import fs from 'node:fs';
import type { IncomingMessage, ServerResponse } from 'node:http';
import path from 'node:path';
import { Transform, type Readable } from 'node:stream';
import { pipeline } from 'node:stream/promises';
import zlib from 'node:zlib';
import * as tar from 'tar';
import { isCrossSiteRequest, type Authenticator } from '../auth/auth.js';
import { requestAbortSignal, writeJson, writeTextError } from '../http-utils.js';
import {
  ActiveTasksBlockStopError,
  type OrchestratorManager,
} from '../orchestrator/manager.js';

export class InvalidArchiveError extends Error {
  constructor(message: string) {
    super(`invalid archive: ${message}`);
    this.name = 'InvalidArchiveError';
  }
}

const MAX_IMPORT_ENTRIES = 50_000;

export class PortalHandler {
  private readonly auth: Authenticator;
  private readonly manager: OrchestratorManager;
  private maxImportBytes: number;

  constructor(auth: Authenticator, manager: OrchestratorManager, maxImportBytes: number) {
    this.auth = auth;
    this.manager = manager;
    this.maxImportBytes = maxImportBytes > 0 ? maxImportBytes : 512 * 1024 * 1024;
  }

  setMaxImportBytes(limit: number): void {
    if (limit > 0) {
      this.maxImportBytes = limit;
    }
  }

  async handle(req: IncomingMessage, res: ServerResponse, pathname: string): Promise<boolean> {
    switch (pathname) {
      case '/cloud-api/v1/me/status':
        await this.handleStatus(req, res);
        return true;
      case '/cloud-api/v1/me/start':
        await this.handleStart(req, res);
        return true;
      case '/cloud-api/v1/me/stop':
        await this.handleStop(req, res);
        return true;
      case '/cloud-api/v1/me/restart':
        await this.handleRestart(req, res);
        return true;
      case '/cloud-api/v1/me/dsh-home/export':
        await this.handleExportHome(req, res);
        return true;
      case '/cloud-api/v1/me/dsh-home/import':
        await this.handleImportHome(req, res);
        return true;
      default:
        return false;
    }
  }

  private async handleStatus(req: IncomingMessage, res: ServerResponse): Promise<void> {
    if (req.method !== 'GET') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      writeTextError(res, 401, 'authentication required');
      return;
    }
    try {
      const status = await this.manager.status(principal.tenantId, requestAbortSignal(req, res));
      writeJson(res, 200, status);
    } catch (err) {
      writeTextError(res, 500, (err as Error).message);
    }
  }

  private async handleStart(req: IncomingMessage, res: ServerResponse): Promise<void> {
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return;
    }
    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      writeTextError(res, 401, 'authentication required');
      return;
    }
    const signal = requestAbortSignal(req, res);
    try {
      await this.manager.ensureRunning(principal.tenantId, signal);
    } catch (err) {
      writeTextError(res, 503, (err as Error).message);
      return;
    }
    try {
      const status = await this.manager.status(principal.tenantId, signal);
      writeJson(res, 200, status);
    } catch (err) {
      writeTextError(res, 500, (err as Error).message);
    }
  }

  private async handleStop(req: IncomingMessage, res: ServerResponse): Promise<void> {
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return;
    }
    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      writeTextError(res, 401, 'authentication required');
      return;
    }
    const url = new URL(req.url ?? '/', 'http://localhost');
    const force = url.searchParams.get('force') === '1';
    const signal = requestAbortSignal(req, res);
    try {
      await this.manager.stopInstance(principal.tenantId, force, signal);
    } catch (err) {
      if (err instanceof ActiveTasksBlockStopError) {
        writeTextError(res, 409, err.message);
        return;
      }
      writeTextError(res, 500, (err as Error).message);
      return;
    }
    try {
      const status = await this.manager.status(principal.tenantId, signal);
      writeJson(res, 200, status);
    } catch (err) {
      writeTextError(res, 500, (err as Error).message);
    }
  }

  private async handleRestart(req: IncomingMessage, res: ServerResponse): Promise<void> {
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return;
    }
    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      writeTextError(res, 401, 'authentication required');
      return;
    }
    const url = new URL(req.url ?? '/', 'http://localhost');
    const force = url.searchParams.get('force') === '1';
    const signal = requestAbortSignal(req, res);
    try {
      await this.manager.stopInstance(principal.tenantId, force, signal);
    } catch (err) {
      if (err instanceof ActiveTasksBlockStopError) {
        writeTextError(res, 409, err.message);
        return;
      }
      writeTextError(res, 500, (err as Error).message);
      return;
    }
    try {
      await this.manager.ensureRunning(principal.tenantId, signal);
    } catch (err) {
      writeTextError(res, 503, (err as Error).message);
      return;
    }
    try {
      const status = await this.manager.status(principal.tenantId, signal);
      writeJson(res, 200, status);
    } catch (err) {
      writeTextError(res, 500, (err as Error).message);
    }
  }

  private async handleExportHome(req: IncomingMessage, res: ServerResponse): Promise<void> {
    if (req.method !== 'GET') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return;
    }
    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      writeTextError(res, 401, 'authentication required');
      return;
    }

    const url = new URL(req.url ?? '/', 'http://localhost');
    const force = url.searchParams.get('force') === '1';
    const signal = requestAbortSignal(req, res);
    let headersWritten = false;

    try {
      await this.manager.withQuiescedTenant(
        principal.tenantId,
        force,
        async (volumePath) => {
          const dshHome = path.join(volumePath, '.dsh');
          let stat: fs.Stats | null = null;
          try {
            stat = fs.lstatSync(dshHome);
          } catch (err) {
            if ((err as NodeJS.ErrnoException).code !== 'ENOENT') {
              throw err;
            }
          }
          if (stat) {
            if (stat.isSymbolicLink()) {
              throw new Error('refusing to export symlinked .dsh directory');
            }
            if (!stat.isDirectory()) {
              throw new Error('.dsh path is not a directory');
            }
          } else {
            fs.mkdirSync(dshHome, { recursive: true, mode: 0o700 });
          }

          res.writeHead(200, {
            'Content-Type': 'application/gzip',
            'Content-Disposition': `attachment; filename=${JSON.stringify(`dsh-home-${principal.tenantId}.tar.gz`)}`,
            'Cache-Control': 'no-store',
          });
          headersWritten = true;
          await archiveDshHome(dshHome, res);
        },
        signal,
      );
    } catch (err) {
      if (!headersWritten && !res.headersSent) {
        if (err instanceof ActiveTasksBlockStopError) {
          writeTextError(res, 409, err.message);
          return;
        }
        writeTextError(res, 500, (err as Error).message);
      } else if (!res.writableEnded) {
        res.destroy();
      }
    }
  }

  private async handleImportHome(req: IncomingMessage, res: ServerResponse): Promise<void> {
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return;
    }
    let principal;
    try {
      principal = await this.auth.authenticateRequest(req);
    } catch {
      writeTextError(res, 401, 'authentication required');
      return;
    }

    const url = new URL(req.url ?? '/', 'http://localhost');
    const force = url.searchParams.get('force') === '1';
    const limit = this.maxImportBytes;
    const signal = requestAbortSignal(req, res);

    try {
      await this.manager.withQuiescedTenant(
        principal.tenantId,
        force,
        async (volumePath) => {
          await replaceDshHomeFromTarGz(volumePath, req, limit);
        },
        signal,
      );
      writeJson(res, 200, { imported: true, tenantId: principal.tenantId });
    } catch (err) {
      if (err instanceof ActiveTasksBlockStopError) {
        writeTextError(res, 409, err.message);
        return;
      }
      if (err instanceof InvalidArchiveError) {
        writeTextError(res, 400, err.message);
        return;
      }
      writeTextError(res, 500, (err as Error).message);
    }
  }
}

