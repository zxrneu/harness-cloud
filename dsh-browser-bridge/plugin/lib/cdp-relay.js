/**
 * Mode 2 (`cdp-relay`): Loopback-only virtual Browser-level CDP server (127.0.0.1:<ephemeralPort>)
 * backed by the Chrome extension WebSocket.
 * - Serves /json/version, /json/list, and Browser-level CDP (Browser.getVersion, Target.*, flattened sessionId routing)
 * - Enforces GuardrailEngine on every CDP frame
 * - Transparently intercepts `DOM.setFileInputFiles` for remote `/workspace/...` paths and bridges them
 *   over FileTransferManager + DataTransfer injection so Playwright MCP file uploads work cross-network!
 */
import { createServer } from 'node:http';
import { randomBytes } from 'node:crypto';
import { existsSync } from 'node:fs';
import { acceptWebSocketUpgrade } from './rfc6455.js';

export class VirtualCdpRelayServer {
  constructor({ bridge, guard, fileTransfer, getPublicTransferBaseUrl = () => '', getActiveAgent = () => undefined }) {
    this.bridge = bridge;
    this.guard = guard;
    this.fileTransfer = fileTransfer;
    this.getPublicTransferBaseUrl = getPublicTransferBaseUrl;
    this.getActiveAgent = getActiveAgent;

    this._server = null;
    this._port = null;
    this._browserId = randomBytes(8).toString('hex');
    this._clients = new Set();
    // sessionId <-> tabId mapping for flattened Target sessions
    this._sessionToTab = new Map();
    this._tabToSession = new Map();
    this._knownTargets = new Map();
    this._onCdpEvent = (ev) => this._forwardExtensionEvent(ev);
    this._onTabsChanged = () => { this._broadcastTargets().catch(() => {}); };
    this._onCdpDetached = (ev) => this._handleCdpDetached(ev);
  }

  getEndpoint() {
    if (!this._port) return null;
    return `http://127.0.0.1:${this._port}`;
  }

  getBrowserWsUrl() {
    if (!this._port) return null;
    return `ws://127.0.0.1:${this._port}/devtools/browser/${this._browserId}`;
  }

  async start() {
    if (this._server) return this.getEndpoint();

    this._server = createServer((req, res) => this._handleHttp(req, res));
    this._server.on('upgrade', (req, socket, head) => this._handleUpgrade(req, socket, head));
    this.bridge.on('cdpEvent', this._onCdpEvent);
    this.bridge.on('tabsChanged', this._onTabsChanged);
    this.bridge.on('cdpDetached', this._onCdpDetached);
    for (const tab of this.bridge.getTabs()) {
      this._knownTargets.set(tab.tabId, this._targetInfoForTab(tab));
    }

    await new Promise((resolve, reject) => {
      this._server.once('error', reject);
      this._server.listen(0, '127.0.0.1', () => {
        const addr = this._server.address();
        this._port = typeof addr === 'object' && addr ? addr.port : null;
        resolve();
      });
    });

    return this.getEndpoint();
  }

  async stop() {
    this.bridge.off('cdpEvent', this._onCdpEvent);
    this.bridge.off('tabsChanged', this._onTabsChanged);
    this.bridge.off('cdpDetached', this._onCdpDetached);
    for (const ws of this._clients) {
      ws.close(1001, 'cdp relay stopping');
    }
    this._clients.clear();
    this._sessionToTab.clear();
    this._tabToSession.clear();
    this._knownTargets.clear();
    if (this._server) {
      const srv = this._server;
      this._server = null;
      this._port = null;
      await new Promise((resolve) => srv.close(() => resolve()));
    }
  }

  _targetInfoForTab(tab) {
    return {
      targetId: `dsh-tab-${tab.tabId}`,
      type: 'page',
      title: tab.title || '',
      url: tab.url || 'about:blank',
      attached: this._tabToSession.has(tab.tabId),
      canAccessOpener: false,
      browserContextId: 'dsh-managed-context',
    };
  }

