import crypto from 'node:crypto';
import http, { type IncomingMessage, type ServerResponse } from 'node:http';
import https from 'node:https';
import path from 'node:path';
import zlib from 'node:zlib';
import { collectHopByHopHeaders, copyWithoutHopByHopHeaders } from '../http-utils.js';
import type { LlmProviderRecord, Store } from '../store/sqlite.js';

export interface TokenRecord {
  tenantId: string;
  token: string;
  issuedAt: Date;
  expiresAt: Date | null;
}

interface UsageBlock {
  total_tokens?: number;
  input_tokens?: number;
  output_tokens?: number;
  prompt_tokens?: number;
  completion_tokens?: number;
}

interface GeminiUsageMetadata {
  totalTokenCount?: number;
  promptTokenCount?: number;
  candidatesTokenCount?: number;
}

interface UsageEnvelope {
  usage?: UsageBlock;
  message?: { usage?: UsageBlock };
  response?: { usage?: UsageBlock };
  usageMetadata?: GeminiUsageMetadata;
}

export class UsageTap {
  private sseMode = false;
  private lineBuf = Buffer.alloc(0);
  private jsonBuf = Buffer.alloc(0);
  private jsonLimit = false;
  private maxTotal = 0;
  private maxInput = 0;
  private maxOutput = 0;

  observeChunk(chunk: Buffer, contentType: string): void {
    const MAX_SSE_LINE_BYTES = 256 * 1024;
    const MAX_JSON_BODY_BYTES = 2 * 1024 * 1024;

    if (!this.sseMode) {
      const ct = contentType.toLowerCase();
      const trimmedStart = trimLeadingWhitespace(chunk);
      if (
        ct.includes('text/event-stream') ||
        startsWithAscii(trimmedStart, 'event:') ||
        startsWithAscii(trimmedStart, 'data:')
      ) {
        this.sseMode = true;
        if (this.jsonBuf.length > 0) {
          this.lineBuf = Buffer.concat([this.lineBuf, this.jsonBuf]);
          this.jsonBuf = Buffer.alloc(0);
        }
      }
    }

    if (this.sseMode) {
      this.lineBuf = Buffer.concat([this.lineBuf, chunk]);
      for (;;) {
        const idx = this.lineBuf.indexOf(0x0a); // '\n'
        if (idx < 0) {
          if (this.lineBuf.length > MAX_SSE_LINE_BYTES) {
            this.lineBuf = Buffer.alloc(0);
          }
          return;
        }
        const line = this.lineBuf.subarray(0, idx).toString('utf8').trim();
        this.lineBuf = this.lineBuf.subarray(idx + 1);
        this.parseSseLine(line);
      }
    }

    if (!this.jsonLimit) {
      if (this.jsonBuf.length + chunk.length <= MAX_JSON_BODY_BYTES) {
        this.jsonBuf = Buffer.concat([this.jsonBuf, chunk]);
      } else {
        this.jsonBuf = Buffer.alloc(0);
        this.jsonLimit = true;
      }
    }
  }

  private parseSseLine(line: string): void {
    if (!line.startsWith('data:')) return;
    const payload = line.slice('data:'.length).trim();
    if (!payload || payload === '[DONE]' || !payload.startsWith('{')) return;
    this.parseUsageJson(payload);
  }

  private parseUsageJson(payload: string): void {
    let env: UsageEnvelope;
    try {
      env = JSON.parse(payload) as UsageEnvelope;
    } catch {
      return;
    }
    if (!env || typeof env !== 'object') return;
    this.recordUsageBlock(env.usage);
    if (env.message?.usage) {
      this.recordUsageBlock(env.message.usage);
    }
    if (env.response?.usage) {
      this.recordUsageBlock(env.response.usage);
    }
    if (env.usageMetadata) {
      const gm = env.usageMetadata;
      if (typeof gm.totalTokenCount === 'number' && gm.totalTokenCount > this.maxTotal) {
        this.maxTotal = gm.totalTokenCount;
      }
      if (typeof gm.promptTokenCount === 'number' && gm.promptTokenCount > this.maxInput) {
        this.maxInput = gm.promptTokenCount;
      }
      if (typeof gm.candidatesTokenCount === 'number' && gm.candidatesTokenCount > this.maxOutput) {
        this.maxOutput = gm.candidatesTokenCount;
      }
    }
  }

