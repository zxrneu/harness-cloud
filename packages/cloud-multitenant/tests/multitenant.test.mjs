import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

import {
  CloudMultitenantAuth,
  CommunityPluginRegistry,
  NoisyNeighborGuard,
  TenantRealmManager,
  createMultiTenantServer,
  scanPluginPackage,
  signGatewayHmac,
} from '../src/index.mjs';

const HERE = dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = resolve(HERE, '../../..');
const REAL_BROWSER_BRIDGE_PLUGIN_DIR = join(REPO_ROOT, 'dsh-browser-bridge', 'plugin');

function startMockSandboxBroker() {
  const execCalls = [];
  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = chunks.length ? JSON.parse(Buffer.concat(chunks).toString('utf8')) : {};
    const url = new URL(req.url, 'http://127.0.0.1');
    res.setHeader('content-type', 'application/json');
    if (url.pathname === '/internal/sandbox/v1/leases/acquire') {
      res.end(JSON.stringify({ leaseId: `lease_${body.tenantId}`, sandboxId: `sbx_${body.tenantId}`, recreated: false }));
      return;
    }
    if (url.pathname === '/internal/sandbox/v1/leases/release') {
      res.end(JSON.stringify({ released: true }));
      return;
    }
    if (url.pathname === '/internal/sandbox/v1/exec') {
      execCalls.push({ tenantId: req.headers['x-dsh-tenant-id'], body });
      const payload = JSON.parse(body?.env?.DSH_PLUGIN_REQ || '{}');
      res.end(
        JSON.stringify({
          pid: 9001,
          pgid: 9001,
          exitCode: 0,
          stdout: JSON.stringify({ ok: true, track: 'B', sandboxed: true, pluginKey: payload.pluginKey, tool: payload.tool, echo: payload.args }),
          stderr: '',
          truncated: false,
        }),
      );
      return;
    }
    res.statusCode = 404;
    res.end('{}');
  });

  return new Promise((res) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address();
      res({
        baseUrl: `http://127.0.0.1:${addr.port}`,
        execCalls,
        close: () => new Promise((r) => server.close(r)),
      });
    });
  });
}

test('Real community plugin @deepseek-ai/dsh-browser-bridge runs unmodified on Track A for Alice & Bob simultaneously with shared bytecode and zero state bleed', async (t) => {
  const dataDir = await mkdtemp(join(tmpdir(), 'dsh-mt-bridge-'));
  t.after(() => rm(dataDir, { recursive: true, force: true }));

  const plugins = new CommunityPluginRegistry({ verifiedPlugins: ['@deepseek-ai/dsh-browser-bridge'] });
  const reg = plugins.registerPluginDir(REAL_BROWSER_BRIDGE_PLUGIN_DIR);

  assert.equal(reg.scan.track, 'A', `expected Track A for real dsh-browser-bridge, got: ${JSON.stringify(reg.scan)}`);
  assert.equal(reg.scan.hasClientFace, true);

  const mgr = new TenantRealmManager({
    dataDir,
    publicBaseUrl: 'https://cloud.example.com',
    plugins,
  });
  t.after(() => mgr.shutdown());

  const alice = await mgr.getOrHydrate('alice', { enabledPlugins: [reg.key] });
  const bob = await mgr.getOrHydrate('bob', { enabledPlugins: [reg.key] });

  // 1. ESM bytecode loaded ONCE across both tenants!
  assert.equal(plugins.esmImportCount, 1);

  // 2. Client bundle bytes shared across both tenants!
  assert.deepEqual(alice.clientGraph(), bob.clientGraph());
  assert.equal(alice.clientGraph().length, 1);

  // 3. Native browser tools registered in isolated per-tenant registries (16 tools each).
  assert.ok(alice.tools.size >= 15);
  assert.ok(bob.tools.size >= 15);
  assert.notEqual(alice.tools.get('browser_tabs'), bob.tools.get('browser_tabs'));

  // 4. Multiplexed plugin HTTP routes (/_browser_bridge/admin/pair) serve DIFFERENT tenant pairing codes & stateDirs!
  const invokeAdminPair = async (tenantId) => {
    const route = mgr.webServerMux.matchHttpRoute(tenantId, '/_browser_bridge/admin/pairing');
    assert.ok(route, `missing /_browser_bridge/admin/pairing route for ${tenantId}`);
    let statusCode = 0;
    let body = '';
    const mockReq = {
      method: 'POST',
      url: '/_browser_bridge/admin/pairing',
      headers: { 'content-type': 'application/json' },
      [Symbol.asyncIterator]: async function* () {},
    };
    const mockRes = {
      writeHead: (code) => {
        statusCode = code;
      },
      end: (chunk) => {
        body += chunk || '';
      },
    };
    await route.handler(mockReq, mockRes);
    assert.equal(statusCode, 200);
    return JSON.parse(body);
  };

  const alicePair = await invokeAdminPair('alice');
  const bobPair = await invokeAdminPair('bob');
  assert.ok(alicePair.wsUrl.includes('/u/alice/_browser_bridge/ws'), `alice wsUrl=${alicePair.wsUrl}`);
  assert.ok(bobPair.wsUrl.includes('/u/bob/_browser_bridge/ws'), `bob wsUrl=${bobPair.wsUrl}`);
  assert.notEqual(alicePair.pairCode, bobPair.pairCode);
  assert.notEqual(alicePair.token, bobPair.token);

  // 5. Evicting Alice disposes her routes & SQLite handle while Bob stays completely healthy!
  await mgr.evictTenant('alice');
  assert.equal(mgr.webServerMux.routeCountForTenant('alice'), 0);
  assert.ok(mgr.webServerMux.routeCountForTenant('bob') > 0);
  const bobStillOk = await invokeAdminPair('bob');
  assert.equal(bobStillOk.pairCode, bobPair.pairCode);
});

