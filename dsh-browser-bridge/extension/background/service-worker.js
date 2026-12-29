/**
 * Manifest V3 Service Worker entrypoint for DSH Browser Bridge.
 * - Registers all chrome.* listeners synchronously at top level.
 * - Persists all state to chrome.storage.local / chrome.storage.session.
 * - Delegates WebSocket long-lived transport and HTTPS streaming transfers to the Offscreen Document.
 */
import {
  BridgeErrorCode,
  createRpcError,
  createRpcNotification,
  createRpcRequest,
  createRpcResult,
  decodePairingCode,
  isValidBridgeTokenFormat,
  parseRpcFrame,
} from '../shared/protocol.js';
import { getLocalConfig, getSessionState, patchLocalConfig, patchSessionState } from './storage.js';
import { createTabGroupManager } from './tab-group-manager.js';
import { createDebuggerDriver } from './debugger-driver.js';
import { createExtensionFileTransfer } from './file-transfer.js';

const OFFSCREEN_URL = 'offscreen/offscreen.html';
const WATCHDOG_ALARM = 'dsh-bridge-watchdog';

const tabManager = createTabGroupManager(chrome);
const debuggerDriver = createDebuggerDriver(chrome, tabManager);

// Pending RPC requests initiated by the extension toward remote DSH (e.g. file/requestUploadTicket).
const pendingRemoteCalls = new Map();
let nextClientRpcId = 1;

async function ensureOffscreenDocument() {
  const session = await getSessionState(chrome.storage.session);
  if (session.offscreenState === 'creating') return;

  if (typeof chrome.runtime.getContexts === 'function') {
    const existing = await chrome.runtime.getContexts({
      contextTypes: ['OFFSCREEN_DOCUMENT'],
      documentUrls: [chrome.runtime.getURL(OFFSCREEN_URL)],
    });
    if (existing.length > 0) {
      await patchSessionState({ offscreenState: 'ready' });
      return;
    }
  }

  await patchSessionState({ offscreenState: 'creating' });
  try {
    await chrome.offscreen.createDocument({
      url: OFFSCREEN_URL,
      reasons: ['WORKERS'],
      justification: 'Maintain persistent WebSocket connection and streaming file transfers with DSH server.',
    });
    await patchSessionState({ offscreenState: 'ready' });
  } catch (err) {
    const msg = err?.message || String(err);
    if (msg.includes('Only a single offscreen document')) {
      await patchSessionState({ offscreenState: 'ready' });
    } else {
      await patchSessionState({ offscreenState: 'idle' });
      throw err;
    }
  }
}

async function sendToOffscreen(message) {
  await ensureOffscreenDocument();
  return chrome.runtime.sendMessage({ ...message, target: 'offscreen' });
}

async function sendWsFrame(frame) {
  await sendToOffscreen({ type: 'OFFSCREEN_WS_SEND', text: JSON.stringify(frame) });
}

async function notifyRemote(method, params) {
  await sendWsFrame(createRpcNotification(method, params));
}

async function requestRemote(method, params, timeoutMs = 20_000) {
  const id = `ext_${Date.now()}_${nextClientRpcId++}`;
  const promise = new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      pendingRemoteCalls.delete(id);
      reject(new Error(`remote RPC "${method}" timed out`));
    }, timeoutMs);
    pendingRemoteCalls.set(id, {
      resolve: (val) => { clearTimeout(timer); resolve(val); },
      reject: (err) => { clearTimeout(timer); reject(err); },
    });
  });
  await sendWsFrame(createRpcRequest(id, method, params));
  return promise;
}

const fileTransfer = createExtensionFileTransfer({
  chromeApi: chrome,
  tabManager,
  debuggerDriver,
  sendToOffscreen,
});

async function updateBadge(state, tabCount = 0) {
  const map = {
    connected: { text: tabCount > 0 ? String(tabCount) : 'ON', color: '#16A34A' },
    connecting: { text: '...', color: '#2563EB' },
    sleeping: { text: 'ZZZ', color: '#D97706' },
    auth_error: { text: 'ERR', color: '#DC2626' },
    disconnected: { text: '', color: '#64748B' },
  };
  const cfg = map[state] || map.disconnected;
  await chrome.action.setBadgeText({ text: cfg.text });
  await chrome.action.setBadgeBackgroundColor({ color: cfg.color });
}

async function broadcastHello() {
  const [config, tabs] = await Promise.all([getLocalConfig(), tabManager.listAuthorizedTabs()]);
  await notifyRemote('bridge/hello', {
    extensionVersion: chrome.runtime.getManifest().version,
    browserInfo: navigator.userAgent,
    capabilities: config.capabilities,
    tabs,
  });
  await updateBadge('connected', tabs.length);
}