  _handleHttp(req, res) {
    const urlObj = new URL(req.url || '/', 'http://127.0.0.1');
    const pathname = urlObj.pathname.replace(/\/+$/, '') || '/';
    res.setHeader('content-type', 'application/json; charset=utf-8');
    res.setHeader('cache-control', 'no-store');

    if (pathname === '/json/version') {
      res.writeHead(200);
      res.end(
        JSON.stringify({
          Browser: 'DSH-Browser-Bridge/0.1',
          'Protocol-Version': '1.3',
          'User-Agent': this.bridge.getStatus().browserInfo || 'Chrome/DSH-Bridge',
          webSocketDebuggerUrl: this.getBrowserWsUrl(),
        }),
      );
      return;
    }

    if (pathname === '/json/list' || pathname === '/json') {
      const list = this.bridge.getTabs().map((t) => ({
        id: `dsh-tab-${t.tabId}`,
        type: 'page',
        title: t.title || '',
        url: t.url || '',
        webSocketDebuggerUrl: `ws://127.0.0.1:${this._port}/devtools/page/${t.tabId}`,
      }));
      res.writeHead(200);
      res.end(JSON.stringify(list));
      return;
    }

    res.writeHead(404);
    res.end(JSON.stringify({ error: 'not found' }));
  }

  _handleUpgrade(req, socket, head) {
    const ws = acceptWebSocketUpgrade(req, socket, head);
    if (!ws) return;
    this._clients.add(ws);
    ws.on('message', (data) => {
      if (typeof data === 'string') {
        this._handleClientMessage(ws, data).catch(() => {});
      }
    });
    ws.on('close', () => {
      this._clients.delete(ws);
    });
  }

