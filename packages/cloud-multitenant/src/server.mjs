/**
 * Runnable Solution 2 Resident Multi-Tenant DSH Host HTTP server (`--profile cloud-multitenant`).
 * Serves authenticated tenant requests directly behind harness-cloud Gateway with 0ms cold start,
 * tenant-scoped plugin HTTP route multiplexing, session persistence, and SandboxBroker delegation.
 * @module @deepseek-ai/dsh-cloud-multitenant/server
 */

import http from 'node:http';
import { CloudMultitenantAuth } from './auth.mjs';
import { TenantRealmManager } from './realm-manager.mjs';

function sendJSON(res, status, payload) {
  const raw = JSON.stringify(payload);
  res.writeHead(status, {
    'content-type': 'application/json; charset=utf-8',
    'content-length': String(Buffer.byteLength(raw)),
    'cache-control': 'no-store',
  });
  res.end(raw);
}

async function readJSONBody(req, maxBytes = 1024 * 1024) {
  const chunks = [];
  let total = 0;
  for await (const chunk of req) {
    total += chunk.length;
    if (total > maxBytes) throw new Error('request body too large');
    chunks.push(chunk);
  }
  const text = Buffer.concat(chunks).toString('utf8').trim();
  return text ? JSON.parse(text) : {};
}

export function createMultiTenantServer({
  hmacSecret,
  dataDir,
  publicBaseUrl = 'http://127.0.0.1:8090',
  brokerUrl = '',
  brokerHmacSecret = '',
  brokerFetchImpl,
  plugins,
  defaultEnabledPlugins = [],
  maxHydratedRealms = 64,
  realmIdleTtlMs = 240_000,
} = {}) {
  const auth = new CloudMultitenantAuth({ hmacSecret });
  const realms = new TenantRealmManager({
    dataDir,
    publicBaseUrl,
    brokerUrl,
    brokerHmacSecret: brokerHmacSecret || hmacSecret,
    brokerFetchImpl,
    plugins,
    maxHydratedRealms,
    realmIdleTtlMs,
  });

  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url || '/', 'http://127.0.0.1');
    const pathname = url.pathname;

    if (pathname === '/_multitenant/health') {
      sendJSON(res, 200, { ok: true, mode: 'cloud-multitenant' });
      return;
    }

    const authRes = auth.authenticateRequest({
      method: req.method,
      path: pathname,
      headers: req.headers,
    });
    if (!authRes.ok) {
      sendJSON(res, authRes.status, { error: authRes.error });
      return;
    }

    const { tenantId } = authRes.principal;
    if (!realms.guard.allowRpc(tenantId)) {
      sendJSON(res, 429, { error: 'tenant RPC rate limit exceeded' });
      return;
    }

    try {
      const realm = await realms.getOrHydrate(tenantId, { enabledPlugins: defaultEnabledPlugins });

      if (pathname === '/_multitenant/metrics') {
        sendJSON(res, 200, realms.snapshotMetrics());
        return;
      }

      if (pathname === '/api/boot') {
        sendJSON(res, 200, {
          tenantId,
          profile: 'cloud-multitenant',
          clientPlugins: realm.clientGraph(),
          tools: realm.scopedCtx.tools.list().map((t) => ({ name: t.name, track: t.track || 'A' })),
        });
        return;
      }

      if (pathname === '/api/sessions' && req.method === 'GET') {
        sendJSON(res, 200, { tenantId, sessions: realm.store.listSessions() });
        return;
      }

      if (pathname === '/api/sessions' && req.method === 'POST') {
        const body = await readJSONBody(req);
        if (!body.sessionId) {
          sendJSON(res, 400, { error: 'sessionId is required' });
          return;
        }
        realm.store.upsertSession({
          sessionId: String(body.sessionId),
          title: String(body.title || ''),
          presetId: String(body.presetId || 'default'),
          messages: Array.isArray(body.messages) ? body.messages : [],
        });
        realms.peers.broadcast(tenantId, { type: 'api-session/added', tenantId, sessionId: body.sessionId });
        sendJSON(res, 200, { ok: true, sessionId: body.sessionId });
        return;
      }

      if (pathname === '/api/tools/invoke' && req.method === 'POST') {
        const body = await readJSONBody(req);
        const tool = realm.scopedCtx.tools.get(body.name);
        if (!tool) {
          sendJSON(res, 404, { error: `tool not found: ${body.name}` });
          return;
        }
        const releaseTurn = realms.guard.acquireTurn(tenantId);
        if (!releaseTurn) {
          sendJSON(res, 429, { error: 'tenant max concurrent active turns reached' });
          return;
        }
        try {
          const result = await tool.execute(body.args || {}, { sessionId: body.sessionId || 'default' });
          sendJSON(res, 200, { ok: true, result });
        } finally {
          releaseTurn();
        }
        return;
      }

      // Check tenant-multiplexed community plugin HTTP routes (e.g. /_browser_bridge/admin).
      const pluginRoute = realms.webServerMux.matchHttpRoute(tenantId, pathname);
      if (pluginRoute) {
        await pluginRoute.handler(req, res);
        return;
      }

      sendJSON(res, 404, { error: 'route not found' });
    } catch (err) {
      sendJSON(res, 500, { error: err instanceof Error ? err.message : String(err) });
    }
  });

  return { server, realms, auth };
}
