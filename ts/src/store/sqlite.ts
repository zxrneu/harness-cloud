import fs from 'node:fs';
import path from 'node:path';
import { DatabaseSync } from 'node:sqlite';

export type InstanceState = 'stopped' | 'starting' | 'running' | 'stopping';

export const STATE_STOPPED: InstanceState = 'stopped';
export const STATE_STARTING: InstanceState = 'starting';
export const STATE_RUNNING: InstanceState = 'running';
export const STATE_STOPPING: InstanceState = 'stopping';

export class StoreNotFoundError extends Error {
  constructor(message = 'store: record not found') {
    super(message);
    this.name = 'StoreNotFoundError';
  }
}

export class TenantAlreadyExistsError extends Error {
  constructor(message = 'store: tenant already exists') {
    super(message);
    this.name = 'TenantAlreadyExistsError';
  }
}

export interface TenantRecord {
  tenantId: string;
  nodeId: string;
  driver: string;
  volumePath: string;
  diskQuotaBytes: number;
  llmTokenQuota: number;
  llmTokensUsed: number;
  createdAt: Date;
  updatedAt: Date;
}

export interface InstanceRecord {
  tenantId: string;
  state: InstanceState;
  runtimeId: string;
  endpoint: string;
  lastTrafficAt: Date;
  nextScheduledAt: Date | null;
  updatedAt: Date;
}

export interface TenantInstanceRecord {
  tenant: TenantRecord;
  instance: InstanceRecord;
}

export interface LlmModelSpec {
  id: string;
  name?: string;
  contextWindow?: number;
  maxTokens?: number;
  input?: string[];
  reasoningEfforts?: Record<string, string>;
}

export interface LlmProviderRecord {
  providerId: string;
  displayName: string;
  protocol: string;
  baseUrl: string;
  apiKey: string;
  models: LlmModelSpec[];
  enabled: boolean;
  isDefault: boolean;
  defaultModelId?: string;
  createdAt: Date;
  updatedAt: Date;
}

/**
 * Fixed-width UTC RFC3339 nanoseconds format ("2006-01-02T15:04:05.000000000Z")
 * matching Go's internal/store/sqlite.go so SQLite TEXT comparisons match chronological order.
 */
export function formatSqliteTime(date: Date): string {
  const iso = date.toISOString(); // e.g. 2026-12-22T14:12:16.123Z
  const dotIdx = iso.indexOf('.');
  if (dotIdx < 0) {
    return `${iso.slice(0, -1)}.000000000Z`;
  }
  const frac = iso.slice(dotIdx + 1, -1).padEnd(9, '0');
  return `${iso.slice(0, dotIdx)}.${frac}Z`;
}

export function parseSqliteTime(raw: string): Date {
  const d = new Date(raw);
  return Number.isNaN(d.getTime()) ? new Date(0) : d;
}

const SCHEMA_DDL = `
CREATE TABLE IF NOT EXISTS tenants (
	tenant_id TEXT PRIMARY KEY,
	node_id TEXT NOT NULL,
	driver TEXT NOT NULL,
	volume_path TEXT NOT NULL,
	disk_quota_bytes INTEGER NOT NULL,
	llm_token_quota INTEGER NOT NULL DEFAULT 0,
	llm_tokens_used INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS instances (
	tenant_id TEXT PRIMARY KEY REFERENCES tenants(tenant_id) ON DELETE CASCADE,
	state TEXT NOT NULL,
	runtime_id TEXT NOT NULL DEFAULT '',
	endpoint TEXT NOT NULL DEFAULT '',
	last_traffic_at TEXT NOT NULL,
	next_scheduled_at TEXT,
	updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_instances_schedule
	ON instances(state, next_scheduled_at)
	WHERE next_scheduled_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS llm_providers (
	provider_id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	protocol TEXT NOT NULL,
	base_url TEXT NOT NULL,
	api_key TEXT NOT NULL DEFAULT '',
	models_json TEXT NOT NULL DEFAULT '[]',
	enabled INTEGER NOT NULL DEFAULT 1,
	is_default INTEGER NOT NULL DEFAULT 0,
	default_model_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`;

export class Store {
  private readonly db: DatabaseSync;