  async _handleClientMessage(ws, text) {
    let msg;
    try {
      msg = JSON.parse(text);
    } catch {
      return;
    }
    const { id, method, params = {}, sessionId } = msg;
    if (id === undefined || typeof method !== 'string') return;

    const reply = (result) => ws.sendText(JSON.stringify({ id, ...(sessionId ? { sessionId } : {}), result }));
    const fail = (code, message) => ws.sendText(JSON.stringify({ id, ...(sessionId ? { sessionId } : {}), error: { code, message } }));

    try {
      if (!sessionId) {
        if (method === 'Browser.getVersion') {
          reply({
            protocolVersion: '1.3',
            product: 'DSH-Browser-Bridge/0.1',
            revision: '0',
            userAgent: this.bridge.getStatus().browserInfo || 'Chrome/DSH-Bridge',
            jsVersion: 'V8',
          });
          return;
        }
        if (method === 'Browser.getWindowForTarget') {
          reply({
            windowId: 1,
            bounds: { left: 0, top: 0, width: 1280, height: 800, windowState: 'normal' },
          });
          return;
        }
        if (method === 'Target.getBrowserContexts') {
          reply({ browserContextIds: [] });
          return;
        }
        if (method === 'Target.createBrowserContext') {
          reply({ browserContextId: 'dsh-managed-context' });
          return;
        }
        if (method === 'Target.disposeBrowserContext') {
          reply({});
          return;
        }
        if (method === 'Target.getTargetInfo') {
          if (params.targetId) {
            const tabId = this._parseTargetTabId(params.targetId);
            const tab = this.bridge.getTabs().find((t) => t.tabId === tabId);
            if (tab) {
              reply({ targetInfo: this._targetInfoForTab(tab) });
              return;
            }
          }
          reply({
            targetInfo: {
              targetId: 'browser',
              type: 'browser',
              title: '',
              url: '',
              attached: true,
              canAccessOpener: false,
            },
          });
          return;
        }
        if (method === 'Target.getTargets') {
          reply({ targetInfos: this.bridge.getTabs().map((t) => this._targetInfoForTab(t)) });
          return;
        }
        if (method === 'Target.setDiscoverTargets') {
          reply({});
          if (params.discover) {
            for (const tab of this.bridge.getTabs()) {
              ws.sendText(JSON.stringify({ method: 'Target.targetCreated', params: { targetInfo: this._targetInfoForTab(tab) } }));
            }
          }
          return;
        }
        if (method === 'Target.setAutoAttach') {
          ws._autoAttach = Boolean(params.autoAttach);
          reply({});
          if (params.autoAttach) {
            for (const tab of this.bridge.getTabs()) {
              const sid = await this._ensureAttachedSession(tab.tabId);
              ws.sendText(
                JSON.stringify({
                  method: 'Target.attachedToTarget',
                  params: { sessionId: sid, targetInfo: this._targetInfoForTab(tab), waitingForDebugger: false },
                }),
              );
            }
          }
          return;
        }
        if (method === 'Target.attachToTarget') {
          const tabId = this._parseTargetTabId(params.targetId);
          const sid = await this._ensureAttachedSession(tabId);
          reply({ sessionId: sid });
          const tab = this.bridge.getTabs().find((t) => t.tabId === tabId);
          if (tab) {
            ws.sendText(
              JSON.stringify({
                method: 'Target.attachedToTarget',
                params: { sessionId: sid, targetInfo: this._targetInfoForTab(tab), waitingForDebugger: false },
              }),
            );
          }
          return;
        }
        if (method === 'Target.detachFromTarget') {
          const sid = params.sessionId;
          const tabId = this._sessionToTab.get(sid);
          if (tabId !== undefined) {
            this._sessionToTab.delete(sid);
            this._tabToSession.delete(tabId);
            await this.bridge.request('cdp/detach', { tabId }).catch(() => {});
          }
          reply({});
          return;
        }
        if (method === 'Target.createTarget') {
          const rawUrl = typeof params.url === 'string' ? params.url.trim() : '';
          const safeUrl = !rawUrl || rawUrl === 'about:blank' ? 'https://example.com' : rawUrl;
          const created = await this.bridge.request('tab/create', { url: safeUrl, active: true });
          const targetId = `dsh-tab-${created.tabId}`;
          const targetInfo = this._targetInfoForTab(created);
          this._knownTargets.set(created.tabId, targetInfo);
          for (const client of this._clients) {
            client.sendText(JSON.stringify({ method: 'Target.targetCreated', params: { targetInfo } }));
            if (client._autoAttach) {
              const sid = await this._ensureAttachedSession(created.tabId);
              client.sendText(
                JSON.stringify({
                  method: 'Target.attachedToTarget',
                  params: { sessionId: sid, targetInfo: this._targetInfoForTab(created), waitingForDebugger: false },
                }),
              );
            }
          }
          reply({ targetId });
          return;
        }
        if (method === 'Target.closeTarget') {
          const tabId = this._parseTargetTabId(params.targetId);
          await this.bridge.request('tab/close', { tabId });
          this._emitTargetRemoved(tabId);
          reply({ success: true });
          return;
        }
        if (method === 'Target.activateTarget') {
          const tabId = this._parseTargetTabId(params.targetId);
          await this.bridge.request('tab/activate', { tabId });
          reply({});
          return;
        }
      }

      // Session-scoped CDP commands handled locally by the virtual browser relay.
      if (method === 'Target.setAutoAttach' || method === 'Target.setDiscoverTargets') {
        reply({});
        return;
      }

      // Session-scoped CDP command -> enforce guardrails + forward to extension.
      const tabId = sessionId ? this._sessionToTab.get(sessionId) : this.bridge.getTabs()[0]?.tabId;
      if (tabId === undefined) {
        fail(-32000, 'No authorized tab attached for CDP session');
        return;
      }

      // Enforce GuardrailEngine on every CDP frame traversing the relay.
      const activeAgent = this.getActiveAgent();
      await this.guard.enforceCdpCommand({
        capabilities: this.bridge.getCapabilities(),
        method,
        params,
        exec: activeAgent ? { agent: activeAgent } : undefined,
      });

      // Transparent cross-network file upload bridge for Playwright MCP's DOM.setFileInputFiles!
      if (method === 'DOM.setFileInputFiles' && Array.isArray(params.files) && params.files.length > 0 && this.fileTransfer) {
        const firstPath = params.files[0];
        if (typeof firstPath === 'string' && existsSync(firstPath)) {
          const prepared = this.fileTransfer.prepareRemoteToLocal(firstPath, {
            publicTransferBaseUrl: this.getPublicTransferBaseUrl(),
          });
          for (const chunk of prepared.chunks) {
            await this.bridge.request('file/chunk', chunk);
          }
          let backendNodeId = params.backendNodeId;
          if (!backendNodeId && typeof params.nodeId === 'number') {
            const desc = await this.bridge.request('cdp/send', { tabId, method: 'DOM.describeNode', params: { nodeId: params.nodeId } });
            backendNodeId = desc?.node?.backendNodeId;
          }
          await this.bridge.request('file/uploadToElement', {
            tabId,
            backendNodeId,
            mode: 'input',
            filename: prepared.meta.filename,
            mimeType: prepared.meta.mimeType,
            size: prepared.meta.size,
            sha256: prepared.sha256,
            transfer: prepared.transfer,
          });
          reply({});
          return;
        }
      }

      // Because the extension enables Runtime during initial debugger attach (before Playwright
      // maps its CDP session), Chrome will not re-emit Runtime.executionContextCreated on a second
      // Runtime.enable unless Runtime is toggled off first. Resetting Runtime ensures Playwright
      // always receives all existing execution contexts and never hangs waiting for them.
      if (method === 'Runtime.enable') {
        await this.bridge.request('cdp/send', { tabId, method: 'Runtime.disable', params: {} }).catch(() => {});
      }

      const result = await this.bridge.request('cdp/send', { tabId, method, params });
      reply(result ?? {});
    } catch (err) {
      fail(-32000, err?.message || String(err));
    }
  }

