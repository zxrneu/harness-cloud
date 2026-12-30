/**
 * Multi-tenant authentication & tenant-partitioned Peer / Event fan-out registry.
 * Replaces DSH's single global `{ kind: 'owner' }` peer with `{ kind: 'owner', tenantId }`.
 * @module @deepseek-ai/dsh-cloud-multitenant/auth
 */

import { createHmac, timingSafeEqual } from 'node:crypto';

export const HEADER_TENANT_ID = 'x-dsh-tenant-id';
export const HEADER_USER_ID = 'x-dsh-user-id';
export const HEADER_TIMESTAMP = 'x-dsh-timestamp';
export const HEADER_SIGNATURE = 'x-dsh-signature';

const TENANT_ID_RE = /^[a-z0-9][a-z0-9_-]{0,62}$/;
const DEFAULT_MAX_SKEW_SEC = 300;

export function validateTenantId(tenantId) {
  return typeof tenantId === 'string' && TENANT_ID_RE.test(tenantId);
}

export function signGatewayHmac({ secret, method, path, tenantId, timestamp }) {
  const canonical = `${String(method || 'GET').toUpperCase()}\n${path}\n${tenantId}\n${timestamp}`;
  return createHmac('sha256', secret).update(canonical).digest('hex');
}

function readSingleHeader(headers, name) {
  if (!headers) return undefined;
  const val = typeof headers.get === 'function' ? headers.get(name) : headers[name];
  if (Array.isArray(val)) return undefined; // reject duplicated smuggled headers
  if (typeof val !== 'string' || val.includes(',')) return undefined;
  return val.trim();
}

export class CloudMultitenantAuth {
  constructor({ hmacSecret, maxSkewSeconds = DEFAULT_MAX_SKEW_SEC, nowSecFn = () => Math.floor(Date.now() / 1000) } = {}) {
    if (!hmacSecret || String(hmacSecret).trim().length < 16) {
      throw new Error('CloudMultitenantAuth: hmacSecret (>= 16 chars) is required');
    }
    this.hmacSecret = String(hmacSecret).trim();
    this.maxSkewSeconds = maxSkewSeconds;
    this.nowSecFn = nowSecFn;
  }

  authenticateRequest({ method = 'GET', path = '/', headers }) {
    const tenantId = readSingleHeader(headers, HEADER_TENANT_ID);
    const userId = readSingleHeader(headers, HEADER_USER_ID) || tenantId;
    const tsRaw = readSingleHeader(headers, HEADER_TIMESTAMP);
    const sigHex = readSingleHeader(headers, HEADER_SIGNATURE);

    if (!tenantId || !tsRaw || !sigHex) {
      return { ok: false, status: 401, error: 'missing multitenant HMAC authentication headers' };
    }
    if (!validateTenantId(tenantId)) {
      return { ok: false, status: 403, error: 'invalid tenantId format' };
    }
    const ts = Number.parseInt(tsRaw, 10);
    if (!Number.isFinite(ts) || String(ts) !== tsRaw) {
      return { ok: false, status: 401, error: 'invalid timestamp header' };
    }
    const skew = Math.abs(this.nowSecFn() - ts);
    if (skew > this.maxSkewSeconds) {
      return { ok: false, status: 401, error: 'expired HMAC timestamp' };
    }
    const expectedHex = signGatewayHmac({
      secret: this.hmacSecret,
      method,
      path,
      tenantId,
      timestamp: ts,
    });
    const gotBuf = Buffer.from(sigHex, 'hex');
    const expBuf = Buffer.from(expectedHex, 'hex');
    if (gotBuf.length !== expBuf.length || !timingSafeEqual(gotBuf, expBuf)) {
      return { ok: false, status: 401, error: 'invalid HMAC signature' };
    }
    return {
      ok: true,
      principal: { kind: 'owner', tenantId, userId },
    };
  }
}

/**
 * TenantPeerRegistry partitions connected WebSocket / SSE Peers and event broadcasts strictly
 * by tenantId so `api-session/*`, `approval/request`, and `settings/*` events NEVER leak across tenants.
 */
export class TenantPeerRegistry {
  constructor() {
    /** @type {Map<string, Set<{ id: string, principal: { kind: 'owner', tenantId: string }, send: (ev: any) => void }>>} */
    this.byTenant = new Map();
  }

  registerPeer(peer) {
    const tenantId = peer?.principal?.tenantId;
    if (!validateTenantId(tenantId)) {
      throw new Error(`TenantPeerRegistry: peer missing valid tenantId (${tenantId})`);
    }
    let bucket = this.byTenant.get(tenantId);
    if (!bucket) {
      bucket = new Set();
      this.byTenant.set(tenantId, bucket);
    }
    bucket.add(peer);
    return () => {
      bucket.delete(peer);
      if (bucket.size === 0) {
        this.byTenant.delete(tenantId);
      }
    };
  }

  listPeers(tenantId) {
    const bucket = this.byTenant.get(tenantId);
    return bucket ? [...bucket] : [];
  }

  /**
   * Strictly tenant-scoped broadcast (fixes upstream TypertGatewayService global owner fan-out).
   */
  broadcast(tenantId, event) {
    const bucket = this.byTenant.get(tenantId);
    if (!bucket) return 0;
    let delivered = 0;
    for (const peer of bucket) {
      if (peer.principal.tenantId !== tenantId) continue;
      peer.send(event);
      delivered += 1;
    }
    return delivered;
  }

  stats() {
    let totalPeers = 0;
    for (const bucket of this.byTenant.values()) totalPeers += bucket.size;
    return { connectedTenants: this.byTenant.size, totalPeers };
  }
}
