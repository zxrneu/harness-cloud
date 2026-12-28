import assert from 'node:assert/strict';
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import http from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

import { ensureDefaultSettings, mergeManagedModels } from '../merge-models.mjs';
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

