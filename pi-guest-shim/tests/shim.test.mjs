import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import { existsSync, mkdtempSync, mkdirSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs';
import http from 'node:http';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import test from 'node:test';

import { ensureDefaultSettings, mergeManagedModels } from '../merge-models.mjs';
import {
  hasRoamOwnerRow,
  normalizeOwnerName,
  syncRoamOwnerName,
  syncRoamPublicBasePlugin,
} from '../sync-roam-owner.mjs';
import {
  buildPiWebAllowedHosts,
  createShimServer,
  extractHostname,
  isLoopbackHost,
  loadGatewaySecret,
  normalizePublicAuthority,
  parsePiRoamStatusWorkers,
  resolveRoamPublicHost,
  rewriteLoopbackRoamResponseHeaders,
} from '../server.mjs';

function listen(server) {
  return new Promise((resolve, reject) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address();
      resolve(addr.port);
    });
    server.once('error', reject);
  });
}

function close(server) {
  return new Promise((resolve) => server.close(() => resolve()));
}

test('loadGatewaySecret reads, validates, and immediately unlinks the secret file', () => {
  const dir = mkdtempSync(join(tmpdir(), 'pi-shim-secret-'));
  try {
    const file = join(dir, 'gateway-secret');
    const secret = 'A'.repeat(43);
    writeFileSync(file, `${secret}\n`, { mode: 0o600 });

    const loaded = loadGatewaySecret(file, true);
    assert.equal(loaded.toString('ascii'), secret);
    assert.equal(existsSync(file), false, 'secret file must be unlinked after read');
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('mergeManagedModels preserves BYOK providers and removes stale managed ones', () => {
  const dir = mkdtempSync(join(tmpdir(), 'pi-shim-models-'));
  try {
    const target = join(dir, 'agent', 'models.json');
    const managed = join(dir, 'managed.json');
    const settings = join(dir, 'agent', 'settings.json');

    // Initial BYOK entry
    writeFileSync(managed, JSON.stringify({
      providers: {
        cloudA: { baseUrl: 'http://llm/p/cloudA', api: 'openai-completions', apiKey: '$DEEPSEEK_API_KEY', models: [{ id: 'm1' }] },
        cloudB: { baseUrl: 'http://llm/p/cloudB', api: 'anthropic-messages', apiKey: '$DEEPSEEK_API_KEY', models: [{ id: 'm2' }] },
      },
    }));

    mergeManagedModels(target, managed);
    let doc = JSON.parse(readFileSync(target, 'utf8'));
    assert.ok(doc.providers.cloudA);
    assert.ok(doc.providers.cloudB);

    // User adds personal BYOK provider
    doc.providers.myByok = { baseUrl: 'https://my.example/v1', api: 'openai-completions', apiKey: 'sk-user', models: [{ id: 'custom' }] };
    writeFileSync(target, JSON.stringify(doc, null, 2));

    // Admin removes cloudB and updates cloudA
    writeFileSync(managed, JSON.stringify({
      providers: {
        cloudA: { baseUrl: 'http://llm/p/cloudA', api: 'openai-completions', apiKey: '$DEEPSEEK_API_KEY', models: [{ id: 'm1-v2' }] },
      },
    }));
    mergeManagedModels(target, managed);

    const updated = JSON.parse(readFileSync(target, 'utf8'));
    assert.equal(updated.providers.cloudA.models[0].id, 'm1-v2');
    assert.equal(updated.providers.cloudB, undefined, 'removed managed provider should be pruned');
    assert.equal(updated.providers.myByok.apiKey, 'sk-user', 'user BYOK provider must be preserved');

    // Default settings only populate when unset
    ensureDefaultSettings(settings, 'cloudA', 'm1-v2');
    assert.deepEqual(JSON.parse(readFileSync(settings, 'utf8')), {
      defaultProvider: 'cloudA',
      defaultModel: 'm1-v2',
    });
    ensureDefaultSettings(settings, 'other', 'other-model');
    assert.equal(JSON.parse(readFileSync(settings, 'utf8')).defaultProvider, 'cloudA');
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('createShimServer enforces secret auth, routes pi-web/pi-roam, neutralizes /sw.js, aggregates status, and handles Roam SSO', async () => {
  const secret = 's'.repeat(44);

  const mockPiWeb = http.createServer((req, res) => {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ backend: 'pi-web', path: req.url, hadCloudHeader: Boolean(req.headers['x-dsh-cloud-gateway-secret']) }));
  });
  const mockPiRoam = http.createServer((req, res) => {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ backend: 'pi-roam', path: req.url, auth: req.headers.authorization || '' }));
  });

  const webPort = await listen(mockPiWeb);
  const roamPort = await listen(mockPiRoam);

  let webStarted = false;
  let roamStarted = false;

  const { server } = createShimServer({
    expectedSecret: Buffer.from(secret, 'ascii'),
    piWebPort: webPort,
    piRoamPort: roamPort,
    piWebBackend: {
      port: webPort,
      isRunning: () => webStarted,
      ensureStarted: async () => { webStarted = true; },
      stop: () => {},
    },
    piRoamBackend: {
      port: roamPort,
      isRunning: () => roamStarted,
      ensureStarted: async () => { roamStarted = true; },
      stop: () => {},
    },
    getPiWebActivity: async () => ({ runningAgents: 2, runningTerminals: 1 }),
    getPiRoamActivity: async () => ({ runningAgents: 1 }),
    fetchRoamOwnerLinkPath: async () => '/_pi-roam/sign-in/owner/#one-time-owner-token',
  });

  const shimPort = await listen(server);
  try {
    // 1. Missing/invalid secret is rejected with 401
    const unauth = await fetch(`http://127.0.0.1:${shimPort}/_dsh_cloud/status`);
    assert.equal(unauth.status, 401);

    // 2. Status probe aggregates both pi-web and pi-roam activity
    const statusRes = await fetch(`http://127.0.0.1:${shimPort}/_dsh_cloud/status`, {
      headers: { 'x-dsh-cloud-gateway-secret': secret },
    });
    assert.equal(statusRes.status, 200);
    const statusJson = await statusRes.json();
    assert.equal(statusJson.ready, true);
    assert.equal(statusJson.activeTasks, true);
    assert.deepEqual(statusJson.activity, {
      runningAgents: 3,
      queuedAgents: 0,
      activeJobs: 0,
      runningTerminals: 1,
    });

    // 3. /sw.js is intercepted with self-unregistering worker for pi-web
    const swRes = await fetch(`http://127.0.0.1:${shimPort}/sw.js`, {
      headers: { 'x-dsh-cloud-gateway-secret': secret, 'x-dsh-cloud-pi-ui': 'pi-web' },
    });
    assert.equal(swRes.status, 200);
    const swBody = await swRes.text();
    assert.match(swBody, /registration\.unregister/);

    // 4. Routes to pi-web and strips x-dsh-cloud-* headers
    const webRes = await fetch(`http://127.0.0.1:${shimPort}/api/sessions?summary=1`, {
      headers: { 'x-dsh-cloud-gateway-secret': secret, 'x-dsh-cloud-pi-ui': 'pi-web' },
    });
    assert.equal(webRes.status, 200);
    const webJson = await webRes.json();
    assert.equal(webJson.backend, 'pi-web');
    assert.equal(webJson.hadCloudHeader, false);
    assert.equal(webStarted, true);

    // 5. Routes to pi-roam preserving Authorization header
    const roamRes = await fetch(`http://127.0.0.1:${shimPort}/v1/hello`, {
      headers: {
        'x-dsh-cloud-gateway-secret': secret,
        'x-dsh-cloud-pi-ui': 'pi-roam',
        authorization: 'Bearer roam-session-tok',
      },
    });
    assert.equal(roamRes.status, 200);
    const roamJson = await roamRes.json();
    assert.equal(roamJson.backend, 'pi-roam');
    assert.equal(roamJson.auth, 'Bearer roam-session-tok');
    assert.equal(roamStarted, true);

    // 6. Roam SSO redirects to one-time owner sign-in link
    const ssoRes = await fetch(`http://127.0.0.1:${shimPort}/_dsh_cloud/pi-roam-sso`, {
      headers: { 'x-dsh-cloud-gateway-secret': secret },
      redirect: 'manual',
    });
    assert.equal(ssoRes.status, 302);
    assert.equal(ssoRes.headers.get('location'), '/_pi-roam/sign-in/owner/#one-time-owner-token');
  } finally {
    await close(server);
    await close(mockPiWeb);
    await close(mockPiRoam);
  }
});

