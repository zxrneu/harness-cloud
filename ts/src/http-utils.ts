import type { IncomingHttpHeaders, IncomingMessage, OutgoingHttpHeaders, ServerResponse } from 'node:http';

export class BodyTooLargeError extends Error {
  constructor(message = 'http: request body too large') {
    super(message);
    this.name = 'BodyTooLargeError';
  }
}

export function writeJson(res: ServerResponse, status: number, body: unknown): void {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
  });
  res.end(`${JSON.stringify(body)}\n`);
}

export function writeTextError(res: ServerResponse, status: number, message: string): void {
  res.writeHead(status, {
    'Content-Type': 'text/plain; charset=utf-8',
    'X-Content-Type-Options': 'nosniff',
  });
  res.end(`${message}\n`);
}

export function writeRedirect(res: ServerResponse, location: string, status = 302): void {
  res.writeHead(status, { Location: location });
  res.end();
}

export function readBodyBuffer(req: IncomingMessage, maxBytes: number): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = [];
    let total = 0;
    let failed = false;

    req.on('data', (chunk: Buffer) => {
      if (failed) return;
      total += chunk.length;
      if (total > maxBytes) {
        failed = true;
        reject(new BodyTooLargeError());
        return;
      }
      chunks.push(chunk);
    });
    req.on('end', () => {
      if (!failed) resolve(Buffer.concat(chunks));
    });
    req.on('error', (err) => {
      if (!failed) {
        failed = true;
        reject(err);
      }
    });
  });
}

export async function readJsonBody<T = unknown>(
  req: IncomingMessage,
  maxBytes: number,
  allowEmpty = false,
): Promise<{ data: T | null; empty: boolean }> {
  const buf = await readBodyBuffer(req, maxBytes);
  const text = buf.toString('utf8').trim();
  if (text === '') {
    if (allowEmpty) {
      return { data: null, empty: true };
    }
    throw new Error('EOF');
  }
  return { data: JSON.parse(text) as T, empty: false };
}

export function escapeHtml(input: string): string {
  return input
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

export function parseListenAddr(addr: string): { host: string; port: number } {
  const trimmed = addr.trim();
  if (trimmed.startsWith('[')) {
    const close = trimmed.indexOf(']');
    if (close < 0) {
      throw new Error(`invalid listen address ${JSON.stringify(addr)}`);
    }
    const host = trimmed.slice(1, close);
    const rest = trimmed.slice(close + 1);
    if (!rest.startsWith(':')) {
      throw new Error(`invalid listen address ${JSON.stringify(addr)}`);
    }
    const port = Number.parseInt(rest.slice(1), 10);
    if (!Number.isInteger(port) || port < 0 || port > 65535) {
      throw new Error(`invalid port in listen address ${JSON.stringify(addr)}`);
    }
    return { host, port };
  }
  const colon = trimmed.lastIndexOf(':');
  if (colon < 0) {
    throw new Error(`invalid listen address ${JSON.stringify(addr)}`);
  }
  const host = trimmed.slice(0, colon) || '0.0.0.0';
  const port = Number.parseInt(trimmed.slice(colon + 1), 10);
  if (!Number.isInteger(port) || port < 0 || port > 65535) {
    throw new Error(`invalid port in listen address ${JSON.stringify(addr)}`);
  }
  return { host, port };
}

export function headerFirst(req: IncomingMessage, name: string): string {
  const val = req.headers[name.toLowerCase()];
  if (Array.isArray(val)) return val[0] ?? '';
  return val ?? '';
}

export function requestAbortSignal(_req: IncomingMessage, res: ServerResponse): AbortSignal {
  const controller = new AbortController();
  res.once('close', () => {
    if (!res.writableEnded) {
      controller.abort(new Error('client disconnected'));
    }
  });
  return controller.signal;
}

const STANDARD_HOP_BY_HOP_HEADERS = new Set([
  'connection',
  'keep-alive',
  'proxy-authenticate',
  'proxy-authorization',
  'te',
  'trailers',
  'transfer-encoding',
  'upgrade',
]);

/**
 * Computes the full set of RFC 7230 hop-by-hop header names for a message,
 * including any custom header tokens nominated in its `Connection` header.
 */
export function collectHopByHopHeaders(headers: IncomingHttpHeaders): Set<string> {
  const skip = new Set(STANDARD_HOP_BY_HOP_HEADERS);
  const conn = headers.connection;
  if (conn) {
    const rawList = Array.isArray(conn) ? conn : [conn];
    for (const item of rawList) {
      for (const token of item.split(',')) {
        const name = token.trim().toLowerCase();
        if (name) skip.add(name);
      }
    }
  }
  return skip;
}

export function copyWithoutHopByHopHeaders(headers: IncomingHttpHeaders): OutgoingHttpHeaders {
  const skip = collectHopByHopHeaders(headers);
  const out: OutgoingHttpHeaders = {};
  for (const [k, v] of Object.entries(headers)) {
    if (v === undefined) continue;
    if (skip.has(k.toLowerCase())) continue;
    out[k] = v;
  }
  return out;
}
