/**
 * RemoteSandboxExecutionBackend: DSH ExecutionBackend implementing 3-Tier Smart Routing:
 *  - Tier 1 (Pure Host): non-sandbox tools remain on host (0 sandbox cost).
 *  - Tier 2 (Cold Read-Only Fast Path): when sandbox is Paused/Destroyed and a host-visible
 *    POSIX workspaceRoot is configured, read/stat/listDir read directly without waking a sandbox.
 *  - Tier 3 (Sandbox Lease): mutating FS ops, subprocess.spawn, spillStore, and PTYs acquire a
 *    short-lived Tool Lease on SandboxBroker, inject cold-recreate drift notices when recreated=true,
 *    and cascade killProcessGroup on AbortSignal.
 * @module @deepseek-ai/dsh-sandbox-remote/backend
 */

import { lstat, readdir, readFile, realpath, stat } from 'node:fs/promises';
import { basename, join, posix, resolve, sep } from 'node:path';
import { randomUUID } from 'node:crypto';

export const COLD_RECREATE_DRIFT_NOTICE =
  '[Sandbox Notice: Execution sandbox was cold-recreated. /workspace files are intact, but /tmp and prior background processes were cleared.]';

function normalizeVirtualWorkspacePath(rawPath, workspaceVirtualRoot = '/workspace') {
  const cleanRoot = posix.normalize(workspaceVirtualRoot || '/workspace').replace(/\/+$/, '') || '/workspace';
  const input = String(rawPath || '').replaceAll('\\', '/').trim();
  const abs = input.startsWith('/') ? posix.normalize(input) : posix.normalize(posix.join(cleanRoot, 'default', input));
  if (abs === cleanRoot) {
    return { abs, inWorkspace: true, rel: '' };
  }
  if (abs.startsWith(`${cleanRoot}/`)) {
    return { abs, inWorkspace: true, rel: abs.slice(cleanRoot.length + 1) };
  }
  return { abs, inWorkspace: false, rel: '' };
}

async function resolveConfinedHostPath(hostWorkspaceRoot, relPath) {
  const rootReal = await realpath(hostWorkspaceRoot);
  const segments = relPath ? relPath.split('/').filter(Boolean) : [];
  let cur = rootReal;
  for (const seg of segments) {
    if (seg === '.' || seg === '..') {
      throw new Error(`path traversal rejected: ${relPath}`);
    }
    const next = join(cur, seg);
    const info = await lstat(next);
    if (info.isSymbolicLink()) {
      throw new Error(`symlink traversal rejected: ${relPath}`);
    }
    cur = next;
  }
  const resolved = resolve(cur);
  if (resolved !== rootReal && !resolved.startsWith(rootReal + sep)) {
    throw new Error(`path escaped workspace root: ${relPath}`);
  }
  return resolved;
}

export class RemoteSandboxExecutionBackend {
  /**
   * @param {object} opts
   * @param {import('./client.mjs').SandboxBrokerClient} opts.client
   * @param {string} opts.tenantId
   * @param {string} [opts.defaultSessionId='default']
   * @param {string} [opts.hostWorkspaceRoot] - optional host POSIX dir enabling Tier-2 cold read-only fast path
   * @param {string} [opts.virtualWorkspaceRoot='/workspace']
   * @param {number} [opts.defaultMaxOutputBytes=262144]
   * @param {number} [opts.leaseTtlSeconds=180]
   */
  constructor(opts = {}) {
    if (!opts.client) throw new Error('RemoteSandboxExecutionBackend: client is required');
    if (!opts.tenantId) throw new Error('RemoteSandboxExecutionBackend: tenantId is required');
    this.client = opts.client;
    this.tenantId = String(opts.tenantId);
    this.defaultSessionId = opts.defaultSessionId || 'default';
    this.hostWorkspaceRoot = opts.hostWorkspaceRoot ? resolve(opts.hostWorkspaceRoot) : '';
    this.virtualWorkspaceRoot = opts.virtualWorkspaceRoot || '/workspace';
    this.defaultMaxOutputBytes = opts.defaultMaxOutputBytes || 256 * 1024;
    this.leaseTtlSeconds = opts.leaseTtlSeconds || 180;

    /** @type {Map<string, { leaseId: string, sandboxId: string, recreatedPending: boolean, effectiveCwd: string }>} */
    this.sessions = new Map();
    this.metrics = {
      tier2FastReads: 0,
      tier3LeaseAcquires: 0,
      tier3ExecCalls: 0,
      tier3FsCalls: 0,
      coldRecreatesObserved: 0,
      artifactsPromoted: 0,
    };
  }

