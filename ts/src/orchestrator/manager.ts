import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { validateTenantId } from '../auth/auth.js';
import {
  DEFAULT_LLM_PROXY_CONTAINER_HOST,
  publicAuthority,
  type Config,
} from '../config/config.js';
import type { LlmProxy } from '../llmproxy/proxy.js';
import {
  LogsUnsupportedError,
  computeNodeMaxOldSpaceMb,
  defaultNetworkPolicy,
  writeFileNoFollow,
  type InstanceHandle,
  type RuntimeDriver,
} from '../runtime/driver.js';
import {
  STATE_RUNNING,
  STATE_STARTING,
  STATE_STOPPED,
  STATE_STOPPING,
  StoreNotFoundError,
  TenantAlreadyExistsError as StoreTenantAlreadyExistsError,
  type InstanceState,
  type Store,
  type TenantInstanceRecord,
} from '../store/sqlite.js';
import { renderManagedLlmPatch } from './llm-patch.js';

export const GATEWAY_SECRET_HEADER = 'x-dsh-cloud-gateway-secret';
export const GUEST_STATUS_PATH = '/_dsh_cloud/status';

export class ActiveTasksBlockStopError extends Error {
  constructor(message = 'tenant instance has active tasks; pass force=1 to interrupt') {
    super(message);
    this.name = 'ActiveTasksBlockStopError';
  }
}

export class TenantDeletedError extends Error {
  constructor(message = 'tenant was deleted') {
    super(message);
    this.name = 'TenantDeletedError';
  }
}

export class TenantAlreadyExistsError extends Error {
  constructor(message = 'tenant already exists') {
    super(message);
    this.name = 'TenantAlreadyExistsError';
  }
}

export class TenantMaintenanceBusyError extends Error {
  constructor(message = 'tenant maintenance operation already in progress') {
    super(message);
    this.name = 'TenantMaintenanceBusyError';
  }
}

export interface Logger {
  debug(msg: string, fields?: Record<string, unknown>): void;
  info(msg: string, fields?: Record<string, unknown>): void;
  warn(msg: string, fields?: Record<string, unknown>): void;
  error(msg: string, fields?: Record<string, unknown>): void;
}

export function createStderrLogger(): Logger {
  const emit = (level: string, msg: string, fields?: Record<string, unknown>) => {
    const ts = new Date().toISOString();
    let line = `time=${ts} level=${level} msg=${JSON.stringify(msg)}`;
    if (fields) {
      for (const [k, v] of Object.entries(fields)) {
        if (v !== undefined) {
          const val = v instanceof Error ? v.message : v;
          line += ` ${k}=${typeof val === 'string' ? JSON.stringify(val) : String(val)}`;
        }
      }
    }
    process.stderr.write(`${line}\n`);
  };
  return {
    debug: () => {
      // suppressed at default INFO level
    },
    info: (msg, fields) => emit('INFO', msg, fields),
    warn: (msg, fields) => emit('WARN', msg, fields),
    error: (msg, fields) => emit('ERROR', msg, fields),
  };
}

export interface GuestActivity {
  runningAgents: number;
  queuedAgents: number;
  activeJobs: number;
  runningTerminals: number;
}

export interface GuestStatus {
  ready: boolean;
  activeTasks: boolean;
  nextScheduledAt?: string | null;
  activity: GuestActivity;
}

export interface ActiveInstance {
  tenantId: string;
  gatewaySecret: string;
  handle: InstanceHandle;
  startedAt: Date;
  lastTrafficAt: Date;
  lastPersistedAt: Date;
  minAwakeUntil: Date | null;
}

export interface TenantStatus {
  tenantId: string;
  state: InstanceState;
  driver: string;
  nodeId: string;
  lastTrafficAt: string;
  nextScheduledAt?: string;
  llmTokenQuota: number;
  llmTokensUsed: number;
  activeTasks: boolean;
  lastError?: string;
}

export interface RefreshSummary {
  totalRunning: number;
  restarted: string[];
  skippedActive: string[];
  failed: string[];
}

export interface AdminInstanceView {
  tenantId: string;
  state: InstanceState;
  driver: string;
  nodeId: string;
  runtimeId?: string;
  endpoint?: string;
  volumePath: string;
  diskQuotaBytes: number;
  llmTokenQuota: number;
  llmTokensUsed: number;
  startedAt?: string;
  lastTrafficAt: string;
  minAwakeUntil?: string;
  nextScheduledAt?: string;
  createdAt: string;
  updatedAt: string;
  activeTasks: boolean;
  activity?: GuestActivity;
  probeOk?: boolean;
  quiesced?: boolean;
  lastError?: string;
}

export interface DiskUsageView {
  tenantId: string;
  volumePath: string;
  usedBytes: number;
  fileCount: number;
  quotaBytes: number;
  exists: boolean;
  computedAt: string;
}

export interface InstanceLogsView {
  tenantId: string;
  driver: string;
  state: InstanceState;
  supported: boolean;
  tail: number;
  logs: string;
  message?: string;
}

interface Deferred<T = void> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
}

function createDeferred<T = void>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

interface BootFlight {
  done: Promise<void>;
  inst: ActiveInstance | null;
  err: Error | null;
}

interface QuiesceEntry {
  done: Promise<void>;
  release: () => void;
  deleted: boolean;
}

function raceWithSignal<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) return promise;
  if (signal.aborted) {
    return Promise.reject(signal.reason ?? new Error('aborted'));
  }
  return new Promise<T>((resolve, reject) => {
    const onAbort = () => reject(signal.reason ?? new Error('aborted'));
    signal.addEventListener('abort', onAbort, { once: true });
    promise.then(
      (v) => {
        signal.removeEventListener('abort', onAbort);
        resolve(v);
      },
      (e) => {
        signal.removeEventListener('abort', onAbort);
        reject(e);
      },
    );
  });
}

function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  if (signal?.aborted) {
    return Promise.reject(signal.reason ?? new Error('aborted'));
  }
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal?.reason ?? new Error('aborted'));
    };
    signal?.addEventListener('abort', onAbort, { once: true });
  });
}