  private recordUsageBlock(u?: UsageBlock): void {
    if (!u || typeof u !== 'object') return;
    if (typeof u.total_tokens === 'number' && u.total_tokens > this.maxTotal) {
      this.maxTotal = u.total_tokens;
    }
    const input = Math.max(
      typeof u.input_tokens === 'number' ? u.input_tokens : 0,
      typeof u.prompt_tokens === 'number' ? u.prompt_tokens : 0,
    );
    if (input > this.maxInput) {
      this.maxInput = input;
    }
    const output = Math.max(
      typeof u.output_tokens === 'number' ? u.output_tokens : 0,
      typeof u.completion_tokens === 'number' ? u.completion_tokens : 0,
    );
    if (output > this.maxOutput) {
      this.maxOutput = output;
    }
  }

  observedTokens(): number {
    if (this.sseMode && this.lineBuf.length > 0) {
      this.parseSseLine(this.lineBuf.toString('utf8').trim());
      this.lineBuf = Buffer.alloc(0);
    } else if (this.jsonBuf.length > 0) {
      const trimmed = this.jsonBuf.toString('utf8').trim();
      if (trimmed.startsWith('{')) {
        this.parseUsageJson(trimmed);
      }
      this.jsonBuf = Buffer.alloc(0);
    }
    if (this.maxTotal > 0) {
      return this.maxTotal;
    }
    return this.maxInput + this.maxOutput;
  }
}

function trimLeadingWhitespace(buf: Buffer): Buffer {
  let i = 0;
  while (i < buf.length && (buf[i] === 0x20 || buf[i] === 0x09 || buf[i] === 0x0a || buf[i] === 0x0d)) {
    i++;
  }
  return buf.subarray(i);
}

function startsWithAscii(buf: Buffer, prefix: string): boolean {
  if (buf.length < prefix.length) return false;
  for (let i = 0; i < prefix.length; i++) {
    if (buf[i] !== prefix.charCodeAt(i)) return false;
  }
  return true;
}

function parseUpstreamUrl(raw: string): URL {
  const trimmed = raw.trim().replace(/\/+$/, '');
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    throw new Error(`llmproxy: invalid upstream URL ${JSON.stringify(raw)}`);
  }
  if ((parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || !parsed.host) {
    throw new Error(`llmproxy: invalid upstream URL ${JSON.stringify(raw)}`);
  }
  return parsed;
}

export class LlmProxy {
  private upstreamUrl: URL;
  private masterApiKey: string;
  private readonly store: Store | null;
  private readonly byToken = new Map<string, TokenRecord>();
  private readonly byTenant = new Map<string, string>();
  private providers = new Map<string, LlmProviderRecord>();

  constructor(upstreamBaseUrl: string, masterApiKey: string, store: Store | null) {
    this.upstreamUrl = parseUpstreamUrl(upstreamBaseUrl);
    this.masterApiKey = masterApiKey;
    this.store = store;
  }

  updateLegacyUpstream(upstreamBaseUrl: string, masterApiKey: string): void {
    this.upstreamUrl = parseUpstreamUrl(upstreamBaseUrl);
    this.masterApiKey = masterApiKey;
  }

  reloadProviders(): void {
    if (!this.store) return;
    const list = this.store.listLlmProviders();
    const next = new Map<string, LlmProviderRecord>();
    for (const rec of list) {
      next.set(rec.providerId, rec);
    }
    this.providers = next;
  }

  issueVirtualToken(tenantId: string, ttlMs = 0): string {
    const token = `dsh_vt_${crypto.randomBytes(32).toString('base64url')}`;
    const now = new Date();
    const expiresAt = ttlMs > 0 ? new Date(now.getTime() + ttlMs) : null;

    const prev = this.byTenant.get(tenantId);
    if (prev) {
      this.byToken.delete(prev);
    }
    this.byToken.set(token, {
      tenantId,
      token,
      issuedAt: now,
      expiresAt,
    });
    this.byTenant.set(tenantId, token);
    return token;
  }

  revokeTenant(tenantId: string): void {
    const prev = this.byTenant.get(tenantId);
    if (prev) {
      this.byToken.delete(prev);
      this.byTenant.delete(tenantId);
    }
  }