function collectPortableEntries(dshHome: string): string[] {
  const entries: string[] = [];

  const walk = (dir: string, relPrefix: string) => {
    const items = fs.readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name));
    for (const item of items) {
      const rel = relPrefix ? `${relPrefix}/${item.name}` : item.name;
      if (rel === 'cache' || rel.startsWith('cache/') || `/${rel}/`.includes('/node_modules/')) {
        continue;
      }
      const full = path.join(dir, item.name);
      const stat = fs.lstatSync(full);
      if (stat.isDirectory()) {
        entries.push(rel);
        walk(full, rel);
      } else if (stat.isFile()) {
        entries.push(rel);
      }
      // Skip symlinks, sockets, FIFOs, and device nodes.
    }
  };

  walk(dshHome, '');
  return entries;
}

export async function archiveDshHome(dshHome: string, dst: NodeJS.WritableStream): Promise<void> {
  const entries = collectPortableEntries(dshHome);
  if (entries.length === 0) {
    const emptyTarGz = zlib.gzipSync(Buffer.alloc(1024));
    await new Promise<void>((resolve, reject) => {
      dst.end(emptyTarGz, (err?: Error | null) => {
        if (err) reject(err);
        else resolve();
      });
    });
    return;
  }

  const packStream = tar.create(
    {
      gzip: true,
      cwd: dshHome,
      portable: true,
      noDirRecurse: true,
    },
    entries,
  );
  await pipeline(packStream as unknown as NodeJS.ReadableStream, dst);
}

export async function replaceDshHomeFromTarGz(
  volumePath: string,
  src: Readable,
  maxBytes: number,
): Promise<void> {
  fs.mkdirSync(volumePath, { recursive: true, mode: 0o700 });
  const stageDir = fs.mkdtempSync(path.join(volumePath, '.dsh-import-'));
  let success = false;

  try {
    await extractHardenedTarGz(stageDir, src, maxBytes);

    const liveDir = path.join(volumePath, '.dsh');
    const backupDir = path.join(volumePath, `.dsh.bak.${Date.now()}${Math.floor(Math.random() * 1000)}`);
    let hadBackup = false;

    if (fs.existsSync(liveDir)) {
      fs.renameSync(liveDir, backupDir);
      hadBackup = true;
    }

    try {
      fs.renameSync(stageDir, liveDir);
    } catch (err) {
      if (hadBackup) {
        try {
          fs.renameSync(backupDir, liveDir);
        } catch {
          // best effort rollback
        }
      }
      throw new Error(`activate imported .dsh: ${(err as Error).message}`);
    }

    success = true;
    if (hadBackup) {
      fs.rmSync(backupDir, { recursive: true, force: true });
    }
  } finally {
    if (!success) {
      fs.rmSync(stageDir, { recursive: true, force: true });
    }
  }
}