export function probeGuest(
  handle: InstanceHandle,
  secret: string,
  timeoutMs = 3_000,
  signal?: AbortSignal,
): Promise<GuestStatus> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(new Error('probe aborted'));
      return;
    }
    const base = handle.endpoint.replace(/\/+$/, '');
    let target: URL;
    try {
      target = new URL(`${base}${GUEST_STATUS_PATH}`);
    } catch (err) {
      reject(err);
      return;
    }

    let settled = false;
    const finish = (err: Error | null, status?: GuestStatus) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      signal?.removeEventListener('abort', onAbort);
      if (err) reject(err);
      else resolve(status!);
    };

    const req = http.request(
      {
        hostname: target.hostname,
        port: target.port || 80,
        path: `${target.pathname}${target.search}`,
        method: 'GET',
        agent: handle.agent,
        headers: {
          [GATEWAY_SECRET_HEADER]: secret,
        },
      },
      (res) => {
        if ((res.statusCode ?? 0) !== 200) {
          res.resume();
          finish(new Error(`status probe returned HTTP ${res.statusCode ?? 0}`));
          return;
        }
        const chunks: Buffer[] = [];
        let total = 0;
        const maxBytes = 64 * 1024;
        res.on('data', (chunk: Buffer) => {
          total += chunk.length;
          if (total <= maxBytes) {
            chunks.push(chunk);
          }
        });
        res.on('end', () => {
          try {
            const parsed = JSON.parse(Buffer.concat(chunks).toString('utf8')) as Partial<GuestStatus>;
            finish(null, {
              ready: Boolean(parsed.ready),
              activeTasks: Boolean(parsed.activeTasks),
              nextScheduledAt: parsed.nextScheduledAt ?? null,
              activity: {
                runningAgents: parsed.activity?.runningAgents ?? 0,
                queuedAgents: parsed.activity?.queuedAgents ?? 0,
                activeJobs: parsed.activity?.activeJobs ?? 0,
                runningTerminals: parsed.activity?.runningTerminals ?? 0,
              },
            });
          } catch (err) {
            finish(err as Error);
          }
        });
        res.on('error', (err) => finish(err));
      },
    );

    const timer = setTimeout(() => {
      req.destroy(new Error('status probe timeout'));
      finish(new Error('status probe timeout'));
    }, timeoutMs);

    const onAbort = () => {
      req.destroy(new Error('probe aborted'));
      finish(new Error('probe aborted'));
    };
    signal?.addEventListener('abort', onAbort, { once: true });

    req.on('error', (err) => finish(err));
    req.end();
  });
}

export class OrchestratorManager {
  private cfg: Config;
  private readonly store: Store;
  private readonly driver: RuntimeDriver | null;
  private readonly llmProxy: LlmProxy | null;
  private readonly logger: Logger;

  private readonly shutdownController = new AbortController();
  private shuttingDown = false;

  private readonly active = new Map<string, ActiveInstance>();
  private readonly booting = new Map<string, BootFlight>();
  private readonly stopping = new Map<string, Promise<void>>();
  private readonly quiesced = new Map<string, QuiesceEntry>();
  private readonly lastError = new Map<string, string>();

  private reaperTimer: ReturnType<typeof setInterval> | null = null;
  private scheduleTimer: ReturnType<typeof setInterval> | null = null;
  private loopsRunning = false;

  constructor(
    cfg: Config,
    store: Store,
    driver: RuntimeDriver | null,
    llmProxy: LlmProxy | null,
    logger: Logger = createStderrLogger(),
  ) {
    this.cfg = { ...cfg };
    this.store = store;
    this.driver = driver;
    this.llmProxy = llmProxy;
    this.logger = logger;
  }

  configSnapshot(): Config {
    return { ...this.cfg };
  }

  driverName(): string {
    return this.driver ? this.driver.name() : this.cfg.driver;
  }

  runningCount(): number {
    return this.active.size;
  }

  updateConfig(next: Config): void {
    const prev = this.cfg;
    this.cfg = { ...next };
    if (this.loopsRunning) {
      if (prev.idleCheckIntervalMs !== next.idleCheckIntervalMs) {
        this.resetReaperTimer();
      }
      if (prev.scheduleWakeLeadMs !== next.scheduleWakeLeadMs) {
        this.resetScheduleTimer();
      }
    }
  }

  async reconcileOnStartup(signal?: AbortSignal): Promise<void> {
    if (this.driver) {
      try {
        const managed = await this.driver.listManaged(signal);
        for (const item of managed) {
          this.logger.info('reconcile: stopping orphaned managed instance', {
            tenant: item.tenantId,
            runtimeId: item.runtimeId,
          });
          try {
            await this.driver.stop(item.tenantId, item.runtimeId, this.cfg.stopGracePeriodMs, signal);
          } catch (stopErr) {
            this.logger.warn('reconcile: stop orphaned instance failed', {
              tenant: item.tenantId,
              error: stopErr,
            });
          }
        }
      } catch (err) {
        this.logger.warn('reconcile: list managed instances failed; continuing with DB reset', {
          error: err,
        });
      }
    }
    this.store.resetTransientStates();
  }

  startBackgroundLoops(): void {
    if (this.loopsRunning) return;
    this.loopsRunning = true;
    this.resetReaperTimer();
    this.resetScheduleTimer();
  }

  stopBackgroundLoops(): void {
    this.loopsRunning = false;
    if (this.reaperTimer) {
      clearInterval(this.reaperTimer);
      this.reaperTimer = null;
    }
    if (this.scheduleTimer) {
      clearInterval(this.scheduleTimer);
      this.scheduleTimer = null;
    }
  }

  private resetReaperTimer(): void {
    if (this.reaperTimer) {
      clearInterval(this.reaperTimer);
    }
    const interval = this.cfg.idleCheckIntervalMs > 0 ? this.cfg.idleCheckIntervalMs : 15_000;
    this.reaperTimer = setInterval(() => {
      void this.reapIdleOnce();
    }, interval);
    this.reaperTimer.unref();
  }

  private resetScheduleTimer(): void {
    if (this.scheduleTimer) {
      clearInterval(this.scheduleTimer);
    }
    const interval = Math.max(2_000, Math.floor(this.cfg.scheduleWakeLeadMs / 2));
    this.scheduleTimer = setInterval(() => {
      this.wakeDueSchedulesOnce();
    }, interval);
    this.scheduleTimer.unref();
  }

