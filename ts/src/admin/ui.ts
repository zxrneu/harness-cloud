import fs from 'node:fs';
import type { IncomingMessage, ServerResponse } from 'node:http';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { escapeHtml, writeTextError } from '../http-utils.js';

const MODULE_DIR = path.dirname(fileURLToPath(import.meta.url));

export function resolveAdminAssetsDir(overrideDir?: string): string {
  const candidates = [
    overrideDir,
    process.env.DSH_CLOUD_ADMIN_ASSETS_DIR,
    path.resolve(MODULE_DIR, '..', 'assets'), // ts/dist/assets when compiled
    path.resolve(MODULE_DIR, '..', '..', '..', 'internal', 'admin', 'assets'), // repo internal/admin/assets from ts/src/admin
    path.resolve(process.cwd(), 'internal', 'admin', 'assets'),
    path.resolve(process.cwd(), '..', 'internal', 'admin', 'assets'),
  ].filter((p): p is string => Boolean(p && p.trim()));

  for (const dir of candidates) {
    if (fs.existsSync(path.join(dir, 'index.html'))) {
      return dir;
    }
  }
  return candidates[0] ?? path.resolve(MODULE_DIR, '..', 'assets');
}

export function serveAdminPage(res: ServerResponse, adminUser: string, assetsDir: string): void {
  let raw: string;
  try {
    raw = fs.readFileSync(path.join(assetsDir, 'index.html'), 'utf8');
  } catch {
    writeTextError(res, 500, 'admin ui unavailable');
    return;
  }
  const rendered = raw.replaceAll('{{ADMIN_USER}}', escapeHtml(adminUser));
  res.writeHead(200, {
    'Content-Type': 'text/html; charset=utf-8',
    'Cache-Control': 'no-store',
  });
  res.end(rendered);
}

export function serveAdminLoginPage(
  res: ServerResponse,
  status: number,
  errMsg: string,
  assetsDir: string,
): void {
  let raw: string;
  try {
    raw = fs.readFileSync(path.join(assetsDir, 'login.html'), 'utf8');
  } catch {
    writeTextError(res, 500, 'admin login ui unavailable');
    return;
  }
  const errBlock = errMsg
    ? `<div class="alert alert-danger" role="alert">${escapeHtml(errMsg)}</div>`
    : '';
  const rendered = raw.replaceAll('{{ERROR_BLOCK}}', errBlock);
  res.writeHead(status, {
    'Content-Type': 'text/html; charset=utf-8',
    'Cache-Control': 'no-store',
  });
  res.end(rendered);
}

const ALLOWED_ASSETS: Record<string, string> = {
  'css/tokens.css': 'text/css; charset=utf-8',
  'css/layout.css': 'text/css; charset=utf-8',
  'css/config.css': 'text/css; charset=utf-8',
  'css/llm.css': 'text/css; charset=utf-8',
  'css/instances.css': 'text/css; charset=utf-8',
  'app.js': 'text/javascript; charset=utf-8',
  'instances.js': 'text/javascript; charset=utf-8',
};

export function handleAdminAsset(
  req: IncomingMessage,
  res: ServerResponse,
  pathname: string,
  assetsDir: string,
): void {
  if (req.method !== 'GET' && req.method !== 'HEAD') {
    writeTextError(res, 405, 'method not allowed');
    return;
  }
  const name = pathname.slice('/admin/assets/'.length);
  const contentType = ALLOWED_ASSETS[name];
  if (!contentType) {
    writeTextError(res, 404, '404 page not found');
    return;
  }
  let data: Buffer;
  try {
    data = fs.readFileSync(path.join(assetsDir, name));
  } catch {
    writeTextError(res, 404, '404 page not found');
    return;
  }
  res.writeHead(200, {
    'Content-Type': contentType,
    'Cache-Control': 'no-cache',
    'X-Content-Type-Options': 'nosniff',
  });
  if (req.method === 'GET') {
    res.end(data);
  } else {
    res.end();
  }
}
