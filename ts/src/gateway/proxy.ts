import http, { type IncomingMessage, type ServerResponse } from 'node:http';
import type { Duplex } from 'node:stream';
import {
  ADMIN_COOKIE_NAME,
  SESSION_COOKIE_NAME,
  isCrossSiteRequest,
  validateTenantId,
  type Authenticator,
} from '../auth/auth.js';
import { collectHopByHopHeaders, headerFirst, writeRedirect, writeTextError } from '../http-utils.js';
import {
  GATEWAY_SECRET_HEADER,
  GUEST_STATUS_PATH,
  type ActiveInstance,
  type OrchestratorManager,
} from '../orchestrator/manager.js';
import { serveWakingPage } from './waking-page.js';
import { WsFrameActivityTracker } from './ws-tracker.js';

export class GatewayProxy {
  private readonly auth: Authenticator;
  private readonly manager: OrchestratorManager;
  private readonly isPublicHttps: boolean;
  private wakeHoldTimeoutMs: number;

  constructor(
    auth: Authenticator,
    manager: OrchestratorManager,
    isPublicHttps: boolean,
    wakeHoldTimeoutMs: number,
  ) {
    this.auth = auth;
    this.manager = manager;
    this.isPublicHttps = isPublicHttps;
    this.wakeHoldTimeoutMs = wakeHoldTimeoutMs > 0 ? wakeHoldTimeoutMs : 25_000;
  }

  setWakeHoldTimeout(ms: number): void {
    if (ms > 0) {
      this.wakeHoldTimeoutMs = ms;
    }
  }

  async serveRoot(req: IncomingMessage, res: ServerResponse): Promise<void> {
    const parsedUrl = new URL(req.url ?? '/', 'http://localhost');
    if (parsedUrl.pathname !== '/') {
      writeTextError(res, 404, '404 page not found');
      return;
    }
    try {
      const principal = await this.auth.authenticateRequest(req);
      writeRedirect(res, `/u/${principal.tenantId}/`, 302);
    } catch {
      writeRedirect(res, '/auth/login', 302);
    }
  }

  async serveTenant(req: IncomingMessage, res: ServerResponse): Promise<void> {
    const rawUrl = req.url ?? '/';
    const qIdx = rawUrl.indexOf('?');
    const rawPath = qIdx >= 0 ? rawUrl.slice(0, qIdx) : rawUrl;
    const rawQuery = qIdx >= 0 ? rawUrl.slice(qIdx + 1) : '';

    if (!rawPath.startsWith('/u/')) {
      writeTextError(res, 404, '404 page not found');
      return;
    }

    const rest = rawPath.slice('/u/'.length);
    const slash = rest.indexOf('/');
    const tenantId = slash < 0 ? rest : rest.slice(0, slash);
    const strippedPath = slash < 0 ? '' : rest.slice(slash);

    try {
      validateTenantId(tenantId);
    } catch {
      writeTextError(res, 400, 'invalid tenant path');
      return;
    }

    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      if (wantsHtml(req)) {
        writeRedirect(res, '/auth/login', 302);
        return;
      }
      writeTextError(res, 401, 'authentication required');
      return;
    }

    if (principal.tenantId !== tenantId) {
      writeTextError(res, 403, 'forbidden: tenant mismatch');
      return;
    }

    // Bare mount /u/<tenant> MUST redirect to /u/<tenant>/ so <base href="./"> anchors cleanly.
    if (slash < 0) {
      const target = rawQuery ? `/u/${tenantId}/?${rawQuery}` : `/u/${tenantId}/`;
      writeRedirect(res, target, 302);
      return;
    }

    // Block external browser access to the internal orchestrator status probe route.
    if (strippedPath === GUEST_STATUS_PATH) {
      writeTextError(res, 404, '404 page not found');
      return;
    }