  getRunning(tenantId: string): ActiveInstance | undefined {
    return this.active.get(tenantId);
  }

  touchTraffic(tenantId: string): void {
    const inst = this.active.get(tenantId);
    if (!inst) return;
    const now = new Date();
    inst.lastTrafficAt = now;
    if (now.getTime() - inst.lastPersistedAt.getTime() >= 10_000) {
      inst.lastPersistedAt = now;
      try {
        this.store.touchTraffic(tenantId, now);
      } catch {
        // ignore transient DB errors
      }
    }
  }

  ensureRunning(tenantId: string, signal?: AbortSignal): Promise<ActiveInstance> {
    return this.ensureRunningWithAwakeWindow(tenantId, 0, signal);
  }

  async ensureRunningWithAwakeWindow(
    tenantId: string,
    minAwakeMs: number,
    signal?: AbortSignal,
  ): Promise<ActiveInstance> {
    validateTenantId(tenantId);

    for (;;) {
      if (this.shuttingDown) {
        throw new Error('orchestrator is shutting down');
      }
      const qEntry = this.quiesced.get(tenantId);
      if (qEntry) {
        await raceWithSignal(qEntry.done, signal);
        if (qEntry.deleted) {
          throw new TenantDeletedError();
        }
        continue;
      }
      const stopPromise = this.stopping.get(tenantId);
      if (stopPromise) {
        await raceWithSignal(stopPromise, signal);
        continue;
      }
      break;
    }

    const existing = this.active.get(tenantId);
    if (existing) {
      const now = new Date();
      existing.lastTrafficAt = now;
      if (minAwakeMs > 0) {
        const until = new Date(now.getTime() + minAwakeMs);
        if (!existing.minAwakeUntil || until.getTime() > existing.minAwakeUntil.getTime()) {
          existing.minAwakeUntil = until;
        }
      }
      return existing;
    }

    const inFlight = this.booting.get(tenantId);
    if (inFlight) {
      await raceWithSignal(inFlight.done, signal);
      if (inFlight.err) throw inFlight.err;
      if (!inFlight.inst) throw new Error('boot flight completed without instance');
      return inFlight.inst;
    }

    this.lastError.delete(tenantId);
    const flightDeferred = createDeferred<void>();
    const flight: BootFlight = {
      done: flightDeferred.promise,
      inst: null,
      err: null,
    };
    this.booting.set(tenantId, flight);

    const bootController = new AbortController();
    const onShutdown = () => bootController.abort(new Error('orchestrator is shutting down'));
    this.shutdownController.signal.addEventListener('abort', onShutdown, { once: true });
    const bootTimer = setTimeout(
      () => bootController.abort(new Error('context deadline exceeded')),
      this.cfg.bootTimeoutMs,
    );

    const bootPromise = this.bootInstance(tenantId, minAwakeMs, bootController.signal)
      .then((inst) => {
        this.booting.delete(tenantId);
        this.active.set(tenantId, inst);
        this.lastError.delete(tenantId);
        flight.inst = inst;
        flightDeferred.resolve();
      })
      .catch((err) => {
        const error = err instanceof Error ? err : new Error(String(err));
        this.booting.delete(tenantId);
        this.lastError.set(tenantId, error.message);
        flight.err = error;
        flightDeferred.resolve();
      })
      .finally(() => {
        clearTimeout(bootTimer);
        this.shutdownController.signal.removeEventListener('abort', onShutdown);
      });

    // Wait for either the caller's signal or the shared singleflight boot to finish.
    await raceWithSignal(bootPromise, signal);
    if (flight.err) throw flight.err;
    if (!flight.inst) throw new Error('boot completed without instance');
    return flight.inst;
  }

  private async bootInstance(
    tenantId: string,
    minAwakeMs: number,
    signal: AbortSignal,
  ): Promise<ActiveInstance> {
    if (!this.driver) {
      throw new Error('runtime driver is not configured');
    }
    const cfg = this.configSnapshot();
    const volumePath = await this.driver.ensureVolume(tenantId, cfg.defaultDiskQuotaBytes);
    this.store.ensureTenant({
      tenantId,
      nodeId: cfg.nodeId,
      driver: this.driver.name(),
      volumePath,
      diskQuotaBytes: cfg.defaultDiskQuotaBytes,
      llmTokenQuota: cfg.defaultLlmTokenQuota,
    });

    const now = new Date();
    try {
      this.store.updateInstanceState(tenantId, STATE_STARTING, '', '', now);
    } catch {
      // ignore
    }

    let bootSucceeded = false;
    let issuedToken = false;

    try {
      const gatewaySecret = crypto.randomBytes(32).toString('base64url');
      const virtualToken = this.llmProxy ? this.llmProxy.issueVirtualToken(tenantId, 0) : '';
      issuedToken = this.llmProxy !== null;

      const llmPort = extractPort(cfg.llmProxyListenAddr);
      const llmProxyHost = this.resolveLlmProxyHostWith(cfg);
      const llmProxyUrl = `http://${llmProxyHost}:${llmPort}/internal/llm`;

      removeContainedSubdir(path.join(cfg.dataDir, 'runtime-secrets'), tenantId);
      const patchDir = path.join(cfg.dataDir, 'runtime-secrets', tenantId);
      const patchPath = path.join(patchDir, 'cloud-llm.patch.yml');
      let llmPatchFile = '';

      try {
        const providers = this.store.listLlmProviders();
        const rendered = renderManagedLlmPatch(providers, llmProxyUrl);
        if (rendered) {
          fs.mkdirSync(patchDir, { recursive: true, mode: 0o700 });
          writeFileNoFollow(patchPath, rendered, 0o600);
          llmPatchFile = patchPath;
        }
      } catch (pErr) {
        this.logger.warn('orchestrator: list managed LLM providers failed', {
          tenant: tenantId,
          error: pErr,
        });
      }

      const handle = await this.driver.start(
        {
          tenantId,
          volumePath,
          publicBaseUrl: `${cfg.publicBaseUrl}/u/${tenantId}/`,
          trustedAuthority: publicAuthority(cfg),
          gatewaySecret,
          llmVirtualToken: virtualToken,
          llmProxyBaseUrl: llmProxyUrl,
          llmPatchFile,
          network: defaultNetworkPolicy(llmPort, cfg.outboundHttpProxy),
          containerImage: cfg.containerImage,
          cpuMilli: cfg.defaultCpuMilli,
          memoryBytes: cfg.defaultMemoryBytes,
          nodeMaxOldSpaceMb: computeNodeMaxOldSpaceMb(cfg.defaultMemoryBytes, cfg.nodeMaxOldSpacePercent),
          diskQuotaBytes: cfg.defaultDiskQuotaBytes,
        },
        signal,
      );

      try {
        await this.waitForGuestReady(handle, gatewaySecret, signal);
      } catch (err) {
        const stopController = new AbortController();
        const stopTimer = setTimeout(() => stopController.abort(), 5_000);
        try {
          await this.driver.stop(tenantId, handle.runtimeId, 2_000, stopController.signal);
        } catch {
          // ignore cleanup failure
        } finally {
          clearTimeout(stopTimer);
        }
        handle.close();
        throw new Error(`orchestrator: tenant ${tenantId} failed readiness probe: ${(err as Error).message}`);
      }

      bootSucceeded = true;
      const readyAt = new Date();
      const inst: ActiveInstance = {
        tenantId,
        gatewaySecret,
        handle,
        startedAt: readyAt,
        lastTrafficAt: readyAt,
        lastPersistedAt: readyAt,
        minAwakeUntil: minAwakeMs > 0 ? new Date(readyAt.getTime() + minAwakeMs) : null,
      };
      try {
        this.store.updateInstanceState(tenantId, STATE_RUNNING, handle.runtimeId, handle.endpoint, readyAt);
      } catch {
        // ignore
      }
      this.logger.info('tenant instance ready', {
        tenant: tenantId,
        driver: this.driver.name(),
        endpoint: handle.endpoint,
      });
      return inst;
    } finally {
      if (!bootSucceeded) {
        if (issuedToken && this.llmProxy) {
          this.llmProxy.revokeTenant(tenantId);
        }
        try {
          this.store.updateInstanceState(tenantId, STATE_STOPPED, '', '', now);
        } catch {
          // ignore
        }
      }
    }
  }

