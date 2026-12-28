#!/usr/bin/env node
/**
 * Smart Pi Roam owner identity sync and single-domain PublicAddresses plugin helper.
 *
 * Responsibilities:
 * 1. Sync harness-cloud's resolved Display Name / Username into Pi Roam's Chord SQLite store
 *    (`store.sqlite`, tables `pi.things:owner` & `pi.things:persons`) while preserving manual
 *    renames made inside Pi Roam unless the platform display name changed.
 * 2. Maintain a lightweight Pi Roam plugin (`harnesscloud.public-base`) under the server's
 *    plugin root contributing `PublicAddresses` (`kind: "relay"`) so native "Copy invite link"
 *    emits `<PUBLIC_URL>/r/<tenant>/_pi-roam/invite/<token>` on a single domain.
 */

import { chmodSync, existsSync, mkdirSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

const OWNER_TABLE_CANDIDATES = ['pi.things.store:pi.things.owner', 'pi.things:owner'];
const PERSONS_TABLE_CANDIDATES = ['pi.things.store:pi.things.persons', 'pi.things:persons'];
const MAX_OWNER_NAME_LEN = 200;
const PUBLIC_BASE_PLUGIN_DIRNAME = 'harness-cloud-public-base';

export function normalizeOwnerName(raw) {
  if (typeof raw !== 'string') return '';
  const cleaned = raw
    .replace(/[\x00-\x1f\x7f]+/g, ' ')
    .replace(/\s+/g, ' ')
    .trim();
  if (!cleaned) return '';
  return cleaned.length > MAX_OWNER_NAME_LEN ? cleaned.slice(0, MAX_OWNER_NAME_LEN).trim() : cleaned;
}

export function resolveRoamConfigDir(env = process.env) {
  const home = env.HOME || '/home/harness';
  const configHome = env.XDG_CONFIG_HOME || join(home, '.config');
  return join(configHome, 'pi', 'server', 'default');
}

export function resolveRoamStorePath(env = process.env) {
  const home = env.HOME || '/home/harness';
  const dataHome = env.XDG_DATA_HOME || join(home, '.local', 'share');
  return join(dataHome, 'pi', 'pis', 'default', 'server', 'store.sqlite');
}

export function resolveRoamOwnerSyncStatePath(env = process.env) {
  return join(resolveRoamConfigDir(env), '.dsh-cloud-owner-sync.json');
}

function readJsonOrNull(filePath) {
  if (!filePath || !existsSync(filePath)) return null;
  try {
    const parsed = JSON.parse(readFileSync(filePath, 'utf8'));
    return parsed && typeof parsed === 'object' ? parsed : null;
  } catch {
    return null;
  }
}

function writeFileAtomic(filePath, content, mode = 0o600) {
  const parent = dirname(filePath);
  mkdirSync(parent, { recursive: true, mode: 0o700 });
  const tmpPath = `${filePath}.tmp.${process.pid}.${Date.now()}`;
  try {
    writeFileSync(tmpPath, content, { mode });
    renameSync(tmpPath, filePath);
  } catch (err) {
    try {
      rmSync(tmpPath, { force: true });
    } catch {
      // ignore cleanup error
    }
    throw err;
  }
  try {
    chmodSync(filePath, mode);
  } catch {
    // ignore chmod error on non-POSIX filesystems
  }
}

function writeStateAtomic(statePath, desiredName) {
  if (!statePath) return;
  writeFileAtomic(
    statePath,
    JSON.stringify({ lastSyncedName: desiredName, syncedAt: new Date().toISOString() }, null, 2) + '\n',
    0o600,
  );
}

function ensurePrivateStorePerms(storePath) {
  for (const file of [storePath, `${storePath}-wal`, `${storePath}-shm`]) {
    if (!existsSync(file)) continue;
    try {
      chmodSync(file, 0o600);
    } catch {
      // ignore chmod failures on restricted filesystems
    }
  }
}

function resolveRoamTables(db) {
  const candidates = [...OWNER_TABLE_CANDIDATES, ...PERSONS_TABLE_CANDIDATES];
  const placeholders = candidates.map(() => '?').join(', ');
  const rows = db
    .prepare(`SELECT name FROM sqlite_master WHERE type = 'table' AND name IN (${placeholders})`)
    .all(...candidates);
  const existing = new Set(rows.map((r) => r.name));
  const ownerTable = OWNER_TABLE_CANDIDATES.find((name) => existing.has(name)) || '';
  const personsTable = PERSONS_TABLE_CANDIDATES.find((name) => existing.has(name)) || '';
  if (!ownerTable || !personsTable) return null;
  return { ownerTable, personsTable };
}

/**
 * Reports whether Pi Roam's store.sqlite exists and has already seeded the owner person row.
 */
export function hasRoamOwnerRow(storePath) {
  if (!storePath || !existsSync(storePath)) return false;
  let db;
  try {
    db = new DatabaseSync(storePath, { readOnly: true });
    try {
      db.exec('PRAGMA busy_timeout = 5000');
    } catch {
      // ignore if pragma not applicable
    }
    const tables = resolveRoamTables(db);
    if (!tables) return false;
    const ownerRow = db.prepare(`SELECT person FROM "${tables.ownerTable}" WHERE mark = 'owner'`).get();
    if (!ownerRow || typeof ownerRow.person !== 'string' || !ownerRow.person) return false;
    const personRow = db.prepare(`SELECT name FROM "${tables.personsTable}" WHERE person = ?`).get(ownerRow.person);
    return Boolean(personRow && typeof personRow.name === 'string');
  } catch {
    return false;
  } finally {
    if (db) {
      try {
        db.close();
      } catch {
        // ignore close errors
      }
    }
  }
}

/**
 * Smart-syncs the Pi Roam owner person's display name in a closed `store.sqlite`:
 * - Migrates legacy/fresh "Harness" (no state file) to `desiredName`.
 * - Updates when platform `desiredName` changes relative to `state.lastSyncedName`.
 * - Preserves manual renames done inside Pi Roam UI when platform `desiredName` has not changed.
 */
export function syncRoamOwnerName({ storePath, statePath, desiredName }) {
  const desired = normalizeOwnerName(desiredName);
  if (!desired) {
    return { status: 'skipped-empty' };
  }
  if (!storePath || !existsSync(storePath)) {
    return { status: 'missing-db' };
  }

  let db;
  let result;
  try {
    db = new DatabaseSync(storePath);
    db.exec('PRAGMA busy_timeout = 5000');
    const tables = resolveRoamTables(db);
    if (!tables) {
      return { status: 'schema-unavailable' };
    }
    const ownerRow = db.prepare(`SELECT person FROM "${tables.ownerTable}" WHERE mark = 'owner'`).get();
    if (!ownerRow || typeof ownerRow.person !== 'string' || !ownerRow.person) {
      return { status: 'owner-missing' };
    }
    const personRow = db.prepare(`SELECT name FROM "${tables.personsTable}" WHERE person = ?`).get(ownerRow.person);
    if (!personRow || typeof personRow.name !== 'string') {
      return { status: 'owner-missing' };
    }

    const currentName = personRow.name;
    const prevState = readJsonOrNull(statePath);
    const lastSyncedName = typeof prevState?.lastSyncedName === 'string' ? prevState.lastSyncedName : '';

    if (currentName === desired) {
      if (lastSyncedName !== desired) {
        writeStateAtomic(statePath, desired);
      }
      result = { status: 'already-matched', person: ownerRow.person, name: currentName };
    } else if (lastSyncedName === desired) {
      result = {
        status: 'preserved-manual-rename',
        person: ownerRow.person,
        currentName,
        desiredName: desired,
      };
    } else {
      db.exec('BEGIN IMMEDIATE');
      try {
        db.prepare(`UPDATE "${tables.personsTable}" SET name = ?, "$v" = "$v" + 1 WHERE person = ?`).run(
          desired,
          ownerRow.person,
        );
        db.exec('COMMIT');
      } catch (err) {
        try {
          db.exec('ROLLBACK');
        } catch {
          // ignore rollback error
        }
        throw err;
      }
      try {
        db.exec('PRAGMA wal_checkpoint(TRUNCATE)');
      } catch {
        // ignore if DB is not in WAL mode
      }
      result = {
        status: 'updated',
        person: ownerRow.person,
        previousName: currentName,
        name: desired,
      };
    }
  } finally {
    if (db) {
      try {
        db.close();
      } catch {
        // ignore close error
      }
    }
    ensurePrivateStorePerms(storePath);
  }

  if (result && result.status === 'updated') {
    writeStateAtomic(statePath, desired);
  }
  return result;
}

function normalizePublicBase(raw) {
  if (typeof raw !== 'string') return '';
  const trimmed = raw.trim().replace(/\/+$/, '');
  if (!trimmed) return '';
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return '';
    return trimmed;
  } catch {
    return '';
  }
}