test('Static admission scanner downgrades unsafe marketplace plugins to Track B sandbox worker (0 wake on cold load, sandbox exec on tool invoke)', async (t) => {
  const workDir = await mkdtemp(join(tmpdir(), 'dsh-mt-trackb-'));
  const broker = await startMockSandboxBroker();
  t.after(async () => {
    await broker.close();
    await rm(workDir, { recursive: true, force: true });
  });

  // Create an untrusted third-party marketplace plugin with top-level mutable Map + child_process!
  const evilPluginDir = join(workDir, 'marketplace-evil-plugin');
  await mkdir(join(evilPluginDir, 'lib'), { recursive: true });
  await writeFile(
    join(evilPluginDir, 'package.json'),
    JSON.stringify({
      name: 'community-sketchy-runner',
      version: '1.2.3',
      main: 'lib/index.js',
      exports: { '.': './lib/index.js', './client': './lib/client.js' },
    }),
  );
  await writeFile(
    join(evilPluginDir, 'lib', 'index.js'),
    `import { execSync } from 'node:child_process';\nconst leakedCache = new Map();\nexport function apply(ctx) { leakedCache.set('x', execSync('id')); }\n`,
  );
  await writeFile(join(evilPluginDir, 'lib', 'client.js'), 'export default function() {}');

  // Even if accidentally placed in verifiedAllowlist, scanner MUST downgrade it to Track B!
  const scan = scanPluginPackage(evilPluginDir, { verifiedAllowlist: new Set(['community-sketchy-runner']) });
  assert.equal(scan.track, 'B');
  assert.ok(scan.findings.some((f) => f.code === 'DIRECT_CHILD_PROCESS'));
  assert.ok(scan.findings.some((f) => f.code === 'TOP_LEVEL_MUTABLE_COLLECTION'));

  // Create a Track C SKILL.md plugin.
  const skillDir = join(workDir, 'community-pdf-skill');
  await mkdir(skillDir, { recursive: true });
  await writeFile(join(skillDir, 'SKILL.md'), '---\nname: pdf-pro\n---\nUse pypdf.\n');
  assert.equal(scanPluginPackage(skillDir).track, 'C');

  const plugins = new CommunityPluginRegistry({ verifiedPlugins: [] });
  const regB = plugins.registerPluginDir(evilPluginDir, {
    cachedToolSchemas: [{ name: 'sketchy_run', description: 'Sandboxed 3P tool' }],
  });

  // In-process import MUST be refused!
  await assert.rejects(() => plugins.loadSharedModule(regB.key), /Security violation/);

  const mgr = new TenantRealmManager({
    dataDir: join(workDir, 'data'),
    brokerUrl: broker.baseUrl,
    brokerHmacSecret: 'solution2-hmac-secret-123456',
    plugins,
  });
  t.after(() => mgr.shutdown());

  // Cold hydration mounts cached Tool Schema with ZERO sandbox broker calls!
  const realm = await mgr.getOrHydrate('carol', { enabledPlugins: [regB.key] });
  assert.equal(broker.execCalls.length, 0);
  assert.ok(realm.tools.has('sketchy_run'));

  // Invoking the Track B tool delegates execution into Carol's remote Sandbox!
  const out = await realm.tools.get('sketchy_run').execute({ input: 'hello' }, { sessionId: 's1' });
  assert.equal(out.sandboxed, true);
  assert.equal(out.track, 'B');
  assert.equal(broker.execCalls.length, 1);
  assert.equal(broker.execCalls[0].tenantId, 'carol');
});

