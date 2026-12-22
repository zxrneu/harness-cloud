import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import {
  computeNodeMaxOldSpaceMb,
  defaultNetworkPolicy,
  ensureContainedDirPath,
} from '../src/runtime/driver.js';
import {
  FirecrackerDriver,
  FirecrackerPhase2PendingError,
  buildTapIsolationRules,
  dialFirecrackerVsock,
} from '../src/runtime/firecracker.js';
import { LocalProcessDriver, LogRingBuffer, filteredHostEnv } from '../src/runtime/local.js';
import { PodmanDriver, buildNoProxyValue } from '../src/runtime/podman.js';

const tmpDirs: string[] = [];
function makeTmpDir(): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-rt-'));
  tmpDirs.push(dir);
  return dir;
}

afterEach(() => {
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('runtime helpers & local driver', () => {
  it('computes Node --max-old-space-size with 256 MiB floor', () => {
    expect(computeNodeMaxOldSpaceMb(2 * 1024 * 1024 * 1024, 50)).toBe(1024);
    expect(computeNodeMaxOldSpaceMb(512 * 1024 * 1024, 10)).toBe(256);
    expect(computeNodeMaxOldSpaceMb(128 * 1024 * 1024, 50)).toBe(128);
    expect(computeNodeMaxOldSpaceMb(2 * 1024 * 1024 * 1024, 0)).toBe(0);
  });

  it('filters control-plane secrets from inherited host env', () => {
    const filtered = filteredHostEnv({
      PATH: '/usr/bin',
      DSH_CLOUD_AUTH_SECRET: 'secret',
      DEEPSEEK_API_KEY: 'sk-master',
      HOME: '/Users/host',
      DSH_HOME: '/Users/host/.dsh',
      LANG: 'en_US.UTF-8',
    });
    expect(filtered.PATH).toBe('/usr/bin');
    expect(filtered.LANG).toBe('en_US.UTF-8');
    expect(filtered.DSH_CLOUD_AUTH_SECRET).toBeUndefined();
    expect(filtered.DEEPSEEK_API_KEY).toBeUndefined();
    expect(filtered.HOME).toBeUndefined();
    expect(filtered.DSH_HOME).toBeUndefined();
  });

  it('bounds LogRingBuffer lines and refuses symlink path components', () => {
    const ring = new LogRingBuffer(3, 1024);
    ring.write('line1\nline2\nline3\nline4\n');
    const tailed = ring.tail(2).split('\n');
    expect(tailed).toHaveLength(2);
    expect(tailed[0]).toContain('line3');
    expect(tailed[1]).toContain('line4');

    const root = makeTmpDir();
    const outside = makeTmpDir();
    fs.symlinkSync(outside, path.join(root, '.dsh'));
    expect(() => ensureContainedDirPath(root, '.dsh', 'profiles')).toThrow(/symlink/);
  });

  it('rejects cleanly without unhandled error event when nodeBin is missing', async () => {
    const dataDir = makeTmpDir();
    const cloudRoot = makeTmpDir();
    fs.mkdirSync(path.join(cloudRoot, 'guest-plugin'), { recursive: true });
    fs.mkdirSync(path.join(cloudRoot, 'images'), { recursive: true });
    const drv = new LocalProcessDriver({
      dataDir,
      repoRoot: cloudRoot,
      cloudRoot,
      nodeBin: '/nonexistent/path/to/missing-node-binary',
    });
    const vol = await drv.ensureVolume('alice', 1024);
    await expect(
      drv.start({
        tenantId: 'alice',
        volumePath: vol,
        publicBaseUrl: 'http://127.0.0.1:8090/u/alice/',
        trustedAuthority: '127.0.0.1:8090',
        gatewaySecret: 'sec',
        llmVirtualToken: 'dsh_vt_1',
        llmProxyBaseUrl: 'http://127.0.0.1:18091/internal/llm',
        llmPatchFile: '',
        network: defaultNetworkPolicy(18091, ''),
        containerImage: '',
        cpuMilli: 1000,
        memoryBytes: 1024 * 1024 * 1024,
        nodeMaxOldSpaceMb: 0,
        diskQuotaBytes: 1024,
      }),
    ).rejects.toThrow(/local: spawn dsh web:/);
    // Secret dir is cleaned up on spawn failure
    expect(fs.existsSync(path.join(dataDir, 'runtime-secrets', 'alice', 'secret'))).toBe(false);
  });
});

describe('PodmanDriver', () => {
  it('builds rootless Podman, rootful Podman, Docker, and HostDataDir/ContainerNetwork invocations', async () => {
    const dataDir = makeTmpDir();
    const volPath = path.join(dataDir, 'tenants', 'alice', 'home');
    fs.mkdirSync(volPath, { recursive: true });
    const llmPatch = path.join(dataDir, 'patch.yml');
    fs.writeFileSync(llmPatch, '- insert: []\n');

    const calls: Array<{ name: string; args: string[] }> = [];
    const driver = new PodmanDriver(
      {
        binary: 'podman',
        image: 'localhost/dsh-cloud-guest:latest',
        dataDir,
        hostDataDir: '/host/data',
      },
      {
        platform: 'linux',
        getuid: () => 1000,
        getgid: () => 1000,
        getenv: () => '',
        pickPort: async () => 41234,
        execCmd: async (_comb, name, args) => {
          calls.push({ name, args });
          return 'cid-123\n';
        },
      },
    );

    const handle = await driver.start({
      tenantId: 'alice',
      volumePath: volPath,
      publicBaseUrl: 'http://127.0.0.1:8090/u/alice/',
      trustedAuthority: '127.0.0.1:8090',
      gatewaySecret: 'sec-abc',
      llmVirtualToken: 'dsh_vt_123',
      llmProxyBaseUrl: 'http://host.containers.internal:18091/internal/llm',
      llmPatchFile: llmPatch,
      network: defaultNetworkPolicy(18091, 'http://proxy.corp:8080'),
      containerImage: 'localhost/dsh-cloud-guest:v2',
      cpuMilli: 2000,
      memoryBytes: 2 * 1024 * 1024 * 1024,
      nodeMaxOldSpaceMb: 1024,
      diskQuotaBytes: 20 * 1024 * 1024 * 1024,
    });

    expect(handle.runtimeId).toBe('cid-123');
    expect(handle.endpoint).toBe('http://127.0.0.1:41234');
    handle.close();

    const runCall = calls.find((c) => c.args[0] === 'run')!;
    expect(runCall.args).toContain('--userns=keep-id:uid=1000,gid=1000');
    expect(runCall.args).toContain('--network=pasta:--map-host-loopback,169.254.1.2');
    expect(runCall.args).toContain('/host/data/tenants/alice/home:/home/dsh:rw');
    expect(runCall.args).toContain('DSH_CLOUD_NODE_MAX_OLD_SPACE_MB=1024');
    expect(runCall.args).toContain('localhost/dsh-cloud-guest:v2');
    expect(buildNoProxyValue('http://dsh-cloud-docker:18091/internal/llm')).toContain('dsh-cloud-docker');

    // Docker NDJSON listManaged + shared container network
    const dockerCalls: string[][] = [];
    const dockerDriver = new PodmanDriver(
      {
        binary: 'docker',
        image: 'localhost/dsh-cloud-guest:latest',
        dataDir,
        containerNetwork: 'dsh-net',
      },
      {
        platform: 'linux',
        getuid: () => 0,
        getgid: () => 0,
        getenv: () => '',
        execCmd: async (_comb, _name, args) => {
          dockerCalls.push(args);
          if (args[0] === 'ps') {
            return '{"ID":"dk1","Labels":"dsh.cloud.managed=true,dsh.cloud.tenant=bob,dsh.cloud.endpoint=http://dsh-cloud-bob:3080"}\n';
          }
          return 'dk-new\n';
        },
      },
    );

    const managed = await dockerDriver.listManaged();
    expect(managed).toEqual([
      { tenantId: 'bob', runtimeId: 'dk1', endpoint: 'http://dsh-cloud-bob:3080' },
    ]);

    const dkHandle = await dockerDriver.start({
      tenantId: 'bob',
      volumePath: volPath,
      publicBaseUrl: 'http://127.0.0.1:8090/u/bob/',
      trustedAuthority: '127.0.0.1:8090',
      gatewaySecret: 'sec',
      llmVirtualToken: 'dsh_vt_1',
      llmProxyBaseUrl: 'http://dsh-cloud-docker:18091/internal/llm',
      llmPatchFile: '',
      network: defaultNetworkPolicy(18091, ''),
      containerImage: '',
      cpuMilli: 1000,
      memoryBytes: 1024 * 1024 * 1024,
      nodeMaxOldSpaceMb: 0,
      diskQuotaBytes: 1000,
    });
    expect(dkHandle.endpoint).toBe('http://dsh-cloud-bob:3080');
    dkHandle.close();
    const dkRun = dockerCalls.find((a) => a[0] === 'run')!;
    expect(dkRun).toContain('--network');
    expect(dkRun).toContain('dsh-net');
    expect(dkRun).toContain('--add-host=host.containers.internal:host-gateway');
  });
});

describe('FirecrackerDriver', () => {
  it('performs hybrid-vsock handshake without losing trailing payload bytes and renders nftables rules', async () => {
    const dir = makeTmpDir();
    const drv = new FirecrackerDriver({ dataDir: dir });
    const vol = await drv.ensureVolume('alice', 1024);
    expect(vol.endsWith(path.join('tenants', 'alice', 'home.ext4'))).toBe(true);

    await expect(
      drv.start({
        tenantId: 'alice',
        volumePath: vol,
        publicBaseUrl: 'http://127.0.0.1:8090/u/alice/',
        trustedAuthority: '127.0.0.1:8090',
        gatewaySecret: 's',
        llmVirtualToken: 'dsh_vt_1',
        llmProxyBaseUrl: 'http://169.254.0.1:18091/internal/llm',
        llmPatchFile: '',
        network: defaultNetworkPolicy(18091, ''),
        containerImage: '',
        cpuMilli: 1000,
        memoryBytes: 1024 * 1024 * 1024,
        nodeMaxOldSpaceMb: 0,
        diskQuotaBytes: 1024,
      }),
    ).rejects.toThrow(FirecrackerPhase2PendingError);

    const udsPath = path.join(dir, 'vsock.sock');
    const srv = net.createServer((sock) => {
      sock.once('data', (chunk) => {
        expect(chunk.toString('utf8')).toBe('CONNECT 3080\n');
        // Send handshake line and immediate guest payload in a single write!
        sock.write('OK 54321\nHTTP/1.1 200 OK\r\n\r\nhello');
      });
    });
    await new Promise<void>((r) => srv.listen(udsPath, () => r()));

    try {
      const conn = await dialFirecrackerVsock(udsPath, 3080);
      const payload = await new Promise<string>((resolve) => {
        conn.once('data', (d: Buffer) => resolve(d.toString('utf8')));
        conn.resume();
      });
      expect(payload).toBe('HTTP/1.1 200 OK\r\n\r\nhello');
      conn.destroy();
    } finally {
      await new Promise<void>((r) => srv.close(() => r()));
    }

    const rules = buildTapIsolationRules('tap0', '172.16.0.1', defaultNetworkPolicy(18091, ''));
    expect(rules.some((r) => r.includes('169.254.169.254 drop'))).toBe(true);
    expect(rules.some((r) => r.includes('tcp dport 18091 accept'))).toBe(true);
  });
});
