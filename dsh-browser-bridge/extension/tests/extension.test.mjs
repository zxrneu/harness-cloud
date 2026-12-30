import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { resolve, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';

import { BridgeErrorCode, MANAGED_TAB_GROUP_TITLE } from '../shared/protocol.js';
import { patchLocalConfig } from '../background/storage.js';
import { createTabGroupManager } from '../background/tab-group-manager.js';
import { createDebuggerDriver } from '../background/debugger-driver.js';
import { createExtensionFileTransfer } from '../background/file-transfer.js';
import { createOffscreenTransport } from '../offscreen/ws-client.js';

const extRoot = resolve(dirname(fileURLToPath(import.meta.url)), '..');

function createMemoryStorage() {
  const store = new Map();
  return {
    async get(key) {
      if (typeof key === 'string') return { [key]: store.get(key) };
      const out = {};
      for (const [k, v] of store.entries()) out[k] = v;
      return out;
    },
    async set(obj) {
      for (const [k, v] of Object.entries(obj)) store.set(k, structuredClone(v));
    },
  };
}

function createMockChrome() {
  const tabs = new Map();
  const groups = new Map();
  let nextTabId = 100;
  let nextGroupId = 10;
  const attached = new Set();
  const cdpCalls = [];
  const downloads = [];

  const chromeApi = {
    storage: {
      local: createMemoryStorage(),
      session: createMemoryStorage(),
    },
    tabs: {
      async get(id) {
        const t = tabs.get(id);
        if (!t) throw new Error(`No tab with id ${id}`);
        return { ...t };
      },
      async query(filter = {}) {
        return [...tabs.values()]
          .filter((t) => (filter.groupId === undefined || t.groupId === filter.groupId))
          .map((t) => ({ ...t }));
      },
      async create(opts) {
        const id = nextTabId++;
        const tab = {
          id,
          windowId: opts.windowId ?? 1,
          url: opts.url,
          title: 'New Tab',
          active: Boolean(opts.active),
          groupId: -1,
        };
        tabs.set(id, tab);
        return { ...tab };
      },
      async group({ tabIds, groupId }) {
        let gid = groupId;
        if (gid === undefined) {
          gid = nextGroupId++;
          groups.set(gid, { id: gid, title: '', color: 'grey', windowId: 1 });
        }
        for (const id of tabIds) {
          const t = tabs.get(id);
          if (t) t.groupId = gid;
        }
        return gid;
      },
      async ungroup(tabId) {
        const t = tabs.get(tabId);
        if (t) t.groupId = -1;
      },
      async remove(tabId) {
        tabs.delete(tabId);
      },
      async update(tabId, props) {
        const t = tabs.get(tabId);
        if (t) Object.assign(t, props);
      },
    },
    tabGroups: {
      async get(id) {
        const g = groups.get(id);
        if (!g) throw new Error('missing group');
        return { ...g };
      },
      async query(filter = {}) {
        return [...groups.values()].filter((g) => !filter.title || g.title === filter.title);
      },
      async update(id, props) {
        const g = groups.get(id);
        if (g) Object.assign(g, props);
      },
    },
    debugger: {
      async attach({ tabId }) {
        attached.add(tabId);
      },
      async detach({ tabId }) {
        attached.delete(tabId);
      },
      async sendCommand(target, method, params) {
        cdpCalls.push({ target, method, params });
        if (method === 'DOM.resolveNode') return { object: { objectId: 'obj-1' } };
        if (method === 'DOM.getDocument') return { root: { nodeId: 1 } };
        if (method === 'DOM.querySelector') return { nodeId: 2 };
        if (method === 'Runtime.callFunctionOn') return { result: { value: { ok: true, mode: 'input', count: 1 } } };
        if (method === 'Fetch.getResponseBody') {
          return { body: Buffer.from('col1,col2\n1,2\n').toString('base64'), base64Encoded: true };
        }
        if (method === 'Runtime.evaluate' && String(params?.expression || '').includes('blob:')) {
          return {
            result: {
              value: {
                base64: Buffer.from('blob-export-data').toString('base64'),
                mime: 'text/csv',
                size: 16,
              },
            },
          };
        }
        return { ok: true };
      },
    },
    downloads: {
      async download(opts) {
        downloads.push(opts);
        return 777;
      },
    },
    _tabs: tabs,
    _groups: groups,
    _attached: attached,
    _cdpCalls: cdpCalls,
    _downloads: downloads,
  };
  return chromeApi;
}

test('manifest.json is valid MV3 and references real PNG icons', () => {
  const manifest = JSON.parse(readFileSync(resolve(extRoot, 'manifest.json'), 'utf8'));
  assert.equal(manifest.manifest_version, 3);
  assert.equal(manifest.background.type, 'module');
  for (const size of ['16', '48', '128']) {
    const iconBytes = readFileSync(resolve(extRoot, manifest.icons[size]));
    assert.equal(iconBytes.subarray(0, 8).toString('hex'), '89504e470d0a1a0a');
    assert.equal(iconBytes.readUInt32BE(16), Number(size));
    assert.equal(iconBytes.readUInt32BE(20), Number(size));
  }
});

test('TabGroupManager enforces strict DSH group isolation and blocks non-HTTP schemes', async () => {
  const chromeApi = createMockChrome();
  chromeApi._tabs.set(1, { id: 1, windowId: 1, url: 'https://github.com/deepseek-ai', title: 'GitHub', active: true, groupId: -1 });
  chromeApi._tabs.set(2, { id: 2, windowId: 1, url: 'https://mail.personal.example', title: 'Personal Mail', active: false, groupId: -1 });
  chromeApi._tabs.set(3, { id: 3, windowId: 1, url: 'chrome://settings', title: 'Settings', active: false, groupId: -1 });

  const mgr = createTabGroupManager(chromeApi);

  // Unauthorized tab is rejected
  await assert.rejects(() => mgr.assertTabAuthorized(1), (err) => err.code === BridgeErrorCode.TAB_NOT_AUTHORIZED);
  await assert.rejects(() => mgr.authorizeTab(3), (err) => err.code === BridgeErrorCode.FORBIDDEN);

  // Authorize tab 1 into DSH group
  const auth = await mgr.authorizeTab(1);
  assert.equal(auth.tabId, 1);
  assert.equal(chromeApi._groups.get(auth.groupId).title, MANAGED_TAB_GROUP_TITLE);

  // Tab 1 succeeds; Tab 2 remains strictly unauthorized
  await mgr.assertTabAuthorized(1);
  await assert.rejects(() => mgr.assertTabAuthorized(2), (err) => err.code === BridgeErrorCode.TAB_NOT_AUTHORIZED);

  // Creating a new tab places it into the same DSH group
  const created = await mgr.createAuthorizedTab('https://docs.example.com');
  assert.equal(created.groupId, auth.groupId);
  const listed = await mgr.listAuthorizedTabs();
  assert.equal(listed.length, 2);
});

test('DebuggerDriver blocks eval/cookies by default and allows once explicitly enabled', async () => {
  const chromeApi = createMockChrome();
  chromeApi._tabs.set(1, { id: 1, windowId: 1, url: 'https://app.example.com', title: 'App', active: true, groupId: -1 });
  const mgr = createTabGroupManager(chromeApi);
  await mgr.authorizeTab(1);
  const driver = createDebuggerDriver(chromeApi, mgr);

  // Blocked by default fail-closed capabilities
  await assert.rejects(
    () => driver.sendCommand(1, 'Runtime.evaluate', { expression: '1+1' }),
    (err) => err.code === BridgeErrorCode.CAPABILITY_DISABLED,
  );
  await assert.rejects(
    () => driver.sendCommand(1, 'Network.getCookies', {}),
    (err) => err.code === BridgeErrorCode.CAPABILITY_DISABLED,
  );
  await assert.rejects(
    () => driver.sendCommand(1, 'Browser.close', {}),
    (err) => err.code === BridgeErrorCode.FORBIDDEN,
  );

  // Enable allowEval and retry
  await patchLocalConfig({ capabilities: { allowEval: true } }, chromeApi.storage.local);
  const res = await driver.sendCommand(1, 'Runtime.evaluate', { expression: '1+1' });
  assert.equal(res.ok, true);
  assert.equal(chromeApi._attached.has(1), true);
});

test('ExtensionFileTransfer handles DataTransfer upload, download fallback, and HTTP/blob capture', async () => {
  const chromeApi = createMockChrome();
  chromeApi._tabs.set(1, { id: 1, windowId: 1, url: 'https://oa.example.com/form', title: 'OA', active: true, groupId: -1 });
  const mgr = createTabGroupManager(chromeApi);
  await mgr.authorizeTab(1);
  const driver = createDebuggerDriver(chromeApi, mgr);

  const notifications = [];
  const transfer = createExtensionFileTransfer({
    chromeApi,
    tabManager: mgr,
    debuggerDriver: driver,
    sendToOffscreen: async () => ({ ok: true }),
  });

  // Disabled by default
  await assert.rejects(
    () => transfer.uploadToElement({ tabId: 1, selector: 'input[type=file]', filename: 'a.txt', transfer: { kind: 'inline-chunks', transferId: 't1' } }),
    (err) => err.code === BridgeErrorCode.CAPABILITY_DISABLED,
  );

  // Enable allowFileTransfer
  await patchLocalConfig(
    {
      wsUrl: 'wss://cloud.example.com/u/alice/_browser_bridge/ws',
      token: 'dshbb_v1_' + 'a'.repeat(40),
      capabilities: { allowFileTransfer: true },
    },
    chromeApi.storage.local,
  );

  const payload = Buffer.from('hello remote workspace file');
  const sha256 = createHash('sha256').update(payload).digest('hex');
  transfer.receiveChunk({ transferId: 'up1', index: 0, total: 1, base64: payload.toString('base64') });
  const upRes = await transfer.uploadToElement({
    tabId: 1,
    selector: 'input[type=file]',
    filename: '../report.pdf',
    mimeType: 'application/pdf',
    sha256,
    transfer: { kind: 'inline-chunks', transferId: 'up1' },
  });
  assert.equal(upRes.ok, true);
  assert.equal(upRes.filename, 'report.pdf');
  assert.equal(upRes.injectedMode, 'input');

  // Fallback download into Downloads/dsh-uploads/
  const fbRes = await transfer.downloadFallback({
    filename: 'big.zip',
    transfer: { kind: 'http-ticket', url: 'https://cloud.example.com/u/alice/_browser_bridge/transfer/t1', ticket: 'ticket_0123456789abcdef' },
  });
  assert.equal(fbRes.downloadId, 777);
  assert.equal(chromeApi._downloads[0].filename, 'dsh-uploads/big.zip');

  // Reverse capture: HTTP Content-Disposition attachment via Fetch.requestPaused
  await transfer.handleFetchPaused(
    1,
    {
      requestId: 'req-1',
      request: { url: 'https://oa.example.com/export' },
      responseHeaders: [
        { name: 'Content-Disposition', value: 'attachment; filename="sales-2026.csv"' },
        { name: 'Content-Type', value: 'text/csv; charset=utf-8' },
      ],
    },
    async (method, params) => { notifications.push({ method, params }); },
    async () => ({}),
  );
  const capturedHttp = notifications.find((n) => n.method === 'file/capturedDownload');
  assert.ok(capturedHttp);
  assert.equal(capturedHttp.params.filename, 'sales-2026.csv');
  assert.equal(capturedHttp.params.sourceKind, 'http');

  // Reverse capture: frontend blob: URL export
  notifications.length = 0;
  await transfer.captureBlobDownload(
    1,
    'blob:https://oa.example.com/1234-5678',
    'chart.csv',
    async (method, params) => { notifications.push({ method, params }); },
    async () => ({}),
  );
  const capturedBlob = notifications.find((n) => n.method === 'file/capturedDownload');
  assert.ok(capturedBlob);
  assert.equal(capturedBlob.params.filename, 'chart.csv');
  assert.equal(capturedBlob.params.sourceKind, 'blob');
});

test('OffscreenTransport handles auth_error (1008) without reconnect loop and sleeping (503) state cleanly', async () => {
  const events = [];
  const instances = [];

  class FakeWS {
    static OPEN = 1;
    constructor(url, protocols) {
      this.url = url;
      this.protocols = protocols;
      this.readyState = 0;
      this.listeners = new Map();
      instances.push(this);
    }
    addEventListener(type, fn) {
      const list = this.listeners.get(type) || [];
      list.push(fn);
      this.listeners.set(type, list);
    }
    emit(type, ev = {}) {
      for (const fn of this.listeners.get(type) || []) fn(ev);
    }
    send() {}
    close() {}
  }

  const transport = createOffscreenTransport({
    WebSocketCtor: FakeWS,
    sendToServiceWorker: async (msg) => { events.push(msg); },
  });

  transport.connect({
    wsUrl: 'wss://cloud.example.com/u/alice/_browser_bridge/ws',
    token: 'dshbb_v1_' + 'b'.repeat(40),
    autoReconnect: true,
  });

  assert.equal(instances.length, 1);
  assert.deepEqual(instances[0].protocols, ['dsh-browser-bridge.v1', 'dsh-bridge-auth.dshbb_v1_' + 'b'.repeat(40)]);

  // Simulate 401/policy close -> auth_error (no reconnect scheduled)
  instances[0].emit('close', { code: 1008, reason: 'Invalid token' });
  assert.equal(events.at(-1).state, 'auth_error');

  // Reconnect and simulate sleeping 503 close (closed before open)
  transport.connect({
    wsUrl: 'wss://cloud.example.com/u/alice/_browser_bridge/ws',
    token: 'dshbb_v1_' + 'b'.repeat(40),
    autoReconnect: false,
  });
  instances[1].emit('close', { code: 1006, reason: '' });
  assert.equal(events.at(-1).state, 'sleeping');
  transport.disconnect();
});

test('TabGroupManager accepts pendingUrl while newly opened Chrome tab is still loading (url === "")', async () => {
  const chromeApi = createMockChrome();
  await patchLocalConfig({ capabilities: { allowNavigation: true } }, chromeApi.storage.local);
  const manager = createTabGroupManager(chromeApi);

  const created = await manager.createAuthorizedTab('https://example.com', true);
  // Simulate Chrome's initial loading state where tab.url is "" and tab.pendingUrl holds the destination URL
  const raw = chromeApi._tabs.get(created.tabId);
  raw.url = '';
  raw.pendingUrl = 'https://example.com/';
  raw.status = 'loading';

  const list = await manager.listAuthorizedTabs();
  assert.equal(list.length, 1);
  assert.equal(list[0].tabId, created.tabId);
  assert.equal(list[0].url, 'https://example.com/');
  assert.equal(list[0].status, 'loading');

  const auth = await manager.assertTabAuthorized(created.tabId);
  assert.equal(auth.tab.id, created.tabId);

  // Blocked schemes in pendingUrl must still be rejected
  raw.pendingUrl = 'chrome://settings';
  await assert.rejects(() => manager.assertTabAuthorized(created.tabId), /URL blocked/);
  assert.equal((await manager.listAuthorizedTabs()).length, 0);
});
