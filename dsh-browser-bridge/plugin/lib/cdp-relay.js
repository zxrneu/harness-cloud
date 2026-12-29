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
    this._onCdpEvent = (ev) => this._forwardExtensionEvent(ev);
    this._onTabsChanged = () => this._broadcastTargets();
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
    for (const ws of this._clients) {
      ws.close(1001, 'cdp relay stopping');
    }
    this._clients.clear();
    this._sessionToTab.clear();
    this._tabToSession.clear();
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
    res.setHeader('content-type', 'application/json; charset=utf-8');
    res.setHeader('cache-control', 'no-store');

    if (urlObj.pathname === '/json/version') {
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

    if (urlObj.pathname === '/json/list' || urlObj.pathname === '/json') {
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
          const created = await this.bridge.request('tab/create', { url: params.url || 'https://example.com', active: true });
          reply({ targetId: `dsh-tab-${created.tabId}` });
          return;
        }
        if (method === 'Target.closeTarget') {
          const tabId = this._parseTargetTabId(params.targetId);
          await this.bridge.request('tab/close', { tabId });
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

  _broadcastTargets() {
    for (const tab of this.bridge.getTabs()) {
      const frame = JSON.stringify({
        method: 'Target.targetInfoChanged',
        params: { targetInfo: this._targetInfoForTab(tab) },
      });
      for (const ws of this._clients) {
        ws.sendText(frame);
      }
    }
  }
}
