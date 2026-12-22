import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import {
  newTcpHandle,
  pickFreeLoopbackPort,
  resetCleanDir,
  writeFileNoFollow,
  type InstanceHandle,
  type ManagedInstance,
  type RuntimeDriver,
  type StartSpec,
} from './driver.js';

const GUEST_CONTAINER_UID = 1000;
const GUEST_CONTAINER_GID = 1000;

export interface PodmanConfig {
  binary: string;
  image: string;
  dataDir: string;
  hostDataDir?: string;
  containerNetwork?: string;
  devRepoMount?: string;
}

export interface PodmanTestHooks {
  platform?: string;
  getuid?: () => number;
  getgid?: () => number;
  getenv?: (key: string) => string;
  execCmd?: (
    combineStderr: boolean,
    name: string,
    args: string[],
    signal?: AbortSignal,
  ) => Promise<string>;
  pickPort?: () => Promise<number>;
  chown?: (targetPath: string, uid: number, gid: number) => void;
}

interface PodmanPsRow {
  Id?: string;
  Labels?: Record<string, string>;
}

interface DockerPsRow {
  ID?: string;
  Labels?: string;
}

export class PodmanDriver implements RuntimeDriver {
  private readonly cfg: Required<PodmanConfig>;
  private readonly hooks: PodmanTestHooks;
  private remoteRootlessKnown = false;
  private remoteRootless = false;

  constructor(cfg: PodmanConfig, hooks: PodmanTestHooks = {}) {
    const hostDataDir = (cfg.hostDataDir ?? '').trim();
    this.cfg = {
      binary: cfg.binary || 'podman',
      image: cfg.image,
      dataDir: cfg.dataDir,
      hostDataDir: hostDataDir ? path.normalize(hostDataDir) : '',
      containerNetwork: (cfg.containerNetwork ?? '').trim(),
      devRepoMount: cfg.devRepoMount ?? '',
    };
    this.hooks = hooks;
  }

  name(): string {
    return 'podman';
  }

  async ensureVolume(tenantId: string, _quotaBytes: number): Promise<string> {
    const homeDir = path.join(this.cfg.dataDir, 'tenants', tenantId, 'home');
    const dirs = [
      homeDir,
      path.join(homeDir, '.dsh'),
      path.join(homeDir, 'workspaces'),
      path.join(homeDir, 'workspaces', 'default'),
    ];
    for (const sub of dirs) {
      fs.mkdirSync(sub, { recursive: true, mode: 0o700 });
      if (this.uid() === 0) {
        try {
          this.chownPath(sub, GUEST_CONTAINER_UID, GUEST_CONTAINER_GID);
        } catch {
          // best effort
        }
      }
    }
    return homeDir;
  }

