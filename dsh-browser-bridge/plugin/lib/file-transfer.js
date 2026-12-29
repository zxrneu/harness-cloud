/**
 * Bidirectional file transfer manager for DSH Browser Bridge:
 * - Enforces strict realpath workspace containment (prevents ../ and symlink escapes)
 * - Blocks sensitive credential files (.env, .ssh, gateway secrets)
 * - Issues 60-second single-use HTTPS streaming transfer tickets for files > 4MB
 * - Handles WSS inline chunk assembly/dispatch for files <= 4MB
 * - Stores captured local browser exports safely under <workspace>/downloads/
 */
import { createHash, randomBytes, timingSafeEqual } from 'node:crypto';
import {
  existsSync,
  mkdirSync,
  readFileSync,
  realpathSync,
  statSync,
  writeFileSync,
} from 'node:fs';
import { basename, extname, isAbsolute, join, relative, resolve } from 'node:path';
import {
  BridgeErrorCode,
  DEFAULT_MAX_FILE_BYTES,
  HARD_MAX_FILE_BYTES,
  TICKET_TTL_MS,
  TRANSFER_TICKET_HEADER,
  TRANSFER_TOKEN_HEADER,
  WSS_CHUNK_BYTES,
  WSS_INLINE_MAX_BYTES,
  isValidTicketId,
  sanitizeDownloadFilename,
} from './protocol.js';

const SENSITIVE_BASENAMES = new Set([
  '.env',
  '.env.local',
  '.env.production',
  'id_rsa',
  'id_ed25519',
  'gateway-secret',
  'auth.json',
]);

const MIME_BY_EXT = {
  '.pdf': 'application/pdf',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.jpeg': 'image/jpeg',
  '.gif': 'image/gif',
  '.webp': 'image/webp',
  '.svg': 'image/svg+xml',
  '.csv': 'text/csv',
  '.txt': 'text/plain',
  '.md': 'text/markdown',
  '.json': 'application/json',
  '.html': 'text/html',
  '.xml': 'application/xml',
  '.zip': 'application/zip',
  '.docx': 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  '.xlsx': 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
  '.pptx': 'application/vnd.openxmlformats-officedocument.presentationml.presentation',
};

function guessMimeType(filePath) {
  return MIME_BY_EXT[extname(filePath).toLowerCase()] || 'application/octet-stream';
}

function sha256Hex(buf) {
  return createHash('sha256').update(buf).digest('hex');
}

function readHeader(headers, name) {
  const val = headers?.[name] ?? headers?.[name.toLowerCase()];
  if (typeof val !== 'string' || val.includes(',')) return null;
  return val.trim();
}

export class FileTransferManager {
  constructor({ workspaceRoot, tokenStore, transferPathPrefix, maxFileBytes = DEFAULT_MAX_FILE_BYTES, ticketTtlMs = TICKET_TTL_MS }) {
    this.workspaceRoot = resolve(workspaceRoot);
    this.tokenStore = tokenStore;
    this.transferPathPrefix = transferPathPrefix;
    this.maxFileBytes = Math.min(Math.max(1024, maxFileBytes), HARD_MAX_FILE_BYTES);
    this.ticketTtlMs = ticketTtlMs;
    this._tickets = new Map();
    this._incomingChunks = new Map();
    this._capturedDownloads = [];
  }