  private async waitForGuestReady(
    handle: InstanceHandle,
    secret: string,
    signal: AbortSignal,
  ): Promise<void> {
    let lastErr: Error | null = null;
    for (;;) {
      try {
        const status = await probeGuest(handle, secret, 2_000, signal);
        if (status.ready) {
          return;
        }
      } catch (err) {
        lastErr = err as Error;
      }

      if (signal.aborted) {
        const reason = signal.reason instanceof Error ? signal.reason.message : String(signal.reason ?? 'aborted');
        if (lastErr) {
          throw new Error(`${reason} (last probe error: ${lastErr.message})`);
        }
        throw new Error(reason);
      }

      try {
        await sleep(250, signal);
      } catch {
        const reason = signal.reason instanceof Error ? signal.reason.message : 'aborted';
        if (lastErr) {
          throw new Error(`${reason} (last probe error: ${lastErr.message})`);
        }
        throw new Error(reason);
      }
    }
  }

  stopInstance(tenantId: string, force: boolean, signal?: AbortSignal): Promise<void> {
    return this.stopInstanceInternal(tenantId, force, 0, signal);
  }

  private async stopInstanceInternal(
    tenantId: string,
    force: boolean,
    requireIdleMs: number,
    signal?: AbortSignal,
  ): Promise<void> {
    let inst: ActiveInstance | undefined;
    for (;;) {
      const stopPromise = this.stopping.get(tenantId);
      if (stopPromise) {
        await raceWithSignal(stopPromise, signal);
        return;
      }
      const flight = this.booting.get(tenantId);
      if (flight) {
        await raceWithSignal(flight.done, signal);
        continue;
      }
      inst = this.active.get(tenantId);
      if (!inst) {
        return;
      }
      break;
    }

    let nextScheduled: Date | null = null;
    let probeOk = false;
    try {
      const status = await probeGuest(inst.handle, inst.gatewaySecret, 3_000, signal);
      probeOk = true;
      if (status.activeTasks && !force) {
        throw new ActiveTasksBlockStopError();
      }
      if (status.nextScheduledAt) {
        const parsed = new Date(status.nextScheduledAt);
        if (!Number.isNaN(parsed.getTime())) {
          nextScheduled = parsed;
        }
      }
    } catch (err) {
      if (err instanceof ActiveTasksBlockStopError) {
        throw err;
      }
      probeOk = false;
    }

    // Re-check live state after async probe.
    const current = this.active.get(tenantId);
    if (!current || current !== inst) {
      return;
    }
    if (requireIdleMs > 0 && Date.now() - inst.lastTrafficAt.getTime() < requireIdleMs) {
      return;
    }

    const lastTrafficAt = inst.lastTrafficAt;
    this.active.delete(tenantId);
    const stopDeferred = createDeferred<void>();
    this.stopping.set(tenantId, stopDeferred.promise);

    try {
      if (probeOk) {
        this.store.updateInstance({
          tenantId,
          state: STATE_STOPPING,
          runtimeId: inst.handle.runtimeId,
          endpoint: inst.handle.endpoint,
          lastTrafficAt,
          nextScheduledAt: nextScheduled,
        });
      } else {
        this.store.updateInstanceState(
          tenantId,
          STATE_STOPPING,
          inst.handle.runtimeId,
          inst.handle.endpoint,
          lastTrafficAt,
        );
      }

      if (this.llmProxy) {
        this.llmProxy.revokeTenant(tenantId);
      }

      const graceMs = this.cfg.stopGracePeriodMs;
      const stopTimeoutMs = Math.max(15_000, graceMs + 10_000);
      const stopController = new AbortController();
      const timer = setTimeout(() => stopController.abort(), stopTimeoutMs);
      let stopErr: Error | null = null;
      try {
        if (this.driver) {
          await this.driver.stop(tenantId, inst.handle.runtimeId, graceMs, stopController.signal);
        }
      } catch (err) {
        stopErr = err as Error;
      } finally {
        clearTimeout(timer);
      }
      inst.handle.close();

      if (probeOk) {
        this.store.updateInstance({
          tenantId,
          state: STATE_STOPPED,
          lastTrafficAt,
          nextScheduledAt: nextScheduled,
        });
      } else {
        this.store.updateInstanceState(tenantId, STATE_STOPPED, '', '', lastTrafficAt);
      }
      this.logger.info('tenant instance stopped', {
        tenant: tenantId,
        nextScheduledAt: nextScheduled?.toISOString(),
      });
      if (stopErr) {
        throw stopErr;
      }
    } finally {
      this.stopping.delete(tenantId);
      stopDeferred.resolve();
    }
  }