async function extractHardenedTarGz(stageDir: string, src: Readable, maxBytes: number): Promise<void> {
  const normalizedStage = path.resolve(stageDir);
  let compressedBytes = 0;
  let totalUncompressed = 0;
  let entryCount = 0;
  let firstError: Error | null = null;
  const writePromises: Promise<void>[] = [];

  const compressedLimiter = new Transform({
    transform(chunk: Buffer, _enc, cb) {
      compressedBytes += chunk.length;
      if (compressedBytes > maxBytes) {
        cb(new InvalidArchiveError('compressed archive exceeds size limit'));
        return;
      }
      cb(null, chunk);
    },
  });

  const gunzip = zlib.createGunzip();

  const parser = new tar.Parser({
    strict: true,
    onReadEntry(entry) {
      if (firstError) {
        entry.resume();
        return;
      }

      entryCount++;
      if (entryCount > MAX_IMPORT_ENTRIES) {
        firstError = new InvalidArchiveError(`archive exceeds maximum entry count (${MAX_IMPORT_ENTRIES})`);
        parser.abort(firstError);
        entry.resume();
        return;
      }

      const entryType = String(entry.type);
      if (entryType !== 'File' && entryType !== 'Directory') {
        firstError = new InvalidArchiveError(
          `unsupported archive entry type ${entryType} for ${JSON.stringify(entry.path)}`,
        );
        parser.abort(firstError);
        entry.resume();
        return;
      }

      const rawName = String(entry.path);
      if (rawName.includes('\\')) {
        firstError = new InvalidArchiveError(`illegal path ${JSON.stringify(rawName)}`);
        parser.abort(firstError);
        entry.resume();
        return;
      }
      const stripped = rawName.replace(/^\.\//, '');
      const clean = path.posix.normalize(stripped);
      if (clean === '.' || clean === '') {
        entry.resume();
        return;
      }
      if (path.posix.isAbsolute(clean) || clean === '..' || clean.startsWith('../')) {
        firstError = new InvalidArchiveError(`illegal path ${JSON.stringify(rawName)}`);
        parser.abort(firstError);
        entry.resume();
        return;
      }

      const target = path.resolve(normalizedStage, clean);
      if (!target.startsWith(`${normalizedStage}${path.sep}`)) {
        firstError = new InvalidArchiveError(`path escapes target root ${JSON.stringify(rawName)}`);
        parser.abort(firstError);
        entry.resume();
        return;
      }

      if (entryType === 'Directory') {
        try {
          fs.mkdirSync(target, { recursive: true, mode: 0o700 });
        } catch (err) {
          firstError = err as Error;
          parser.abort(firstError);
        }
        entry.resume();
        return;
      }

      const declaredSize = typeof entry.size === 'number' ? entry.size : 0;
      if (declaredSize < 0 || declaredSize > maxBytes - totalUncompressed) {
        firstError = new InvalidArchiveError('uncompressed size exceeds limit');
        parser.abort(firstError);
        entry.resume();
        return;
      }

      try {
        fs.mkdirSync(path.dirname(target), { recursive: true, mode: 0o700 });
      } catch (err) {
        firstError = err as Error;
        parser.abort(firstError);
        entry.resume();
        return;
      }

      const out = fs.createWriteStream(target, { flags: 'w', mode: 0o600 });
      const writeDone = new Promise<void>((resolve, reject) => {
        out.on('finish', resolve);
        out.on('error', reject);
      });
      writePromises.push(writeDone);

      entry.on('data', (chunk: Buffer) => {
        totalUncompressed += chunk.length;
        if (totalUncompressed > maxBytes) {
          firstError = new InvalidArchiveError('uncompressed size exceeds limit');
          out.destroy(firstError);
          parser.abort(firstError);
          return;
        }
        if (!out.write(chunk)) {
          entry.pause();
          out.once('drain', () => {
            if (!firstError) entry.resume();
          });
        }
      });
      entry.on('end', () => {
        out.end();
      });
      entry.on('error', (err: unknown) => {
        out.destroy(err instanceof Error ? err : new Error(String(err)));
      });
    },
  });

  try {
    await pipeline(src, compressedLimiter, gunzip, parser as unknown as NodeJS.WritableStream);
    await Promise.all(writePromises);
  } catch (err) {
    // Ensure any pending file streams settle before cleanup.
    await Promise.allSettled(writePromises);
    if (firstError) {
      throw firstError;
    }
    if (err instanceof InvalidArchiveError) {
      throw err;
    }
    throw new InvalidArchiveError((err as Error).message);
  }

  if (firstError) {
    throw firstError;
  }
}