  async _canUseTier2FastRead(sessionId) {
    if (!this.hostWorkspaceRoot) return false;
    // If we currently hold an active lease locally, route through SandboxBroker to avoid split-brain cache divergence.
    if (this.sessions.has(sessionId)) return false;
    try {
      const stateRes = await this.client.getState({ tenantId: this.tenantId, sessionId });
      const st = String(stateRes?.state || stateRes?.sandbox?.state || '').toLowerCase();
      return st === '' || st === 'paused' || st === 'destroyed' || st === 'none' || st === 'cold';
    } catch {
      return false;
    }
  }

  async ensureLease(sessionId = this.defaultSessionId, { scopes = [], signal } = {}) {
    const sid = sessionId || this.defaultSessionId;
    const existing = this.sessions.get(sid);
    if (existing) {
      return existing;
    }
    this.metrics.tier3LeaseAcquires += 1;
    const res = await this.client.acquireLease({
      tenantId: this.tenantId,
      sessionId: sid,
      scopes,
      ttlSeconds: this.leaseTtlSeconds,
      signal,
    });
    const recreated = Boolean(res.recreated);
    if (recreated) {
      this.metrics.coldRecreatesObserved += 1;
    }
    const entry = {
      leaseId: res.leaseId,
      sandboxId: res.sandboxId,
      recreatedPending: recreated,
      effectiveCwd: res.effectiveCwd || posix.join(this.virtualWorkspaceRoot, 'default'),
    };
    this.sessions.set(sid, entry);
    return entry;
  }

  async releaseSessionLease(sessionId = this.defaultSessionId) {
    const sid = sessionId || this.defaultSessionId;
    const entry = this.sessions.get(sid);
    if (!entry) return;
    this.sessions.delete(sid);
    await this.client.releaseLease({ tenantId: this.tenantId, leaseId: entry.leaseId }).catch(() => {});
  }

  async dispose() {
    const sids = [...this.sessions.keys()];
    await Promise.all(sids.map((sid) => this.releaseSessionLease(sid)));
  }

  /**
   * FileSystem capability (ctx.fs) with Tier-2 cold read-only fast path and Tier-3 Sandbox RPC.
   */
  createFileSystem(sessionId = this.defaultSessionId) {
    const sid = sessionId || this.defaultSessionId;
    return {
      readText: async (targetPath, opts = {}) => {
        const norm = normalizeVirtualWorkspacePath(targetPath, this.virtualWorkspaceRoot);
        if (norm.inWorkspace && (await this._canUseTier2FastRead(sid))) {
          const hostPath = await resolveConfinedHostPath(this.hostWorkspaceRoot, norm.rel);
          this.metrics.tier2FastReads += 1;
          return readFile(hostPath, 'utf8');
        }
        const lease = await this.ensureLease(sid, { signal: opts.signal });
        this.metrics.tier3FsCalls += 1;
        const res = await this.client.fsOp({
          tenantId: this.tenantId,
          leaseId: lease.leaseId,
          op: 'read',
          path: norm.abs,
          signal: opts.signal,
        });
        return Buffer.from(res.contentBase64 || '', 'base64').toString('utf8');
      },

      stat: async (targetPath, opts = {}) => {
        const norm = normalizeVirtualWorkspacePath(targetPath, this.virtualWorkspaceRoot);
        if (norm.inWorkspace && (await this._canUseTier2FastRead(sid))) {
          const hostPath = await resolveConfinedHostPath(this.hostWorkspaceRoot, norm.rel);
          const st = await stat(hostPath);
          this.metrics.tier2FastReads += 1;
          return {
            path: norm.abs,
            name: basename(norm.abs),
            isDir: st.isDirectory(),
            isFile: st.isFile(),
            size: st.size,
            modTime: st.mtime.toISOString(),
          };
        }
        const lease = await this.ensureLease(sid, { signal: opts.signal });
        this.metrics.tier3FsCalls += 1;
        const res = await this.client.fsOp({
          tenantId: this.tenantId,
          leaseId: lease.leaseId,
          op: 'stat',
          path: norm.abs,
          signal: opts.signal,
        });
        return res.entry;
      },

      listDir: async (targetPath, opts = {}) => {
        const norm = normalizeVirtualWorkspacePath(targetPath, this.virtualWorkspaceRoot);
        if (norm.inWorkspace && (await this._canUseTier2FastRead(sid))) {
          const hostPath = await resolveConfinedHostPath(this.hostWorkspaceRoot, norm.rel);
          const dirents = await readdir(hostPath, { withFileTypes: true });
          this.metrics.tier2FastReads += 1;
          return dirents.map((d) => ({
            name: d.name,
            path: posix.join(norm.abs, d.name),
            isDir: d.isDirectory(),
            isSymlink: d.isSymbolicLink(),
          }));
        }
        const lease = await this.ensureLease(sid, { signal: opts.signal });
        this.metrics.tier3FsCalls += 1;
        const res = await this.client.fsOp({
          tenantId: this.tenantId,
          leaseId: lease.leaseId,
          op: 'list',
          path: norm.abs,
          signal: opts.signal,
        });
        return res.entries || [];
      },

      writeText: async (targetPath, text, opts = {}) => {
        const norm = normalizeVirtualWorkspacePath(targetPath, this.virtualWorkspaceRoot);
        const lease = await this.ensureLease(sid, { signal: opts.signal });
        this.metrics.tier3FsCalls += 1;
        const res = await this.client.fsOp({
          tenantId: this.tenantId,
          leaseId: lease.leaseId,
          op: 'write',
          path: norm.abs,
          contentBase64: Buffer.from(String(text), 'utf8').toString('base64'),
          createParents: opts.createParents !== false,
          signal: opts.signal,
        });
        return res.entry;
      },

      deleteFile: async (targetPath, opts = {}) => {
        const norm = normalizeVirtualWorkspacePath(targetPath, this.virtualWorkspaceRoot);
        const lease = await this.ensureLease(sid, { signal: opts.signal });
        this.metrics.tier3FsCalls += 1;
        await this.client.fsOp({
          tenantId: this.tenantId,
          leaseId: lease.leaseId,
          op: 'remove',
          path: norm.abs,
          recursive: Boolean(opts.recursive),
          signal: opts.signal,
        });
      },
    };
  }