  async evictIfUnhealthy(tenantId: string, inst: ActiveInstance | null | undefined): Promise<void> {
    if (!inst) return;
    if (this.active.get(tenantId) !== inst) return;

    let probeErr: Error | null = null;
    try {
      const status = await probeGuest(inst.handle, inst.gatewaySecret, 1_500);
      if (status.ready) {
        return;
      }
    } catch (err) {
      probeErr = err as Error;
    }

    if (this.active.get(tenantId) !== inst) return;

    const lastTrafficAt = inst.lastTrafficAt;
    this.active.delete(tenantId);
    const stopDeferred = createDeferred<void>();
    this.stopping.set(tenantId, stopDeferred.promise);

    try {
      if (this.llmProxy) {
        this.llmProxy.revokeTenant(tenantId);
      }
      const stopController = new AbortController();
      const timer = setTimeout(() => stopController.abort(), 10_000);
      try {
        if (this.driver) {
          await this.driver.stop(tenantId, inst.handle.runtimeId, 2_000, stopController.signal);
        }
      } catch {
        // ignore
      } finally {
        clearTimeout(timer);
      }
      inst.handle.close();
      try {
        this.store.updateInstanceState(tenantId, STATE_STOPPED, '', '', lastTrafficAt);
      } catch {
        // ignore
      }
      this.logger.warn('evicted unreachable tenant instance', {
        tenant: tenantId,
        runtimeId: inst.handle.runtimeId,
        probeError: probeErr?.message,
      });
    } finally {
      this.stopping.delete(tenantId);
      stopDeferred.resolve();
    }
  }

  async withQuiescedTenant<T>(
    tenantId: string,
    force: boolean,
    fn: (volumePath: string) => Promise<T> | T,
    signal?: AbortSignal,
  ): Promise<T> {
    validateTenantId(tenantId);
    if (this.quiesced.has(tenantId)) {
      throw new TenantMaintenanceBusyError();
    }

    const qDeferred = createDeferred<void>();
    const qEntry: QuiesceEntry = {
      done: qDeferred.promise,
      release: () => qDeferred.resolve(),
      deleted: false,
    };
    this.quiesced.set(tenantId, qEntry);

    try {
      const cfg = this.configSnapshot();
      const volumePath = this.driver
        ? await this.driver.ensureVolume(tenantId, cfg.defaultDiskQuotaBytes)
        : path.join(cfg.dataDir, 'tenants', tenantId, 'home');
      this.store.ensureTenant({
        tenantId,
        nodeId: cfg.nodeId,
        driver: this.driverName(),
        volumePath,
        diskQuotaBytes: cfg.defaultDiskQuotaBytes,
        llmTokenQuota: cfg.defaultLlmTokenQuota,
      });

      await this.stopInstance(tenantId, force, signal);
      return await fn(volumePath);
    } finally {
      this.quiesced.delete(tenantId);
      qEntry.release();
    }
  }

  async status(tenantId: string, signal?: AbortSignal): Promise<TenantStatus> {
    validateTenantId(tenantId);
    const isQuiesced = this.quiesced.has(tenantId);

    const tenant = isQuiesced
      ? this.store.getTenant(tenantId)
      : await (async () => {
          const cfg = this.configSnapshot();
          const vol = this.driver
            ? await this.driver.ensureVolume(tenantId, cfg.defaultDiskQuotaBytes)
            : path.join(cfg.dataDir, 'tenants', tenantId, 'home');
          return this.store.ensureTenant({
            tenantId,
            nodeId: cfg.nodeId,
            driver: this.driverName(),
            volumePath: vol,
            diskQuotaBytes: cfg.defaultDiskQuotaBytes,
            llmTokenQuota: cfg.defaultLlmTokenQuota,
          });
        })();

    const instRec = this.store.getInstance(tenantId);
    const out: TenantStatus = {
      tenantId: tenant.tenantId,
      state: instRec.state,
      driver: tenant.driver,
      nodeId: tenant.nodeId,
      lastTrafficAt: instRec.lastTrafficAt.toISOString(),
      nextScheduledAt: instRec.nextScheduledAt ? instRec.nextScheduledAt.toISOString() : undefined,
      llmTokenQuota: tenant.llmTokenQuota,
      llmTokensUsed: tenant.llmTokensUsed,
      activeTasks: false,
      lastError: this.lastError.get(tenantId) || undefined,
    };

    const live = this.active.get(tenantId);
    if (this.stopping.has(tenantId)) {
      out.state = STATE_STOPPING;
    } else if (this.booting.has(tenantId)) {
      out.state = STATE_STARTING;
    } else if (live) {
      out.state = STATE_RUNNING;
      out.lastTrafficAt = live.lastTrafficAt.toISOString();
      try {
        const gs = await probeGuest(live.handle, live.gatewaySecret, 2_000, signal);
        out.activeTasks = gs.activeTasks;
        if (gs.nextScheduledAt) {
          const parsed = new Date(gs.nextScheduledAt);
          if (!Number.isNaN(parsed.getTime())) {
            out.nextScheduledAt = parsed.toISOString();
          }
        }
      } catch {
        // leave default activeTasks=false
      }
    }

    return out;
  }

