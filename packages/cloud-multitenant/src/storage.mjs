/**
 * TenantStorageProvider: Eliminates DSH's global `$DSH_HOME` singleton.
 *  - Backend 2A (default): Sharded `<dataDir>/tenants/<tenantId>/.dsh/` with per-tenant SQLite WAL
 *    (`storages.sqlite`) + LRU FD eviction, 100% compatible with Desktop `.dsh` archive export/import.
 *  - Backend 2B (pluggable adapter): Custom KV/Session store implementing the 4-method KvFacet interface
 *    (e.g. PostgreSQL with composite `(tenant_id, domain, key)` PK + Row-Level Security).
 * @module @deepseek-ai/dsh-cloud-multitenant/storage
 */

import { mkdirSync } from 'node:fs';
import { join, resolve, sep } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import { validateTenantId } from './auth.mjs';

class SQLiteTenantHandle {
  constructor(tenantId, dshHomeDir) {
    this.tenantId = tenantId;
    this.dshHomeDir = dshHomeDir;
    this.lastUsedAt = Date.now();
    this.closed = false;

    mkdirSync(dshHomeDir, { recursive: true, mode: 0o700 });
    mkdirSync(join(dshHomeDir, 'sessions'), { recursive: true, mode: 0o700 });
    mkdirSync(join(dshHomeDir, 'plugins'), { recursive: true, mode: 0o700 });

    this.dbPath = join(dshHomeDir, 'storages.sqlite');
    this.db = new DatabaseSync(this.dbPath);
    this.db.exec(`
      PRAGMA journal_mode = WAL;
      PRAGMA synchronous = NORMAL;
      PRAGMA busy_timeout = 5000;
      CREATE TABLE IF NOT EXISTS tenant_kv (
        domain TEXT NOT NULL,
        key TEXT NOT NULL,
        value_json TEXT NOT NULL,
        updated_at INTEGER NOT NULL,
        PRIMARY KEY (domain, key)
      );
      CREATE TABLE IF NOT EXISTS tenant_sessions (
        session_id TEXT PRIMARY KEY,
        title TEXT NOT NULL DEFAULT '',
        preset_id TEXT NOT NULL DEFAULT 'default',
        messages_json TEXT NOT NULL DEFAULT '[]',
        updated_at INTEGER NOT NULL
      );
    `);
  }

  touch() {
    this.lastUsedAt = Date.now();
  }

  getKV(domain, key) {
    this.touch();
    const row = this.db.prepare('SELECT value_json FROM tenant_kv WHERE domain = ? AND key = ?').get(domain, key);
    return row ? JSON.parse(row.value_json) : undefined;
  }

