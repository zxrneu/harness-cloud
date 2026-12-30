import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { mkdtemp, mkdir, writeFile, symlink, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import {
  apply,
  SandboxBrokerClient,
  RemoteSandboxExecutionBackend,
  COLD_RECREATE_DRIFT_NOTICE,
  signBrokerHmac,
} from '../src/index.mjs';

function startMockBrokerServer() {
  const calls = [];
  let sandboxState = 'paused';
  let nextRecreated = false;
  let files = new Map([['/workspace/default/hello.txt', 'from-sandbox']]);

  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const bodyText = Buffer.concat(chunks).toString('utf8');
    const body = bodyText ? JSON.parse(bodyText) : {};
    const url = new URL(req.url, 'http://127.0.0.1');
    calls.push({ method: req.method, path: url.pathname, headers: req.headers, body });

    res.setHeader('content-type', 'application/json');
    if (url.pathname === '/internal/sandbox/v1/state') {
      res.end(JSON.stringify({ state: sandboxState }));
      return;
    }
    if (url.pathname === '/internal/sandbox/v1/leases/acquire') {
      sandboxState = 'active';
      res.end(
        JSON.stringify({
          leaseId: 'lease_test_1',
          sandboxId: 'sbx_test_1',
          recreated: nextRecreated,
          effectiveCwd: '/workspace/default',
        }),
      );
      nextRecreated = false;
      return;
    }
    if (url.pathname === '/internal/sandbox/v1/leases/release') {
      sandboxState = 'paused';
      res.end(JSON.stringify({ released: true }));
      return;
    }
    if (url.pathname === '/internal/sandbox/v1/exec') {
      res.end(
        JSON.stringify({
          pid: 4242,
          pgid: 4242,
          exitCode: 0,
          stdout: `ran:${body.cmd}:${(body.args || []).join(' ')}`,
          stderr: '',
          truncated: false,
          effectiveCwd: '/workspace/default/sub',
          promotedArtifacts: [{ artifactId: 'art_demo1234', filename: 'chart.png' }],
        }),
      );
      return;
    }
    if (url.pathname === '/internal/sandbox/v1/fs') {
      if (body.op === 'write') {
        files.set(body.path, Buffer.from(body.contentBase64 || '', 'base64').toString('utf8'));
        res.end(JSON.stringify({ entry: { path: body.path, size: files.get(body.path).length } }));
        return;
      }
      if (body.op === 'read') {
        const txt = files.get(body.path) ?? '';
        res.end(JSON.stringify({ contentBase64: Buffer.from(txt, 'utf8').toString('base64') }));
        return;
      }
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    if (url.pathname === '/internal/sandbox/v1/kill') {
      res.end(JSON.stringify({ killed: true }));
      return;
    }
    res.statusCode = 404;
    res.end(JSON.stringify({ error: 'not found' }));
  });

  return new Promise((resolvePromise) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address();
      resolvePromise({
        baseUrl: `http://127.0.0.1:${addr.port}`,
        calls,
        setNextRecreated: (v) => {
          nextRecreated = v;
        },
        close: () => new Promise((r) => server.close(r)),
      });
    });
  });
}

test('3-tier routing: Tier-2 cold read skips sandbox wake; Tier-3 write/exec acquires lease, injects drift notice, and spills inside sandbox', async (t) => {
  const srv = await startMockBrokerServer();
  const wsDir = await mkdtemp(join(tmpdir(), 'dsh-sr-ws-'));
  t.after(async () => {
    await srv.close();
    await rm(wsDir, { recursive: true, force: true });
  });
  await mkdir(join(wsDir, 'default'), { recursive: true });
  await writeFile(join(wsDir, 'default', 'cold.txt'), 'cold-host-content', 'utf8');
  await symlink('/etc/passwd', join(wsDir, 'default', 'evil-link'));

  const provided = {};
  const ctx = {
    provide: (k, v) => {
      provided[k] = v;
    },
  };

  const backend = apply(ctx, {
    brokerUrl: srv.baseUrl,
    brokerToken: 'dsh_bt_test_secret_token',
    tenantId: 'alice',
    hostWorkspaceRoot: wsDir,
  });

  // 1. Tier-2 fast cold read: 0 lease acquires!
  const coldText = await provided.fs.readText('/workspace/default/cold.txt');
  assert.equal(coldText, 'cold-host-content');
  assert.equal(backend.metrics.tier2FastReads, 1);
  assert.equal(backend.metrics.tier3LeaseAcquires, 0);

  // Symlink escape on Tier-2 fast read must be rejected!
  await assert.rejects(() => provided.fs.readText('/workspace/default/evil-link'), /symlink traversal rejected/);

  // 2. Tier-3 exec with recreated=true injects cold-recreate drift notice once & tracks promotedArtifacts.
  srv.setNextRecreated(true);
  const res1 = await provided.subprocess.spawn('echo', ['hi']);
  assert.equal(backend.metrics.tier3LeaseAcquires, 1);
  assert.equal(backend.metrics.coldRecreatesObserved, 1);
  assert.equal(backend.metrics.artifactsPromoted, 1);
  assert.ok(res1.stdout.startsWith(COLD_RECREATE_DRIFT_NOTICE));
  assert.equal(res1.effectiveCwd, '/workspace/default/sub');

  // Second exec reuses lease and does NOT duplicate drift notice.
  const res2 = await provided.subprocess.spawn('pwd', []);
  assert.equal(backend.metrics.tier3LeaseAcquires, 1);
  assert.ok(!res2.stdout.includes(COLD_RECREATE_DRIFT_NOTICE));

  // 3. SpillStore writes into remote sandbox /tmp/dsh-spill/*.txt
  const spillPath = await provided.spillStore.writeSpill('huge tool output', 'log');
  assert.match(spillPath, /^\/tmp\/dsh-spill\/.+\.log$/);

  // 4. While Active, reads route via Sandbox RPC (not host fast path) to avoid split-brain.
  const activeRead = await provided.fs.readText('/workspace/default/hello.txt');
  assert.equal(activeRead, 'from-sandbox');

  // 5. Release lease returns to Paused -> Tier-2 fast read works again.
  await backend.dispose();
  const coldAgain = await provided.fs.readText('/workspace/default/cold.txt');
  assert.equal(coldAgain, 'cold-host-content');
  assert.equal(backend.metrics.tier2FastReads, 2);
});

test('HMAC client authentication signs canonical method/path/tenant/timestamp headers', async (t) => {
  const srv = await startMockBrokerServer();
  t.after(() => srv.close());

  const secret = 'multi-tenant-hmac-key';
  const client = new SandboxBrokerClient({
    baseUrl: srv.baseUrl,
    hmacSecret: secret,
    tenantId: 'bob',
  });
  await client.getState({ tenantId: 'bob', sessionId: 's9' });

  const last = srv.calls.at(-1);
  assert.equal(last.headers['x-dsh-tenant-id'], 'bob');
  const expected = signBrokerHmac({
    secret,
    method: 'GET',
    path: '/internal/sandbox/v1/state',
    tenantId: 'bob',
    timestamp: last.headers['x-dsh-timestamp'],
  });
  assert.equal(last.headers['x-dsh-signature'], expected);
});