  async refreshRunningInstances(force: boolean, signal?: AbortSignal): Promise<RefreshSummary> {
    const ids = [...this.active.keys()];
    const summary: RefreshSummary = {
      totalRunning: ids.length,
      restarted: [],
      skippedActive: [],
      failed: [],
    };
    for (const id of ids) {
      try {
        await this.stopInstance(id, force, signal);
      } catch (err) {
        if (err instanceof ActiveTasksBlockStopError) {
          summary.skippedActive.push(id);
        } else {
          summary.failed.push(`${id}: ${(err as Error).message}`);
        }
        continue;
      }
      try {
        await this.ensureRunning(id, signal);
        summary.restarted.push(id);
      } catch (err) {
        summary.failed.push(`${id}: ${(err as Error).message}`);
      }
    }
    return summary;
  }

  async shutdown(signal?: AbortSignal): Promise<void> {
    this.shuttingDown = true;
    this.stopBackgroundLoops();
    const seen = new Set<string>([...this.active.keys(), ...this.booting.keys()]);
    this.shutdownController.abort(new Error('orchestrator is shutting down'));

    await Promise.all(
      [...seen].map(async (id) => {
        try {
          await this.stopInstance(id, true, signal);
        } catch {
          // best effort
        }
      }),
    );
  }

  async reapIdleOnce(signal?: AbortSignal): Promise<void> {
    const idleTimeoutMs = this.cfg.idleTimeoutMs;
    const now = Date.now();
    const candidates: ActiveInstance[] = [];
    for (const inst of this.active.values()) {
      if (inst.minAwakeUntil && now < inst.minAwakeUntil.getTime()) {
        continue;
      }
      if (now - inst.lastTrafficAt.getTime() >= idleTimeoutMs) {
        candidates.push(inst);
      }
    }

    for (const inst of candidates) {
      try {
        await this.stopInstanceInternal(inst.tenantId, false, idleTimeoutMs, signal);
      } catch (err) {
        if (err instanceof ActiveTasksBlockStopError) {
          this.logger.debug('reaper: deferring stop because guest reports activeTasks', {
            tenant: inst.tenantId,
          });
        } else {
          this.logger.warn('reaper: stop idle instance failed', {
            tenant: inst.tenantId,
            error: err,
          });
        }
      }
    }
  }

  wakeDueSchedulesOnce(): void {
    const cfg = this.configSnapshot();
    const cutoff = new Date(Date.now() + cfg.scheduleWakeLeadMs);
    let due: string[];
    try {
      due = this.store.listDueScheduledTenants(cutoff);
    } catch (err) {
      this.logger.warn('schedule-wake: query due tenants failed', { error: err });
      return;
    }

    for (const tenantId of due) {
      this.logger.info('schedule-wake: waking tenant for due dsh-schedule task', { tenant: tenantId });
      const wakeController = new AbortController();
      const timer = setTimeout(() => wakeController.abort(), cfg.bootTimeoutMs);
      void this.ensureRunningWithAwakeWindow(tenantId, cfg.scheduleMinAwakeMs, wakeController.signal)
        .catch((err) => {
          this.logger.warn('schedule-wake: failed to wake tenant', { tenant: tenantId, error: err });
        })
        .finally(() => clearTimeout(timer));
    }
  }

  // ---- Admin Operations (mirroring internal/orchestrator/admin_ops.go) ----

  async listInstances(signal?: AbortSignal): Promise<AdminInstanceView[]> {
    const records = this.store.listTenantInstances();
    const views: AdminInstanceView[] = [];
    const targets: Array<{ index: number; handle: InstanceHandle; secret: string }> = [];

    for (let i = 0; i < records.length; i++) {
      const { view, target } = this.buildAdminView(records[i]);
      views.push(view);
      if (target) {
        targets.push({ index: i, ...target });
      }
    }

    if (targets.length > 0) {
      const maxConcurrency = 8;
      let cursor = 0;
      const worker = async () => {
        while (cursor < targets.length) {
          if (signal?.aborted) return;
          const t = targets[cursor++];
          try {
            const gs = await probeGuest(t.handle, t.secret, 1_500, signal);
            applyProbeToView(views[t.index], gs, null);
          } catch (err) {
            applyProbeToView(views[t.index], null, err as Error);
          }
        }
      };
      await Promise.all(Array.from({ length: Math.min(maxConcurrency, targets.length) }, () => worker()));
    }

    return views;
  }

  async getInstanceDetail(tenantId: string, signal?: AbortSignal): Promise<AdminInstanceView> {
    validateTenantId(tenantId);
    const rec = this.store.getTenantInstance(tenantId);
    const { view, target } = this.buildAdminView(rec);
    if (target) {
      try {
        const gs = await probeGuest(target.handle, target.secret, 2_000, signal);
        applyProbeToView(view, gs, null);
      } catch (err) {
        applyProbeToView(view, null, err as Error);
      }
    }
    return view;
  }

  async provisionTenant(
    tenantId: string,
    llmTokenQuota: number | null | undefined,
    diskQuotaBytes: number | null | undefined,
    startNow: boolean,
    signal?: AbortSignal,
  ): Promise<AdminInstanceView> {
    validateTenantId(tenantId);
    if (llmTokenQuota !== null && llmTokenQuota !== undefined && llmTokenQuota < 0) {
      throw new Error('llmTokenQuota must be >= 0');
    }
    if (diskQuotaBytes !== null && diskQuotaBytes !== undefined && diskQuotaBytes < 0) {
      throw new Error('diskQuotaBytes must be >= 0');
    }

    try {
      this.store.getTenant(tenantId);
      throw new TenantAlreadyExistsError();
    } catch (err) {
      if (!(err instanceof StoreNotFoundError)) {
        throw err;
      }
    }

    const cfg = this.configSnapshot();
    const effTokenQuota = llmTokenQuota !== null && llmTokenQuota !== undefined ? llmTokenQuota : cfg.defaultLlmTokenQuota;
    const effDiskQuota = diskQuotaBytes !== null && diskQuotaBytes !== undefined ? diskQuotaBytes : cfg.defaultDiskQuotaBytes;
    const driverName = this.driverName();

    let volumePath: string;
    if (this.driver) {
      volumePath = await this.driver.ensureVolume(tenantId, effDiskQuota);
    } else {
      volumePath = path.join(cfg.dataDir, 'tenants', tenantId, 'home');
      fs.mkdirSync(path.join(volumePath, '.dsh'), { recursive: true, mode: 0o700 });
    }

    try {
      this.store.createTenant({
        tenantId,
        nodeId: cfg.nodeId,
        driver: driverName,
        volumePath,
        diskQuotaBytes: effDiskQuota,
        llmTokenQuota: effTokenQuota,
      });
    } catch (err) {
      if (err instanceof StoreTenantAlreadyExistsError) {
        throw new TenantAlreadyExistsError();
      }
      throw err;
    }

    if (startNow) {
      if (!this.driver) {
        throw new Error('tenant created, but runtime driver is not configured');
      }
      try {
        await this.ensureRunning(tenantId, signal);
      } catch (err) {
        throw new Error(`tenant created, but failed to start: ${(err as Error).message}`);
      }
    }

    return this.getInstanceDetail(tenantId, signal);
  }