  /**
   * Resolve and strictly verify that a file path stays inside the allowed workspace root.
   * Rejects ../ traversal, symlink escapes, directories, and sensitive secret basenames.
   */
  resolveWorkspaceFile(inputPath) {
    if (typeof inputPath !== 'string' || inputPath.trim().length === 0) {
      const err = new Error('workspacePath is required');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    const realRoot = existsSync(this.workspaceRoot) ? realpathSync(this.workspaceRoot) : this.workspaceRoot;
    const candidate = isAbsolute(inputPath) ? resolve(inputPath) : resolve(realRoot, inputPath);
    if (!existsSync(candidate)) {
      const err = new Error(`File not found: ${inputPath}`);
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    const realFile = realpathSync(candidate);
    const rel = relative(realRoot, realFile);
    if (rel === '' || rel.startsWith('..') || isAbsolute(rel)) {
      const err = new Error(`Access denied: "${inputPath}" escapes workspace root`);
      err.code = BridgeErrorCode.PATH_OUTSIDE_WORKSPACE;
      throw err;
    }
    const base = basename(realFile).toLowerCase();
    if (SENSITIVE_BASENAMES.has(base) || rel.split(/[\\/]/).includes('.ssh')) {
      const err = new Error(`Access denied: "${base}" is a protected credential file`);
      err.code = BridgeErrorCode.FORBIDDEN;
      throw err;
    }
    const st = statSync(realFile);
    if (!st.isFile()) {
      const err = new Error(`Path is not a regular file: ${inputPath}`);
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }
    if (st.size > this.maxFileBytes) {
      const err = new Error(`File size ${st.size} exceeds limit (${this.maxFileBytes} bytes)`);
      err.code = BridgeErrorCode.FILE_TOO_LARGE;
      throw err;
    }
    return {
      realPath: realFile,
      relativePath: rel,
      filename: sanitizeDownloadFilename(basename(realFile)),
      size: st.size,
      mimeType: guessMimeType(realFile),
    };
  }

  /**
   * Prepare a workspace file for remote-to-local upload, picking WSS inline chunks (<=4MB)
   * or a 60s single-use HTTPS GET ticket (>4MB or download-fallback).
   */
  prepareRemoteToLocal(inputPath, { forceHttpTicket = false, publicTransferBaseUrl = '' } = {}) {
    const meta = this.resolveWorkspaceFile(inputPath);
    const bytes = readFileSync(meta.realPath);
    const sha256 = sha256Hex(bytes);

    if (!forceHttpTicket && bytes.length <= WSS_INLINE_MAX_BYTES) {
      const transferId = `up_${randomBytes(12).toString('base64url')}`;
      const chunks = [];
      const total = Math.max(1, Math.ceil(bytes.length / WSS_CHUNK_BYTES));
      for (let i = 0; i < total; i += 1) {
        const slice = bytes.subarray(i * WSS_CHUNK_BYTES, Math.min((i + 1) * WSS_CHUNK_BYTES, bytes.length));
        chunks.push({
          transferId,
          index: i,
          total,
          base64: slice.toString('base64'),
        });
      }
      return {
        meta,
        sha256,
        chunks,
        transfer: { kind: 'inline-chunks', transferId },
      };
    }

    const { transferId, ticket } = this.createDownloadTicket({
      filePath: meta.realPath,
      filename: meta.filename,
      mimeType: meta.mimeType,
      size: bytes.length,
      sha256,
    });
    const url = publicTransferBaseUrl
      ? publicTransferBaseUrl.replace(/\/+$/, '') + '/' + encodeURIComponent(transferId)
      : this.transferPathPrefix + encodeURIComponent(transferId);

    return {
      meta,
      sha256,
      chunks: [],
      transfer: { kind: 'http-ticket', transferId, url, ticket },
    };
  }

  createDownloadTicket({ filePath, filename, mimeType, size, sha256 }) {
    this._pruneExpiredTickets();
    const transferId = `dl_${randomBytes(16).toString('base64url')}`;
    const ticket = randomBytes(24).toString('base64url');
    this._tickets.set(transferId, {
      direction: 'GET',
      ticketHash: createHash('sha256').update(ticket, 'utf8').digest(),
      filePath,
      filename: sanitizeDownloadFilename(filename),
      mimeType: mimeType || 'application/octet-stream',
      size,
      sha256,
      expiresAt: Date.now() + this.ticketTtlMs,
      consumed: false,
    });
    return { transferId, ticket };
  }

  createUploadTicket({ filename, mimeType, size, sha256 }) {
    this._pruneExpiredTickets();
    if (typeof size === 'number' && size > this.maxFileBytes) {
      const err = new Error(`Upload exceeds limit (${size} > ${this.maxFileBytes})`);
      err.code = BridgeErrorCode.FILE_TOO_LARGE;
      throw err;
    }
    const transferId = `ul_${randomBytes(16).toString('base64url')}`;
    const ticket = randomBytes(24).toString('base64url');
    this._tickets.set(transferId, {
      direction: 'PUT',
      ticketHash: createHash('sha256').update(ticket, 'utf8').digest(),
      filename: sanitizeDownloadFilename(filename),
      mimeType: mimeType || 'application/octet-stream',
      size,
      sha256: typeof sha256 === 'string' ? sha256.toLowerCase() : null,
      expiresAt: Date.now() + this.ticketTtlMs,
      consumed: false,
      savedPath: null,
    });
    return { transferId, ticket };
  }

  receiveChunkFromExtension({ transferId, index, total, base64 }) {
    if (!transferId || typeof index !== 'number' || typeof total !== 'number' || typeof base64 !== 'string') {
      throw new Error('invalid incoming chunk');
    }
    if (total <= 0 || total > 512 || index < 0 || index >= total) {
      throw new Error('invalid chunk bounds');
    }
    let state = this._incomingChunks.get(transferId);
    if (!state) {
      state = { total, parts: new Array(total), received: 0, totalBytes: 0, createdAt: Date.now() };
      this._incomingChunks.set(transferId, state);
    }
    const buf = Buffer.from(base64, 'base64');
    if (state.totalBytes + buf.length > this.maxFileBytes) {
      this._incomingChunks.delete(transferId);
      const err = new Error('chunked upload exceeds maxFileBytes');
      err.code = BridgeErrorCode.FILE_TOO_LARGE;
      throw err;
    }
    if (!state.parts[index]) {
      state.received += 1;
      state.totalBytes += buf.length;
    }
    state.parts[index] = buf;
  }

  /**
   * Finalize a captured local-browser download and persist it into <workspace>/downloads/.
   */
  recordCapturedDownload({ tabId, downloadId, filename, mimeType, size, sha256, sourceKind, transfer }) {
    const safeName = sanitizeDownloadFilename(filename);
    let savedPath;

    if (transfer?.kind === 'inline-chunks') {
      const state = this._incomingChunks.get(transfer.transferId);
      this._incomingChunks.delete(transfer.transferId);
      if (!state || state.received !== state.total) {
        const err = new Error('incomplete captured download chunks');
        err.code = BridgeErrorCode.FILE_INTEGRITY_MISMATCH;
        throw err;
      }
      const bytes = Buffer.concat(state.parts, state.totalBytes);
      if (sha256 && sha256Hex(bytes) !== String(sha256).toLowerCase()) {
        const err = new Error('captured download SHA-256 mismatch');
        err.code = BridgeErrorCode.FILE_INTEGRITY_MISMATCH;
        throw err;
      }
      savedPath = this._saveToDownloadsDir(safeName, bytes);
    } else if (transfer?.kind === 'http-ticket') {
      const rec = this._tickets.get(transfer.transferId);
      if (!rec?.savedPath) {
        const err = new Error('HTTP ticket upload not completed');
        err.code = BridgeErrorCode.TICKET_INVALID;
        throw err;
      }
      savedPath = rec.savedPath;
      this._tickets.delete(transfer.transferId);
    } else {
      const err = new Error('unsupported captured download transfer');
      err.code = BridgeErrorCode.INVALID_PARAMS;
      throw err;
    }

    const entry = {
      downloadId: downloadId || `cap_${Date.now()}`,
      tabId,
      filename: safeName,
      mimeType: mimeType || guessMimeType(safeName),
      size,
      sha256,
      sourceKind: sourceKind || 'http',
      workspacePath: savedPath,
      capturedAt: new Date().toISOString(),
    };
    this._capturedDownloads.unshift(entry);
    if (this._capturedDownloads.length > 100) {
      this._capturedDownloads.length = 100;
    }
    return entry;
  }

  listCapturedDownloads(tabId) {
    if (typeof tabId === 'number') {
      return this._capturedDownloads.filter((d) => d.tabId === tabId);
    }
    return [...this._capturedDownloads];
  }

  _saveToDownloadsDir(safeName, bytes) {
    const downloadsDir = join(this.workspaceRoot, 'downloads');
    mkdirSync(downloadsDir, { recursive: true, mode: 0o700 });
    let target = join(downloadsDir, safeName);
    if (existsSync(target)) {
      const ext = extname(safeName);
      const stem = ext ? safeName.slice(0, -ext.length) : safeName;
      target = join(downloadsDir, `${stem}-${Date.now()}${ext}`);
    }
    writeFileSync(target, bytes, { mode: 0o600 });
    return target;
  }

  /**
   * Handle single-use HTTPS streaming GET/PUT at /_browser_bridge/transfer/<transferId>.
   */
  async handleHttpRequest(req, res) {
    this._pruneExpiredTickets();
    res.setHeader('cache-control', 'no-store');

    const method = req.method || 'GET';
    if (method !== 'GET' && method !== 'PUT') {
      res.writeHead(405, { allow: 'GET, PUT' });
      res.end();
      return;
    }

    const token = readHeader(req.headers, TRANSFER_TOKEN_HEADER);
    const ticket = readHeader(req.headers, TRANSFER_TICKET_HEADER);
    if (!this.tokenStore.verify(token) || !isValidTicketId(ticket)) {
      res.writeHead(401);
      res.end('unauthorized');
      return;
    }

    const urlObj = new URL(req.url || '/', 'http://localhost');
    const rawId = urlObj.pathname.startsWith(this.transferPathPrefix)
      ? decodeURIComponent(urlObj.pathname.slice(this.transferPathPrefix.length))
      : '';
    if (!isValidTicketId(rawId)) {
      res.writeHead(400);
      res.end('invalid transfer id');
      return;
    }

    const entry = this._tickets.get(rawId);
    if (!entry || entry.consumed || entry.expiresAt < Date.now() || entry.direction !== method) {
      res.writeHead(404);
      res.end('ticket not found or expired');
      return;
    }

    const actualHash = createHash('sha256').update(ticket, 'utf8').digest();
    if (actualHash.length !== entry.ticketHash.length || !timingSafeEqual(actualHash, entry.ticketHash)) {
      res.writeHead(401);
      res.end('invalid ticket');
      return;
    }

    // Mark consumed immediately to guarantee single-use semantics even under concurrent replay.
    entry.consumed = true;

    if (method === 'GET') {
      this._tickets.delete(rawId);
      const data = readFileSync(entry.filePath);
      res.writeHead(200, {
        'content-type': entry.mimeType,
        'content-length': String(data.length),
        'content-disposition': `attachment; filename="${entry.filename}"`,
        'x-content-sha256': entry.sha256,
      });
      res.end(data);
      return;
    }

    // PUT: stream request body with strict byte cap and SHA-256 verification.
    const chunks = [];
    let total = 0;
    try {
      for await (const chunk of req) {
        total += chunk.length;
        if (total > this.maxFileBytes) {
          this._tickets.delete(rawId);
          res.writeHead(413);
          res.end('payload too large');
          return;
        }
        chunks.push(chunk);
      }
    } catch {
      this._tickets.delete(rawId);
      res.writeHead(400);
      res.end('stream aborted');
      return;
    }

    const bytes = Buffer.concat(chunks, total);
    const actualSha = sha256Hex(bytes);
    if (entry.sha256 && actualSha !== entry.sha256) {
      this._tickets.delete(rawId);
      res.writeHead(422);
      res.end('sha256 mismatch');
      return;
    }
    entry.savedPath = this._saveToDownloadsDir(entry.filename, bytes);
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({ ok: true, size: bytes.length, sha256: actualSha }));
  }

  _pruneExpiredTickets() {
    const now = Date.now();
    for (const [id, entry] of this._tickets.entries()) {
      if (entry.expiresAt < now && !entry.savedPath) {
        this._tickets.delete(id);
      }
    }
    for (const [id, state] of this._incomingChunks.entries()) {
      if (now - state.createdAt > 5 * 60_000) {
        this._incomingChunks.delete(id);
      }
    }
  }
}