    if (isWebSocketUpgrade(req)) {
      if (req.method !== 'GET') {
        writeTextError(res, 405, 'websocket upgrade requires GET');
        return;
      }
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-origin websocket rejected');
        return;
      }
      writeTextError(res, 426, 'upgrade required');
      return;
    }

    let inst = this.manager.getRunning(tenantId);
    if (!inst) {
      if ((strippedPath === '/' || strippedPath === '/index.html') && wantsHtml(req)) {
        void this.manager.ensureRunning(tenantId).catch(() => {});
        serveWakingPage(res, tenantId);
        return;
      }

      const holdController = new AbortController();
      const timer = setTimeout(() => holdController.abort(new Error('wake hold timeout')), this.wakeHoldTimeoutMs);
      const onClose = () => {
        if (!res.writableEnded) holdController.abort(new Error('client disconnected'));
      };
      res.once('close', onClose);
      try {
        inst = await this.manager.ensureRunning(tenantId, holdController.signal);
      } catch (err) {
        if (!res.writableEnded) {
          res.setHeader('Retry-After', '3');
          writeTextError(res, 503, `instance waking; retry shortly: ${(err as Error).message}`);
        }
        return;
      } finally {
        clearTimeout(timer);
        res.removeListener('close', onClose);
      }
    }

    this.proxyHttp(req, res, tenantId, strippedPath, rawQuery, inst);
  }

  async handleUpgrade(req: IncomingMessage, clientSocket: Duplex, head: Buffer): Promise<void> {
    const rawUrl = req.url ?? '/';
    const qIdx = rawUrl.indexOf('?');
    const rawPath = qIdx >= 0 ? rawUrl.slice(0, qIdx) : rawUrl;
    const rawQuery = qIdx >= 0 ? rawUrl.slice(qIdx + 1) : '';

    if (!rawPath.startsWith('/u/')) {
      writeRawHttpError(clientSocket, 404, 'Not Found', '404 page not found');
      return;
    }

    const rest = rawPath.slice('/u/'.length);
    const slash = rest.indexOf('/');
    const tenantId = slash < 0 ? rest : rest.slice(0, slash);
    const strippedPath = slash < 0 ? '' : rest.slice(slash);

    try {
      validateTenantId(tenantId);
    } catch {
      writeRawHttpError(clientSocket, 400, 'Bad Request', 'invalid tenant path');
      return;
    }

    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      writeRawHttpError(clientSocket, 401, 'Unauthorized', 'authentication required');
      return;
    }

    if (principal.tenantId !== tenantId) {
      writeRawHttpError(clientSocket, 403, 'Forbidden', 'forbidden: tenant mismatch');
      return;
    }

    if (slash < 0) {
      const target = rawQuery ? `/u/${tenantId}/?${rawQuery}` : `/u/${tenantId}/`;
      clientSocket.write(
        `HTTP/1.1 302 Found\r\nLocation: ${target}\r\nConnection: close\r\nContent-Length: 0\r\n\r\n`,
      );
      clientSocket.destroy();
      return;
    }

    if (strippedPath === GUEST_STATUS_PATH) {
      writeRawHttpError(clientSocket, 404, 'Not Found', '404 page not found');
      return;
    }

    if (!isWebSocketUpgrade(req)) {
      writeRawHttpError(clientSocket, 400, 'Bad Request', 'expected websocket upgrade');
      return;
    }

    if (req.method !== 'GET') {
      writeRawHttpError(clientSocket, 405, 'Method Not Allowed', 'websocket upgrade requires GET');
      return;
    }

    if (isCrossSiteRequest(req)) {
      writeRawHttpError(clientSocket, 403, 'Forbidden', 'cross-origin websocket rejected');
      return;
    }

    // Never wake a stopped instance on a bare WebSocket upgrade so scale-to-zero stays effective.
    const inst = this.manager.getRunning(tenantId);
    if (!inst) {
      writeRawHttpError(
        clientSocket,
        503,
        'Service Unavailable',
        'instance stopped; reload or send an HTTP request to wake',
        { 'Retry-After': '5' },
      );
      return;
    }

    let upstreamSocket;
    try {
      upstreamSocket = await inst.handle.dialRaw();
    } catch {
      void this.manager.evictIfUnhealthy(tenantId, inst);
      writeRawHttpError(clientSocket, 502, 'Bad Gateway', 'upstream websocket dial failed');
      return;
    }

    upstreamSocket.setNoDelay(true);
    if ('setNoDelay' in clientSocket && typeof (clientSocket as { setNoDelay?: unknown }).setNoDelay === 'function') {
      (clientSocket as { setNoDelay: (noDelay: boolean) => void }).setNoDelay(true);
    }
    this.manager.touchTraffic(tenantId);

    // Reconstruct the HTTP/1.1 upgrade request with stripped path, preserved Host, and scrubbed headers.
    const outPath = rawQuery ? `${strippedPath}?${rawQuery}` : strippedPath;
    const rawHeaders = buildUpgradeHeaderLines(req, inst.gatewaySecret);
    const requestHead = `GET ${outPath} HTTP/1.1\r\n${rawHeaders.join('\r\n')}\r\n\r\n`;

    const clientTracker = new WsFrameActivityTracker(false);
    const upstreamTracker = new WsFrameActivityTracker(true);

    let closed = false;
    const teardown = () => {
      if (closed) return;
      closed = true;
      clientSocket.destroy();
      upstreamSocket.destroy();
    };

    clientSocket.on('error', teardown);
    upstreamSocket.on('error', teardown);
    clientSocket.on('end', teardown);
    upstreamSocket.on('end', teardown);
    clientSocket.on('close', teardown);
    upstreamSocket.on('close', teardown);

    upstreamSocket.write(requestHead);

    let lastClientTouch = 0;
    let lastUpstreamTouch = 0;
    const maybeTouchClient = (chunk: Buffer) => {
      if (clientTracker.feed(chunk)) {
        const now = Date.now();
        if (now - lastClientTouch >= 5_000) {
          lastClientTouch = now;
          this.manager.touchTraffic(tenantId);
        }
      }
    };
    const maybeTouchUpstream = (chunk: Buffer) => {
      if (upstreamTracker.feed(chunk)) {
        const now = Date.now();
        if (now - lastUpstreamTouch >= 5_000) {
          lastUpstreamTouch = now;
          this.manager.touchTraffic(tenantId);
        }
      }
    };

    if (head && head.length > 0) {
      if (clientTracker.feed(head)) {
        lastClientTouch = Date.now();
        this.manager.touchTraffic(tenantId);
      }
      upstreamSocket.write(head);
    }

    clientSocket.on('data', (chunk: Buffer) => {
      if (closed) return;
      const ok = upstreamSocket.write(chunk);
      if (!ok) {
        clientSocket.pause();
        upstreamSocket.once('drain', () => {
          if (!closed) clientSocket.resume();
        });
      }
      maybeTouchClient(chunk);
    });

    upstreamSocket.on('data', (chunk: Buffer) => {
      if (closed) return;
      const ok = clientSocket.write(chunk);
      if (!ok) {
        upstreamSocket.pause();
        clientSocket.once('drain', () => {
          if (!closed) upstreamSocket.resume();
        });
      }
      maybeTouchUpstream(chunk);
    });
  }

  private proxyHttp(
    req: IncomingMessage,
    res: ServerResponse,
    tenantId: string,
    strippedPath: string,
    rawQuery: string,
    inst: ActiveInstance,
  ): void {
    let targetUrl: URL;
    try {
      targetUrl = new URL(inst.handle.endpoint);
    } catch {
      writeTextError(res, 502, 'invalid upstream endpoint');
      return;
    }

    const prefix = `/u/${tenantId}/`;
    const outPath = rawQuery ? `${strippedPath}?${rawQuery}` : strippedPath;
    const outHeaders = prepareUpstreamHeaders(req.headers, inst.gatewaySecret);
    // Preserve browser-facing Host so DSH Connection trustedHosts validation passes.
    if (req.headers.host) {
      outHeaders.host = req.headers.host;
    }

    let clientAborted = false;
    res.once('close', () => {
      if (!res.writableEnded) {
        clientAborted = true;
        upReq.destroy();
      }
    });

    const upReq = http.request(
      {
        hostname: targetUrl.hostname,
        port: targetUrl.port || 80,
        method: req.method ?? 'GET',
        path: outPath,
        agent: inst.handle.agent,
        headers: outHeaders,
      },
      (upRes) => {
        this.manager.touchTraffic(tenantId);

        const skipResp = collectHopByHopHeaders(upRes.headers);
        const respHeaders: http.OutgoingHttpHeaders = {};
        for (const [k, v] of Object.entries(upRes.headers)) {
          if (v === undefined) continue;
          const lower = k.toLowerCase();
          if (skipResp.has(lower)) continue;
          if (lower === 'set-cookie') {
            const rewritten = rewriteSetCookies(
              Array.isArray(v) ? v : [String(v)],
              prefix,
              this.isPublicHttps,
            );
            if (rewritten.length > 0) {
              respHeaders['set-cookie'] = rewritten;
            }
            continue;
          }
          if (lower === 'location') {
            const rawLoc = Array.isArray(v) ? v[0] : String(v);
            respHeaders.location = rewriteLocationHeader(rawLoc, prefix);
            continue;
          }
          respHeaders[k] = v;
        }

        res.writeHead(upRes.statusCode ?? 502, upRes.statusMessage, respHeaders);
        res.flushHeaders();
        upRes.pipe(res);
      },
    );

    upReq.on('error', () => {
      if (!clientAborted) {
        void this.manager.evictIfUnhealthy(tenantId, inst);
      }
      if (!res.headersSent) {
        writeTextError(res, 502, 'upstream instance unavailable');
      } else if (!res.writableEnded) {
        res.end();
      }
    });

    req.pipe(upReq);
  }
}