async function connectBridge() {
  const config = await getLocalConfig();
  if (!config.wsUrl || !isValidBridgeTokenFormat(config.token)) {
    await patchSessionState({ connectionState: 'disconnected', lastError: 'Missing valid wsUrl or token' });
    await updateBadge('disconnected');
    return { ok: false, error: 'Missing valid wsUrl or token' };
  }
  await patchLocalConfig({ desiredConnected: true });
  await patchSessionState({ connectionState: 'connecting', lastError: '' });
  await updateBadge('connecting');
  await sendToOffscreen({
    type: 'OFFSCREEN_WS_CONNECT',
    wsUrl: config.wsUrl,
    token: config.token,
    autoReconnect: config.autoReconnect,
  });
  return { ok: true };
}

async function disconnectBridge() {
  await patchLocalConfig({ desiredConnected: false });
  await debuggerDriver.detachAll();
  try {
    await sendToOffscreen({ type: 'OFFSCREEN_WS_DISCONNECT' });
  } catch {
    // Offscreen may not exist.
  }
  await patchSessionState({ connectionState: 'disconnected', lastError: '' });
  await updateBadge('disconnected');
  return { ok: true };
}

async function dispatchRemoteRequest(id, method, params) {
  try {
    let result;
    switch (method) {
      case 'bridge/ping':
        result = { ts: Date.now() };
        break;
      case 'tab/list':
        result = { tabs: await tabManager.listAuthorizedTabs() };
        break;
      case 'tab/create':
        result = await tabManager.createAuthorizedTab(params?.url, params?.active ?? true);
        break;
      case 'tab/close':
        result = await tabManager.closeAuthorizedTab(params?.tabId);
        break;
      case 'tab/activate':
        result = await tabManager.activateAuthorizedTab(params?.tabId);
        break;
      case 'tab/detach':
        await debuggerDriver.detachTab(params?.tabId);
        await tabManager.unauthorizeTab(params?.tabId);
        result = { detached: true, tabId: params?.tabId };
        break;
      case 'cdp/attach':
        result = await debuggerDriver.attachTab(params?.tabId);
        break;
      case 'cdp/detach':
        result = await debuggerDriver.detachTab(params?.tabId);
        break;
      case 'cdp/send':
        result = await debuggerDriver.sendCommand(
          params?.tabId,
          params?.method,
          params?.params ?? {},
          { cdpSessionId: params?.cdpSessionId },
        );
        break;
      case 'file/chunk':
        result = fileTransfer.receiveChunk(params ?? {});
        break;
      case 'file/uploadToElement':
        result = await fileTransfer.uploadToElement(params ?? {});
        break;
      case 'file/downloadFallback':
        result = await fileTransfer.downloadFallback(params ?? {});
        break;
      case 'file/enableDownloadCapture':
        result = await fileTransfer.enableDownloadCapture(params?.tabId);
        break;
      case 'file/disableDownloadCapture':
        result = await fileTransfer.disableDownloadCapture(params?.tabId);
        break;
      default: {
        const err = new Error(`Unsupported RPC method "${method}"`);
        err.code = BridgeErrorCode.INVALID_PARAMS;
        throw err;
      }
    }
    await sendWsFrame(createRpcResult(id, result));
  } catch (err) {
    const code = err?.code || BridgeErrorCode.INTERNAL_ERROR;
    const message = err?.message || String(err);
    await sendWsFrame(createRpcError(id, code, message));
  }
}

async function handleIncomingWsText(text) {
  const frame = parseRpcFrame(text);
  if (!frame) return;

  if (frame.kind === 'request') {
    await dispatchRemoteRequest(frame.id, frame.method, frame.params);
    return;
  }
  if (frame.kind === 'notification') {
    if (frame.method === 'bridge/ping') {
      await notifyRemote('bridge/pong', { ts: Date.now() });
    } else if (frame.method === 'bridge/modeChanged' && typeof frame.params?.mode === 'string') {
      await patchSessionState({ remoteMode: frame.params.mode });
    } else if (frame.method === 'file/chunk') {
      fileTransfer.receiveChunk(frame.params ?? {});
    }
    return;
  }
  if (frame.kind === 'result' || frame.kind === 'error') {
    const pending = pendingRemoteCalls.get(frame.id);
    if (!pending) return;
    pendingRemoteCalls.delete(frame.id);
    if (frame.kind === 'result') pending.resolve(frame.result);
    else pending.reject(new Error(`${frame.error.code}: ${frame.error.message}`));
  }
}