  /**
   * Subprocess capability (ctx.subprocess) executing commands inside SandboxBroker with PGID kill & drift notices.
   */
  createSubprocess(sessionId = this.defaultSessionId) {
    const sid = sessionId || this.defaultSessionId;
    return {
      spawn: async (cmd, args = [], opts = {}) => {
        const lease = await this.ensureLease(sid, { scopes: opts.scopes || [], signal: opts.signal });
        this.metrics.tier3ExecCalls += 1;
        const res = await this.client.exec({
          tenantId: this.tenantId,
          leaseId: lease.leaseId,
          cmd,
          args,
          cwd: opts.cwd || lease.effectiveCwd,
          env: opts.env,
          stdin: opts.stdin,
          timeoutMs: opts.timeoutMs || 0,
          maxOutputBytes: opts.maxOutputBytes || this.defaultMaxOutputBytes,
          signal: opts.signal,
        });
        if (res.effectiveCwd) {
          lease.effectiveCwd = res.effectiveCwd;
        }
        if (Array.isArray(res.promotedArtifacts) && res.promotedArtifacts.length > 0) {
          this.metrics.artifactsPromoted += res.promotedArtifacts.length;
        }
        let stdout = res.stdout || '';
        if (lease.recreatedPending) {
          lease.recreatedPending = false;
          stdout = `${COLD_RECREATE_DRIFT_NOTICE}\n${stdout}`;
        }
        return {
          pid: res.pid,
          pgid: res.pgid,
          exitCode: res.exitCode ?? 0,
          stdout,
          stderr: res.stderr || '',
          truncated: Boolean(res.truncated),
          effectiveCwd: lease.effectiveCwd,
          promotedArtifacts: res.promotedArtifacts || [],
        };
      },

      killProcessGroup: async (pgid, graceMs = 200) => {
        const entry = this.sessions.get(sid);
        if (!entry || !pgid) return;
        await this.client.kill({ tenantId: this.tenantId, leaseId: entry.leaseId, pgid, graceMs });
      },
    };
  }

  /**
   * SpillStore capability (ctx.spillStore) writing oversized outputs inside the remote Sandbox (/tmp/dsh-spill/*)
   * so subsequent remote `read` / `grep` calls see the exact spilled path.
   */
  createSpillStore(sessionId = this.defaultSessionId) {
    const fs = this.createFileSystem(sessionId);
    return {
      writeSpill: async (content, ext = 'txt') => {
        const path = `/tmp/dsh-spill/${randomUUID()}.${ext}`;
        await fs.writeText(path, content, { createParents: true });
        return path;
      },
    };
  }

  /**
   * SandboxService capability (ctx.sandbox) reporting remote MicroVM/container isolation active.
   */
  createSandboxService() {
    return {
      mode: 'remote-sandbox-as-tool',
      tenantId: this.tenantId,
      isIsolated: () => true,
      getMetrics: () => ({ ...this.metrics }),
    };
  }
}