  async start(spec: StartSpec, signal?: AbortSignal): Promise<InstanceHandle> {
    const containerName = containerNameForTenant(spec.tenantId);
    try {
      await this.runPodmanOutput(['rm', '-f', containerName], signal);
    } catch {
      // ignore if container does not exist
    }

    const tenantSecretsRoot = path.join(this.cfg.dataDir, 'runtime-secrets', spec.tenantId);
    const secretDir = path.join(tenantSecretsRoot, 'secret');
    resetCleanDir(secretDir);
    const secretHostFile = path.join(secretDir, 'gateway-secret');
    writeFileNoFollow(secretHostFile, `${spec.gatewaySecret}\n`, 0o600);
    if (this.uid() === 0) {
      try {
        this.chownPath(secretDir, GUEST_CONTAINER_UID, GUEST_CONTAINER_GID);
        this.chownPath(secretHostFile, GUEST_CONTAINER_UID, GUEST_CONTAINER_GID);
      } catch {
        // best effort
      }
    }

    const llmDir = path.join(tenantSecretsRoot, 'llm');
    let llmPatchContainerPath = '';
    if (spec.llmPatchFile) {
      try {
        resetCleanDir(llmDir);
        const patchBytes = fs.readFileSync(spec.llmPatchFile);
        const patchDest = path.join(llmDir, 'cloud-llm.patch.yml');
        writeFileNoFollow(patchDest, patchBytes, 0o600);
        if (this.uid() === 0) {
          try {
            this.chownPath(llmDir, GUEST_CONTAINER_UID, GUEST_CONTAINER_GID);
            this.chownPath(patchDest, GUEST_CONTAINER_UID, GUEST_CONTAINER_GID);
          } catch {
            // best effort
          }
        }
        llmPatchContainerPath = '/run/dsh-cloud-llm/cloud-llm.patch.yml';
      } catch (err) {
        fs.rmSync(secretDir, { recursive: true, force: true });
        throw new Error(`podman: prepare llm patch: ${(err as Error).message}`);
      }
    } else {
      fs.rmSync(llmDir, { recursive: true, force: true });
    }

    let volumeMountSrc: string;
    let secretMountSrc: string;
    let llmMountSrc = '';
    try {
      volumeMountSrc = this.translateMountPath(spec.volumePath);
      secretMountSrc = this.translateMountPath(secretDir);
      if (llmPatchContainerPath) {
        llmMountSrc = this.translateMountPath(llmDir);
      }
    } catch (err) {
      fs.rmSync(secretDir, { recursive: true, force: true });
      throw new Error(`podman: translate mount path: ${(err as Error).message}`);
    }

    const useSharedNet = this.cfg.containerNetwork !== '';
    let host = '127.0.0.1';
    let port = 3080;
    let endpointLabel: string;

    if (useSharedNet) {
      host = containerName;
      port = 3080;
      endpointLabel = `http://${containerName}:3080`;
    } else {
      try {
        port = await this.allocatePort();
      } catch (err) {
        fs.rmSync(secretDir, { recursive: true, force: true });
        throw new Error(`podman: allocate loopback port: ${(err as Error).message}`);
      }
      host = '127.0.0.1';
      endpointLabel = `http://127.0.0.1:${port}`;
    }

    const cpuArg = (spec.cpuMilli / 1000).toFixed(2);
    const memArg = String(spec.memoryBytes);

    const args: string[] = [
      'run',
      '-d',
      '--rm',
      '--name',
      containerName,
      '--label',
      'dsh.cloud.managed=true',
      '--label',
      `dsh.cloud.tenant=${spec.tenantId}`,
      '--label',
      `dsh.cloud.endpoint=${endpointLabel}`,
    ];
    if (!useSharedNet) {
      args.push('--label', `dsh.cloud.port=${port}`);
    }

    args.push(
      '--cap-drop=ALL',
      '--security-opt=no-new-privileges',
      '--pids-limit=512',
      '--cpus',
      cpuArg,
      '--memory',
      memArg,
    );

    if (useSharedNet) {
      args.push('--network', this.cfg.containerNetwork);
    } else {
      args.push('-p', `127.0.0.1:${port}:3080`);
    }

    args.push(
      '-v',
      `${volumeMountSrc}:/home/dsh:rw`,
      '-v',
      `${secretMountSrc}:/run/dsh-cloud:rw`,
      '-e',
      'HOME=/home/dsh',
      '-e',
      'DSH_HOME=/home/dsh/.dsh',
      '-e',
      'DSH_CLOUD_SECRET_FILE=/run/dsh-cloud/gateway-secret',
      '-e',
      'DSH_CLOUD_BIND_PORT=3080',
      '-e',
      `DSH_CLOUD_PUBLIC_URL=${spec.publicBaseUrl}`,
      '-e',
      `DSH_CLOUD_TRUSTED_HOST=${spec.trustedAuthority}`,
      '-e',
      `DEEPSEEK_API_KEY=${spec.llmVirtualToken}`,
      '-e',
      `DEEPSEEK_BASE_URL=${spec.llmProxyBaseUrl}`,
    );

    if (llmPatchContainerPath) {
      args.push('-v', `${llmMountSrc}:/run/dsh-cloud-llm:ro`, '-e', `DSH_CLOUD_LLM_PATCH=${llmPatchContainerPath}`);
    }

    if (spec.nodeMaxOldSpaceMb > 0) {
      args.push('-e', `DSH_CLOUD_NODE_MAX_OLD_SPACE_MB=${spec.nodeMaxOldSpaceMb}`);
    }

    if (spec.network.outboundHttpProxy) {
      const noProxy = buildNoProxyValue(spec.llmProxyBaseUrl);
      args.push(
        '-e',
        `HTTP_PROXY=${spec.network.outboundHttpProxy}`,
        '-e',
        `HTTPS_PROXY=${spec.network.outboundHttpProxy}`,
        '-e',
        `NO_PROXY=${noProxy}`,
        '-e',
        `no_proxy=${noProxy}`,
      );
    }

    if (this.targetOs() === 'linux') {
      if (this.isDocker()) {
        let runUid = this.uid();
        let runGid = this.gid();
        if (runUid === 0) {
          runUid = GUEST_CONTAINER_UID;
          runGid = GUEST_CONTAINER_GID;
        }
        args.push('--user', `${runUid}:${runGid}`, '--add-host=host.containers.internal:host-gateway');
      } else if (await this.isRootlessPodman(signal)) {
        args.push('--userns=keep-id:uid=1000,gid=1000');
        if (!useSharedNet) {
          args.push('--network=pasta:--map-host-loopback,169.254.1.2');
        }
      } else {
        args.push('--user', `${GUEST_CONTAINER_UID}:${GUEST_CONTAINER_GID}`);
      }
    }

    if (this.cfg.devRepoMount) {
      args.push('-v', `${this.cfg.devRepoMount}:/opt/dsh:ro`);
    }

    const image = spec.containerImage.trim() || this.cfg.image;
    args.push(image);

    let out: string;
    try {
      out = await this.runPodmanOutput(args, signal);
    } catch (err) {
      fs.rmSync(secretDir, { recursive: true, force: true });
      throw new Error(`podman: run container ${containerName}: ${(err as Error).message}`);
    }

    const runtimeId = out.trim();
    return newTcpHandle(runtimeId, host, port);
  }