export function prepareUpstreamHeaders(
  incoming: http.IncomingHttpHeaders,
  gatewaySecret: string,
): http.OutgoingHttpHeaders {
  const skip = collectHopByHopHeaders(incoming);
  const out: http.OutgoingHttpHeaders = {};
  for (const [k, v] of Object.entries(incoming)) {
    if (v === undefined) continue;
    const lower = k.toLowerCase();
    if (skip.has(lower)) continue;
    if (lower.startsWith('x-dsh-cloud-')) continue;
    if (lower === 'authorization') continue;
    if (lower === 'cookie') {
      const cleaned = stripCloudCookies(Array.isArray(v) ? v : [String(v)]);
      if (cleaned) {
        out.cookie = cleaned;
      }
      continue;
    }
    out[k] = v;
  }
  out[GATEWAY_SECRET_HEADER] = gatewaySecret;
  return out;
}

export function stripCloudCookies(rawCookies: string[]): string {
  const kept: string[] = [];
  for (const headerVal of rawCookies) {
    for (const part of headerVal.split(';')) {
      const trimmed = part.trim();
      if (!trimmed) continue;
      const eq = trimmed.indexOf('=');
      const name = (eq >= 0 ? trimmed.slice(0, eq) : trimmed).trim();
      if (name === SESSION_COOKIE_NAME || name === ADMIN_COOKIE_NAME) {
        continue;
      }
      kept.push(trimmed);
    }
  }
  return kept.join('; ');
}

