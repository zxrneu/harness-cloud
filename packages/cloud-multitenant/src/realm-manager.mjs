/**
 * Two-Plane TenantRealmManager + MultiTenantScheduleCoordinator + Noisy-Neighbor Guard.
 *  - Plane 1 (Global Shared Shell): fixed ~110 MiB RSS, shared HTTP/WS/Bundle/Plugin-Bytecode/Schedule coordinator.
 *  - Plane 2 (Per-Tenant Hydrated Realm): lazily hydrated on first request with TenantStorageProvider,
 *    TenantScopedContext, RemoteSandboxExecutionBackend, and per-tenant plugins; evicted via LRU + idle TTL
 *    calling full `dispose()` hooks so idle tenants drop to 0 B RAM and 0 open SQLite FDs.
 * @module @deepseek-ai/dsh-cloud-multitenant/realm-manager
 */

import { RemoteSandboxExecutionBackend } from '../../sandbox-remote/src/backend.mjs';
import { SandboxBrokerClient } from '../../sandbox-remote/src/client.mjs';
import { TenantPeerRegistry, validateTenantId } from './auth.mjs';
import {
  CommunityPluginRegistry,
  TenantMultiplexedWebServer,
  createTenantScopedContext,
} from './plugin-manager.mjs';
import { TenantStorageProvider } from './storage.mjs';

export class NoisyNeighborGuard {
  constructor({ maxActiveTurnsPerTenant = 4, rpcRatePerMinute = 240 } = {}) {
    this.maxActiveTurnsPerTenant = maxActiveTurnsPerTenant;
    this.rpcRatePerMinute = rpcRatePerMinute;
    this.activeTurns = new Map();
    this.rateBuckets = new Map();
  }

  allowRpc(tenantId, nowMs = Date.now()) {
    let bucket = this.rateBuckets.get(tenantId);
    if (!bucket || nowMs - bucket.windowStart >= 60_000) {
      bucket = { windowStart: nowMs, count: 0 };
      this.rateBuckets.set(tenantId, bucket);
    }
    if (bucket.count >= this.rpcRatePerMinute) {
      return false;
    }
    bucket.count += 1;
    return true;
  }

  acquireTurn(tenantId) {
    const cur = this.activeTurns.get(tenantId) || 0;
    if (cur >= this.maxActiveTurnsPerTenant) {
      return null;
    }
    this.activeTurns.set(tenantId, cur + 1);
    let released = false;
    return () => {
      if (released) return;
      released = true;
      const n = this.activeTurns.get(tenantId) || 0;
      if (n <= 1) this.activeTurns.delete(tenantId);
      else this.activeTurns.set(tenantId, n - 1);
    };
  }

  activeTurnCount(tenantId) {
    return this.activeTurns.get(tenantId) || 0;
  }
}

/**
 * Lightweight global schedule coordinator tracking due schedules across all tenants in Plane 1
 * without needing per-tenant containers or waking sandboxes unless the due turn invokes a Tier-3 tool.
 */
export class MultiTenantScheduleCoordinator {
  constructor() {
    /** @type {Map<string, { scheduleId: string, tenantId: string, sessionId: string, nextRunAtMs: number, prompt: string }>} */
    this.tasks = new Map();
  }

  upsert({ scheduleId, tenantId, sessionId = 'default', nextRunAtMs, prompt = '' }) {
    if (!validateTenantId(tenantId)) throw new Error('invalid tenantId');
    const key = `${tenantId}:${scheduleId}`;
    this.tasks.set(key, { scheduleId, tenantId, sessionId, nextRunAtMs, prompt });
  }

  remove(tenantId, scheduleId) {
    this.tasks.delete(`${tenantId}:${scheduleId}`);
  }

  popDue(nowMs = Date.now()) {
    const due = [];
    for (const [key, item] of [...this.tasks.entries()]) {
      if (item.nextRunAtMs <= nowMs) {
        due.push(item);
        this.tasks.delete(key);
      }
    }
    due.sort((a, b) => a.nextRunAtMs - b.nextRunAtMs);
    return due;
  }
}

