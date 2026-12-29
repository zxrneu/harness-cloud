import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { tmpdir } from 'node:os';
import { fileURLToPath, pathToFileURL } from 'node:url';

const repoBridgeRoot = resolve(dirname(fileURLToPath(import.meta.url)), '../..');
const zipPath = resolve(repoBridgeRoot, 'plugin/assets/dsh-browser-bridge-extension.zip');

function listAllFiles(dir, acc = []) {
  for (const name of readdirSync(dir)) {
    const full = join(dir, name);
    if (statSync(full).isDirectory()) listAllFiles(full, acc);
    else acc.push(full);
  }
  return acc;
}

test('QA Extracted ZIP Audit: all manifest assets & ES imports exist inside zip, zero inline JS/event handlers (MV3 CSP)', () => {
  const tmp = mkdtempSync(join(tmpdir(), 'dsh-ext-zip-qa-'));
  try {
    execFileSync('python3', [
      '-c',
      `import zipfile, sys; z = zipfile.ZipFile(sys.argv[1]); assert z.testzip() is None; z.extractall(sys.argv[2])`,
      zipPath,
      tmp,
    ]);

    const extRoot = join(tmp, 'dsh-browser-bridge-extension');
    assert.ok(existsSync(join(extRoot, 'manifest.json')), 'manifest.json missing in extracted zip');
    assert.ok(!existsSync(join(extRoot, 'tests')), 'tests/ must not be packaged into user zip');
    assert.ok(!existsSync(join(extRoot, 'scripts')), 'scripts/ must not be packaged into user zip');

    const manifest = JSON.parse(readFileSync(join(extRoot, 'manifest.json'), 'utf8'));
    assert.equal(manifest.manifest_version, 3);
    assert.ok(existsSync(join(extRoot, manifest.background.service_worker)));
    assert.ok(existsSync(join(extRoot, manifest.action.default_popup)));
    for (const iconPath of Object.values(manifest.icons)) {
      assert.ok(existsSync(join(extRoot, iconPath)), `missing icon ${iconPath}`);
    }

    const files = listAllFiles(extRoot);
    for (const file of files) {
      const content = readFileSync(file, 'utf8');
      if (file.endsWith('.html')) {
        // MV3 CSP forbids inline scripts and inline event handlers
        assert.equal(/<script(?![^>]*\bsrc=)[^>]*>/i.test(content), false, `inline <script> found in ${file}`);
        assert.equal(/\son[a-z]+\s*=/i.test(content), false, `inline on* handler found in ${file}`);
        // Every referenced src/href local asset must exist inside the extracted zip
        for (const m of content.matchAll(/(?:src|href)="(\.[^"]+)"/g)) {
          const target = resolve(dirname(file), m[1]);
          assert.ok(existsSync(target), `broken HTML reference "${m[1]}" in ${file}`);
        }
      }
      if (file.endsWith('.js')) {
        // Every static relative import must resolve inside extRoot (Chrome rejects imports escaping extension dir)
        for (const m of content.matchAll(/from\s+['"](\.[^'"]+)['"]/g)) {
          const target = resolve(dirname(file), m[1]);
          assert.ok(target.startsWith(extRoot), `import escapes extension root: ${m[1]} in ${file}`);
          assert.ok(existsSync(target), `broken JS import "${m[1]}" in ${file}`);
        }
      }
    }
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});

