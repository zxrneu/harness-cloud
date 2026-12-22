import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import type {
  InstanceHandle,
  ManagedInstance,
  NetworkPolicy,
  RuntimeDriver,
  StartSpec,
} from './driver.js';

export class FirecrackerPhase2PendingError extends Error {
  constructor(
    message = 'firecracker: VMM launch is scheduled for Phase 2 on Linux KVM hosts; use --driver podman for Phase 1',
  ) {
    super(message);
    this.name = 'FirecrackerPhase2PendingError';
  }
}

export interface FirecrackerConfig {
  dataDir: string;
  kernelImagePath?: string;
  rootfsImagePath?: string;
  jailerBinary?: string;
  vsockCidBase?: number;
  enableSnapshotState?: boolean;
}

export class FirecrackerDriver implements RuntimeDriver {
  private readonly cfg: Required<FirecrackerConfig>;

  constructor(cfg: FirecrackerConfig) {
    this.cfg = {
      dataDir: cfg.dataDir,
      kernelImagePath: cfg.kernelImagePath ?? '',
      rootfsImagePath: cfg.rootfsImagePath ?? '',
      jailerBinary: cfg.jailerBinary ?? '',
      vsockCidBase: cfg.vsockCidBase && cfg.vsockCidBase > 0 ? cfg.vsockCidBase : 1000,
      enableSnapshotState: Boolean(cfg.enableSnapshotState),
    };
  }

  name(): string {
    return 'firecracker';
  }

  async ensureVolume(tenantId: string, _quotaBytes: number): Promise<string> {
    const volDir = path.join(this.cfg.dataDir, 'tenants', tenantId);
    fs.mkdirSync(volDir, { recursive: true, mode: 0o700 });
    return path.join(volDir, 'home.ext4');
  }

  async start(spec: StartSpec): Promise<InstanceHandle> {
    if (process.platform !== 'linux') {
      throw new FirecrackerPhase2PendingError(
        `firecracker: requires linux/kvm (current OS: ${process.platform}): VMM launch is scheduled for Phase 2 on Linux KVM hosts; use --driver podman for Phase 1`,
      );
    }
    try {
      fs.statSync('/dev/kvm');
    } catch (err) {
      throw new FirecrackerPhase2PendingError(
        `firecracker: /dev/kvm unavailable (${(err as Error).message}): VMM launch is scheduled for Phase 2 on Linux KVM hosts; use --driver podman for Phase 1`,
      );
    }
    if (!this.cfg.kernelImagePath || !this.cfg.rootfsImagePath) {
      throw new FirecrackerPhase2PendingError(
        `firecracker: kernel and rootfs paths are required for tenant ${spec.tenantId}: VMM launch is scheduled for Phase 2 on Linux KVM hosts; use --driver podman for Phase 1`,
      );
    }
    throw new FirecrackerPhase2PendingError();
  }

  async stop(_tenantId: string, _runtimeId: string, _graceMs: number): Promise<void> {
    // Phase 1 no-op stub
  }

  async listManaged(): Promise<ManagedInstance[]> {
    return [];
  }
}

/**
 * Connects to a Firecracker host-side vsock Unix socket and performs the
 * hybrid-vsock "CONNECT <guestPort>\n" -> "OK <localPort>\n" handshake without
 * losing any guest payload bytes arriving immediately after '\n'.
 */
export function dialFirecrackerVsock(
  udsPath: string,
  guestPort: number,
  signal?: AbortSignal,
): Promise<net.Socket> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(new Error(`firecracker vsock dial ${udsPath}: aborted`));
      return;
    }

    const socket = net.createConnection({ path: udsPath });
    let settled = false;
    let buf = Buffer.alloc(0);

    const cleanup = () => {
      signal?.removeEventListener('abort', onAbort);
      socket.removeListener('data', onData);
      socket.removeListener('error', onError);
      socket.removeListener('close', onClose);
    };

    const fail = (err: Error) => {
      if (settled) return;
      settled = true;
      cleanup();
      socket.destroy();
      reject(err);
    };

    const onAbort = () => fail(new Error(`firecracker vsock dial ${udsPath}: aborted`));
    signal?.addEventListener('abort', onAbort, { once: true });

    const onError = (err: Error) => fail(new Error(`firecracker vsock dial ${udsPath}: ${err.message}`));
    const onClose = () => fail(new Error('firecracker vsock handshake closed prematurely'));

    const onData = (chunk: Buffer) => {
      buf = Buffer.concat([buf, chunk]);
      const nlIdx = buf.indexOf(0x0a); // '\n'
      if (nlIdx < 0) {
        if (buf.length >= 64) {
          fail(new Error(`firecracker vsock handshake rejected: ${JSON.stringify(buf.toString('utf8').trim())}`));
        }
        return;
      }
      const line = buf.subarray(0, nlIdx + 1).toString('utf8');
      const remainder = buf.subarray(nlIdx + 1);
      if (!line.startsWith('OK ') || !line.endsWith('\n')) {
        fail(new Error(`firecracker vsock handshake rejected: ${JSON.stringify(line.trim())}`));
        return;
      }
      settled = true;
      cleanup();
      socket.pause();
      if (remainder.length > 0) {
        socket.unshift(remainder);
      }
      resolve(socket);
    };

    socket.on('error', onError);
    socket.on('close', onClose);
    socket.on('data', onData);
    socket.once('connect', () => {
      socket.write(`CONNECT ${guestPort}\n`);
    });
  });
}

export function buildTapIsolationRules(
  tapIface: string,
  hostGatewayIp: string,
  policy: NetworkPolicy,
): string[] {
  const qIface = JSON.stringify(tapIface);
  const rules: string[] = [`iifname ${qIface} ct state established,related accept`];
  if (policy.allowHostLlmProxyPort > 0 && hostGatewayIp !== '') {
    rules.push(`iifname ${qIface} ip daddr ${hostGatewayIp} tcp dport ${policy.allowHostLlmProxyPort} accept`);
  }
  if (policy.blockCloudMetadata) {
    rules.push(`iifname ${qIface} ip daddr 169.254.169.254 drop`);
  }
  if (policy.blockRfc1918 || policy.blockEastWest) {
    rules.push(
      `iifname ${qIface} ip daddr 10.0.0.0/8 drop`,
      `iifname ${qIface} ip daddr 172.16.0.0/12 drop`,
      `iifname ${qIface} ip daddr 192.168.0.0/16 drop`,
      `iifname ${qIface} ip daddr 127.0.0.0/8 drop`,
    );
  }
  if (policy.allowPublicInternet) {
    rules.push(`iifname ${qIface} accept`);
  } else {
    rules.push(`iifname ${qIface} drop`);
  }
  return rules;
}