// ── Top-level MV3 Event Registrations ────────────────────────────────────────

chrome.runtime.onInstalled.addListener(async () => {
  await chrome.alarms.create(WATCHDOG_ALARM, { periodInMinutes: 1 });
  const config = await getLocalConfig();
  if (config.desiredConnected && config.wsUrl && config.token) {
    await connectBridge().catch(() => {});
  }
});

chrome.runtime.onStartup.addListener(async () => {
  await chrome.alarms.create(WATCHDOG_ALARM, { periodInMinutes: 1 });
  const config = await getLocalConfig();
  if (config.desiredConnected && config.autoReconnect && config.wsUrl && config.token) {
    await connectBridge().catch(() => {});
  }
});

chrome.alarms.onAlarm.addListener(async (alarm) => {
  if (alarm.name !== WATCHDOG_ALARM) return;
  const [config, session] = await Promise.all([getLocalConfig(), getSessionState()]);
  if (config.desiredConnected && config.autoReconnect && session.connectionState === 'disconnected') {
    await connectBridge().catch(() => {});
  }
});

chrome.debugger.onEvent.addListener(async (source, method, params) => {
  const tabId = source?.tabId;
  if (typeof tabId !== 'number') return;

  if (method === 'Fetch.requestPaused') {
    await fileTransfer.handleFetchPaused(tabId, params, notifyRemote, requestRemote).catch(() => {});
    return;
  }
  if (method === 'Page.downloadWillBegin' && typeof params?.url === 'string' && params.url.startsWith('blob:')) {
    await fileTransfer
      .captureBlobDownload(tabId, params.url, params.suggestedFilename, notifyRemote, requestRemote)
      .catch(() => {});
  }

  const session = await getSessionState();
  if (session.connectionState !== 'connected') return;
  await notifyRemote('cdp/event', {
    tabId,
    cdpSessionId: source.sessionId,
    method,
    params,
  }).catch(() => {});
});

chrome.debugger.onDetach.addListener(async (source, reason) => {
  const tabId = source?.tabId;
  if (typeof tabId !== 'number') return;
  await debuggerDriver.markAttached(tabId, false);
  const session = await getSessionState();
  if (session.connectionState === 'connected') {
    await notifyRemote('cdp/detached', { tabId, reason }).catch(() => {});
  }
});

chrome.tabs.onUpdated.addListener(async (tabId, changeInfo, tab) => {
  const session = await getSessionState();
  const managedGroupId = await tabManager.findManagedGroupId();
  // If user dragged an attached tab out of the DSH group, immediately detach debugger!
  if (session.attachedTabIds.includes(tabId) && (managedGroupId === null || tab.groupId !== managedGroupId)) {
    await debuggerDriver.detachTab(tabId);
  }
  if (session.connectionState === 'connected' && (changeInfo.url || changeInfo.title || changeInfo.groupId !== undefined)) {
    const tabs = await tabManager.listAuthorizedTabs();
    await updateBadge('connected', tabs.length);
    await notifyRemote('tab/updated', { tabs }).catch(() => {});
  }
});

chrome.tabs.onRemoved.addListener(async (tabId) => {
  const session = await getSessionState();
  if (session.attachedTabIds.includes(tabId)) {
    await debuggerDriver.markAttached(tabId, false);
  }
  if (session.connectionState === 'connected') {
    const tabs = await tabManager.listAuthorizedTabs();
    await updateBadge('connected', tabs.length);
    await notifyRemote('tab/removed', { tabId, tabs }).catch(() => {});
  }
});