test('host normalization preserves non-443 ports for HTTPS Pi Roam, uses loopback for HTTP, and recognizes IPv6 loopback', () => {
  assert.equal(extractHostname('cloud.example.com:8443'), 'cloud.example.com');
  assert.equal(extractHostname('10.0.0.5:8090'), '10.0.0.5');
  assert.equal(extractHostname('[::1]:8090'), '::1');
  assert.equal(extractHostname('[2001:db8::1]:8443'), '2001:db8::1');

  assert.equal(normalizePublicAuthority('Cloud.Example.com:443'), 'cloud.example.com');
  assert.equal(normalizePublicAuthority('Cloud.Example.com:8443'), 'cloud.example.com:8443');
  assert.equal(normalizePublicAuthority('[2001:db8::1]:8443'), '[2001:db8::1]:8443');

  assert.equal(isLoopbackHost('127.0.0.1:8090'), true);
  assert.equal(isLoopbackHost('localhost:8090'), true);
  assert.equal(isLoopbackHost('[::1]:8090'), true);
  assert.equal(isLoopbackHost('cloud.example.com:8443'), false);

  const allowed = buildPiWebAllowedHosts(['10.0.0.5:8090', 'cloud.example.com:8443']).split(',');
  assert.ok(allowed.includes('10.0.0.5:8090'));
  assert.ok(allowed.includes('10.0.0.5'));
  assert.ok(allowed.includes('cloud.example.com:8443'));
  assert.ok(allowed.includes('cloud.example.com'));
  assert.ok(allowed.includes('127.0.0.1'));
  assert.ok(allowed.includes('localhost'));

  assert.equal(resolveRoamPublicHost(['127.0.0.1:8090', 'localhost:8090', '[::1]:8090']), '');
  assert.equal(resolveRoamPublicHost(['127.0.0.1:8090', 'cloud.example.com:8443'], 'https://cloud.example.com:8443'), 'cloud.example.com:8443');
  assert.equal(resolveRoamPublicHost(['cloud.example.com:443'], 'https://cloud.example.com'), 'cloud.example.com');
  assert.equal(resolveRoamPublicHost(['192.168.110.40:8090'], 'http://192.168.110.40:8090'), '');
  assert.equal(resolveRoamPublicHost(['10.0.0.5:8443']), '10.0.0.5:8443');

  const rewritten = rewriteLoopbackRoamResponseHeaders(
    {
      'content-security-policy': "default-src 'none'; script-src http://127.0.0.1:8799/_chord/web/ 'nonce-abc'; connect-src 'self' ws://127.0.0.1:8799",
      location: 'http://127.0.0.1:8799/_pi-roam/done',
    },
    8799,
    '192.168.110.40:8090',
    'http',
  );
  assert.equal(
    rewritten['content-security-policy'],
    "default-src 'none'; script-src http://192.168.110.40:8090/_chord/web/ 'nonce-abc'; connect-src 'self' ws://192.168.110.40:8090",
  );
  assert.equal(rewritten.location, 'http://192.168.110.40:8090/_pi-roam/done');
});

