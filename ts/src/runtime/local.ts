import { spawn, type ChildProcess } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import {
  ensureContainedDirPath,
  newTcpHandle,
  pickFreeLoopbackPort,
  resetCleanDir,
  writeFileNoFollow,
  type InstanceHandle,
  type ManagedInstance,
  type RuntimeDriver,
  type StartSpec,
} from './driver.js';

export interface LocalConfig {
  dataDir: string;
  repoRoot: string;
  cloudRoot: string;
  nodeBin?: string;
}

export class LogRingBuffer {
  private readonly maxLines: number;
  private readonly maxBytes: number;
  private readonly lines: string[] = [];
  private totalBytes = 0;
  private partial = '';

  constructor(maxLines = 1000, maxBytes = 256 * 1024) {
    this.maxLines = maxLines > 0 ? maxLines : 1000;
    this.maxBytes = maxBytes > 0 ? maxBytes : 256 * 1024;
  }

  write(chunk: Buffer | string): void {
    const MAX_LINE_BYTES = 16 * 1024;
    let rest = typeof chunk === 'string' ? chunk : chunk.toString('utf8');
    while (rest.length > 0) {
      const idx = rest.indexOf('\n');
      if (idx < 0) {
        if (this.partial.length + rest.length > MAX_LINE_BYTES) {
          const remaining = MAX_LINE_BYTES - this.partial.length;
          if (remaining > 0) {
            this.partial += rest.slice(0, remaining);
          }
          this.appendLine(this.partial.replace(/\r+$/, ''));
          this.partial = '';
        } else {
          this.partial += rest;
        }
        break;
      }
      const part = rest.slice(0, idx);
      if (this.partial.length + part.length > MAX_LINE_BYTES) {
        const remaining = MAX_LINE_BYTES - this.partial.length;
        if (remaining > 0) {
          this.partial += part.slice(0, remaining);
        }
      } else {
        this.partial += part;
      }
      const line = this.partial.replace(/\r+$/, '');
      this.partial = '';
      this.appendLine(line);
      rest = rest.slice(idx + 1);
    }
  }

  private appendLine(line: string): void {
    const ts = `${new Date().toISOString().slice(0, 19)}Z`;
    const entry = `${ts} ${line}`;
    this.lines.push(entry);
    this.totalBytes += Buffer.byteLength(entry, 'utf8') + 1;
    while (
      this.lines.length > this.maxLines ||
      (this.lines.length > 1 && this.totalBytes > this.maxBytes)
    ) {
      const removed = this.lines.shift()!;
      this.totalBytes -= Buffer.byteLength(removed, 'utf8') + 1;
    }
  }

  tail(n: number): string {
    const hasPartial = this.partial.length > 0;
    if (this.lines.length === 0 && !hasPartial) {
      return '';
    }
    const out = [...this.lines];
    if (hasPartial) {
      const ts = `${new Date().toISOString().slice(0, 19)}Z`;
      out.push(`${ts} ${this.partial.replace(/\r+$/, '')}`);
    }
    const sliced = n > 0 && out.length > n ? out.slice(out.length - n) : out;
    return sliced.join('\n');
  }
}

export function filteredHostEnv(env: NodeJS.ProcessEnv): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [key, val] of Object.entries(env)) {
    if (val === undefined) continue;
    const upper = key.toUpperCase();
    if (
      upper.startsWith('DSH_CLOUD_') ||
      upper === 'DEEPSEEK_API_KEY' ||
      upper === 'DEEPSEEK_BASE_URL' ||
      upper === 'HOME' ||
      upper === 'DSH_HOME'
    ) {
      continue;
    }
    out[key] = val;
  }
  return out;
}

export class LocalProcessDriver implements RuntimeDriver {
  private readonly cfg: Required<LocalConfig>;
  private readonly procs = new Map<string, ChildProcess>();
  private readonly logs = new Map<string, LogRingBuffer>();

  constructor(cfg: LocalConfig) {
    this.cfg = {
      dataDir: cfg.dataDir,
      repoRoot: cfg.repoRoot,
      cloudRoot: cfg.cloudRoot,
      nodeBin: cfg.nodeBin || process.execPath || 'node',
    };
  }

  name(): string {
    return 'local';
  }

  async ensureVolume(tenantId: string, _quotaBytes: number): Promise<string> {
    const homeDir = path.join(this.cfg.dataDir, 'tenants', tenantId, 'home');
    for (const sub of [
      homeDir,
      path.join(homeDir, '.dsh'),
      path.join(homeDir, 'workspaces', 'default'),
    ]) {
      fs.mkdirSync(sub, { recursive: true, mode: 0o700 });
    }
    return homeDir;
  }