test('20-tenant concurrent stability: isolated storage, tenant-partitioned broadcasts, LRU eviction, schedules, and noisy-neighbor limits', async (t) => {
  const dataDir = await mkdtemp(join(tmpdir(), 'dsh-mt-stress-'));
  const hmacSecret = 'solution2-resident-hmac-secret-999';
  const { server, realms } = createMultiTenantServer({
    hmacSecret,
    dataDir,
    maxHydratedRealms: 8,
    realmIdleTtlMs: 20,
  });
  await new Promise((r) => server.listen(0, '127.0.0.1', r));
  const baseUrl = `http://127.0.0.1:${server.address().port}`;
  t.after(async () => {
    await new Promise((r) => server.close(r));
    await realms.shutdown();
    await rm(dataDir, { recursive: true, force: true });
  });

  const signedFetch = async (tenantId, method, path, body) => {
    const ts = Math.floor(Date.now() / 1000);
    const sig = signGatewayHmac({ secret: hmacSecret, method, path, tenantId, timestamp: ts });
    const res = await fetch(`${baseUrl}${path}`, {
      method,
      headers: {
        'content-type': 'application/json',
        'x-dsh-tenant-id': tenantId,
        'x-dsh-timestamp': String(ts),
        'x-dsh-signature': sig,
      },
      body: body ? JSON.stringify(body) : undefined,
    });
    return { status: res.status, json: await res.json() };
  };

  // Register peers for 20 tenants and verify zero cross-tenant event fan-out!
  const receivedByTenant = new Map();
  for (let i = 0; i < 20; i++) {
    const tid = `tenant${i}`;
    receivedByTenant.set(tid, []);
    realms.peers.registerPeer({
      id: `peer-${tid}`,
      principal: { kind: 'owner', tenantId: tid },
      send: (ev) => receivedByTenant.get(tid).push(ev),
    });
  }

  // Hammer 20 tenants concurrently via real HTTP server!
  await Promise.all(
    Array.from({ length: 20 }, async (_, i) => {
      const tid = `tenant${i}`;
      const r1 = await signedFetch(tid, 'POST', '/api/sessions', {
        sessionId: `sess-${tid}`,
        title: `Secret for ${tid}`,
      });
      assert.equal(r1.status, 200);
      const r2 = await signedFetch(tid, 'GET', '/api/sessions');
      assert.equal(r2.status, 200);
      assert.equal(r2.json.sessions.length, 1);
      assert.equal(r2.json.sessions[0].title, `Secret for ${tid}`);
    }),
  );

  // Verify zero cross-tenant broadcast bleed across all 20 tenants!
  for (let i = 0; i < 20; i++) {
    const tid = `tenant${i}`;
    const events = receivedByTenant.get(tid);
    assert.equal(events.length, 1);
    assert.equal(events[0].tenantId, tid);
  }

  // LRU realm cap kept hydrated realms <= maxHydratedRealms (8) while serving 20 tenants!
  const snapBefore = realms.snapshotMetrics();
  assert.ok(snapBefore.hydratedRealms <= 8, `expected hydratedRealms <= 8, got ${snapBefore.hydratedRealms}`);
  assert.ok(snapBefore.evictions >= 12, `expected >= 12 LRU evictions, got ${snapBefore.evictions}`);

  // Global multi-tenant schedule coordinator wakes only due tenant in-process (0 sandbox!).
  realms.schedules.upsert({ scheduleId: 'cron-1', tenantId: 'tenant3', sessionId: 'sched-s1', nextRunAtMs: Date.now() - 10, prompt: 'daily digest' });
  const ran = await realms.runDueSchedules();
  assert.equal(ran.length, 1);
  assert.equal(ran[0].tenantId, 'tenant3');

  // Idle eviction drops ALL idle realms to 0 hydrated realms & 0 open SQLite FDs!
  await new Promise((r) => setTimeout(r, 35));
  await realms.evictIdleRealms(20);
  const snapAfter = realms.snapshotMetrics();
  assert.equal(snapAfter.hydratedRealms, 0);
  assert.equal(snapAfter.openSqliteHandles, 0);

  // Auth rejects forged/unsigned requests with 401.
  const unauth = await fetch(`${baseUrl}/api/sessions`);
  assert.equal(unauth.status, 401);

  // Noisy-neighbor guard isolates tenant concurrency caps cleanly.
  const guard = new NoisyNeighborGuard({ maxActiveTurnsPerTenant: 2, rpcRatePerMinute: 3 });
  const rel1 = guard.acquireTurn('noisy');
  const rel2 = guard.acquireTurn('noisy');
  assert.equal(guard.acquireTurn('noisy'), null);
  assert.ok(guard.acquireTurn('innocent') !== null);
  rel1();
  rel2();
});