  private constructor(db: DatabaseSync) {
    this.db = db;
  }

  static open(dbPath: string): Store {
    fs.mkdirSync(path.dirname(dbPath), { recursive: true, mode: 0o700 });
    const db = new DatabaseSync(dbPath);
    try {
      db.exec('PRAGMA busy_timeout = 5000;');
      db.exec('PRAGMA journal_mode = WAL;');
      db.exec('PRAGMA foreign_keys = ON;');
      db.exec(SCHEMA_DDL);
    } catch (err) {
      db.close();
      throw err;
    }

    for (const p of [dbPath, `${dbPath}-wal`, `${dbPath}-shm`]) {
      try {
        fs.chmodSync(p, 0o600);
      } catch {
        // sidecar files may not exist yet
      }
    }
    return new Store(db);
  }

  close(): void {
    this.db.close();
  }

  private runTransaction<T>(fn: () => T): T {
    this.db.exec('BEGIN IMMEDIATE');
    try {
      const result = fn();
      this.db.exec('COMMIT');
      return result;
    } catch (err) {
      try {
        this.db.exec('ROLLBACK');
      } catch {
        // ignore rollback error
      }
      throw err;
    }
  }

  ensureTenant(rec: Omit<TenantRecord, 'llmTokensUsed' | 'createdAt' | 'updatedAt'>): TenantRecord {
    const now = formatSqliteTime(new Date());
    return this.runTransaction(() => {
      this.db
        .prepare(
          `INSERT INTO tenants (tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, created_at, updated_at)
           VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
           ON CONFLICT(tenant_id) DO NOTHING`,
        )
        .run(
          rec.tenantId,
          rec.nodeId,
          rec.driver,
          rec.volumePath,
          rec.diskQuotaBytes,
          rec.llmTokenQuota,
          now,
          now,
        );

      this.db
        .prepare(
          `INSERT INTO instances (tenant_id, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
           VALUES (?, ?, '', '', ?, NULL, ?)
           ON CONFLICT(tenant_id) DO NOTHING`,
        )
        .run(rec.tenantId, STATE_STOPPED, now, now);

      return this.getTenant(rec.tenantId);
    });
  }

  createTenant(rec: Omit<TenantRecord, 'llmTokensUsed' | 'createdAt' | 'updatedAt'>): TenantRecord {
    const now = formatSqliteTime(new Date());
    return this.runTransaction(() => {
      const res = this.db
        .prepare(
          `INSERT INTO tenants (tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, created_at, updated_at)
           VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
           ON CONFLICT(tenant_id) DO NOTHING`,
        )
        .run(
          rec.tenantId,
          rec.nodeId,
          rec.driver,
          rec.volumePath,
          rec.diskQuotaBytes,
          rec.llmTokenQuota,
          now,
          now,
        );

      if (Number(res.changes) === 0) {
        throw new TenantAlreadyExistsError();
      }

      this.db
        .prepare(
          `INSERT INTO instances (tenant_id, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
           VALUES (?, ?, '', '', ?, NULL, ?)`,
        )
        .run(rec.tenantId, STATE_STOPPED, now, now);

      return this.getTenant(rec.tenantId);
    });
  }

  getTenant(tenantId: string): TenantRecord {
    const row = this.db
      .prepare(
        `SELECT tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, created_at, updated_at
         FROM tenants WHERE tenant_id = ?`,
      )
      .get(tenantId) as Record<string, unknown> | undefined;

    if (!row) {
      throw new StoreNotFoundError(`store: tenant ${tenantId} not found`);
    }
    return {
      tenantId: String(row.tenant_id),
      nodeId: String(row.node_id),
      driver: String(row.driver),
      volumePath: String(row.volume_path),
      diskQuotaBytes: Number(row.disk_quota_bytes),
      llmTokenQuota: Number(row.llm_token_quota),
      llmTokensUsed: Number(row.llm_tokens_used),
      createdAt: parseSqliteTime(String(row.created_at)),
      updatedAt: parseSqliteTime(String(row.updated_at)),
    };
  }

