import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import { defaultConfig, validateConfig } from '../src/config/config.js';
import { LlmProxy } from '../src/llmproxy/proxy.js';
import { renderManagedLlmPatch } from '../src/orchestrator/llm-patch.js';
import {
  ActiveTasksBlockStopError,
  GATEWAY_SECRET_HEADER,
  GUEST_STATUS_PATH,
  OrchestratorManager,
  type Logger,
} from '../src/orchestrator/manager.js';
import {
  newTcpHandle,
  type InstanceHandle,
  type ManagedInstance,
  type RuntimeDriver,
  type StartSpec,
} from '../src/runtime/driver.js';
import { STATE_RUNNING, STATE_STOPPED, Store } from '../src/store/sqlite.js';

const silentLogger: Logger = {
  debug() {},
  info() {},
  warn() {},
  error() {},
};

const servers: http.Server[] = [];
const tmpDirs: string[] = [];

function makeTmpDir(): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-orch-'));
  tmpDirs.push(dir);
  return dir;
}

class FakeDriver implements RuntimeDriver {
  startCalls = 0;
  stopCalls = 0;
  activeTasks = false;
  nextScheduledAt: string | null = null;
  healthy = true;
  lastSpec: StartSpec | null = null;
  private readonly dataDir: string;

  constructor(dataDir: string) {
    this.dataDir = dataDir;
  }

  name(): string {
    return 'fake';
  }

  async ensureVolume(tenantId: string): Promise<string> {
    const dir = path.join(this.dataDir, 'tenants', tenantId, 'home');
    fs.mkdirSync(path.join(dir, '.dsh'), { recursive: true });
    return dir;
  }

  async start(spec: StartSpec): Promise<InstanceHandle> {
    this.startCalls++;
    this.lastSpec = spec;
    const srv = http.createServer((req, res) => {
      if (req.url === GUEST_STATUS_PATH) {
        if (!this.healthy) {
          res.writeHead(500);
          res.end();
          return;
        }
        if (req.headers[GATEWAY_SECRET_HEADER] !== spec.gatewaySecret) {
          res.writeHead(401);
          res.end();
          return;
        }
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end(
          JSON.stringify({
            ready: true,
            activeTasks: this.activeTasks,
            nextScheduledAt: this.nextScheduledAt,
            activity: {
              runningAgents: this.activeTasks ? 1 : 0,
              queuedAgents: 0,
              activeJobs: 0,
              runningTerminals: 0,
            },
          }),
        );
        return;
      }
      res.writeHead(200);
      res.end('ok');
    });
    servers.push(srv);
    await new Promise<void>((r) => srv.listen(0, '127.0.0.1', () => r()));
    const port = (srv.address() as { port: number }).port;
    return newTcpHandle(`fake-${spec.tenantId}-${this.startCalls}`, '127.0.0.1', port);
  }

  async stop(): Promise<void> {
    this.stopCalls++;
  }

  async listManaged(): Promise<ManagedInstance[]> {
    return [];
  }

  async readLogs(tenantId: string): Promise<string> {
    return `log-line-for-${tenantId}`;
  }
}