export class TenantRealmManager {
  /**
   * @param {object} opts
   * @param {string} opts.dataDir
   * @param {string} [opts.publicBaseUrl='http://127.0.0.1:8090']
   * @param {string} [opts.brokerUrl]
   * @param {string} [opts.brokerHmacSecret]
   * @param {typeof fetch} [opts.brokerFetchImpl]
   * @param {number} [opts.maxHydratedRealms=64]
   * @param {number} [opts.realmIdleTtlMs=240000]
   * @param {CommunityPluginRegistry} [opts.plugins]
   * @param {NoisyNeighborGuard} [opts.guard]
   */
  constructor(opts = {}) {
    if (!opts.dataDir) throw new Error('TenantRealmManager: dataDir is required');
    this.publicBaseUrl = opts.publicBaseUrl || 'http://127.0.0.1:8090';
    this.brokerUrl = opts.brokerUrl || '';
    this.brokerHmacSecret = opts.brokerHmacSecret || '';
    this.brokerFetchImpl = opts.brokerFetchImpl;
    this.maxHydratedRealms = Math.max(2, opts.maxHydratedRealms || 64);
    this.realmIdleTtlMs = opts.realmIdleTtlMs || 240_000;

    this.storage = new TenantStorageProvider({
      dataDir: opts.dataDir,
      maxOpenHandles: Math.max(this.maxHydratedRealms * 2, 32),
    });
    this.peers = new TenantPeerRegistry();
    this.webServerMux = new TenantMultiplexedWebServer();
    this.plugins = opts.plugins || new CommunityPluginRegistry();
    this.guard = opts.guard || new NoisyNeighborGuard();
    this.schedules = new MultiTenantScheduleCoordinator();

    /** @type {Map<string, any>} */
    this.realms = new Map();
    /** @type {Map<string, Promise<any>>} */
    this.hydrating = new Map();
    this.metrics = {
      hydrations: 0,
      evictions: 0,
      cacheHits: 0,
    };
  }

  async getOrHydrate(tenantId, { enabledPlugins = [] } = {}) {
    if (!validateTenantId(tenantId)) {
      throw new Error(`TenantRealmManager: invalid tenantId "${tenantId}"`);
    }
    const existing = this.realms.get(tenantId);
    if (existing) {
      // Refresh LRU position.
      this.realms.delete(tenantId);
      this.realms.set(tenantId, existing);
      existing.lastActiveAt = Date.now();
      this.metrics.cacheHits += 1;
      return existing;
    }

    if (this.hydrating.has(tenantId)) {
      return this.hydrating.get(tenantId);
    }

    const flight = this._hydrateRealm(tenantId, enabledPlugins);
    this.hydrating.set(tenantId, flight);
    try {
      return await flight;
    } finally {
      this.hydrating.delete(tenantId);
    }
  }