chrome.runtime.onMessage.addListener((message, _sender, sendResponse) => {
  if (!message || message.target === 'offscreen') return false;

  (async () => {
    switch (message.type) {
      case 'OFFSCREEN_WS_OPEN': {
        await patchSessionState({ connectionState: 'connected', lastError: '' });
        await broadcastHello();
        sendResponse({ ok: true });
        return;
      }
      case 'OFFSCREEN_WS_MESSAGE': {
        await handleIncomingWsText(message.text);
        sendResponse({ ok: true });
        return;
      }
      case 'OFFSCREEN_WS_STATUS': {
        const nextState = message.state || 'disconnected';
        await patchSessionState({ connectionState: nextState, lastError: message.error || '' });
        const tabs = nextState === 'connected' ? await tabManager.listAuthorizedTabs() : [];
        await updateBadge(nextState, tabs.length);
        sendResponse({ ok: true });
        return;
      }
      case 'POPUP_GET_STATE': {
        const [config, session, tabs, activeTabs] = await Promise.all([
          getLocalConfig(),
          getSessionState(),
          tabManager.listAuthorizedTabs(),
          chrome.tabs.query({ active: true, currentWindow: true }),
        ]);
        sendResponse({
          ok: true,
          config: { ...config, hasToken: Boolean(config.token), tokenPreview: config.token ? config.token.slice(0, 14) + '…' : '' },
          session,
          tabs,
          activeTab: activeTabs[0]
            ? { tabId: activeTabs[0].id, title: activeTabs[0].title || '', url: activeTabs[0].url || '', groupId: activeTabs[0].groupId }
            : null,
        });
        return;
      }
      case 'POPUP_SAVE_PAIRING': {
        let wsUrl = message.wsUrl;
        let token = message.token;
        let label = message.label || '';
        if (typeof message.pairCode === 'string' && message.pairCode.trim()) {
          const decoded = decodePairingCode(message.pairCode.trim());
          wsUrl = decoded.wsUrl;
          token = decoded.token;
          label = decoded.label || label;
        }
        if (!wsUrl || !isValidBridgeTokenFormat(token)) {
          sendResponse({ ok: false, error: 'Invalid WebSocket URL or Pairing Token format' });
          return;
        }
        await patchLocalConfig({ wsUrl: wsUrl.trim(), token: token.trim(), label });
        const res = await connectBridge();
        sendResponse(res);
        return;
      }
      case 'POPUP_CONNECT':
        sendResponse(await connectBridge());
        return;
      case 'POPUP_DISCONNECT':
        sendResponse(await disconnectBridge());
        return;
      case 'POPUP_AUTHORIZE_ACTIVE_TAB': {
        const [active] = await chrome.tabs.query({ active: true, currentWindow: true });
        if (!active?.id) {
          sendResponse({ ok: false, error: 'No active tab found' });
          return;
        }
        const added = await tabManager.authorizeTab(active.id);
        const tabs = await tabManager.listAuthorizedTabs();
        const session = await getSessionState();
        if (session.connectionState === 'connected') {
          await updateBadge('connected', tabs.length);
          await notifyRemote('tab/updated', { tabs }).catch(() => {});
        }
        sendResponse({ ok: true, tab: added, tabs });
        return;
      }
      case 'POPUP_UNAUTHORIZE_TAB': {
        await debuggerDriver.detachTab(message.tabId);
        await tabManager.unauthorizeTab(message.tabId);
        const tabs = await tabManager.listAuthorizedTabs();
        const session = await getSessionState();
        if (session.connectionState === 'connected') {
          await updateBadge('connected', tabs.length);
          await notifyRemote('tab/updated', { tabs }).catch(() => {});
        }
        sendResponse({ ok: true, tabs });
        return;
      }
      case 'POPUP_UPDATE_CAPABILITIES': {
        const next = await patchLocalConfig({ capabilities: message.capabilities });
        const session = await getSessionState();
        if (session.connectionState === 'connected') {
          await notifyRemote('bridge/capabilitiesChanged', { capabilities: next.capabilities }).catch(() => {});
        }
        sendResponse({ ok: true, capabilities: next.capabilities });
        return;
      }
      case 'POPUP_PAIR_FROM_ACTIVE_TAB': {
        const [active] = await chrome.tabs.query({ active: true, currentWindow: true });
        if (!active?.id) {
          sendResponse({ ok: false, error: 'No active DSH tab found' });
          return;
        }
        const results = await chrome.scripting.executeScript({
          target: { tabId: active.id },
          func: () => {
            const el = document.querySelector('[data-dsh-browser-bridge-pair]');
            if (!el) return null;
            const val = el.getAttribute('data-dsh-browser-bridge-pair');
            const expires = Number(el.getAttribute('data-dsh-browser-bridge-expires') || '0');
            if (expires && Date.now() > expires) return { expired: true };
            return { pairCode: val };
          },
        });
        const payload = results?.[0]?.result;
        if (!payload) {
          sendResponse({ ok: false, error: '未在当前页面检测到 DSH 配对面板，请先在 DSH 插件页点击「开启一键配对」或直接粘贴配对码。' });
          return;
        }
        if (payload.expired) {
          sendResponse({ ok: false, error: '页面配对码已过期，请在 DSH 面板重新点击「一键配对」。' });
          return;
        }
        const decoded = decodePairingCode(payload.pairCode);
        await patchLocalConfig({ wsUrl: decoded.wsUrl, token: decoded.token, label: decoded.label || '' });
        const res = await connectBridge();
        sendResponse(res);
        return;
      }
      default:
        sendResponse({ ok: false, error: `Unknown message type: ${message.type}` });
    }
  })().catch((err) => {
    sendResponse({ ok: false, error: err?.message || String(err) });
  });

  return true;
});