test('loopback HTTP Pi Roam mode strips forwarded headers, rewrites same-origin Origin and CSP, and routes /_chord/', async () => {
  const secret = 'r'.repeat(44);
  const mockPiWeb = http.createServer((req, res) => {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ backend: 'pi-web' }));
  });
  let roamPort = 0;
  const mockPiRoam = http.createServer((req, res) => {
    res.writeHead(200, {
      'content-type': 'application/json',
      'content-security-policy': `default-src 'none'; script-src http://127.0.0.1:${roamPort}/_chord/web/ 'nonce-xyz'; connect-src 'self' ws://127.0.0.1:${roamPort}`,
    });
    res.end(JSON.stringify({
      backend: 'pi-roam',
      path: req.url,
      host: req.headers.host || '',
      origin: req.headers.origin || '',
      xfp: req.headers['x-forwarded-proto'] || '',
      xff: req.headers['x-forwarded-for'] || '',
      fwd: req.headers.forwarded || '',
    }));
  });

  const webPort = await listen(mockPiWeb);
  roamPort = await listen(mockPiRoam);
  const { server } = createShimServer({
    expectedSecret: Buffer.from(secret, 'ascii'),
    trustedHosts: '192.168.110.40:8090',
    publicBaseURL: 'http://192.168.110.40:8090',
    piWebPort: webPort,
    piRoamPort: roamPort,
    piWebBackend: { port: webPort, isRunning: () => true, ensureStarted: async () => {}, stop: () => {} },
    piRoamBackend: { port: roamPort, isRunning: () => true, ensureStarted: async () => {}, stop: () => {} },
  });
  const shimPort = await listen(server);

  const sendRaw = (path, extraHeaders = {}) => new Promise((resolve, reject) => {
    const req = http.request(
      {
        hostname: '127.0.0.1',
        port: shimPort,
        method: 'POST',
        path,
        headers: {
          'x-dsh-cloud-gateway-secret': secret,
          host: '192.168.110.40:8090',
          'x-forwarded-proto': 'http',
          'x-forwarded-for': '192.168.110.1',
          forwarded: 'for=192.168.110.1;proto=http',
          ...extraHeaders,
        },
      },
      (res) => {
        const chunks = [];
        res.on('data', (c) => chunks.push(c));
        res.on('end', () => resolve({
          status: res.statusCode,
          headers: res.headers,
          json: JSON.parse(Buffer.concat(chunks).toString('utf8')),
        }));
      },
    );
    req.on('error', reject);
    req.end();
  });

  try {
    // Same-origin POST to /_chord/web/app.js routes to pi-roam without explicit UI header,
    // strips forwarded headers, maps Host & Origin to loopback, and rewrites CSP back to browser origin.
    const sameOrigin = await sendRaw('/_chord/web/app.js', { origin: 'http://192.168.110.40:8090' });
    assert.equal(sameOrigin.status, 200);
    assert.equal(sameOrigin.json.backend, 'pi-roam');
    assert.equal(sameOrigin.json.host, `127.0.0.1:${roamPort}`);
    assert.equal(sameOrigin.json.origin, `http://127.0.0.1:${roamPort}`);
    assert.equal(sameOrigin.json.xfp, '');
    assert.equal(sameOrigin.json.xff, '');
    assert.equal(sameOrigin.json.fwd, '');
    assert.equal(
      sameOrigin.headers['content-security-policy'],
      "default-src 'none'; script-src http://192.168.110.40:8090/_chord/web/ 'nonce-xyz'; connect-src 'self' ws://192.168.110.40:8090",
    );

    // Foreign Origin must NOT be rewritten to loopback so Pi Roam keeps defense-in-depth rejection.
    const foreignOrigin = await sendRaw('/_pi-roam/sign-in/owner/', {
      'x-dsh-cloud-pi-ui': 'pi-roam',
      origin: 'http://evil.example',
    });
    assert.equal(foreignOrigin.status, 200);
    assert.equal(foreignOrigin.json.origin, 'http://evil.example');
  } finally {
    await close(server);
    await close(mockPiWeb);
    await close(mockPiRoam);
  }
});

