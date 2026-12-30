/**
 * HTTP/WebSocket client for harness-cloud SandboxBroker (/internal/sandbox/v1/*).
 * Supports both per-tenant Bearer dsh_bt_* auth (Solution 1 Slim Host) and
 * HMAC-SHA256 multi-tenant auth (Solution 2 Resident Multi-Tenant Host).
 * @module @deepseek-ai/dsh-sandbox-remote/client
 */

import { createHmac } from 'node:crypto';

export function signBrokerHmac({ secret, method, path, tenantId, timestamp }) {
  const canonical = `${String(method || 'GET').toUpperCase()}\n${path}\n${tenantId}\n${timestamp}`;
  return createHmac('sha256', secret).update(canonical).digest('hex');
}

export class SandboxBrokerError extends Error {
  constructor(message, { status = 500, code = 'BROKER_ERROR', detail } = {}) {
    super(message);
    this.name = 'SandboxBrokerError';
    this.status = status;
    this.code = code;
    this.detail = detail;
  }
}

export class SandboxBrokerClient {
  /**
   * @param {object} opts
   * @param {string} opts.baseUrl - e.g. http://127.0.0.1:18091
   * @param {string} [opts.bearerToken] - Solution 1 dsh_bt_* per-tenant token
   * @param {string} [opts.hmacSecret] - Solution 2 shared HMAC secret
   * @param {string} [opts.tenantId] - default tenantId
   * @param {typeof fetch} [opts.fetchImpl]
   */
  constructor(opts = {}) {
    if (!opts.baseUrl) {
      throw new Error('SandboxBrokerClient: baseUrl is required');
    }
    this.baseUrl = String(opts.baseUrl).replace(/\/+$/, '');
    this.bearerToken = opts.bearerToken ? String(opts.bearerToken).trim() : '';
    this.hmacSecret = opts.hmacSecret ? String(opts.hmacSecret).trim() : '';
    this.defaultTenantId = opts.tenantId ? String(opts.tenantId).trim() : '';
    this.fetchImpl = opts.fetchImpl || globalThis.fetch;
  }

  _authHeaders(method, pathname, tenantId) {
    const tid = tenantId || this.defaultTenantId;
    const headers = { 'content-type': 'application/json' };
    if (this.bearerToken) {
      headers.authorization = `Bearer ${this.bearerToken}`;
      if (tid) headers['x-dsh-tenant-id'] = tid;
      return headers;
    }
    if (this.hmacSecret) {
      if (!tid) throw new Error('SandboxBrokerClient: tenantId required for HMAC auth');
      const ts = Math.floor(Date.now() / 1000);
      headers['x-dsh-tenant-id'] = tid;
      headers['x-dsh-timestamp'] = String(ts);
      headers['x-dsh-signature'] = signBrokerHmac({
        secret: this.hmacSecret,
        method,
        path: pathname,
        tenantId: tid,
        timestamp: ts,
      });
      return headers;
    }
    throw new Error('SandboxBrokerClient: bearerToken or hmacSecret is required');
  }

  async _request(method, subPath, { tenantId, query, body, signal } = {}) {
    const pathname = `/internal/sandbox/v1/${subPath.replace(/^\/+/, '')}`;
    const url = new URL(`${this.baseUrl}${pathname}`);
    if (query) {
      for (const [k, v] of Object.entries(query)) {
        if (v !== undefined && v !== null && v !== '') {
          url.searchParams.set(k, String(v));
        }
      }
    }
    const headers = this._authHeaders(method, pathname, tenantId);
    const init = { method, headers, signal };
    if (body !== undefined) {
      init.body = JSON.stringify(body);
    } else {
      delete headers['content-type'];
    }
    const res = await this.fetchImpl(url, init);
    const text = await res.text();
    let parsed = null;
    if (text) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = { raw: text };
      }
    }
    if (!res.ok) {
      const msg = parsed?.error || parsed?.message || `broker ${method} ${pathname} failed (${res.status})`;
      throw new SandboxBrokerError(msg, {
        status: res.status,
        code: parsed?.code || 'BROKER_ERROR',
        detail: parsed,
      });
    }
    return parsed ?? {};
  }

  acquireLease({ tenantId, sessionId, scopes = [], ttlSeconds = 0, signal } = {}) {
    return this._request('POST', 'leases/acquire', {
      tenantId,
      body: { tenantId: tenantId || this.defaultTenantId, sessionId, scopes, ttlSeconds },
      signal,
    });
  }

  renewLease({ tenantId, leaseId, ttlSeconds = 0, signal } = {}) {
    return this._request('POST', 'leases/renew', {
      tenantId,
      body: { leaseId, ttlSeconds },
      signal,
    });
  }

  releaseLease({ tenantId, leaseId, signal } = {}) {
    return this._request('POST', 'leases/release', {
      tenantId,
      body: { leaseId },
      signal,
    });
  }

  getState({ tenantId, sessionId, signal } = {}) {
    return this._request('GET', 'state', {
      tenantId,
      query: { tenantId: tenantId || this.defaultTenantId, sessionId },
      signal,
    });
  }

  exec({ tenantId, leaseId, cmd, args = [], cwd, env, stdin, timeoutMs = 0, maxOutputBytes = 0, signal } = {}) {
    return this._request('POST', 'exec', {
      tenantId,
      body: {
        leaseId,
        cmd,
        args,
        cwd,
        env,
        stdin,
        timeoutMs,
        maxOutputBytes,
      },
      signal,
    });
  }

  kill({ tenantId, leaseId, pgid, graceMs = 200, signal } = {}) {
    return this._request('POST', 'kill', {
      tenantId,
      body: { leaseId, pgid, graceMs },
      signal,
    });
  }

  fsOp({ tenantId, leaseId, op, path, destPath, contentBase64, createParents, recursive, overwrite, offset, length, signal } = {}) {
    return this._request('POST', 'fs', {
      tenantId,
      body: {
        leaseId,
        op,
        path,
        destPath,
        contentBase64,
        createParents,
        recursive,
        overwrite,
        offset,
        length,
      },
      signal,
    });
  }

  promoteArtifact({ tenantId, leaseId, sandboxPath, filename, mimeType, signal } = {}) {
    return this._request('POST', 'artifacts/promote', {
      tenantId,
      body: { leaseId, sandboxPath, filename, mimeType },
      signal,
    });
  }

  discoverPorts({ tenantId, leaseId, signal } = {}) {
    return this._request('GET', 'ports', {
      tenantId,
      query: { tenantId: tenantId || this.defaultTenantId, leaseId },
      signal,
    });
  }

  ptyActivity({ tenantId, leaseId, ptyId, signal } = {}) {
    return this._request('GET', 'pty/activity', {
      tenantId,
      query: { leaseId, ptyId },
      signal,
    });
  }
}