  recordUsage(tenantId: string, tokens: number): void {
    if (!this.store || tokens <= 0) return;
    try {
      this.store.addLlmTokens(tenantId, tokens);
    } catch {
      // ignore if tenant was deleted concurrently
    }
  }

  handleRequest(req: IncomingMessage, res: ServerResponse): void {
    const rawUrl = req.url ?? '/';
    const qIdx = rawUrl.indexOf('?');
    const rawPath = qIdx >= 0 ? rawUrl.slice(0, qIdx) : rawUrl;
    const rawQuery = qIdx >= 0 ? rawUrl.slice(qIdx + 1) : '';
    const searchParams = new URLSearchParams(rawQuery);

    const candidate = extractCandidateToken(req, searchParams);
    const tokenRec = this.verifyToken(candidate);
    if (!tokenRec) {
      writeJsonError(res, 401, 'invalid or revoked dsh-cloud virtual LLM token');
      return;
    }

    if (this.store) {
      try {
        const tenant = this.store.getTenant(tokenRec.tenantId);
        if (tenant.llmTokenQuota > 0 && tenant.llmTokensUsed >= tenant.llmTokenQuota) {
          writeJsonError(res, 429, 'tenant LLM token quota exceeded');
          return;
        }
      } catch {
        // tenant might not exist in standalone unit tests
      }
    }

    if (hasPathTraversal(rawPath)) {
      writeJsonError(res, 400, 'illegal path traversal in LLM proxy request');
      return;
    }

    let decodedPath: string;
    try {
      decodedPath = decodeURIComponent(rawPath);
    } catch {
      writeJsonError(res, 400, 'illegal path encoding in LLM proxy request');
      return;
    }
    if (hasPathTraversal(decodedPath)) {
      writeJsonError(res, 400, 'illegal path traversal in LLM proxy request');
      return;
    }

    const providerPrefix = '/internal/llm/p/';
    if (decodedPath.startsWith(providerPrefix)) {
      this.serveManagedProvider(req, res, tokenRec.tenantId, decodedPath.slice(providerPrefix.length), rawQuery);
      return;
    }

    if (decodedPath !== '/internal/llm' && !decodedPath.startsWith('/internal/llm/')) {
      writeJsonError(res, 404, 'invalid LLM proxy path');
      return;
    }

    if (this.masterApiKey === '') {
      writeJsonError(
        res,
        503,
        'platform upstream DEEPSEEK_API_KEY is not configured; ask an administrator to add an LLM in /admin or configure a BYOK key',
      );
      return;
    }

    const suffix = cleanSubpath(decodedPath.slice('/internal/llm'.length));
    const targetPath = joinUrlPath(this.upstreamUrl.pathname, suffix);
    const cleanedQuery = scrubVirtualTokenQuery(rawQuery);

    const headers = copyAndScrubHeaders(req.headers, this.upstreamUrl.host);
    headers.authorization = `Bearer ${this.masterApiKey}`;
    headers['x-api-key'] = this.masterApiKey;

    this.forwardStreaming(req, res, this.upstreamUrl, targetPath, cleanedQuery, headers, tokenRec.tenantId);
  }

  private serveManagedProvider(
    req: IncomingMessage,
    res: ServerResponse,
    tenantId: string,
    rest: string,
    rawQuery: string,
  ): void {
    const slash = rest.indexOf('/');
    const providerId = slash < 0 ? rest : rest.slice(0, slash);
    const suffix = slash < 0 ? '' : rest.slice(slash);
    if (!providerId) {
      writeJsonError(res, 404, 'missing provider id');
      return;
    }

    const prov = this.lookupProvider(providerId);
    if (!prov || !prov.enabled) {
      writeJsonError(res, 404, `managed LLM provider ${JSON.stringify(providerId)} is unavailable or disabled`);
      return;
    }

    let target: URL;
    try {
      target = parseUpstreamUrl(prov.baseUrl);
    } catch {
      writeJsonError(res, 502, `invalid upstream base URL for provider ${JSON.stringify(providerId)}`);
      return;
    }

    const targetPath = joinUrlPath(target.pathname, cleanSubpath(suffix));
    const cleanedQuery = scrubVirtualTokenQuery(rawQuery);
    const headers = copyAndScrubHeaders(req.headers, target.host);
    applyProtocolAuth(headers, prov.protocol, prov.apiKey);

    this.forwardStreaming(req, res, target, targetPath, cleanedQuery, headers, tenantId);
  }