export function rewriteLocationHeader(rawLoc: string, tenantPrefix: string): string {
  const loc = rawLoc.trim();
  if (!loc || !loc.startsWith('/') || loc.startsWith('//')) {
    return rawLoc;
  }
  const trimmedPrefix = tenantPrefix.replace(/\/+$/, '');
  if (loc === trimmedPrefix || loc.startsWith(tenantPrefix)) {
    return loc;
  }
  return trimmedPrefix + loc;
}

export function rewriteSetCookies(
  rawEntries: string[],
  tenantPrefix: string,
  secure: boolean,
): string[] {
  const out: string[] = [];
  for (const entry of rawEntries) {
    const parts = entry.split(';');
    if (parts.length === 0) continue;
    const first = parts[0].trim();
    const eq = first.indexOf('=');
    const cookieName = (eq >= 0 ? first.slice(0, eq) : first).trim();
    if (!cookieName || cookieName === SESSION_COOKIE_NAME || cookieName === ADMIN_COOKIE_NAME) {
      continue;
    }

    const filtered: string[] = [parts[0]];
    let hasPath = false;
    let hasSecure = false;
    for (let i = 1; i < parts.length; i++) {
      const trimmed = parts[i].trim();
      const lower = trimmed.toLowerCase();
      if (lower.startsWith('domain=')) {
        continue;
      }
      if (lower.startsWith('path=')) {
        if (!hasPath) {
          filtered.push(` Path=${tenantPrefix}`);
          hasPath = true;
        }
        continue;
      }
      if (lower === 'secure') {
        hasSecure = true;
      }
      filtered.push(parts[i]);
    }
    if (!hasPath) {
      filtered.push(` Path=${tenantPrefix}`);
    }
    if (secure && !hasSecure) {
      filtered.push(' Secure');
    }
    out.push(filtered.join(';'));
  }
  return out;
}