test('parsePiRoamStatusWorkers parses plain-text pi-roam status output and JSON fallback', () => {
  assert.equal(parsePiRoamStatusWorkers(''), 0);
  assert.equal(
    parsePiRoamStatusWorkers([
      'running',
      '  data directory  /home/harness/.local/share/pi/pis/default',
      '  port            8799',
      '  pid             45',
      '  workers         none',
    ].join('\n')),
    0,
  );
  assert.equal(
    parsePiRoamStatusWorkers([
      'running',
      '  port            8799',
      '  pid             45',
      '  workers         525',
    ].join('\n')),
    1,
  );
  assert.equal(
    parsePiRoamStatusWorkers([
      'running',
      '  port            8799',
      '  workers         525 612 733',
    ].join('\n')),
    3,
  );
  assert.equal(parsePiRoamStatusWorkers(JSON.stringify({ workers: [525, 612] })), 2);
  assert.equal(parsePiRoamStatusWorkers('stopped\n'), 0);
});

function seedMockRoamStore(storePath, ownerName = 'Harness') {
  mkdirSync(dirname(storePath), { recursive: true, mode: 0o700 });
  const db = new DatabaseSync(storePath);
  try {
    db.exec(`
      CREATE TABLE "pi.things.store:pi.things.owner" (
        "mark" TEXT NOT NULL,
        "person" TEXT NOT NULL,
        "$v" INTEGER NOT NULL,
        PRIMARY KEY ("mark")
      ) STRICT, WITHOUT ROWID;
      CREATE TABLE "pi.things.store:pi.things.persons" (
        "person" TEXT NOT NULL,
        "name" TEXT NOT NULL,
        "owner" INTEGER NOT NULL CHECK ("owner" BETWEEN -9007199254740991 AND 9007199254740991),
        "madeBy" TEXT NOT NULL,
        "madeBy$v" INTEGER NOT NULL,
        "madeByKey" TEXT NOT NULL,
        "$v" INTEGER NOT NULL,
        PRIMARY KEY ("person")
      ) STRICT, WITHOUT ROWID;
    `);
    db.prepare(`INSERT INTO "pi.things.store:pi.things.persons" ("person", "name", "owner", "madeBy", "madeBy$v", "madeByKey", "$v") VALUES (?, ?, 1, '{"kind":"plugin","plugin":"pi.things"}', 1, 'plugin:pi.things', 1)`)
      .run('person-owner-1', ownerName);
    db.prepare(`INSERT INTO "pi.things.store:pi.things.owner" ("mark", "person", "$v") VALUES ('owner', ?, 1)`)
      .run('person-owner-1');
  } finally {
    db.close();
  }
}