  private forwardStreaming(
    req: IncomingMessage,
    res: ServerResponse,
    target: URL,
    targetPath: string,
    query: string,
    headers: http.OutgoingHttpHeaders,
    tenantId: string,
  ): void {
    const isHttps = target.protocol === 'https:';
    const requestFn = isHttps ? https.request : http.request;
    const fullPath = query ? `${targetPath}?${query}` : targetPath;

    const upReq = requestFn(
      {
        protocol: target.protocol,
        hostname: target.hostname,
        port: target.port || (isHttps ? 443 : 80),
        method: req.method ?? 'GET',
        path: fullPath,
        headers,
      },
      (upRes) => {
        const tap = new UsageTap();
        const ctHeader = upRes.headers['content-type'];
        const contentType = Array.isArray(ctHeader) ? ctHeader.join(', ') : (ctHeader ?? '');
        const ceHeader = upRes.headers['content-encoding'];
        const contentEncoding = (Array.isArray(ceHeader) ? ceHeader.join(',') : (ceHeader ?? ''))
          .trim()
          .toLowerCase();

        // If upstream returns gzip/deflate despite Accept-Encoding being stripped, tee-decompress
        // into UsageTap so token metering and quota enforcement still observe structured JSON/SSE.
        let tapDecoder: zlib.Gunzip | zlib.Inflate | null = null;
        let tapDecoderFailed = false;
        let tapDone: Promise<void> = Promise.resolve();
        if (contentEncoding === 'gzip' || contentEncoding === 'x-gzip') {
          tapDecoder = zlib.createGunzip();
        } else if (contentEncoding === 'deflate') {
          tapDecoder = zlib.createInflate();
        }
        if (tapDecoder) {
          const dec = tapDecoder;
          tapDone = new Promise<void>((resolve) => {
            dec.on('data', (decodedChunk: Buffer) => {
              tap.observeChunk(decodedChunk, contentType);
            });
            dec.once('end', () => resolve());
            dec.once('error', () => {
              tapDecoderFailed = true;
              resolve();
            });
          });
        }

        const respHeaders = copyWithoutHopByHopHeaders(upRes.headers);
        res.writeHead(upRes.statusCode ?? 502, upRes.statusMessage, respHeaders);
        res.flushHeaders();

        upRes.on('data', (chunk: Buffer) => {
          if (tapDecoder && !tapDecoderFailed) {
            tapDecoder.write(chunk);
          } else if (!tapDecoder) {
            tap.observeChunk(chunk, contentType);
          }
          if (!res.write(chunk)) {
            upRes.pause();
            res.once('drain', () => {
              if (!upRes.destroyed) upRes.resume();
            });
          }
        });
        upRes.on('end', () => {
          if (tapDecoder && !tapDecoderFailed) {
            tapDecoder.end();
          }
          void tapDone.then(() => {
            const tokens = tap.observedTokens();
            if (tokens > 0) {
              this.recordUsage(tenantId, tokens);
            }
            if (!res.writableEnded) {
              res.end();
            }
          });
        });
        upRes.on('error', () => {
          if (tapDecoder && !tapDecoderFailed) {
            tapDecoder.destroy();
          }
          if (!res.writableEnded) {
            res.end();
          }
        });
      },
    );

    upReq.on('error', (err) => {
      if (!res.headersSent) {
        writeJsonError(res, 502, `upstream LLM request failed: ${err.message}`);
      } else if (!res.writableEnded) {
        res.end();
      }
    });

    res.once('close', () => {
      if (!res.writableEnded) {
        upReq.destroy();
      }
    });

    req.pipe(upReq);
  }

  private lookupProvider(providerId: string): LlmProviderRecord | null {
    const cached = this.providers.get(providerId);
    if (cached) return cached;
    if (!this.store) return null;
    try {
      const loaded = this.store.getLlmProvider(providerId);
      this.providers.set(providerId, loaded);
      return loaded;
    } catch {
      return null;
    }
  }

