import { execFileSync, spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import { ADMIN_COOKIE_NAME, Authenticator, SESSION_COOKIE_NAME } from '../src/auth/auth.js';
import { defaultConfig, validateConfig } from '../src/config/config.js';
import { RuntimeStore } from '../src/config/runtime-store.js';
import { pickFreeLoopbackPort } from '../src/runtime/driver.js';
import { resolveDefaultCloudRoot, resolveDefaultRepoRoot } from '../src/server.js';
import { Store } from '../src/store/sqlite.js';

const tmpDirs: string[] = [];
function makeTmpDir(): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-interop-'));
  tmpDirs.push(dir);
  return dir;
}

afterEach(() => {
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('CLI root path discovery', () => {
  it('resolves default repo root preferring submodule over sibling', () => {
    const base = makeTmpDir();
    const cloudRoot = path.join(base, 'dsh-cloud');
    const submodule = path.join(cloudRoot, 'third_party', 'deepseek-harness');
    const sibling = path.join(base, 'deepseek-harness');

    fs.mkdirSync(submodule, { recursive: true });
    fs.mkdirSync(sibling, { recursive: true });
    fs.writeFileSync(path.join(sibling, 'package.json'), '{}');

    expect(resolveDefaultRepoRoot(cloudRoot)).toBe(sibling);

    fs.writeFileSync(path.join(submodule, 'package.json'), '{}');
    expect(resolveDefaultRepoRoot(cloudRoot)).toBe(submodule);
  });

  it('resolves default cloud root when launched from repo root or ts/ subdir', () => {
    const base = makeTmpDir();
    fs.mkdirSync(path.join(base, 'images'), { recursive: true });
    fs.mkdirSync(path.join(base, 'guest-plugin'), { recursive: true });
    fs.writeFileSync(path.join(base, 'images', 'cloud-guest.patch.yml'), '');
    const tsDir = path.join(base, 'ts');
    fs.mkdirSync(tsDir, { recursive: true });

    expect(resolveDefaultCloudRoot(base)).toBe(base);
    expect(resolveDefaultCloudRoot(tsDir)).toBe(base);
  });
});

describe('Go <-> TypeScript data & protocol interoperability', () => {
  it('allows the real Go control plane to boot on a TS-populated data-dir and accept TS-minted JWT cookies', async () => {
    const repoRoot = path.resolve(process.cwd(), '..');
    const hasGo = (() => {
      try {
        execFileSync('go', ['version'], { stdio: 'ignore' });
        return true;
      } catch {
        return false;
      }
    })();

    if (!hasGo || !fs.existsSync(path.join(repoRoot, 'go.mod'))) {
      return;
    }

    const dataDir = makeTmpDir();
    const secret = 'shared-go-ts-signing-secret-32-bytes-minimum';
    const baseCfg = validateConfig({
      ...defaultConfig({}),
      dataDir,
      authSigningSecret: secret,
    });

    // 1. Write runtime-config.json via TS RuntimeStore
    const rtStore = new RuntimeStore(baseCfg);
    rtStore.apply({
      idleTimeout: '18m',
      defaultCpuMilli: 3000,
      upstreamLlmBaseUrl: 'https://api.deepseek.com',
    });

    // 2. Write tenant + LLM provider via TS SQLite Store
    const dbPath = path.join(dataDir, 'dsh-cloud.sqlite');
    const st = Store.open(dbPath);
    const aliceHome = path.join(dataDir, 'tenants', 'alice', 'home');
    fs.mkdirSync(path.join(aliceHome, '.dsh'), { recursive: true });
    st.createTenant({
      tenantId: 'alice',
      nodeId: 'node-interop',
      driver: 'local',
      volumePath: aliceHome,
      diskQuotaBytes: 10_000,
      llmTokenQuota: 50_000,
    });
    st.addLlmTokens('alice', 420);
    st.upsertLlmProvider({
      providerId: 'deepseek',
      displayName: 'DeepSeek',
      protocol: 'openai-completions',
      baseUrl: 'https://api.deepseek.com/v1',
      apiKey: 'sk-interop-123456',
      models: [{ id: 'deepseek-chat', input: ['text'] }],
      enabled: true,
      isDefault: true,
      defaultModelId: 'deepseek-chat',
    });
    st.close();

    // 3. Mint HS256 user & admin JWT cookies via TS Authenticator
    const auth = new Authenticator({ signingSecret: secret, allowDevLogin: true });
    const { token: userJwt } = auth.issueSessionToken('alice', 'alice');
    const { token: adminJwt } = auth.issueAdminToken('admin');

    // 4. Boot the actual Go binary against the TS-generated dataDir
    const pubPort = await pickFreeLoopbackPort();
    const llmPort = await pickFreeLoopbackPort();
    const goProc = spawn(
      'go',
      [
        'run',
        './cmd/dsh-cloud',
        '--driver',
        'local',
        '--listen',
        `127.0.0.1:${pubPort}`,
        '--llm-proxy-listen',
        `127.0.0.1:${llmPort}`,
        '--public-url',
        `http://127.0.0.1:${pubPort}`,
        '--data-dir',
        dataDir,
      ],
      {
        cwd: repoRoot,
        env: {
          ...process.env,
          DSH_CLOUD_AUTH_SECRET: secret,
        },
        stdio: ['ignore', 'pipe', 'pipe'],
      },
    );

    const baseUrl = `http://127.0.0.1:${pubPort}`;
    try {
      // Wait for Go server /healthz
      const deadline = Date.now() + 15_000;
      let ready = false;
      while (Date.now() < deadline) {
        try {
          const r = await fetch(`${baseUrl}/healthz`);
          if (r.status === 200) {
            ready = true;
            break;
          }
        } catch {
          // still compiling/starting
        }
        await new Promise((r) => setTimeout(r, 200));
      }
      expect(ready).toBe(true);

      // Verify Go accepts TS-minted admin cookie and reads TS-written runtime-config.json
      const cfgResp = await fetch(`${baseUrl}/cloud-api/v1/admin/config`, {
        headers: { Cookie: `${ADMIN_COOKIE_NAME}=${adminJwt}` },
      });
      expect(cfgResp.status).toBe(200);
      const cfgJson = (await cfgResp.json()) as {
        dynamic: { idleTimeout: string; defaultCpuMilli: number };
      };
      expect(cfgJson.dynamic.idleTimeout).toBe('18m');
      expect(cfgJson.dynamic.defaultCpuMilli).toBe(3000);

      // Verify Go reads TS-written SQLite LLM providers
      const provResp = await fetch(`${baseUrl}/cloud-api/v1/admin/llm/providers`, {
        headers: { Cookie: `${ADMIN_COOKIE_NAME}=${adminJwt}` },
      });
      expect(provResp.status).toBe(200);
      const provJson = (await provResp.json()) as {
        providers: Array<{ providerId: string; isDefault: boolean; hasApiKey: boolean }>;
      };
      expect(provJson.providers).toHaveLength(1);
      expect(provJson.providers[0]).toMatchObject({
        providerId: 'deepseek',
        isDefault: true,
        hasApiKey: true,
      });

      // Verify Go accepts TS-minted user session cookie and reads TS-written tenant token usage
      const meResp = await fetch(`${baseUrl}/cloud-api/v1/me/status`, {
        headers: { Cookie: `${SESSION_COOKIE_NAME}=${userJwt}` },
      });
      expect(meResp.status).toBe(200);
      const meJson = (await meResp.json()) as {
        tenantId: string;
        llmTokenQuota: number;
        llmTokensUsed: number;
      };
      expect(meJson.tenantId).toBe('alice');
      expect(meJson.llmTokenQuota).toBe(50_000);
      expect(meJson.llmTokensUsed).toBe(420);
    } finally {
      goProc.kill('SIGTERM');
      await new Promise<void>((resolve) => {
        const timer = setTimeout(() => {
          goProc.kill('SIGKILL');
          resolve();
        }, 3_000);
        goProc.once('exit', () => {
          clearTimeout(timer);
          resolve();
        });
      });
    }
  });
});
