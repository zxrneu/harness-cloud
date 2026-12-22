import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import { defaultConfig, validateConfig } from '../src/config/config.js';
import { GUEST_STATUS_PATH, type Logger } from '../src/orchestrator/manager.js';
import { newTcpHandle, type ManagedInstance, type RuntimeDriver } from '../src/runtime/driver.js';
import { createControlPlane, type ControlPlaneApp } from '../src/server.js';

const silentLogger: Logger = { debug() {}, info() {}, warn() {}, error() {} };
const apps: ControlPlaneApp[] = [];
const extraServers: http.Server[] = [];
const tmpDirs: string[] = [];

afterEach(async () => {
  while (apps.length > 0) {
    await apps.pop()!.shutdown();
  }
  while (extraServers.length > 0) {
    const s = extraServers.pop()!;
    await new Promise<void>((r) => s.close(() => r()));
  }
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('Admin APIs & full ControlPlane wiring', () => {
  it('supports admin auth, assets, dynamic config origin guard, LLM catalog, and instance management', async () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-admin-'));
    tmpDirs.push(dir);

    // Fake upstream models server
    const modelsSrv = http.createServer((req, res) => {
      if (req.url === '/v1/models') {
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ data: [{ id: 'deepseek-chat', display_name: 'DeepSeek Chat' }] }));
        return;
      }
      res.writeHead(404);
      res.end();
    });
    extraServers.push(modelsSrv);
    await new Promise<void>((r) => modelsSrv.listen(0, '127.0.0.1', () => r()));
    const modelsPort = (modelsSrv.address() as { port: number }).port;

    const fakeDriver: RuntimeDriver = {
      name: () => 'local',
      async ensureVolume(tenantId) {
        const vol = path.join(dir, 'tenants', tenantId, 'home');
        fs.mkdirSync(path.join(vol, '.dsh'), { recursive: true });
        return vol;
      },
      async start(spec) {
        const guestSrv = http.createServer((req, res) => {
          if (req.url === GUEST_STATUS_PATH) {
            res.writeHead(200, { 'Content-Type': 'application/json' });
            res.end(
              JSON.stringify({
                ready: true,
                activeTasks: false,
                activity: { runningAgents: 0, queuedAgents: 0, activeJobs: 0, runningTerminals: 0 },
              }),
            );
            return;
          }
          res.writeHead(200);
          res.end('ok');
        });
        extraServers.push(guestSrv);
        await new Promise<void>((r) => guestSrv.listen(0, '127.0.0.1', () => r()));
        const port = (guestSrv.address() as { port: number }).port;
        return newTcpHandle(`local-${spec.tenantId}`, '127.0.0.1', port);
      },
      async stop() {},
      async listManaged(): Promise<ManagedInstance[]> {
        return [];
      },
      async readLogs(tenantId) {
        return `sample log for ${tenantId}`;
      },
    };

    const cfg = validateConfig({
      ...defaultConfig({}),
      listenAddr: '127.0.0.1:0',
      llmProxyListenAddr: '127.0.0.1:0',
      dataDir: dir,
      driver: 'local',
      adminUsername: 'admin',
      adminPassword: 'secret-password',
      adminToken: 'admin-bearer-123',
      masterDeepSeekApiKey: 'sk-baseline-secret-9999',
      upstreamLlmBaseUrl: 'https://api.deepseek.com',
    });

    const app = createControlPlane(cfg, { driver: fakeDriver, logger: silentLogger });
    apps.push(app);
    const { publicAddress } = await app.start();
    const baseUrl = `http://${publicAddress}`;
    const authHeader = { Authorization: 'Bearer admin-bearer-123' };

    // Healthz
    const hz = await fetch(`${baseUrl}/healthz`);
    expect(hz.status).toBe(200);
    expect(await hz.text()).toBe('ok\n');

    // Admin login JSON flow & admin page HTML + static asset
    const loginRes = await fetch(`${baseUrl}/admin/login`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ username: 'admin', password: 'secret-password' }),
    });
    expect(loginRes.status).toBe(200);
    const adminCookie = loginRes.headers.get('set-cookie')?.split(';')[0] ?? '';
    expect(adminCookie).toContain('dsh_cloud_admin_session=');

    const adminPage = await fetch(`${baseUrl}/admin`, { headers: { Cookie: adminCookie } });
    expect(adminPage.status).toBe(200);
    expect(await adminPage.text()).toContain('admin');

    const assetRes = await fetch(`${baseUrl}/admin/assets/app.js`);
    expect(assetRes.status).toBe(200);
    expect(assetRes.headers.get('content-type')).toContain('text/javascript');

    // Dynamic Config: reject non-object overrides (e.g. array) with 400
    const badOverrides = await fetch(`${baseUrl}/cloud-api/v1/admin/config`, {
      method: 'PUT',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ overrides: ['bad'] }),
    });
    expect(badOverrides.status).toBe(400);

    // Dynamic Config: prevent masterDeepSeekApiKey exfiltration across origins (including 2-step attack)
    const exfil1 = await fetch(`${baseUrl}/cloud-api/v1/admin/config`, {
      method: 'PUT',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ overrides: { upstreamLlmBaseUrl: 'https://evil.example.com' } }),
    });
    expect(exfil1.status).toBe(400);

    // Clear key + change URL succeeds, then resetting key back to baseline MUST fail
    const step1 = await fetch(`${baseUrl}/cloud-api/v1/admin/config`, {
      method: 'PUT',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({
        overrides: { upstreamLlmBaseUrl: 'https://other.example.com' },
        masterDeepSeekApiKeyAction: 'clear',
      }),
    });
    expect(step1.status).toBe(200);

    const step2 = await fetch(`${baseUrl}/cloud-api/v1/admin/config/reset`, {
      method: 'POST',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ fields: ['masterDeepSeekApiKey'] }),
    });
    expect(step2.status).toBe(400);

    // Reset all restores baseline cleanly
    const resetAll = await fetch(`${baseUrl}/cloud-api/v1/admin/config/reset`, {
      method: 'POST',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ all: true }),
    });
    expect(resetAll.status).toBe(200);
    const resetJson = (await resetAll.json()) as { dynamic: { hasMasterDeepSeekApiKey: boolean; masterDeepSeekApiKeyPreview: string } };
    expect(resetJson.dynamic.hasMasterDeepSeekApiKey).toBe(true);
    expect(resetJson.dynamic.masterDeepSeekApiKeyPreview).toBe('sk-****9999');

    // LLM Catalog: discover, upsert, test, list, delete
    const disc = await fetch(`${baseUrl}/cloud-api/v1/admin/llm/discover-models`, {
      method: 'POST',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({
        protocol: 'openai-completions',
        baseUrl: `http://127.0.0.1:${modelsPort}/v1`,
        apiKey: 'sk-test-123456',
      }),
    });
    expect(disc.status).toBe(200);
    const discBody = (await disc.json()) as { models: Array<{ id: string }> };
    expect(discBody.models[0].id).toBe('deepseek-chat');

    const putProv = await fetch(`${baseUrl}/cloud-api/v1/admin/llm/providers/ds`, {
      method: 'PUT',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({
        displayName: 'DeepSeek',
        protocol: 'openai-completions',
        baseUrl: `http://127.0.0.1:${modelsPort}/v1`,
        apiKey: 'sk-test-123456',
        models: [{ id: 'deepseek-chat', input: ['text'] }],
        enabled: true,
        isDefault: true,
        defaultModelId: 'deepseek-chat',
      }),
    });
    expect(putProv.status).toBe(200);

    const testProv = await fetch(`${baseUrl}/cloud-api/v1/admin/llm/providers/ds/test`, {
      method: 'POST',
      headers: authHeader,
    });
    expect(testProv.status).toBe(200);
    expect(((await testProv.json()) as { ok: boolean }).ok).toBe(true);

    // Instances API: create + startNow, list, quotas, logs, deleteVolume confirmation guard
    const createInst = await fetch(`${baseUrl}/cloud-api/v1/admin/instances`, {
      method: 'POST',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ tenantId: 'charlie', llmTokenQuota: 2000, startNow: true }),
    });
    expect(createInst.status).toBe(201);

    const listInst = await fetch(`${baseUrl}/cloud-api/v1/admin/instances`, { headers: authHeader });
    expect(listInst.status).toBe(200);
    const listData = (await listInst.json()) as { total: number; running: number };
    expect(listData.total).toBe(1);
    expect(listData.running).toBe(1);

    const badQuotaCreate = await fetch(`${baseUrl}/cloud-api/v1/admin/instances`, {
      method: 'POST',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ tenantId: 'float-user', llmTokenQuota: 12.5 }),
    });
    expect(badQuotaCreate.status).toBe(400);

    const patchQuotas = await fetch(`${baseUrl}/cloud-api/v1/admin/instances/charlie/quotas`, {
      method: 'PATCH',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ llmTokenQuota: 8000, resetUsedTokens: true }),
    });
    expect(patchQuotas.status).toBe(200);

    const badQuotaPatch = await fetch(`${baseUrl}/cloud-api/v1/admin/instances/charlie/quotas`, {
      method: 'PATCH',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ diskQuotaBytes: 99.9 }),
    });
    expect(badQuotaPatch.status).toBe(400);

    const logsRes = await fetch(`${baseUrl}/cloud-api/v1/admin/instances/charlie/logs?tail=50`, {
      headers: authHeader,
    });
    expect(logsRes.status).toBe(200);
    expect(((await logsRes.json()) as { logs: string }).logs).toContain('sample log for charlie');

    // Deleting volume without matching confirmTenantId -> 400
    const badDel = await fetch(`${baseUrl}/cloud-api/v1/admin/instances/charlie`, {
      method: 'DELETE',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ deleteVolume: true, confirmTenantId: 'wrong' }),
    });
    expect(badDel.status).toBe(400);

    const goodDel = await fetch(`${baseUrl}/cloud-api/v1/admin/instances/charlie`, {
      method: 'DELETE',
      headers: { ...authHeader, 'Content-Type': 'application/json' },
      body: JSON.stringify({ force: true, deleteVolume: true, confirmTenantId: 'charlie' }),
    });
    expect(goodDel.status).toBe(200);
    expect(fs.existsSync(path.join(dir, 'tenants', 'charlie'))).toBe(false);
  });
});