afterEach(async () => {
  while (servers.length > 0) {
    const s = servers.pop()!;
    await new Promise<void>((r) => s.close(() => r()));
  }
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('renderManagedLlmPatch', () => {
  it('renders deterministic Cordis YAML overlay with default model and reasoningEfforts', () => {
    const yaml = renderManagedLlmPatch(
      [
        {
          providerId: 'deepseek',
          displayName: 'DeepSeek',
          protocol: 'openai-completions',
          baseUrl: 'https://api.deepseek.com/v1',
          apiKey: 'secret',
          models: [
            {
              id: 'deepseek-reasoner',
              name: 'DeepSeek R1',
              contextWindow: 128000,
              maxTokens: 8192,
              input: ['text'],
              reasoningEfforts: { off: '', high: 'high' },
            },
          ],
          enabled: true,
          isDefault: true,
          defaultModelId: 'deepseek-reasoner',
          createdAt: new Date(),
          updatedAt: new Date(),
        },
        {
          providerId: 'disabled-prov',
          displayName: 'Disabled',
          protocol: 'openai-completions',
          baseUrl: 'https://example.com',
          apiKey: '',
          models: [{ id: 'm1' }],
          enabled: false,
          isDefault: false,
          createdAt: new Date(),
          updatedAt: new Date(),
        },
      ],
      'http://127.0.0.1:18091/internal/llm',
    );
    expect(yaml).toContain('- id: agent-default-model');
    expect(yaml).toContain('provider: "deepseek"');
    expect(yaml).toContain('baseURL: "http://127.0.0.1:18091/internal/llm/p/deepseek"');
    expect(yaml).toContain('              off:\n');
    expect(yaml).toContain('              high: "high"\n');
    expect(yaml).not.toContain('disabled-prov');
  });
});

describe('OrchestratorManager', () => {
  it('coalesces concurrent cold starts, enforces activeTasks stop guard, reaps idle instances, and wakes due schedules', async () => {
    const dir = makeTmpDir();
    const cfg = validateConfig({
      ...defaultConfig({}),
      dataDir: dir,
      driver: 'local',
      idleTimeoutMs: 50,
      scheduleWakeLeadMs: 10_000,
      scheduleMinAwakeMs: 10_000,
    });
    const store = Store.open(path.join(dir, 'dsh-cloud.sqlite'));
    const llmProxy = new LlmProxy('https://api.deepseek.com', 'sk-test', store);
    const driver = new FakeDriver(dir);
    const mgr = new OrchestratorManager(cfg, store, driver, llmProxy, silentLogger);

    try {
      // Singleflight concurrent boots
      const [i1, i2, i3] = await Promise.all([
        mgr.ensureRunning('alice'),
        mgr.ensureRunning('alice'),
        mgr.ensureRunning('alice'),
      ]);
      expect(driver.startCalls).toBe(1);
      expect(i1).toBe(i2);
      expect(i2).toBe(i3);

      // Active tasks block graceful stop without force
      driver.activeTasks = true;
      await expect(mgr.stopInstance('alice', false)).rejects.toThrow(ActiveTasksBlockStopError);
      expect(mgr.getRunning('alice')).toBeDefined();

      // Idle reaper defers while activeTasks = true
      await new Promise((r) => setTimeout(r, 80));
      await mgr.reapIdleOnce();
      expect(mgr.getRunning('alice')).toBeDefined();

      // Clear activeTasks & set nextScheduledAt -> reaper stops and persists schedule
      driver.activeTasks = false;
      const due = new Date(Date.now() + 2_000).toISOString();
      driver.nextScheduledAt = due;
      await mgr.reapIdleOnce();
      expect(mgr.getRunning('alice')).toBeUndefined();
      const rec = store.getInstance('alice');
      expect(rec.state).toBe(STATE_STOPPED);
      expect(rec.nextScheduledAt).not.toBeNull();

      // Schedule wake pulls stopped tenant back up
      mgr.wakeDueSchedulesOnce();
      await new Promise((r) => setTimeout(r, 150));
      expect(mgr.getRunning('alice')).toBeDefined();
      expect(driver.startCalls).toBe(2);

      // Evict unhealthy running instance
      driver.healthy = false;
      await mgr.evictIfUnhealthy('alice', mgr.getRunning('alice'));
      expect(mgr.getRunning('alice')).toBeUndefined();
      driver.healthy = true;

      // Admin operations: provision, quotas, disk-usage, logs, delete
      const created = await mgr.provisionTenant('bob', 500, 4096, true);
      expect(created.state).toBe(STATE_RUNNING);
      expect(created.llmTokenQuota).toBe(500);

      fs.writeFileSync(path.join(created.volumePath, '.dsh', 'hello.txt'), '12345');
      const usage = await mgr.computeDiskUsage('bob');
      expect(usage.exists).toBe(true);
      expect(usage.usedBytes).toBe(5);
      expect(usage.fileCount).toBe(1);

      const logs = await mgr.readInstanceLogs('bob', 50);
      expect(logs.supported).toBe(true);
      expect(logs.logs).toContain('log-line-for-bob');

      await mgr.deleteTenant('bob', true, true);
      expect(fs.existsSync(path.join(dir, 'tenants', 'bob'))).toBe(false);
    } finally {
      await mgr.shutdown();
      store.close();
    }
  });
});