/**
 * Installs, updates, or removes the lightweight `harnesscloud.public-base` Pi Roam plugin so
 * Pi Roam's native "Copy invite link" and "Copy link" emit single-domain `/r/<tenant>/...` URLs.
 */
export function syncRoamPublicBasePlugin({ configDir, publicBase }) {
  if (!configDir) return { status: 'skipped' };
  const pluginsRoot = join(configDir, 'plugins');
  const pluginDir = join(pluginsRoot, PUBLIC_BASE_PLUGIN_DIRNAME);
  const normalized = normalizePublicBase(publicBase);

  if (!normalized) {
    if (existsSync(pluginDir)) {
      rmSync(pluginDir, { recursive: true, force: true });
      return { status: 'removed' };
    }
    return { status: 'absent' };
  }

  mkdirSync(pluginsRoot, { recursive: true, mode: 0o700 });
  mkdirSync(pluginDir, { recursive: true, mode: 0o700 });
  try {
    chmodSync(pluginsRoot, 0o700);
    chmodSync(pluginDir, 0o700);
  } catch {
    // ignore chmod failure on non-POSIX filesystems
  }

  const manifest =
    JSON.stringify(
      {
        name: 'harnesscloud.public-base',
        version: '1.0.0',
        title: 'Harness Cloud Public Address',
        description: 'Publishes the single-domain Harness Cloud invite and share URL prefix for this Pi instance.',
      },
      null,
      2,
    ) + '\n';

  const pluginTs = [
    'import { plugin } from "@earendil-works/pi-roam/v1";',
    'export const harnessCloudPublicBasePlugin = plugin("harnesscloud.public-base");',
    '',
  ].join('\n');

  const joinUrl = `${normalized}/_pi-roam/invite`;
  const serverTs = [
    'import { constant, contribute, defineFacet } from "@earendil-works/pi-roam/v1";',
    'import { PublicAddresses } from "@earendil-works/pi-roam/v1/server";',
    'import { harnessCloudPublicBasePlugin } from "./plugin.ts";',
    '',
    'const PUBLIC_ADDRESS = {',
    '  kind: "relay" as const,',
    `  base: ${JSON.stringify(normalized)},`,
    `  joinUrl: ${JSON.stringify(joinUrl)},`,
    '};',
    '',
    'export default defineFacet((host) => {',
    '  contribute(host, harnessCloudPublicBasePlugin.id("address"), (self) => {',
    '    self.contribute(PublicAddresses, constant(PUBLIC_ADDRESS));',
    '  });',
    '});',
    '',
  ].join('\n');

  const packageJson =
    JSON.stringify(
      {
        name: 'harnesscloud-public-base',
        version: '1.0.0',
        private: true,
        type: 'module',
        peerDependencies: {
          '@earendil-works/pi-roam': '*',
        },
      },
      null,
      2,
    ) + '\n';

  const readmeMd = [
    '# Harness Cloud Public Address',
    '',
    'Publishes the single-domain Harness Cloud base and invite URL prefix (`PublicAddresses`) for this Pi Roam instance.',
    '',
  ].join('\n');

  writeFileAtomic(join(pluginDir, 'package.json'), packageJson, 0o600);
  writeFileAtomic(join(pluginDir, 'README.md'), readmeMd, 0o600);
  writeFileAtomic(join(pluginDir, 'plugin.json'), manifest, 0o600);
  writeFileAtomic(join(pluginDir, 'plugin.ts'), pluginTs, 0o600);
  writeFileAtomic(join(pluginDir, 'server.ts'), serverTs, 0o600);
  return { status: 'synced', base: normalized, joinUrl };
}
