import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { Readable } from 'node:stream';
import zlib from 'node:zlib';
import * as tar from 'tar';
import { afterEach, describe, expect, it } from 'vitest';
import { Authenticator, SESSION_COOKIE_NAME } from '../src/auth/auth.js';
import { defaultConfig, validateConfig } from '../src/config/config.js';
import { LlmProxy } from '../src/llmproxy/proxy.js';
import { OrchestratorManager, type Logger } from '../src/orchestrator/manager.js';
import { PortalHandler, replaceDshHomeFromTarGz } from '../src/portal/api.js';
import type { ManagedInstance, RuntimeDriver } from '../src/runtime/driver.js';
import { Store } from '../src/store/sqlite.js';

const silentLogger: Logger = { debug() {}, info() {}, warn() {}, error() {} };
const servers: http.Server[] = [];
const tmpDirs: string[] = [];

afterEach(async () => {
  while (servers.length > 0) {
    const s = servers.pop()!;
    await new Promise<void>((r) => s.close(() => r()));
  }
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('PortalHandler $DSH_HOME export & import', () => {
  it('exports portable .dsh archive excluding cache/node_modules/symlinks and imports atomically', async () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-portal-'));
    tmpDirs.push(dir);

    const driver: RuntimeDriver = {
      name: () => 'fake',
      async ensureVolume(tenantId) {
        const vol = path.join(dir, 'tenants', tenantId, 'home');
        fs.mkdirSync(path.join(vol, '.dsh'), { recursive: true });
        return vol;
      },
      async start() {
        throw new Error('not needed');
      },
      async stop() {},
      async listManaged(): Promise<ManagedInstance[]> {
        return [];
      },
    };

    const cfg = validateConfig({ ...defaultConfig({}), dataDir: dir, driver: 'local' });
    const store = Store.open(path.join(dir, 'dsh-cloud.sqlite'));
    const llmProxy = new LlmProxy('https://api.deepseek.com', 'sk-test', store);
    const mgr = new OrchestratorManager(cfg, store, driver, llmProxy, silentLogger);
    const auth = new Authenticator({ signingSecret: cfg.authSigningSecret, allowDevLogin: true });
    const portal = new PortalHandler(auth, mgr, 1024 * 1024);

    const srv = http.createServer((req, res) => {
      const p = new URL(req.url ?? '/', 'http://localhost').pathname;
      void portal.handle(req, res, p).then((handled) => {
        if (!handled) {
          res.writeHead(404);
          res.end();
        }
      });
    });
    servers.push(srv);
    await new Promise<void>((r) => srv.listen(0, '127.0.0.1', () => r()));
    const port = (srv.address() as { port: number }).port;

    try {
      const vol = await driver.ensureVolume('alice', 1000);
      const dshDir = path.join(vol, '.dsh');
      fs.writeFileSync(path.join(dshDir, 'config.json'), '{"ok":true}');
      fs.mkdirSync(path.join(dshDir, 'cache'), { recursive: true });
      fs.writeFileSync(path.join(dshDir, 'cache', 'tmp.bin'), 'skip-me');
      fs.mkdirSync(path.join(dshDir, 'plugins', 'node_modules', 'pkg'), { recursive: true });
      fs.writeFileSync(path.join(dshDir, 'plugins', 'node_modules', 'pkg', 'index.js'), 'skip');
      fs.symlinkSync('/etc/passwd', path.join(dshDir, 'evil-link'));

      const { token } = auth.issueSessionToken('alice', 'alice');
      const cookie = `${SESSION_COOKIE_NAME}=${token}`;

      // Export
      const expRes = await fetch(`http://127.0.0.1:${port}/cloud-api/v1/me/dsh-home/export`, {
        headers: { Cookie: cookie },
      });
      expect(expRes.status).toBe(200);
      const tarGzBytes = Buffer.from(await expRes.arrayBuffer());

      // Wipe original and re-import via API
      fs.rmSync(dshDir, { recursive: true, force: true });
      fs.mkdirSync(dshDir, { recursive: true });
      fs.writeFileSync(path.join(dshDir, 'stale.txt'), 'old');

      const impRes = await fetch(`http://127.0.0.1:${port}/cloud-api/v1/me/dsh-home/import`, {
        method: 'POST',
        headers: { Cookie: cookie },
        body: tarGzBytes,
      });
      expect(impRes.status).toBe(200);
      expect(fs.readFileSync(path.join(dshDir, 'config.json'), 'utf8')).toBe('{"ok":true}');
      expect(fs.existsSync(path.join(dshDir, 'stale.txt'))).toBe(false);
      expect(fs.existsSync(path.join(dshDir, 'cache'))).toBe(false);
      expect(fs.existsSync(path.join(dshDir, 'evil-link'))).toBe(false);

      // Reject archive with symlink entry (400)
      const evilSrc = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-evil-'));
      tmpDirs.push(evilSrc);
      fs.symlinkSync('/etc/passwd', path.join(evilSrc, 'link'));
      const evilTar = await streamToBuffer(
        tar.create({ gzip: true, cwd: evilSrc }, ['link']) as unknown as Readable,
      );
      const badRes = await fetch(`http://127.0.0.1:${port}/cloud-api/v1/me/dsh-home/import`, {
        method: 'POST',
        headers: { Cookie: cookie },
        body: evilTar,
      });
      expect(badRes.status).toBe(400);
      // Existing .dsh remains untouched after rejected import
      expect(fs.readFileSync(path.join(dshDir, 'config.json'), 'utf8')).toBe('{"ok":true}');

      // Reject path traversal tar entry directly
      const travTar = buildSingleEntryTarGz('../escape.txt', Buffer.from('bad'));
      await expect(
        replaceDshHomeFromTarGz(vol, Readable.from(travTar), 1024 * 1024),
      ).rejects.toThrow(/illegal path/);

      // Multi-chunk larger file (~512 KiB) exercises streaming backpressure cleanly
      const bigContent = Buffer.alloc(512 * 1024, 0x61);
      const bigTar = buildSingleEntryTarGz('big.bin', bigContent);
      await replaceDshHomeFromTarGz(vol, Readable.from(bigTar), 2 * 1024 * 1024);
      expect(fs.readFileSync(path.join(vol, '.dsh', 'big.bin'))).toEqual(bigContent);
    } finally {
      await mgr.shutdown();
      store.close();
    }
  });
});

async function streamToBuffer(stream: Readable): Promise<Buffer> {
  const chunks: Buffer[] = [];
  for await (const c of stream) {
    chunks.push(Buffer.isBuffer(c) ? c : Buffer.from(c));
  }
  return Buffer.concat(chunks);
}

function buildSingleEntryTarGz(name: string, content: Buffer): Buffer {
  const header = Buffer.alloc(512);
  header.write(name, 0, Math.min(name.length, 100), 'utf8');
  header.write('0000644\0', 100, 'ascii');
  header.write('0000000\0', 108, 'ascii');
  header.write('0000000\0', 116, 'ascii');
  header.write(`${content.length.toString(8).padStart(11, '0')}\0`, 124, 'ascii');
  header.write(`${Math.floor(Date.now() / 1000).toString(8).padStart(11, '0')}\0`, 136, 'ascii');
  header.fill(0x20, 148, 156);
  header[156] = '0'.charCodeAt(0);
  header.write('ustar\0', 257, 'ascii');
  header.write('00', 263, 'ascii');
  let sum = 0;
  for (let i = 0; i < 512; i++) sum += header[i];
  header.write(`${sum.toString(8).padStart(6, '0')}\0 `, 148, 'ascii');

  const padLen = (512 - (content.length % 512)) % 512;
  const tarBuf = Buffer.concat([header, content, Buffer.alloc(padLen), Buffer.alloc(1024)]);
  return zlib.gzipSync(tarBuf);
}