function readRoamOwnerRow(storePath) {
  const db = new DatabaseSync(storePath, { readOnly: true });
  try {
    return db.prepare(`SELECT person, name, "$v" AS ver FROM "pi.things.store:pi.things.persons" WHERE person = 'person-owner-1'`).get();
  } finally {
    db.close();
  }
}

test('syncRoamOwnerName migrates Harness, preserves manual Pi Roam rename, and updates on platform DisplayName change', () => {
  const dir = mkdtempSync(join(tmpdir(), 'pi-roam-owner-sync-'));
  try {
    const storePath = join(dir, 'data', 'pi', 'pis', 'default', 'server', 'store.sqlite');
    const statePath = join(dir, 'config', 'pi', 'server', 'default', '.dsh-cloud-owner-sync.json');

    assert.equal(normalizeOwnerName('  Alice\n\tChen  '), 'Alice Chen');
    assert.equal(hasRoamOwnerRow(storePath), false);

    // 1. Missing store.sqlite returns missing-db without writing state file.
    assert.deepEqual(syncRoamOwnerName({ storePath, statePath, desiredName: 'Alice Chen' }), { status: 'missing-db' });
    assert.equal(existsSync(statePath), false);

    // 2. Legacy/fresh "Harness" migrates to "Alice Chen" and keeps 0600 permissions.
    seedMockRoamStore(storePath, 'Harness');
    assert.equal(hasRoamOwnerRow(storePath), true);

    const res1 = syncRoamOwnerName({ storePath, statePath, desiredName: 'Alice Chen' });
    assert.equal(res1.status, 'updated');
    assert.equal(res1.previousName, 'Harness');
    assert.equal(res1.name, 'Alice Chen');
    assert.equal(readRoamOwnerRow(storePath).name, 'Alice Chen');
    assert.equal(readRoamOwnerRow(storePath).ver, 2);
    assert.equal(statSync(storePath).mode & 0o777, 0o600);

    // 3. User manually renames inside Pi Roam UI to "Alice Local" while platform DisplayName is unchanged -> preserved!
    {
      const db = new DatabaseSync(storePath);
      db.prepare(`UPDATE "pi.things.store:pi.things.persons" SET name = ?, "$v" = "$v" + 1 WHERE person = 'person-owner-1'`).run('Alice Local');
      db.close();
    }
    const res2 = syncRoamOwnerName({ storePath, statePath, desiredName: 'Alice Chen' });
    assert.equal(res2.status, 'preserved-manual-rename');
    assert.equal(readRoamOwnerRow(storePath).name, 'Alice Local');

    // 4. Platform DisplayName changes to "陈爱丽" -> overwrites with new platform name and updates state file.
    const res3 = syncRoamOwnerName({ storePath, statePath, desiredName: '陈爱丽' });
    assert.equal(res3.status, 'updated');
    assert.equal(res3.previousName, 'Alice Local');
    assert.equal(res3.name, '陈爱丽');
    assert.equal(readRoamOwnerRow(storePath).name, '陈爱丽');
    assert.equal(JSON.parse(readFileSync(statePath, 'utf8')).lastSyncedName, '陈爱丽');

    // 5. Missing tables degrade safely with schema-unavailable.
    const emptyDbPath = join(dir, 'empty.sqlite');
    const emptyDb = new DatabaseSync(emptyDbPath);
    emptyDb.exec('CREATE TABLE foo (id INTEGER PRIMARY KEY)');
    emptyDb.close();
    assert.deepEqual(
      syncRoamOwnerName({ storePath: emptyDbPath, statePath, desiredName: 'Alice' }),
      { status: 'schema-unavailable' },
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('syncRoamPublicBasePlugin writes and cleans up harnesscloud.public-base plugin cleanly', () => {
  const dir = mkdtempSync(join(tmpdir(), 'pi-roam-pubbase-'));
  try {
    const configDir = join(dir, 'config', 'pi', 'server', 'default');
    const synced = syncRoamPublicBasePlugin({
      configDir,
      publicBase: 'https://cloud.example.com/r/alice/',
    });
    assert.equal(synced.status, 'synced');
    assert.equal(synced.base, 'https://cloud.example.com/r/alice');
    assert.equal(synced.joinUrl, 'https://cloud.example.com/r/alice/_pi-roam/invite');

    const pluginDir = join(configDir, 'plugins', 'harness-cloud-public-base');
    const manifest = JSON.parse(readFileSync(join(pluginDir, 'plugin.json'), 'utf8'));
    assert.equal(manifest.name, 'harnesscloud.public-base');
    const serverTs = readFileSync(join(pluginDir, 'server.ts'), 'utf8');
    assert.match(serverTs, /"https:\/\/cloud\.example\.com\/r\/alice"/);
    assert.match(serverTs, /"https:\/\/cloud\.example\.com\/r\/alice\/_pi-roam\/invite"/);

    // Clearing publicBase removes the generated plugin directory.
    const removed = syncRoamPublicBasePlugin({ configDir, publicBase: '' });
    assert.equal(removed.status, 'removed');
    assert.equal(existsSync(pluginDir), false);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('createShimServer runs first-boot Pi Roam bootstrap restart to replace initial Harness owner before serving', async () => {
  const dir = mkdtempSync(join(tmpdir(), 'pi-roam-bootstrap-'));
  const storePath = join(dir, 'store.sqlite');
  const statePath = join(dir, '.dsh-cloud-owner-sync.json');
  const configDir = join(dir, 'config');
  const secret = 'b'.repeat(44);

  // Allocate a free port for the simulated pi-roam backend.
  const probeSrv = http.createServer();
  const roamPort = await listen(probeSrv);
  await close(probeSrv);

  let spawnCount = 0;
  let activeMock = null;
  const mockChildren = [];

  const { server, stopBackends } = createShimServer({
    expectedSecret: Buffer.from(secret, 'ascii'),
    piRoamPort: roamPort,
    roamOwnerName: 'Alice Chen',
    roamPublicBase: 'https://cloud.example.com/r/alice',
    roamStorePath: storePath,
    roamSyncStatePath: statePath,
    roamConfigDir: configDir,
    piRoamSpawnFn: () => {
      spawnCount += 1;
      const runNum = spawnCount;
      const fakeChild = new EventEmitter();
      fakeChild.pid = 999999; // invalid negative pgid forces fallback to fakeChild.kill()
      fakeChild.exitCode = null;
      fakeChild.killed = false;
      const srv = http.createServer((req, res) => {
        const owner = readRoamOwnerRow(storePath).name;
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ runNum, owner }));
      });
      activeMock = srv;
      if (runNum === 1) {
        // First boot simulates Pi Roam initializing store.sqlite with default "Harness".
        seedMockRoamStore(storePath, 'Harness');
      }
      srv.listen(roamPort, '127.0.0.1');
      fakeChild.kill = () => {
        fakeChild.killed = true;
        fakeChild.exitCode = 0;
        srv.close(() => fakeChild.emit('exit', 0, 'SIGTERM'));
      };
      mockChildren.push({ child: fakeChild, srv });
      return fakeChild;
    },
  });

  const shimPort = await listen(server);
  try {
    // Fire two concurrent requests; both must wait for the single-flight bootstrap restart and observe "Alice Chen".
    const reqOnce = () =>
      new Promise((resolve, reject) => {
        const req = http.request(
          {
            hostname: '127.0.0.1',
            port: shimPort,
            path: '/v1/me',
            method: 'GET',
            headers: {
              'x-dsh-cloud-gateway-secret': secret,
              'x-dsh-cloud-pi-ui': 'pi-roam',
            },
          },
          (res) => {
            const chunks = [];
            res.on('data', (c) => chunks.push(c));
            res.on('end', () => resolve({ status: res.statusCode, json: JSON.parse(Buffer.concat(chunks).toString('utf8')) }));
          },
        );
        req.on('error', reject);
        req.end();
      });

    const [r1, r2] = await Promise.all([reqOnce(), reqOnce()]);
    assert.equal(r1.status, 200);
    assert.equal(r2.status, 200);
    assert.equal(spawnCount, 2, 'first-boot bootstrap must start once to seed DB and restart once with synced owner');
    assert.equal(r1.json.runNum, 2);
    assert.equal(r2.json.runNum, 2);
    assert.equal(r1.json.owner, 'Alice Chen');
    assert.equal(r2.json.owner, 'Alice Chen');
    assert.equal(existsSync(join(configDir, 'plugins', 'harness-cloud-public-base', 'server.ts')), true);
  } finally {
    stopBackends();
    for (const item of mockChildren) {
      try {
        item.srv.close();
      } catch {}
    }
    if (activeMock) {
      try {
        activeMock.close();
      } catch {}
    }
    await close(server);
    rmSync(dir, { recursive: true, force: true });
  }
});

test('createShimServer caches pi-roam status probes with in-flight dedup, handles spawn ENOENT without crashing, and awaits stopBackendsAndWait', async () => {
  const secret = 'c'.repeat(44);
  let roamStatusCalls = 0;
  let webStopped = false;
  let roamStopped = false;

  const { server, stopBackendsAndWait } = createShimServer({
    expectedSecret: Buffer.from(secret, 'ascii'),
    piWebBackend: {
      port: 1,
      isRunning: () => false,
      ensureStarted: async () => {},
      stop: () => { webStopped = true; },
      stopAndWait: async () => {
        await new Promise((r) => setTimeout(r, 20));
        webStopped = true;
      },
    },
    piRoamBackend: {
      port: 1,
      isRunning: () => true,
      ensureStarted: async () => {},
      stop: () => { roamStopped = true; },
      stopAndWait: async () => {
        await new Promise((r) => setTimeout(r, 20));
        roamStopped = true;
      },
    },
    roamActivityCacheMs: 3000,
    execRoamStatus: async () => {
      roamStatusCalls += 1;
      await new Promise((r) => setTimeout(r, 30));
      return 'running\n  workers 101 202\n';
    },
  });

  const shimPort = await listen(server);
  try {
    const fetchStatus = async () => {
      const res = await fetch(`http://127.0.0.1:${shimPort}/_dsh_cloud/status`, {
        headers: { 'x-dsh-cloud-gateway-secret': secret },
      });
      assert.equal(res.status, 200);
      return res.json();
    };

    // Two concurrent probes must coalesce into a single execRoamStatus call.
    const [s1, s2] = await Promise.all([fetchStatus(), fetchStatus()]);
    assert.equal(s1.activity.runningAgents, 2);
    assert.equal(s2.activity.runningAgents, 2);
    assert.equal(roamStatusCalls, 1, 'concurrent status probes should dedup pi-roam status');

    // Immediate subsequent probe hits the TTL cache.
    const s3 = await fetchStatus();
    assert.equal(s3.activity.runningAgents, 2);
    assert.equal(roamStatusCalls, 1, 'cached status probe should not re-exec within TTL');

    await stopBackendsAndWait(2000);
    assert.equal(webStopped, true);
    assert.equal(roamStopped, true);
  } finally {
    await close(server);
  }

  // Missing pi-roam binary must return 503 cleanly instead of crashing on unhandled spawn error.
  const { server: enoentServer } = createShimServer({
    expectedSecret: Buffer.from(secret, 'ascii'),
    piRoamBin: '/nonexistent/path/to/pi-roam-binary-xyz',
    piRoamPort: 19999,
  });
  const enoentPort = await listen(enoentServer);
  try {
    const res = await fetch(`http://127.0.0.1:${enoentPort}/v1/hello`, {
      headers: {
        'x-dsh-cloud-gateway-secret': secret,
        'x-dsh-cloud-pi-ui': 'pi-roam',
      },
    });
    assert.equal(res.status, 503);
    const txt = await res.text();
    assert.match(txt, /pi-roam backend failed to start/);
  } finally {
    await close(enoentServer);
  }
});