  setKV(domain, key, value) {
    this.touch();
    this.db
      .prepare(
        `INSERT INTO tenant_kv (domain, key, value_json, updated_at) VALUES (?, ?, ?, ?)
         ON CONFLICT(domain, key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
      )
      .run(domain, key, JSON.stringify(value), Date.now());
  }

  deleteKV(domain, key) {
    this.touch();
    this.db.prepare('DELETE FROM tenant_kv WHERE domain = ? AND key = ?').run(domain, key);
  }

  listKV(domain) {
    this.touch();
    const rows = this.db.prepare('SELECT key, value_json FROM tenant_kv WHERE domain = ? ORDER BY key ASC').all(domain);
    const out = {};
    for (const r of rows) {
      out[r.key] = JSON.parse(r.value_json);
    }
    return out;
  }

  upsertSession({ sessionId, title = '', presetId = 'default', messages = [] }) {
    this.touch();
    this.db
      .prepare(
        `INSERT INTO tenant_sessions (session_id, title, preset_id, messages_json, updated_at) VALUES (?, ?, ?, ?, ?)
         ON CONFLICT(session_id) DO UPDATE SET title = excluded.title, preset_id = excluded.preset_id,
           messages_json = excluded.messages_json, updated_at = excluded.updated_at`,
      )
      .run(sessionId, title, presetId, JSON.stringify(messages), Date.now());
  }

  getSession(sessionId) {
    this.touch();
    const row = this.db
      .prepare('SELECT session_id, title, preset_id, messages_json, updated_at FROM tenant_sessions WHERE session_id = ?')
      .get(sessionId);
    if (!row) return null;
    return {
      sessionId: row.session_id,
      title: row.title,
      presetId: row.preset_id,
      messages: JSON.parse(row.messages_json),
      updatedAt: row.updated_at,
    };
  }

  listSessions() {
    this.touch();
    return this.db
      .prepare('SELECT session_id, title, preset_id, updated_at FROM tenant_sessions ORDER BY updated_at DESC')
      .all()
      .map((r) => ({
        sessionId: r.session_id,
        title: r.title,
        presetId: r.preset_id,
        updatedAt: r.updated_at,
      }));
  }

  close() {
    if (this.closed) return;
    this.closed = true;
    try {
      this.db.close();
    } catch {
      // ignore close errors on shutdown
    }
  }
}

export class TenantStorageProvider {
  /**
   * @param {object} opts
   * @param {string} opts.dataDir - control-plane DataDir containing tenants/<tenantId>/.dsh
   * @param {number} [opts.maxOpenHandles=128] - LRU SQLite handle cap to bound open file descriptors
   */
  constructor({ dataDir, maxOpenHandles = 128 } = {}) {
    if (!dataDir) throw new Error('TenantStorageProvider: dataDir is required');
    this.dataDir = resolve(dataDir);
    this.maxOpenHandles = Math.max(4, maxOpenHandles);
    /** @type {Map<string, SQLiteTenantHandle>} */
    this.handles = new Map();
    this.metrics = { opened: 0, evicted: 0 };
  }

  dshHomeFor(tenantId) {
    if (!validateTenantId(tenantId)) {
      throw new Error(`TenantStorageProvider: invalid tenantId "${tenantId}"`);
    }
    const base = resolve(join(this.dataDir, 'tenants'));
    const target = resolve(join(base, tenantId, 'home', '.dsh'));
    if (!target.startsWith(base + sep)) {
      throw new Error(`TenantStorageProvider: path traversal detected for "${tenantId}"`);
    }
    return target;
  }

  workspaceDirFor(tenantId) {
    if (!validateTenantId(tenantId)) {
      throw new Error(`TenantStorageProvider: invalid tenantId "${tenantId}"`);
    }
    return resolve(join(this.dataDir, 'tenants', tenantId, 'workspaces'));
  }

  forTenant(tenantId) {
    if (!validateTenantId(tenantId)) {
      throw new Error(`TenantStorageProvider: invalid tenantId "${tenantId}"`);
    }
    const existing = this.handles.get(tenantId);
    if (existing && !existing.closed) {
      // Refresh LRU insertion order.
      this.handles.delete(tenantId);
      this.handles.set(tenantId, existing);
      existing.touch();
      return existing;
    }

    while (this.handles.size >= this.maxOpenHandles) {
      const oldestKey = this.handles.keys().next().value;
      if (!oldestKey) break;
      this.closeTenant(oldestKey);
    }

    const handle = new SQLiteTenantHandle(tenantId, this.dshHomeFor(tenantId));
    this.handles.set(tenantId, handle);
    this.metrics.opened += 1;
    return handle;
  }

  closeTenant(tenantId) {
    const h = this.handles.get(tenantId);
    if (!h) return false;
    this.handles.delete(tenantId);
    h.close();
    this.metrics.evicted += 1;
    return true;
  }

  evictIdle(maxIdleMs, nowMs = Date.now()) {
    let closed = 0;
    for (const [tenantId, h] of [...this.handles.entries()]) {
      if (nowMs - h.lastUsedAt >= maxIdleMs) {
        if (this.closeTenant(tenantId)) closed += 1;
      }
    }
    return closed;
  }

  closeAll() {
    for (const tenantId of [...this.handles.keys()]) {
      this.closeTenant(tenantId);
    }
  }
}