  async stop(tenantId: string, runtimeId: string, graceMs: number, signal?: AbortSignal): Promise<void> {
    const target = runtimeId || containerNameForTenant(tenantId);
    const sec = Math.max(1, Math.floor(graceMs / 1000));
    let stopErr: Error | null = null;
    try {
      await this.runPodmanOutput(['stop', '--time', String(sec), target], signal);
    } catch (err) {
      stopErr = err as Error;
    }
    fs.rmSync(path.join(this.cfg.dataDir, 'runtime-secrets', tenantId, 'secret'), {
      recursive: true,
      force: true,
    });
    if (stopErr && !stopErr.message.toLowerCase().includes('no such container')) {
      throw new Error(`podman: stop ${target}: ${stopErr.message}`);
    }
  }

  async listManaged(signal?: AbortSignal): Promise<ManagedInstance[]> {
    let out: string;
    try {
      out = await this.runPodmanOutput(
        ['ps', '--filter', 'label=dsh.cloud.managed=true', '--format', 'json'],
        signal,
      );
    } catch (err) {
      throw new Error(`podman: list managed: ${(err as Error).message}`);
    }
    const trimmed = out.trim();
    if (!trimmed || trimmed === '[]' || trimmed === 'null') {
      return [];
    }

    if (this.isDocker() && !trimmed.startsWith('[')) {
      const result: ManagedInstance[] = [];
      for (const rawLine of trimmed.split('\n')) {
        const line = rawLine.trim();
        if (!line) continue;
        let row: DockerPsRow;
        try {
          row = JSON.parse(line) as DockerPsRow;
        } catch (err) {
          throw new Error(`docker: parse ps json: ${(err as Error).message}`);
        }
        const labels = parseDockerLabels(row.Labels ?? '');
        const tenant = labels['dsh.cloud.tenant'] ?? '';
        if (!tenant) continue;
        result.push({
          tenantId: tenant,
          runtimeId: row.ID ?? '',
          endpoint: endpointFromLabels(labels),
        });
      }
      return result;
    }

    let rows: PodmanPsRow[];
    try {
      rows = JSON.parse(trimmed) as PodmanPsRow[];
    } catch (err) {
      throw new Error(`podman: parse ps json: ${(err as Error).message}`);
    }
    const result: ManagedInstance[] = [];
    for (const row of rows ?? []) {
      const labels = row.Labels ?? {};
      const tenant = labels['dsh.cloud.tenant'] ?? '';
      if (!tenant) continue;
      result.push({
        tenantId: tenant,
        runtimeId: row.Id ?? '',
        endpoint: endpointFromLabels(labels),
      });
    }
    return result;
  }