  getInstance(tenantId: string): InstanceRecord {
    const row = this.db
      .prepare(
        `SELECT tenant_id, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at
         FROM instances WHERE tenant_id = ?`,
      )
      .get(tenantId) as Record<string, unknown> | undefined;

    if (!row) {
      throw new StoreNotFoundError(`store: instance ${tenantId} not found`);
    }
    const nextRaw = row.next_scheduled_at;
    return {
      tenantId: String(row.tenant_id),
      state: String(row.state) as InstanceState,
      runtimeId: String(row.runtime_id),
      endpoint: String(row.endpoint),
      lastTrafficAt: parseSqliteTime(String(row.last_traffic_at)),
      nextScheduledAt: typeof nextRaw === 'string' && nextRaw !== '' ? parseSqliteTime(nextRaw) : null,
      updatedAt: parseSqliteTime(String(row.updated_at)),
    };
  }

  updateInstance(rec: {
    tenantId: string;
    state: InstanceState;
    runtimeId?: string;
    endpoint?: string;
    lastTrafficAt?: Date | null;
    nextScheduledAt?: Date | null;
  }): void {
    const now = formatSqliteTime(new Date());
    const lastStr = rec.lastTrafficAt && rec.lastTrafficAt.getTime() > 0 ? formatSqliteTime(rec.lastTrafficAt) : now;
    const nextVal = rec.nextScheduledAt ? formatSqliteTime(rec.nextScheduledAt) : null;
    this.db
      .prepare(
        `UPDATE instances
         SET state = ?, runtime_id = ?, endpoint = ?, last_traffic_at = ?, next_scheduled_at = ?, updated_at = ?
         WHERE tenant_id = ?`,
      )
      .run(rec.state, rec.runtimeId ?? '', rec.endpoint ?? '', lastStr, nextVal, now, rec.tenantId);
  }

  updateInstanceState(
    tenantId: string,
    state: InstanceState,
    runtimeId: string,
    endpoint: string,
    lastTrafficAt: Date,
  ): void {
    const now = formatSqliteTime(new Date());
    const lastStr = lastTrafficAt.getTime() > 0 ? formatSqliteTime(lastTrafficAt) : now;
    this.db
      .prepare(
        `UPDATE instances
         SET state = ?, runtime_id = ?, endpoint = ?, last_traffic_at = ?, updated_at = ?
         WHERE tenant_id = ?`,
      )
      .run(state, runtimeId, endpoint, lastStr, now, tenantId);
  }

  touchTraffic(tenantId: string, at: Date): void {
    const ts = formatSqliteTime(at);
    this.db
      .prepare(`UPDATE instances SET last_traffic_at = ?, updated_at = ? WHERE tenant_id = ?`)
      .run(ts, ts, tenantId);
  }

  listDueScheduledTenants(cutoff: Date): string[] {
    const rows = this.db
      .prepare(
        `SELECT tenant_id FROM instances
         WHERE state = ? AND next_scheduled_at IS NOT NULL AND next_scheduled_at <= ?
         ORDER BY next_scheduled_at ASC`,
      )
      .all(STATE_STOPPED, formatSqliteTime(cutoff)) as Array<{ tenant_id: string }>;
    return rows.map((r) => String(r.tenant_id));
  }

  resetTransientStates(): void {
    const now = formatSqliteTime(new Date());
    this.db
      .prepare(
        `UPDATE instances SET state = ?, runtime_id = '', endpoint = '', updated_at = ?
         WHERE state != ?`,
      )
      .run(STATE_STOPPED, now, STATE_STOPPED);
  }

  addLlmTokens(tenantId: string, delta: number): void {
    if (delta <= 0) return;
    const now = formatSqliteTime(new Date());
    const res = this.db
      .prepare(`UPDATE tenants SET llm_tokens_used = llm_tokens_used + ?, updated_at = ? WHERE tenant_id = ?`)
      .run(delta, now, tenantId);
    if (Number(res.changes) === 0) {
      throw new StoreNotFoundError('store: tenant not found');
    }
  }