test('QA Extracted Service Worker Runtime: top-level listener registration, drag-out-of-group auto-detach, and one-click pairing', async () => {
  const tmp = mkdtempSync(join(tmpdir(), 'dsh-ext-sw-qa-'));
  const prevChrome = globalThis.chrome;
  try {
    execFileSync('python3', [
      '-c',
      `import zipfile, sys; zipfile.ZipFile(sys.argv[1]).extractall(sys.argv[2])`,
      zipPath,
      tmp,
    ]);
    const extRoot = join(tmp, 'dsh-browser-bridge-extension');

    const storageBacking = { local: new Map(), session: new Map() };
    const mkStorage = (map) => ({
      async get(key) { return typeof key === 'string' ? { [key]: map.get(key) } : Object.fromEntries(map); },
      async set(obj) { for (const [k, v] of Object.entries(obj)) map.set(k, structuredClone(v)); },
    });

    const listeners = {
      onInstalled: [],
      onStartup: [],
      onAlarm: [],
      debuggerEvent: [],
      debuggerDetach: [],
      tabsUpdated: [],
      tabsRemoved: [],
      onMessage: [],
    };
    const detachedTabs = [];
    let offscreenCreateCount = 0;
    const offscreenMessages = [];
    const groups = new Map([[10, { id: 10, title: 'DSH', color: 'blue', windowId: 1 }]]);
    const tabs = new Map([[55, { id: 55, windowId: 1, url: 'https://github.com/deepseek-ai', title: 'DSH', active: true, groupId: 10 }]]);

    let pairPayload = {
      pairCode: 'dsh-bridge-pair:' + Buffer.from(JSON.stringify({
        v: '1',
        wsUrl: 'wss://cloud.example.com/u/alice/_browser_bridge/ws',
        token: 'dshbb_v1_' + 'x'.repeat(40),
        label: 'Test',
      })).toString('base64url'),
    };

    globalThis.chrome = {
      storage: { local: mkStorage(storageBacking.local), session: mkStorage(storageBacking.session) },
      alarms: {
        async create() {},
        onAlarm: { addListener: (fn) => listeners.onAlarm.push(fn) },
      },
      action: {
        async setBadgeText() {},
        async setBadgeBackgroundColor() {},
      },
      offscreen: {
        async createDocument() { offscreenCreateCount += 1; },
      },
      runtime: {
        getManifest: () => ({ version: '0.1.0' }),
        getURL: (p) => `chrome-extension://testext/${p}`,
        getContexts: async () => (offscreenCreateCount > 0 ? [{ contextType: 'OFFSCREEN_DOCUMENT' }] : []),
        sendMessage: async (msg) => { offscreenMessages.push(msg); return { ok: true }; },
        onInstalled: { addListener: (fn) => listeners.onInstalled.push(fn) },
        onStartup: { addListener: (fn) => listeners.onStartup.push(fn) },
        onMessage: { addListener: (fn) => listeners.onMessage.push(fn) },
      },
      debugger: {
        async attach() {},
        async detach({ tabId }) { detachedTabs.push(tabId); },
        async sendCommand() { return {}; },
        onEvent: { addListener: (fn) => listeners.debuggerEvent.push(fn) },
        onDetach: { addListener: (fn) => listeners.debuggerDetach.push(fn) },
      },
      tabs: {
        async get(id) { return { ...tabs.get(id) }; },
        async query(f = {}) {
          return [...tabs.values()].filter((t) => (f.groupId === undefined || t.groupId === f.groupId) && (!f.active || t.active));
        },
        async group({ tabIds, groupId }) {
          const gid = groupId ?? 10;
          for (const id of tabIds) tabs.get(id).groupId = gid;
          return gid;
        },
        async ungroup(id) { tabs.get(id).groupId = -1; },
        async remove(id) { tabs.delete(id); },
        async update(id, p) { Object.assign(tabs.get(id), p); },
        onUpdated: { addListener: (fn) => listeners.tabsUpdated.push(fn) },
        onRemoved: { addListener: (fn) => listeners.tabsRemoved.push(fn) },
      },
      tabGroups: {
        async get(id) { return { ...groups.get(id) }; },
        async query() { return [...groups.values()]; },
        async update(id, p) { Object.assign(groups.get(id), p); },
      },
      scripting: {
        async executeScript() { return [{ result: pairPayload }]; },
      },
      downloads: { async download() { return 1; } },
    };

    // Import the REAL extracted service-worker.js!
    await import(pathToFileURL(join(extRoot, 'background/service-worker.js')).href);

    // 1. All 8 MV3 listeners must be registered synchronously at top level
    for (const [name, list] of Object.entries(listeners)) {
      assert.equal(list.length, 1, `listener ${name} was not registered synchronously at top level`);
    }

    const sendPopupMsg = (msg) =>
      new Promise((resolve) => {
        const ret = listeners.onMessage[0](msg, {}, resolve);
        assert.equal(ret, true, 'async onMessage handler must return true');
      });

    // 2. Test one-click pairing from active tab (valid + expired)
    const pairOk = await sendPopupMsg({ type: 'POPUP_PAIR_FROM_ACTIVE_TAB' });
    assert.equal(pairOk.ok, true);
    assert.equal(offscreenCreateCount, 1);
    assert.ok(offscreenMessages.some((m) => m.type === 'OFFSCREEN_WS_CONNECT'));

    pairPayload = { expired: true };
    const pairExpired = await sendPopupMsg({ type: 'POPUP_PAIR_FROM_ACTIVE_TAB' });
    assert.equal(pairExpired.ok, false);

    // 3. Simulate attached tab 55 being dragged OUT of the DSH group -> must immediately detach debugger!
    storageBacking.session.set('dshBridgeSession', {
      connectionState: 'connected',
      managedGroupId: 10,
      attachedTabIds: [55],
      offscreenState: 'ready',
      recentTransfers: [],
    });
    tabs.get(55).groupId = -1;
    await listeners.tabsUpdated[0](55, { groupId: -1 }, tabs.get(55));
    assert.deepEqual(detachedTabs, [55]);
  } finally {
    globalThis.chrome = prevChrome;
    rmSync(tmp, { recursive: true, force: true });
  }
});