  private verifyToken(candidate: string): TokenRecord | null {
    if (!candidate.startsWith('dsh_vt_')) {
      return null;
    }
    const candBuf = Buffer.from(candidate, 'utf8');
    const now = Date.now();
    for (const [tok, rec] of this.byToken.entries()) {
      const tokBuf = Buffer.from(tok, 'utf8');
      if (tokBuf.length === candBuf.length && crypto.timingSafeEqual(tokBuf, candBuf)) {
        if (rec.expiresAt && now > rec.expiresAt.getTime()) {
          return null;
        }
        return rec;
      }
    }
    return null;
  }
}

function headerFirst(req: IncomingMessage, name: string): string {
  const val = req.headers[name.toLowerCase()];
  if (Array.isArray(val)) return val[0] ?? '';
  return val ?? '';
}

function extractCandidateToken(req: IncomingMessage, searchParams: URLSearchParams): string {
  const authz = headerFirst(req, 'authorization').trim();
  if (authz.toLowerCase().startsWith('bearer ')) {
    return authz.slice('bearer '.length).trim();
  }
  const apiKey = headerFirst(req, 'x-api-key').trim();
  if (apiKey) return apiKey;
  const googKey = headerFirst(req, 'x-goog-api-key').trim();
  if (googKey) return googKey;
  return (searchParams.get('key') ?? '').trim();
}

function copyAndScrubHeaders(
  incoming: http.IncomingHttpHeaders,
  upstreamHost: string,
): http.OutgoingHttpHeaders {
  const skip = collectHopByHopHeaders(incoming);
  const out: http.OutgoingHttpHeaders = {};
  for (const [k, v] of Object.entries(incoming)) {
    if (v === undefined) continue;
    const lower = k.toLowerCase();
    if (
      skip.has(lower) ||
      lower === 'host' ||
      lower === 'accept-encoding' ||
      lower === 'authorization' ||
      lower === 'x-api-key' ||
      lower === 'x-goog-api-key'
    ) {
      continue;
    }
    out[k] = v;
  }
  out.host = upstreamHost;
  return out;
}

function scrubVirtualTokenQuery(rawQuery: string): string {
  if (!rawQuery) return '';
  const params = new URLSearchParams(rawQuery);
  const keys = params.getAll('key');
  if (keys.length === 0) return rawQuery;
  const kept: string[] = [];
  let changed = false;
  for (const v of keys) {
    if (v.startsWith('dsh_vt_')) {
      changed = true;
      continue;
    }
    kept.push(v);
  }
  if (!changed) return rawQuery;
  params.delete('key');
  for (const v of kept) {
    params.append('key', v);
  }
  return params.toString();
}

function applyProtocolAuth(headers: http.OutgoingHttpHeaders, protocol: string, apiKey: string): void {
  if (!apiKey) return;
  switch (protocol) {
    case 'anthropic-messages':
      headers['x-api-key'] = apiKey;
      headers.authorization = `Bearer ${apiKey}`;
      break;
    case 'google-generative-ai':
      headers['x-goog-api-key'] = apiKey;
      break;
    default:
      headers.authorization = `Bearer ${apiKey}`;
      break;
  }
}

export function hasPathTraversal(p: string): boolean {
  if (p.includes('\\')) return true;
  for (const seg of p.split('/')) {
    if (seg === '..') return true;
    try {
      const decoded = decodeURIComponent(seg);
      if (decoded === '..' || decoded.includes('/') || decoded.includes('\\')) {
        return true;
      }
    } catch {
      // malformed percent encoding will be caught by full decode
    }
  }
  return false;
}

function cleanSubpath(p: string): string {
  if (p === '') return '';
  const trailingSlash = p.endsWith('/');
  let cleaned = path.posix.normalize(`/${p}`);
  if (trailingSlash && cleaned !== '/') {
    cleaned += '/';
  }
  return cleaned;
}

function joinUrlPath(basePath: string, suffix: string): string {
  const b = basePath.replace(/\/+$/, '');
  const s = suffix.replace(/^\/+/, '');
  if (b === '' && s === '') return '/';
  if (b === '') return `/${s}`;
  if (s === '') return b;
  return `${b}/${s}`;
}

function writeJsonError(res: ServerResponse, status: number, message: string): void {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
  });
  res.end(
    `${JSON.stringify({
      error: {
        type: 'dsh_cloud_llm_proxy_error',
        message,
      },
    })}\n`,
  );
}