  listTenantInstances(): TenantInstanceRecord[] {
    const rows = this.db
      .prepare(
        `SELECT
           t.tenant_id, t.node_id, t.driver, t.volume_path, t.disk_quota_bytes,
           t.llm_token_quota, t.llm_tokens_used, t.created_at, t.updated_at,
           COALESCE(i.state, ?) AS i_state,
           COALESCE(i.runtime_id, '') AS i_runtime_id,
           COALESCE(i.endpoint, '') AS i_endpoint,
           COALESCE(i.last_traffic_at, t.created_at) AS i_last_traffic_at,
           i.next_scheduled_at AS i_next_scheduled_at,
           COALESCE(i.updated_at, t.updated_at) AS i_updated_at
         FROM tenants t
         LEFT JOIN instances i ON t.tenant_id = i.tenant_id
         ORDER BY t.created_at DESC, t.tenant_id ASC`,
      )
      .all(STATE_STOPPED) as Array<Record<string, unknown>>;

    return rows.map(mapTenantInstanceRow);
  }

  getTenantInstance(tenantId: string): TenantInstanceRecord {
    const row = this.db
      .prepare(
        `SELECT
           t.tenant_id, t.node_id, t.driver, t.volume_path, t.disk_quota_bytes,
           t.llm_token_quota, t.llm_tokens_used, t.created_at, t.updated_at,
           COALESCE(i.state, ?) AS i_state,
           COALESCE(i.runtime_id, '') AS i_runtime_id,
           COALESCE(i.endpoint, '') AS i_endpoint,
           COALESCE(i.last_traffic_at, t.created_at) AS i_last_traffic_at,
           i.next_scheduled_at AS i_next_scheduled_at,
           COALESCE(i.updated_at, t.updated_at) AS i_updated_at
         FROM tenants t
         LEFT JOIN instances i ON t.tenant_id = i.tenant_id
         WHERE t.tenant_id = ?`,
      )
      .get(STATE_STOPPED, tenantId) as Record<string, unknown> | undefined;

    if (!row) {
      throw new StoreNotFoundError(`store: tenant ${tenantId} not found`);
    }
    return mapTenantInstanceRow(row);
  }

  updateTenantQuotas(
    tenantId: string,
    llmTokenQuota: number | null | undefined,
    diskQuotaBytes: number | null | undefined,
    resetUsedTokens: boolean,
  ): TenantRecord {
    if (llmTokenQuota !== null && llmTokenQuota !== undefined && llmTokenQuota < 0) {
      throw new Error('store: llmTokenQuota must be >= 0');
    }
    if (diskQuotaBytes !== null && diskQuotaBytes !== undefined && diskQuotaBytes < 0) {
      throw new Error('store: diskQuotaBytes must be >= 0');
    }

    return this.runTransaction(() => {
      const cur = this.getTenant(tenantId);
      const nextTokenQuota = llmTokenQuota !== null && llmTokenQuota !== undefined ? llmTokenQuota : cur.llmTokenQuota;
      const nextDiskQuota = diskQuotaBytes !== null && diskQuotaBytes !== undefined ? diskQuotaBytes : cur.diskQuotaBytes;
      const nextUsed = resetUsedTokens ? 0 : cur.llmTokensUsed;
      const now = formatSqliteTime(new Date());

      this.db
        .prepare(
          `UPDATE tenants
           SET llm_token_quota = ?, disk_quota_bytes = ?, llm_tokens_used = ?, updated_at = ?
           WHERE tenant_id = ?`,
        )
        .run(nextTokenQuota, nextDiskQuota, nextUsed, now, tenantId);

      return this.getTenant(tenantId);
    });
  }

  deleteTenant(tenantId: string): void {
    const res = this.db.prepare(`DELETE FROM tenants WHERE tenant_id = ?`).run(tenantId);
    if (Number(res.changes) === 0) {
      throw new StoreNotFoundError(`store: tenant ${tenantId} not found`);
    }
  }

  listLlmProviders(): LlmProviderRecord[] {
    const rows = this.db
      .prepare(
        `SELECT provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at
         FROM llm_providers
         ORDER BY is_default DESC, provider_id ASC`,
      )
      .all() as Array<Record<string, unknown>>;
    return rows.map(mapLlmProviderRow);
  }

  getLlmProvider(providerId: string): LlmProviderRecord {
    const row = this.db
      .prepare(
        `SELECT provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at
         FROM llm_providers WHERE provider_id = ?`,
      )
      .get(providerId) as Record<string, unknown> | undefined;

    if (!row) {
      throw new StoreNotFoundError(`store: provider ${providerId} not found`);
    }
    return mapLlmProviderRow(row);
  }