function buildUpgradeHeaderLines(req: IncomingMessage, gatewaySecret: string): string[] {
  const lines: string[] = [];
  const raw = req.rawHeaders;
  const cookieValues: string[] = [];
  let hasHost = false;

  for (let i = 0; i + 1 < raw.length; i += 2) {
    const k = raw[i];
    const v = raw[i + 1];
    const lower = k.toLowerCase();
    if (lower.startsWith('x-dsh-cloud-')) continue;
    if (lower === 'authorization') continue;
    if (lower === 'content-length' || lower === 'transfer-encoding') continue;
    if (lower === 'cookie') {
      cookieValues.push(v);
      continue;
    }
    if (lower === 'host') {
      hasHost = true;
    }
    lines.push(`${k}: ${v}`);
  }

  if (!hasHost && req.headers.host) {
    lines.unshift(`Host: ${req.headers.host}`);
  }
  const cleanedCookies = stripCloudCookies(cookieValues);
  if (cleanedCookies) {
    lines.push(`Cookie: ${cleanedCookies}`);
  }
  lines.push(`${GATEWAY_SECRET_HEADER}: ${gatewaySecret}`);
  return lines;
}

function writeRawHttpError(
  socket: Duplex,
  status: number,
  reason: string,
  message: string,
  extraHeaders: Record<string, string> = {},
): void {
  const body = `${message}\n`;
  const headers: string[] = [
    `HTTP/1.1 ${status} ${reason}`,
    'Content-Type: text/plain; charset=utf-8',
    `Content-Length: ${Buffer.byteLength(body, 'utf8')}`,
    'Connection: close',
  ];
  for (const [k, v] of Object.entries(extraHeaders)) {
    headers.push(`${k}: ${v}`);
  }
  socket.end(`${headers.join('\r\n')}\r\n\r\n${body}`, () => {
    socket.destroy();
  });
}

function wantsHtml(req: IncomingMessage): boolean {
  if (req.method !== 'GET' && req.method !== 'HEAD') {
    return false;
  }
  return headerFirst(req, 'accept').toLowerCase().includes('text/html');
}

function isWebSocketUpgrade(req: IncomingMessage): boolean {
  return (
    headerFirst(req, 'upgrade').toLowerCase() === 'websocket' &&
    headerFirst(req, 'connection').toLowerCase().includes('upgrade')
  );
}