  async _hydrateRealm(tenantId, requestedPlugins) {
    // Evict LRU idle realm when at capacity.
    if (this.realms.size >= this.maxHydratedRealms) {
      for (const [candidateId, candidate] of [...this.realms.entries()]) {
        if (this.guard.activeTurnCount(candidateId) === 0 && candidate.activeJobs === 0 && candidate.busyTerminals === 0) {
          await this.evictTenant(candidateId);
          break;
        }
      }
    }

    const storeHandle = this.storage.forTenant(tenantId);
    const tenantDshHome = storeHandle.dshHomeDir;
    const hostWorkspaceRoot = this.storage.workspaceDirFor(tenantId);

    let executionBackend = null;
    if (this.brokerUrl && this.brokerHmacSecret) {
      const brokerClient = new SandboxBrokerClient({
        baseUrl: this.brokerUrl,
        hmacSecret: this.brokerHmacSecret,
        tenantId,
        fetchImpl: this.brokerFetchImpl,
      });
      executionBackend = new RemoteSandboxExecutionBackend({
        client: brokerClient,
        tenantId,
        hostWorkspaceRoot,
      });
    }

    const { scopedCtx, tools } = createTenantScopedContext({
      tenantId,
      publicBaseUrl: this.publicBaseUrl,
      tenantDshHome,
      workspaceRoot: '/workspace',
      webServerMux: this.webServerMux,
      executionBackend,
    });

    const persistedEnabled = storeHandle.getKV('plugins', 'enabled') || [];
    const pluginKeys = [...new Set([...persistedEnabled, ...requestedPlugins])];
    const mountedPlugins = [];
    for (const pluginKey of pluginKeys) {
      if (!this.plugins.catalog.has(pluginKey)) continue;
      const mounted = await this.plugins.mountForTenant({
        pluginKey,
        scopedCtx,
        tenantDshHome,
        executionBackend,
      });
      mountedPlugins.push(mounted);
    }

    const realm = {
      tenantId,
      hydratedAt: Date.now(),
      lastActiveAt: Date.now(),
      activeJobs: 0,
      busyTerminals: 0,
      store: storeHandle,
      scopedCtx,
      tools,
      executionBackend,
      enabledPluginKeys: pluginKeys,
      mountedPlugins,
      clientGraph: () => this.plugins.clientBundles.graphForTenant(pluginKeys),
    };
    this.realms.set(tenantId, realm);
    this.metrics.hydrations += 1;
    return realm;
  }

  async evictTenant(tenantId) {
    const realm = this.realms.get(tenantId);
    if (!realm) return false;
    this.realms.delete(tenantId);
    await realm.scopedCtx.dispose();
    if (realm.executionBackend) {
      await realm.executionBackend.dispose();
    }
    this.storage.closeTenant(tenantId);
    this.metrics.evictions += 1;
    return true;
  }

  async evictIdleRealms(maxIdleMs = this.realmIdleTtlMs, nowMs = Date.now()) {
    let count = 0;
    for (const [tenantId, realm] of [...this.realms.entries()]) {
      if (nowMs - realm.lastActiveAt < maxIdleMs) continue;
      if (this.guard.activeTurnCount(tenantId) > 0 || realm.activeJobs > 0 || realm.busyTerminals > 0) {
        continue;
      }
      if (await this.evictTenant(tenantId)) {
        count += 1;
      }
    }
    return count;
  }

  async runDueSchedules(nowMs = Date.now()) {
    const due = this.schedules.popDue(nowMs);
    const executed = [];
    for (const task of due) {
      const realm = await this.getOrHydrate(task.tenantId);
      const release = this.guard.acquireTurn(task.tenantId);
      if (!release) continue;
      try {
        realm.store.upsertSession({
          sessionId: task.sessionId,
          title: `Scheduled: ${task.scheduleId}`,
          messages: [{ role: 'system', text: task.prompt, ranAt: nowMs }],
        });
        this.peers.broadcast(task.tenantId, {
          type: 'schedule/executed',
          tenantId: task.tenantId,
          scheduleId: task.scheduleId,
          sessionId: task.sessionId,
        });
        executed.push(task);
      } finally {
        release();
      }
    }
    return executed;
  }

  snapshotMetrics() {
    const mem = process.memoryUsage();
    return {
      hydratedRealms: this.realms.size,
      openSqliteHandles: this.storage.handles.size,
      sharedEsmImports: this.plugins.esmImportCount,
      cachedClientBundles: this.plugins.clientBundles.bundles.size,
      hydrations: this.metrics.hydrations,
      evictions: this.metrics.evictions,
      cacheHits: this.metrics.cacheHits,
      rssMiB: Number((mem.rss / (1024 * 1024)).toFixed(2)),
      heapUsedMiB: Number((mem.heapUsed / (1024 * 1024)).toFixed(2)),
    };
  }

  async shutdown() {
    for (const tenantId of [...this.realms.keys()]) {
      await this.evictTenant(tenantId);
    }
    this.storage.closeAll();
  }
}