  async startExistingInstance(tenantId: string, signal?: AbortSignal): Promise<AdminInstanceView> {
    validateTenantId(tenantId);
    this.store.getTenant(tenantId);
    if (!this.driver) {
      throw new Error('runtime driver is not configured');
    }
    await this.ensureRunning(tenantId, signal);
    return this.getInstanceDetail(tenantId, signal);
  }

  async stopExistingInstance(
    tenantId: string,
    force: boolean,
    signal?: AbortSignal,
  ): Promise<AdminInstanceView> {
    validateTenantId(tenantId);
    this.store.getTenant(tenantId);
    await this.stopInstance(tenantId, force, signal);
    return this.getInstanceDetail(tenantId, signal);
  }

  async restartInstance(
    tenantId: string,
    force: boolean,
    signal?: AbortSignal,
  ): Promise<AdminInstanceView> {
    validateTenantId(tenantId);
    this.store.getTenant(tenantId);
    if (!this.driver) {
      throw new Error('runtime driver is not configured');
    }
    await this.stopInstance(tenantId, force, signal);
    await this.ensureRunning(tenantId, signal);
    return this.getInstanceDetail(tenantId, signal);
  }

  async updateTenantQuotas(
    tenantId: string,
    llmTokenQuota: number | null | undefined,
    diskQuotaBytes: number | null | undefined,
    resetUsedTokens: boolean,
    signal?: AbortSignal,
  ): Promise<AdminInstanceView> {
    validateTenantId(tenantId);
    this.store.updateTenantQuotas(tenantId, llmTokenQuota, diskQuotaBytes, resetUsedTokens);
    return this.getInstanceDetail(tenantId, signal);
  }

  async deleteTenant(
    tenantId: string,
    force: boolean,
    deleteVolume: boolean,
    signal?: AbortSignal,
  ): Promise<void> {
    validateTenantId(tenantId);
    this.store.getTenant(tenantId);

    if (this.quiesced.has(tenantId)) {
      throw new TenantMaintenanceBusyError();
    }
    const qDeferred = createDeferred<void>();
    const qEntry: QuiesceEntry = {
      done: qDeferred.promise,
      release: () => qDeferred.resolve(),
      deleted: false,
    };
    this.quiesced.set(tenantId, qEntry);

    try {
      await this.stopInstance(tenantId, force, signal);
      if (this.llmProxy) {
        this.llmProxy.revokeTenant(tenantId);
      }
      this.store.deleteTenant(tenantId);
      qEntry.deleted = true;
      this.lastError.delete(tenantId);
      this.driver?.clearLogs?.(tenantId);

      const cfg = this.configSnapshot();
      try {
        removeContainedSubdir(path.join(cfg.dataDir, 'runtime-secrets'), tenantId);
      } catch (err) {
        this.logger.warn('delete-tenant: cleanup runtime-secrets failed', {
          tenant: tenantId,
          error: err,
        });
      }
      if (deleteVolume) {
        removeContainedSubdir(path.join(cfg.dataDir, 'tenants'), tenantId);
      }
      this.logger.info('tenant deleted by admin', { tenant: tenantId, deleteVolume });
    } finally {
      this.quiesced.delete(tenantId);
      qEntry.release();
    }
  }

  async computeDiskUsage(tenantId: string, signal?: AbortSignal): Promise<DiskUsageView> {
    validateTenantId(tenantId);
    const rec = this.store.getTenant(tenantId);
    const out: DiskUsageView = {
      tenantId: rec.tenantId,
      volumePath: rec.volumePath,
      usedBytes: 0,
      fileCount: 0,
      quotaBytes: rec.diskQuotaBytes,
      exists: false,
      computedAt: new Date().toISOString(),
    };

    let stat: fs.Stats;
    try {
      stat = fs.lstatSync(rec.volumePath);
    } catch (err) {
      if ((err as NodeJS.ErrnoException).code === 'ENOENT') {
        return out;
      }
      throw new Error(`orchestrator: stat tenant volume: ${(err as Error).message}`);
    }

    out.exists = true;
    if (!stat.isDirectory()) {
      if (stat.isFile()) {
        out.usedBytes = stat.size;
        out.fileCount = 1;
      }
      return out;
    }

    const stack: string[] = [rec.volumePath];
    while (stack.length > 0) {
      if (signal?.aborted) {
        throw signal.reason ?? new Error('aborted');
      }
      const dir = stack.pop()!;
      let entries: fs.Dirent[];
      try {
        entries = fs.readdirSync(dir, { withFileTypes: true });
      } catch (err) {
        if ((err as NodeJS.ErrnoException).code === 'ENOENT') continue;
        throw new Error(`orchestrator: walk tenant volume: ${(err as Error).message}`);
      }
      for (const entry of entries) {
        if (entry.isSymbolicLink()) continue;
        const full = path.join(dir, entry.name);
        if (entry.isDirectory()) {
          stack.push(full);
          continue;
        }
        try {
          const fi = fs.lstatSync(full);
          if (fi.isFile()) {
            out.usedBytes += fi.size;
            out.fileCount++;
          }
        } catch (err) {
          if ((err as NodeJS.ErrnoException).code === 'ENOENT') continue;
          throw new Error(`orchestrator: walk tenant volume: ${(err as Error).message}`);
        }
      }
    }

    out.computedAt = new Date().toISOString();
    return out;
  }