  upsertLlmProvider(rec: Omit<LlmProviderRecord, 'createdAt' | 'updatedAt'>): LlmProviderRecord {
    const now = formatSqliteTime(new Date());
    const modelsJson = JSON.stringify(rec.models ?? []);

    return this.runTransaction(() => {
      const existing = this.db
        .prepare(`SELECT api_key, created_at FROM llm_providers WHERE provider_id = ?`)
        .get(rec.providerId) as { api_key?: string; created_at?: string } | undefined;

      const apiKey = rec.apiKey !== '' ? rec.apiKey : (existing?.api_key ?? '');
      const createdAt = existing?.created_at && existing.created_at !== '' ? existing.created_at : now;

      if (rec.isDefault) {
        this.db.prepare(`UPDATE llm_providers SET is_default = 0 WHERE provider_id != ?`).run(rec.providerId);
      }

      this.db
        .prepare(
          `INSERT INTO llm_providers (provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at)
           VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
           ON CONFLICT(provider_id) DO UPDATE SET
             display_name = excluded.display_name,
             protocol = excluded.protocol,
             base_url = excluded.base_url,
             api_key = excluded.api_key,
             models_json = excluded.models_json,
             enabled = excluded.enabled,
             is_default = excluded.is_default,
             default_model_id = excluded.default_model_id,
             updated_at = excluded.updated_at`,
        )
        .run(
          rec.providerId,
          rec.displayName,
          rec.protocol,
          rec.baseUrl,
          apiKey,
          modelsJson,
          rec.enabled ? 1 : 0,
          rec.isDefault ? 1 : 0,
          rec.defaultModelId ?? '',
          createdAt,
          now,
        );

      return this.getLlmProvider(rec.providerId);
    });
  }

  deleteLlmProvider(providerId: string): void {
    const res = this.db.prepare(`DELETE FROM llm_providers WHERE provider_id = ?`).run(providerId);
    if (Number(res.changes) === 0) {
      throw new StoreNotFoundError(`store: provider ${providerId} not found`);
    }
  }
}

function mapTenantInstanceRow(row: Record<string, unknown>): TenantInstanceRecord {
  const tenantId = String(row.tenant_id);
  const nextRaw = row.i_next_scheduled_at;
  return {
    tenant: {
      tenantId,
      nodeId: String(row.node_id),
      driver: String(row.driver),
      volumePath: String(row.volume_path),
      diskQuotaBytes: Number(row.disk_quota_bytes),
      llmTokenQuota: Number(row.llm_token_quota),
      llmTokensUsed: Number(row.llm_tokens_used),
      createdAt: parseSqliteTime(String(row.created_at)),
      updatedAt: parseSqliteTime(String(row.updated_at)),
    },
    instance: {
      tenantId,
      state: String(row.i_state) as InstanceState,
      runtimeId: String(row.i_runtime_id),
      endpoint: String(row.i_endpoint),
      lastTrafficAt: parseSqliteTime(String(row.i_last_traffic_at)),
      nextScheduledAt: typeof nextRaw === 'string' && nextRaw !== '' ? parseSqliteTime(nextRaw) : null,
      updatedAt: parseSqliteTime(String(row.i_updated_at)),
    },
  };
}

function mapLlmProviderRow(row: Record<string, unknown>): LlmProviderRecord {
  let models: LlmModelSpec[] = [];
  try {
    const parsed = JSON.parse(String(row.models_json));
    if (Array.isArray(parsed)) {
      models = parsed as LlmModelSpec[];
    }
  } catch {
    models = [];
  }
  const defaultModelId = String(row.default_model_id ?? '');
  return {
    providerId: String(row.provider_id),
    displayName: String(row.display_name),
    protocol: String(row.protocol),
    baseUrl: String(row.base_url),
    apiKey: String(row.api_key ?? ''),
    models,
    enabled: Number(row.enabled) !== 0,
    isDefault: Number(row.is_default) !== 0,
    defaultModelId: defaultModelId || undefined,
    createdAt: parseSqliteTime(String(row.created_at)),
    updatedAt: parseSqliteTime(String(row.updated_at)),
  };
}