  async _ensureAttachedSession(tabId) {
    if (this._tabToSession.has(tabId)) {
      return this._tabToSession.get(tabId);
    }
    await this.bridge.request('cdp/attach', { tabId });
    const sid = `dsh-sess-${tabId}-${randomBytes(4).toString('hex')}`;
    this._tabToSession.set(tabId, sid);
    this._sessionToTab.set(sid, tabId);
    return sid;
  }

  _parseTargetTabId(targetId) {
    const m = String(targetId || '').match(/^dsh-tab-(\d+)$/);
    if (!m) throw new Error(`Invalid targetId "${targetId}"`);
    return Number(m[1]);
  }

  _forwardExtensionEvent(ev) {
    const sid = this._tabToSession.get(ev?.tabId);
    if (!sid) return;
    const frame = JSON.stringify({ sessionId: sid, method: ev.method, params: ev.params ?? {} });
    for (const ws of this._clients) {
      ws.sendText(frame);
    }
  }

  _handleCdpDetached(ev) {
    const tabId = ev?.tabId;
    if (typeof tabId !== 'number') return;
    const sid = this._tabToSession.get(tabId);
    if (!sid) return;
    this._tabToSession.delete(tabId);
    this._sessionToTab.delete(sid);
    const frame = JSON.stringify({
      method: 'Target.detachedFromTarget',
      params: { sessionId: sid, targetId: `dsh-tab-${tabId}` },
    });
    for (const ws of this._clients) {
      ws.sendText(frame);
    }
  }

  _emitTargetRemoved(tabId) {
    const sid = this._tabToSession.get(tabId);
    if (sid) {
      this._tabToSession.delete(tabId);
      this._sessionToTab.delete(sid);
      const detachFrame = JSON.stringify({
        method: 'Target.detachedFromTarget',
        params: { sessionId: sid, targetId: `dsh-tab-${tabId}` },
      });
      for (const ws of this._clients) {
        ws.sendText(detachFrame);
      }
    }
    if (this._knownTargets.delete(tabId)) {
      const destroyFrame = JSON.stringify({
        method: 'Target.targetDestroyed',
        params: { targetId: `dsh-tab-${tabId}` },
      });
      for (const ws of this._clients) {
        ws.sendText(destroyFrame);
      }
    }
  }

  async _broadcastTargets() {
    const currentTabs = this.bridge.getTabs();
    const currentIds = new Set(currentTabs.map((t) => t.tabId));

    // Notify clients about any closed or unauthorized tabs so Playwright drops stale pages immediately.
    const goneIds = new Set();
    for (const tabId of this._knownTargets.keys()) {
      if (!currentIds.has(tabId)) goneIds.add(tabId);
    }
    for (const tabId of this._tabToSession.keys()) {
      if (!currentIds.has(tabId)) goneIds.add(tabId);
    }
    for (const tabId of goneIds) {
      this._emitTargetRemoved(tabId);
    }

    for (const tab of currentTabs) {
      const isNew = !this._knownTargets.has(tab.tabId);
      const targetInfo = this._targetInfoForTab(tab);
      this._knownTargets.set(tab.tabId, targetInfo);
      const frame = JSON.stringify({
        method: isNew ? 'Target.targetCreated' : 'Target.targetInfoChanged',
        params: { targetInfo },
      });
      for (const ws of this._clients) {
        ws.sendText(frame);
        if (isNew && ws._autoAttach && !this._tabToSession.has(tab.tabId)) {
          try {
            const sid = await this._ensureAttachedSession(tab.tabId);
            ws.sendText(
              JSON.stringify({
                method: 'Target.attachedToTarget',
                params: { sessionId: sid, targetInfo: this._targetInfoForTab(tab), waitingForDebugger: false },
              }),
            );
          } catch {
            // Best-effort auto-attach for newly discovered tabs.
          }
        }
      }
    }
  }
}