  async readInstanceLogs(
    tenantId: string,
    tail: number,
    signal?: AbortSignal,
  ): Promise<InstanceLogsView> {
    validateTenantId(tenantId);
    let n = tail;
    if (n <= 0) n = 200;
    if (n > 2000) n = 2000;

    const rec = this.store.getTenantInstance(tenantId);
    const { view } = this.buildAdminView(rec);
    const driverName = this.driverName();

    const out: InstanceLogsView = {
      tenantId,
      driver: driverName,
      state: view.state,
      supported: false,
      tail: n,
      logs: '',
    };

    if (!this.driver || typeof this.driver.readLogs !== 'function') {
      out.message = `当前 ${driverName} 运行时驱动暂不支持在线查看实例日志。`;
      return out;
    }
    out.supported = true;

    if (driverName === 'podman' && view.state !== STATE_RUNNING) {
      out.message = '实例当前未运行（Podman 容器停止后会自动移除），启动实例后可查看实时日志。';
      return out;
    }

    try {
      const logs = await this.driver.readLogs(tenantId, view.runtimeId ?? '', n, signal);
      out.logs = logs;
      if (logs.trim() === '') {
        out.message =
          view.state === STATE_RUNNING ? '当前暂无输出日志。' : '实例未运行，暂无缓存日志。';
      }
      return out;
    } catch (err) {
      if (err instanceof LogsUnsupportedError) {
        out.supported = false;
        out.message = `当前 ${driverName} 运行时驱动暂不支持在线查看实例日志。`;
        return out;
      }
      throw err;
    }
  }

  private buildAdminView(rec: TenantInstanceRecord): {
    view: AdminInstanceView;
    target: { handle: InstanceHandle; secret: string } | null;
  } {
    const tenantId = rec.tenant.tenantId;
    const view: AdminInstanceView = {
      tenantId,
      state: rec.instance.state,
      driver: rec.tenant.driver,
      nodeId: rec.tenant.nodeId,
      runtimeId: rec.instance.runtimeId || undefined,
      endpoint: rec.instance.endpoint || undefined,
      volumePath: rec.tenant.volumePath,
      diskQuotaBytes: rec.tenant.diskQuotaBytes,
      llmTokenQuota: rec.tenant.llmTokenQuota,
      llmTokensUsed: rec.tenant.llmTokensUsed,
      lastTrafficAt: rec.instance.lastTrafficAt.toISOString(),
      nextScheduledAt: rec.instance.nextScheduledAt
        ? rec.instance.nextScheduledAt.toISOString()
        : undefined,
      createdAt: rec.tenant.createdAt.toISOString(),
      updatedAt: rec.tenant.updatedAt.toISOString(),
      activeTasks: false,
      lastError: this.lastError.get(tenantId) || undefined,
    };

    if (this.quiesced.has(tenantId)) {
      view.quiesced = true;
    }

    let target: { handle: InstanceHandle; secret: string } | null = null;
    const live = this.active.get(tenantId);
    if (this.stopping.has(tenantId)) {
      view.state = STATE_STOPPING;
    } else if (this.booting.has(tenantId)) {
      view.state = STATE_STARTING;
    } else if (live) {
      view.state = STATE_RUNNING;
      view.runtimeId = live.handle.runtimeId;
      view.endpoint = live.handle.endpoint;
      view.lastTrafficAt = live.lastTrafficAt.toISOString();
      view.startedAt = live.startedAt.toISOString();
      if (live.minAwakeUntil && live.minAwakeUntil.getTime() > Date.now()) {
        view.minAwakeUntil = live.minAwakeUntil.toISOString();
      }
      target = { handle: live.handle, secret: live.gatewaySecret };
    }

    return { view, target };
  }

  private resolveLlmProxyHostWith(cfg: Config): string {
    const host = cfg.llmProxyContainerHost.trim();
    if (
      this.driver &&
      this.driver.name() === 'local' &&
      (host === '' || host === DEFAULT_LLM_PROXY_CONTAINER_HOST)
    ) {
      const listenHost = splitHostPort(cfg.llmProxyListenAddr)?.host ?? '';
      if (listenHost && listenHost !== '0.0.0.0' && listenHost !== '::') {
        return listenHost;
      }
      return '127.0.0.1';
    }
    return host || DEFAULT_LLM_PROXY_CONTAINER_HOST;
  }
}

function applyProbeToView(
  view: AdminInstanceView,
  gs: GuestStatus | null,
  err: Error | null,
): void {
  view.probeOk = err === null && Boolean(gs?.ready);
  if (err || !gs) return;
  view.activeTasks = gs.activeTasks;
  view.activity = { ...gs.activity };
  if (gs.nextScheduledAt) {
    const parsed = new Date(gs.nextScheduledAt);
    if (!Number.isNaN(parsed.getTime())) {
      view.nextScheduledAt = parsed.toISOString();
    }
  }
}

export function removeContainedSubdir(parentDir: string, childName: string): void {
  if (!parentDir.trim() || !childName.trim()) return;
  const root = path.resolve(parentDir);
  const target = path.resolve(root, childName);
  if (target === root || !target.startsWith(`${root}${path.sep}`)) {
    throw new Error(`refusing to delete path outside ${root}`);
  }
  fs.rmSync(target, { recursive: true, force: true });
}

function splitHostPort(addr: string): { host: string; port: number } | null {
  const trimmed = addr.trim();
  if (!trimmed) return null;
  if (trimmed.startsWith('[')) {
    const closeIdx = trimmed.indexOf(']');
    if (closeIdx < 0) return null;
    const host = trimmed.slice(1, closeIdx);
    const rest = trimmed.slice(closeIdx + 1);
    if (!rest.startsWith(':')) return null;
    const port = Number.parseInt(rest.slice(1), 10);
    return Number.isInteger(port) && port > 0 ? { host, port } : null;
  }
  const colonIdx = trimmed.lastIndexOf(':');
  if (colonIdx < 0) return null;
  const host = trimmed.slice(0, colonIdx);
  const port = Number.parseInt(trimmed.slice(colonIdx + 1), 10);
  return Number.isInteger(port) && port > 0 ? { host, port } : null;
}

function extractPort(listenAddr: string): number {
  return splitHostPort(listenAddr)?.port ?? 18091;
}