  async start(spec: StartSpec): Promise<InstanceHandle> {
    const secretDir = path.join(this.cfg.dataDir, 'runtime-secrets', spec.tenantId, 'secret');
    resetCleanDir(secretDir);
    const secretFile = path.join(secretDir, 'gateway-secret');
    writeFileNoFollow(secretFile, `${spec.gatewaySecret}\n`, 0o600);

    const cloudRoot = this.cfg.cloudRoot || process.cwd();
    const dshHome = path.join(spec.volumePath, '.dsh');

    let profileScope: string;
    try {
      profileScope = ensureContainedDirPath(
        spec.volumePath,
        '.dsh',
        'profiles',
        'web',
        'node_modules',
        '@deepseek-ai',
      );
    } catch (err) {
      fs.rmSync(secretDir, { recursive: true, force: true });
      throw new Error(`local: verify profile scope dir: ${(err as Error).message}`);
    }

    const cloudGuestLink = path.join(profileScope, 'dsh-cloud-guest');
    const cloudGuestSrc = path.join(cloudRoot, 'guest-plugin');
    let currentTarget: string | null = null;
    try {
      currentTarget = fs.readlinkSync(cloudGuestLink);
    } catch {
      currentTarget = null;
    }
    if (currentTarget !== cloudGuestSrc) {
      fs.rmSync(cloudGuestLink, { recursive: true, force: true });
      try {
        fs.symlinkSync(cloudGuestSrc, cloudGuestLink);
      } catch (err) {
        fs.rmSync(secretDir, { recursive: true, force: true });
        throw new Error(`local: symlink cloud-guest: ${(err as Error).message}`);
      }
    }

    const port = await pickFreeLoopbackPort();
    const binPath = path.join(this.cfg.repoRoot, 'apps', 'cli', 'lib', 'bin.js');
    const patchPath = path.join(cloudRoot, 'images', 'cloud-guest.patch.yml');
    const defaultWorkspace = path.join(spec.volumePath, 'workspaces', 'default');

    const cmdArgs: string[] = [];
    if (spec.nodeMaxOldSpaceMb > 0) {
      cmdArgs.push(`--max-old-space-size=${spec.nodeMaxOldSpaceMb}`);
    }
    cmdArgs.push(binPath, '--profile', 'web', '--patch', patchPath);
    if (spec.llmPatchFile) {
      cmdArgs.push('--patch', spec.llmPatchFile);
    }
    cmdArgs.push(
      '--no-open',
      '--host',
      '127.0.0.1',
      '--port',
      String(port),
      '--public-url',
      spec.publicBaseUrl,
      '--trusted-host',
      spec.trustedAuthority,
    );

    const env: Record<string, string> = {
      ...filteredHostEnv(process.env),
      HOME: spec.volumePath,
      DSH_HOME: dshHome,
      DSH_CLOUD_SECRET_FILE: secretFile,
      DEEPSEEK_API_KEY: spec.llmVirtualToken,
      DEEPSEEK_BASE_URL: spec.llmProxyBaseUrl,
    };

    const ringBuf = new LogRingBuffer(1000, 256 * 1024);
    this.logs.set(spec.tenantId, ringBuf);

    const child = spawn(this.cfg.nodeBin, cmdArgs, {
      cwd: defaultWorkspace,
      env,
      detached: true,
      stdio: ['ignore', 'pipe', 'pipe'],
    });

    const onChunk = (chunk: Buffer) => {
      ringBuf.write(chunk);
      process.stderr.write(chunk);
    };
    child.stdout?.on('data', onChunk);
    child.stderr?.on('data', onChunk);

    try {
      await new Promise<void>((resolve, reject) => {
        const onSpawn = () => {
          child.removeListener('error', onError);
          resolve();
        };
        const onError = (err: Error) => {
          child.removeListener('spawn', onSpawn);
          reject(err);
        };
        child.once('spawn', onSpawn);
        child.once('error', onError);
      });
    } catch (err) {
      fs.rmSync(secretDir, { recursive: true, force: true });
      throw new Error(`local: spawn dsh web: ${(err as Error).message}`);
    }

    if (!child.pid) {
      fs.rmSync(secretDir, { recursive: true, force: true });
      throw new Error('local: spawn dsh web failed: missing pid');
    }

    const runtimeId = `local-${spec.tenantId}-${child.pid}`;
    this.procs.set(runtimeId, child);
    child.once('exit', () => {
      this.procs.delete(runtimeId);
    });
    child.once('error', () => {
      this.procs.delete(runtimeId);
    });

    return newTcpHandle(runtimeId, '127.0.0.1', port);
  }

  async stop(tenantId: string, runtimeId: string, graceMs: number): Promise<void> {
    fs.rmSync(path.join(this.cfg.dataDir, 'runtime-secrets', tenantId, 'secret'), {
      recursive: true,
      force: true,
    });
    const child = this.procs.get(runtimeId);
    if (!child || !child.pid) {
      return;
    }
    const pid = child.pid;
    try {
      process.kill(-pid, 'SIGTERM');
    } catch {
      try {
        child.kill('SIGTERM');
      } catch {
        // already exited
      }
    }

    const deadline = Date.now() + Math.max(graceMs, 50);
    while (Date.now() < deadline) {
      if (!this.procs.has(runtimeId)) {
        return;
      }
      await new Promise((r) => setTimeout(r, 50));
    }

    try {
      process.kill(-pid, 'SIGKILL');
    } catch {
      try {
        child.kill('SIGKILL');
      } catch {
        // already exited
      }
    }
  }

  async listManaged(): Promise<ManagedInstance[]> {
    return [];
  }

  async readLogs(tenantId: string, _runtimeId: string, tail: number): Promise<string> {
    let n = tail;
    if (n <= 0) n = 200;
    if (n > 2000) n = 2000;
    const buf = this.logs.get(tenantId);
    return buf ? buf.tail(n) : '';
  }

  clearLogs(tenantId: string): void {
    this.logs.delete(tenantId);
  }
}
