import fs from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import path from 'node:path';

export class LogsUnsupportedError extends Error {
  constructor(message = 'runtime: logs are not supported by this driver') {
    super(message);
    this.name = 'LogsUnsupportedError';
  }
}

export interface NetworkPolicy {
  allowPublicInternet: boolean;
  blockEastWest: boolean;
  blockRfc1918: boolean;
  blockCloudMetadata: boolean;
  allowHostLlmProxyPort: number;
  outboundHttpProxy: string;
}

export function defaultNetworkPolicy(llmProxyPort: number, outboundProxy: string): NetworkPolicy {
  return {
    allowPublicInternet: true,
    blockEastWest: true,
    blockRfc1918: true,
    blockCloudMetadata: true,
    allowHostLlmProxyPort: llmProxyPort,
    outboundHttpProxy: outboundProxy,
  };
}

export interface StartSpec {
  tenantId: string;
  volumePath: string;
  publicBaseUrl: string;
  trustedAuthority: string;
  gatewaySecret: string;
  llmVirtualToken: string;
  llmProxyBaseUrl: string;
  llmPatchFile: string;
  network: NetworkPolicy;
  containerImage: string;
  cpuMilli: number;
  memoryBytes: number;
  nodeMaxOldSpaceMb: number;
  diskQuotaBytes: number;
}

export function computeNodeMaxOldSpaceMb(memoryBytes: number, percent: number): number {
  if (percent <= 0 || memoryBytes <= 0) {
    return 0;
  }
  const memMb = Math.floor(memoryBytes / (1024 * 1024));
  if (memMb <= 0) {
    return 0;
  }
  let mb = Math.floor((memMb * percent) / 100);
  const minFloorMb = 256;
  if (mb < minFloorMb) {
    mb = memMb >= minFloorMb ? minFloorMb : memMb;
  }
  if (mb > memMb) {
    mb = memMb;
  }
  return mb;
}

export interface InstanceHandle {
  runtimeId: string;
  endpoint: string;
  agent: http.Agent;
  dialRaw: (signal?: AbortSignal) => Promise<net.Socket>;
  close: () => void;
}

export interface ManagedInstance {
  tenantId: string;
  runtimeId: string;
  endpoint: string;
}

export interface RuntimeDriver {
  name(): string;
  ensureVolume(tenantId: string, quotaBytes: number): Promise<string>;
  start(spec: StartSpec, signal?: AbortSignal): Promise<InstanceHandle>;
  stop(tenantId: string, runtimeId: string, graceMs: number, signal?: AbortSignal): Promise<void>;
  listManaged(signal?: AbortSignal): Promise<ManagedInstance[]>;
  readLogs?: (tenantId: string, runtimeId: string, tail: number, signal?: AbortSignal) => Promise<string>;
  clearLogs?: (tenantId: string) => void;
}

export function pickFreeLoopbackPort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.unref();
    srv.on('error', reject);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      if (!addr || typeof addr === 'string') {
        srv.close(() => reject(new Error('unexpected listener address')));
        return;
      }
      const { port } = addr;
      srv.close((err) => {
        if (err) reject(err);
        else resolve(port);
      });
    });
  });
}

export function newTcpHandle(runtimeId: string, host: string, port: number): InstanceHandle {
  const addr = `${host}:${port}`;
  const agent = new http.Agent({
    keepAlive: true,
    maxSockets: 16,
    keepAliveMsecs: 30_000,
    timeout: 60_000,
  });

  const dialRaw = (signal?: AbortSignal): Promise<net.Socket> =>
    new Promise((resolve, reject) => {
      if (signal?.aborted) {
        reject(new Error('dial aborted'));
        return;
      }
      const socket = net.createConnection({ host, port });
      socket.setKeepAlive(true, 30_000);
      const timer = setTimeout(() => {
        socket.destroy(new Error(`dial tcp ${addr}: timeout`));
      }, 5_000);

      const onAbort = () => {
        clearTimeout(timer);
        socket.destroy(new Error('dial aborted'));
      };
      signal?.addEventListener('abort', onAbort, { once: true });

      socket.once('connect', () => {
        clearTimeout(timer);
        signal?.removeEventListener('abort', onAbort);
        resolve(socket);
      });
      socket.once('error', (err) => {
        clearTimeout(timer);
        signal?.removeEventListener('abort', onAbort);
        reject(err);
      });
    });

  return {
    runtimeId,
    endpoint: `http://${addr}`,
    agent,
    dialRaw,
    close: () => {
      agent.destroy();
    },
  };
}

export function resetCleanDir(dir: string): void {
  fs.rmSync(dir, { recursive: true, force: true });
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
}

export function writeFileNoFollow(filePath: string, data: Buffer | string, mode: number): void {
  try {
    fs.unlinkSync(filePath);
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code !== 'ENOENT') {
      throw err;
    }
  }
  const fd = fs.openSync(filePath, fs.constants.O_CREAT | fs.constants.O_EXCL | fs.constants.O_WRONLY, mode);
  try {
    fs.writeFileSync(fd, data);
  } catch (err) {
    try {
      fs.closeSync(fd);
    } catch {
      // ignore
    }
    try {
      fs.unlinkSync(filePath);
    } catch {
      // ignore
    }
    throw err;
  }
  fs.closeSync(fd);
}

/**
 * Creates each subdirectory segment under root while verifying that no intermediate
 * path component is a symlink escaping root.
 */
export function ensureContainedDirPath(root: string, ...segments: string[]): string {
  let cur = path.normalize(root);
  for (const seg of segments) {
    cur = path.join(cur, seg);
    let stat: fs.Stats | null = null;
    try {
      stat = fs.lstatSync(cur);
    } catch (err) {
      if ((err as NodeJS.ErrnoException).code !== 'ENOENT') {
        throw err;
      }
    }
    if (stat) {
      if (stat.isSymbolicLink()) {
        throw new Error(`refusing symlink path component ${cur}`);
      }
      if (!stat.isDirectory()) {
        throw new Error(`expected directory at ${cur}`);
      }
      continue;
    }
    fs.mkdirSync(cur, { mode: 0o700 });
  }
  return cur;
}