  async readLogs(tenantId: string, runtimeId: string, tail: number, signal?: AbortSignal): Promise<string> {
    let n = tail;
    if (n <= 0) n = 200;
    if (n > 2000) n = 2000;
    const target = runtimeId.trim() || containerNameForTenant(tenantId);
    const cmdArgs = this.buildCmdArgs(['logs', '--timestamps', '--tail', String(n), target]);

    let out: string;
    try {
      out = await this.invokeCommand(true, this.cfg.binary, cmdArgs, signal);
    } catch (err) {
      const msg = (err as Error).message.toLowerCase();
      if (msg.includes('no such container') || msg.includes('no container with name or id')) {
        return '';
      }
      throw new Error(`podman: logs ${target}: ${(err as Error).message}`);
    }

    const MAX_LOG_BYTES = 512 * 1024;
    if (Buffer.byteLength(out, 'utf8') > MAX_LOG_BYTES) {
      const buf = Buffer.from(out, 'utf8');
      return buf.subarray(buf.length - MAX_LOG_BYTES).toString('utf8');
    }
    return out;
  }

  private isDocker(): boolean {
    const base = path.basename(this.cfg.binary).toLowerCase();
    return base === 'docker' || base === 'docker.exe';
  }

  private isPodmanRemoteBinary(): boolean {
    const base = path.basename(this.cfg.binary).toLowerCase();
    return base === 'podman-remote' || base === 'podman-remote.exe';
  }

  private isRemotePodman(): boolean {
    if (this.isDocker()) return false;
    return this.isPodmanRemoteBinary() || this.env('CONTAINER_HOST').trim() !== '';
  }

  private async isRootlessPodman(signal?: AbortSignal): Promise<boolean> {
    if (!this.isRemotePodman()) {
      return this.uid() !== 0;
    }
    if (this.remoteRootlessKnown) {
      return this.remoteRootless;
    }
    const probeController = new AbortController();
    const timer = setTimeout(() => probeController.abort(), 5_000);
    const onAbort = () => probeController.abort();
    signal?.addEventListener('abort', onAbort, { once: true });
    try {
      const out = await this.runPodmanOutput(
        ['info', '--format', '{{.Host.Security.Rootless}}'],
        probeController.signal,
      );
      const trimmed = out.trim().toLowerCase();
      if (trimmed === 'true' || trimmed === 'false') {
        this.remoteRootless = trimmed === 'true';
        this.remoteRootlessKnown = true;
        return this.remoteRootless;
      }
    } catch {
      // fall through
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener('abort', onAbort);
    }
    return this.uid() !== 0;
  }

  private buildCmdArgs(args: string[]): string[] {
    if (!this.isDocker() && !this.isPodmanRemoteBinary() && this.env('CONTAINER_HOST').trim() !== '') {
      if (args.length === 0 || args[0] !== '--remote') {
        return ['--remote', ...args];
      }
    }
    return args;
  }

  translateMountPath(localPath: string): string {
    if (!this.cfg.hostDataDir) {
      return localPath;
    }
    if (!this.cfg.dataDir) {
      throw new Error('DataDir is required when HostDataDir is set');
    }
    const cleanData = path.normalize(this.cfg.dataDir);
    const cleanLocal = path.normalize(localPath);
    const rel = path.relative(cleanData, cleanLocal);
    if (rel === '..' || rel.startsWith(`..${path.sep}`) || path.isAbsolute(rel)) {
      throw new Error(`path ${JSON.stringify(localPath)} escapes DataDir ${JSON.stringify(this.cfg.dataDir)}`);
    }
    if (rel === '' || rel === '.') {
      return this.cfg.hostDataDir;
    }
    return path.join(this.cfg.hostDataDir, rel);
  }

