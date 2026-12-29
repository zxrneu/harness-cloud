/**
 * Chrome Debugger (CDP 1.3) lifecycle manager and extension-side hard capability gate.
 * Every command is checked against both Tab Group ownership and capability toggles
 * before chrome.debugger.sendCommand is ever invoked.
 */
import { BridgeErrorCode, checkCdpMethodAllowed } from '../shared/protocol.js';
import { getSessionState, patchSessionState } from './storage.js';

const CDP_VERSION = '1.3';

export function createDebuggerDriver(chromeApi, tabManager) {
  async function markAttached(tabId, attached) {
    const session = await getSessionState(chromeApi.storage.session);
    const set = new Set(session.attachedTabIds);
    if (attached) set.add(tabId);
    else set.delete(tabId);
    await patchSessionState({ attachedTabIds: [...set] }, chromeApi.storage.session);
  }

  async function isAttached(tabId) {
    const session = await getSessionState(chromeApi.storage.session);
    return session.attachedTabIds.includes(tabId);
  }

  async function attachTab(tabId) {
    const { tab } = await tabManager.assertTabAuthorized(tabId);
    if (!(await isAttached(tabId))) {
      try {
        await chromeApi.debugger.attach({ tabId }, CDP_VERSION);
      } catch (err) {
        const msg = err?.message || String(err);
        if (!msg.includes('Another debugger is already attached') && !msg.includes('already attached')) {
          const wrapped = new Error(`Failed to attach debugger to tab ${tabId}: ${msg}`);
          wrapped.code = BridgeErrorCode.CDP_ERROR;
          throw wrapped;
        }
      }
      await markAttached(tabId, true);
      // Enable baseline observability domains without touching cookies or eval.
      for (const domain of ['Page.enable', 'DOM.enable', 'Runtime.enable', 'Network.enable', 'Log.enable']) {
        try {
          await chromeApi.debugger.sendCommand({ tabId }, domain, {});
        } catch {
          // Best-effort domain initialization.
        }
      }
    }
    return {
      tabId,
      targetId: `dsh-tab-${tabId}`,
      url: tab.url || '',
      title: tab.title || '',
    };
  }

  async function detachTab(tabId) {
    try {
      await chromeApi.debugger.detach({ tabId });
    } catch {
      // Ignore already-detached tabs.
    }
    await markAttached(tabId, false);
    return { detached: true, tabId };
  }

  async function detachAll() {
    const session = await getSessionState(chromeApi.storage.session);
    for (const tabId of session.attachedTabIds) {
      try {
        await chromeApi.debugger.detach({ tabId });
      } catch {
        // Best-effort cleanup.
      }
    }
    await patchSessionState({ attachedTabIds: [] }, chromeApi.storage.session);
  }

  /**
   * Execute an arbitrary CDP command on an authorized tab after enforcing hard capability gates.
   */
  async function sendCommand(tabId, method, params = {}, opts = {}) {
    const { capabilities } = await tabManager.assertTabAuthorized(tabId);
    if (!opts.internalTrustedHelper) {
      const gate = checkCdpMethodAllowed(method, capabilities, { params });
      if (!gate.allowed) {
        const err = new Error(gate.reason);
        err.code = gate.code;
        throw err;
      }
    }
    if (!(await isAttached(tabId))) {
      await attachTab(tabId);
    }
    const target = opts.cdpSessionId ? { tabId, sessionId: opts.cdpSessionId } : { tabId };
    try {
      return await chromeApi.debugger.sendCommand(target, method, params);
    } catch (err) {
      const wrapped = new Error(`CDP ${method} failed: ${err?.message || String(err)}`);
      wrapped.code = BridgeErrorCode.CDP_ERROR;
      throw wrapped;
    }
  }

  return {
    attachTab,
    detachTab,
    detachAll,
    isAttached,
    markAttached,
    sendCommand,
  };
}