  private runPodmanOutput(args: string[], signal?: AbortSignal): Promise<string> {
    return this.invokeCommand(false, this.cfg.binary, this.buildCmdArgs(args), signal);
  }

  private invokeCommand(
    combineStderr: boolean,
    name: string,
    args: string[],
    signal?: AbortSignal,
  ): Promise<string> {
    if (this.hooks.execCmd) {
      return this.hooks.execCmd(combineStderr, name, args, signal);
    }
    return new Promise((resolve, reject) => {
      const child = spawn(name, args, {
        stdio: ['ignore', 'pipe', 'pipe'],
        signal,
      });
      const stdoutChunks: Buffer[] = [];
      const stderrChunks: Buffer[] = [];
      const combinedChunks: Buffer[] = [];

      child.stdout?.on('data', (chunk: Buffer) => {
        if (combineStderr) combinedChunks.push(chunk);
        else stdoutChunks.push(chunk);
      });
      child.stderr?.on('data', (chunk: Buffer) => {
        if (combineStderr) combinedChunks.push(chunk);
        else stderrChunks.push(chunk);
      });
      child.on('error', (err) => reject(err));
      child.on('close', (code) => {
        if (code === 0) {
          const out = Buffer.concat(combineStderr ? combinedChunks : stdoutChunks).toString('utf8');
          resolve(out);
        } else {
          const errOut = Buffer.concat(combineStderr ? combinedChunks : stderrChunks)
            .toString('utf8')
            .trim();
          reject(new Error(`exit status ${code}: ${errOut}`));
        }
      });
    });
  }

  private targetOs(): string {
    return this.hooks.platform ?? process.platform;
  }

  private uid(): number {
    if (this.hooks.getuid) return this.hooks.getuid();
    return typeof process.getuid === 'function' ? process.getuid() : 1000;
  }

  private gid(): number {
    if (this.hooks.getgid) return this.hooks.getgid();
    return typeof process.getgid === 'function' ? process.getgid() : 1000;
  }

  private env(key: string): string {
    if (this.hooks.getenv) return this.hooks.getenv(key);
    return process.env[key] ?? '';
  }

  private allocatePort(): Promise<number> {
    if (this.hooks.pickPort) return this.hooks.pickPort();
    return pickFreeLoopbackPort();
  }

  private chownPath(targetPath: string, uid: number, gid: number): void {
    if (this.hooks.chown) {
      this.hooks.chown(targetPath, uid, gid);
      return;
    }
    fs.chownSync(targetPath, uid, gid);
  }
}

export function containerNameForTenant(tenantId: string): string {
  return `dsh-cloud-${tenantId}`;
}

export function buildNoProxyValue(llmProxyBaseUrl: string): string {
  const entries = ['localhost', '127.0.0.1', 'host.containers.internal'];
  try {
    const u = new URL(llmProxyBaseUrl.trim());
    const host = u.hostname.trim();
    if (host && !entries.some((e) => e.toLowerCase() === host.toLowerCase())) {
      entries.push(host);
    }
  } catch {
    // ignore invalid URL
  }
  return entries.join(',');
}

function endpointFromLabels(labels: Record<string, string>): string {
  const ep = (labels['dsh.cloud.endpoint'] ?? '').trim();
  if (ep) return ep;
  const port = (labels['dsh.cloud.port'] ?? '').trim();
  if (port) return `http://127.0.0.1:${port}`;
  return '';
}

function parseDockerLabels(raw: string): Record<string, string> {
  const labels: Record<string, string> = {};
  for (const item of raw.split(',')) {
    const trimmed = item.trim();
    const eq = trimmed.indexOf('=');
    if (eq > 0) {
      labels[trimmed.slice(0, eq)] = trimmed.slice(eq + 1);
    }
  }
  return labels;
}
