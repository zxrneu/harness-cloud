import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import { Authenticator, SESSION_COOKIE_NAME } from '../src/auth/auth.js';
import { defaultConfig, validateConfig } from '../src/config/config.js';
import {
  GatewayProxy,
  prepareUpstreamHeaders,
  rewriteLocationHeader,
  rewriteSetCookies,
} from '../src/gateway/proxy.js';
import { WsFrameActivityTracker } from '../src/gateway/ws-tracker.js';
import { LlmProxy } from '../src/llmproxy/proxy.js';
import {
  GATEWAY_SECRET_HEADER,
  GUEST_STATUS_PATH,
  OrchestratorManager,
  type Logger,
} from '../src/orchestrator/manager.js';
import {
  newTcpHandle,
  type InstanceHandle,
  type ManagedInstance,
  type RuntimeDriver,
  type StartSpec,
} from '../src/runtime/driver.js';
import { Store } from '../src/store/sqlite.js';

const silentLogger: Logger = { debug() {}, info() {}, warn() {}, error() {} };
const servers: http.Server[] = [];
const tmpDirs: string[] = [];

afterEach(async () => {
  while (servers.length > 0) {
    const s = servers.pop()!;
    await new Promise<void>((r) => {
      s.close(() => r());
      s.closeAllConnections();
    });
  }
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('gateway header & cookie helpers + WS frame tracker', () => {
  it('rewrites Location and Set-Cookie headers safely and strips cloud headers', () => {
    expect(rewriteLocationHeader('/settings', '/u/alice/')).toBe('/u/alice/settings');
    expect(rewriteLocationHeader('/u/alice/done', '/u/alice/')).toBe('/u/alice/done');
    expect(rewriteLocationHeader('https://example.com/a', '/u/alice/')).toBe('https://example.com/a');

    const cookies = rewriteSetCookies(
      [
        `${SESSION_COOKIE_NAME}=hijack; Path=/`,
        'dsh_pref=dark; Domain=evil.com; Path=/; HttpOnly',
      ],
      '/u/alice/',
      true,
    );
    expect(cookies).toHaveLength(1);
    expect(cookies[0]).toContain('dsh_pref=dark');
    expect(cookies[0]).toContain('Path=/u/alice/');
    expect(cookies[0]).toContain('Secure');
    expect(cookies[0]).not.toContain('Domain=');

    const upHeaders = prepareUpstreamHeaders(
      {
        'x-dsh-cloud-gateway-secret': 'spoofed',
        'x-dsh-cloud-extra': 'spoofed',
        authorization: 'Bearer user-jwt',
        connection: 'keep-alive, x-custom-hop',
        'x-custom-hop': 'strip-me',
        cookie: `${SESSION_COOKIE_NAME}=secret; app_theme=dark`,
      },
      'real-secret',
    );
    expect(upHeaders[GATEWAY_SECRET_HEADER]).toBe('real-secret');
    expect(upHeaders['x-dsh-cloud-extra']).toBeUndefined();
    expect(upHeaders.authorization).toBeUndefined();
    expect(upHeaders.connection).toBeUndefined();
    expect(upHeaders['x-custom-hop']).toBeUndefined();
    expect(upHeaders.cookie).toBe('app_theme=dark');
  });

  it('distinguishes RFC 6455 data frames from Ping/Pong/Close control frames', () => {
    const clientTracker = new WsFrameActivityTracker(false);
    // Masked Ping (opcode 0x9, FIN=1 -> 0x89, mask=1 len=2 -> 0x82, 4-byte mask + 2-byte payload)
    const pingFrame = Buffer.from([0x89, 0x82, 1, 2, 3, 4, 0x68, 0x69]);
    expect(clientTracker.feed(pingFrame)).toBe(false);

    // Masked Text frame (opcode 0x1, FIN=1 -> 0x81, mask=1 len=2 -> 0x82)
    const textFrame = Buffer.from([0x81, 0x82, 1, 2, 3, 4, 0x68, 0x69]);
    expect(clientTracker.feed(textFrame)).toBe(true);

    // Upstream tracker skips HTTP/1.1 101 headers first, then ignores Pong (0x8A) and detects Binary (0x82)
    const upTracker = new WsFrameActivityTracker(true);
    const http101 = Buffer.from('HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n');
    const pongFrame = Buffer.from([0x8a, 0x00]);
    const binFrame = Buffer.from([0x82, 0x01, 0x42]);
    expect(upTracker.feed(Buffer.concat([http101, pongFrame]))).toBe(false);
    expect(upTracker.feed(binFrame)).toBe(true);
  });
});

describe('GatewayProxy HTTP & WebSocket tunneling', () => {
  it('proxies tenant HTTP, blocks cross-tenant/status probe, returns waking page, and tunnels WebSocket', async () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-gw-'));
    tmpDirs.push(dir);

    let lastSeenHost = '';
    let lastSeenSecret = '';
    let lastSeenPath = '';

    const guestDriver: RuntimeDriver = {
      name: () => 'fake',
      async ensureVolume(tenantId) {
        const vol = path.join(dir, 'tenants', tenantId, 'home');
        fs.mkdirSync(path.join(vol, '.dsh'), { recursive: true });
        return vol;
      },
      async start(spec: StartSpec): Promise<InstanceHandle> {
        const guestSrv = http.createServer((req, res) => {
          if (req.url === GUEST_STATUS_PATH) {
            res.writeHead(200, { 'Content-Type': 'application/json' });
            res.end(JSON.stringify({ ready: true, activeTasks: false, activity: {} }));
            return;
          }
          lastSeenHost = req.headers.host ?? '';
          lastSeenSecret = String(req.headers[GATEWAY_SECRET_HEADER] ?? '');
          lastSeenPath = req.url ?? '';
          res.writeHead(200, {
            'Content-Type': 'text/plain',
            'Set-Cookie': 'dsh_ui=1; Path=/',
          });
          res.end(`hello:${req.url}`);
        });
        guestSrv.on('upgrade', (req, socket) => {
          const secOk = req.headers[GATEWAY_SECRET_HEADER] === spec.gatewaySecret;
          if (!secOk) {
            socket.write('HTTP/1.1 401 Unauthorized\r\n\r\n');
            socket.destroy();
            return;
          }
          const key = String(req.headers['sec-websocket-key'] ?? '');
          const accept = crypto
            .createHash('sha1')
            .update(`${key}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`)
            .digest('base64');
          socket.write(
            `HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`,
          );
          socket.on('data', (chunk) => {
            socket.write(chunk); // raw echo
          });
          socket.on('end', () => socket.destroy());
          socket.on('error', () => socket.destroy());
        });
        servers.push(guestSrv);
        await new Promise<void>((r) => guestSrv.listen(0, '127.0.0.1', () => r()));
        const port = (guestSrv.address() as { port: number }).port;
        return newTcpHandle(`guest-${spec.tenantId}`, '127.0.0.1', port);
      },
      async stop() {},
      async listManaged(): Promise<ManagedInstance[]> {
        return [];
      },
    };

    const cfg = validateConfig({ ...defaultConfig({}), dataDir: dir, driver: 'local' });
    const store = Store.open(path.join(dir, 'dsh-cloud.sqlite'));
    const llmProxy = new LlmProxy('https://api.deepseek.com', 'sk-test', store);
    const mgr = new OrchestratorManager(cfg, store, guestDriver, llmProxy, silentLogger);
    const auth = new Authenticator({ signingSecret: cfg.authSigningSecret, allowDevLogin: true });
    const proxy = new GatewayProxy(auth, mgr, false, 5_000);

    const gwSrv = http.createServer((req, res) => {
      const p = new URL(req.url ?? '/', 'http://localhost').pathname;
      if (p.startsWith('/u/')) void proxy.serveTenant(req, res);
      else void proxy.serveRoot(req, res);
    });
    gwSrv.on('upgrade', (req, sock, head) => {
      void proxy.handleUpgrade(req, sock, head);
    });
    servers.push(gwSrv);
    await new Promise<void>((r) => gwSrv.listen(0, '127.0.0.1', () => r()));
    const gwPort = (gwSrv.address() as { port: number }).port;

    try {
      const { token: aliceTok } = auth.issueSessionToken('alice', 'alice');
      const cookie = `${SESSION_COOKIE_NAME}=${aliceTok}`;

      // Bare /u/alice redirects to /u/alice/
      const bare = await fetch(`http://127.0.0.1:${gwPort}/u/alice`, {
        headers: { Cookie: cookie },
        redirect: 'manual',
      });
      expect(bare.status).toBe(302);
      expect(bare.headers.get('location')).toBe('/u/alice/');

      // Cross-tenant access -> 403
      const cross = await fetch(`http://127.0.0.1:${gwPort}/u/bob/`, {
        headers: { Cookie: cookie },
      });
      expect(cross.status).toBe(403);

      // Internal guest status route blocked -> 404
      const blocked = await fetch(`http://127.0.0.1:${gwPort}/u/alice${GUEST_STATUS_PATH}`, {
        headers: { Cookie: cookie },
      });
      expect(blocked.status).toBe(404);

      // WebSocket upgrade while stopped returns 503 and does NOT wake the instance
      const stoppedWsResp = await rawUpgradeRequest(gwPort, '/u/alice/ws', cookie);
      expect(stoppedWsResp).toContain('HTTP/1.1 503 Service Unavailable');
      expect(stoppedWsResp).toContain('Retry-After: 5');
      expect(mgr.getRunning('alice')).toBeUndefined();

      // Top-level HTML GET when stopped returns waking page & triggers background wake
      const wakePage = await fetch(`http://127.0.0.1:${gwPort}/u/alice/`, {
        headers: { Cookie: cookie, Accept: 'text/html' },
      });
      expect(wakePage.status).toBe(200);
      expect(await wakePage.text()).toContain('Waking your DeepSeek Harness workspace');

      // Non-HTML API call waits for boot and proxies with stripped path + secret + rewritten Set-Cookie
      const apiResp = await fetch(`http://127.0.0.1:${gwPort}/u/alice/api/ping?x=1`, {
        headers: { Cookie: cookie, 'x-dsh-cloud-gateway-secret': 'fake' },
      });
      expect(apiResp.status).toBe(200);
      expect(await apiResp.text()).toBe('hello:/api/ping?x=1');
      expect(lastSeenPath).toBe('/api/ping?x=1');
      expect(lastSeenHost).toBe(`127.0.0.1:${gwPort}`);
      expect(lastSeenSecret).not.toBe('fake');
      expect(apiResp.headers.get('set-cookie')).toContain('Path=/u/alice/');

      // WebSocket upgrade while running tunnels bidirectionally
      const wsResult = await rawUpgradeEcho(gwPort, '/u/alice/ws', cookie);
      expect(wsResult.head).toContain('HTTP/1.1 101 Switching Protocols');
      expect(wsResult.echoed).toEqual(Buffer.from([0x81, 0x02, 0x6f, 0x6b]));
    } finally {
      await mgr.shutdown();
      store.close();
    }
  });
});

function rawUpgradeRequest(port: number, reqPath: string, cookie: string): Promise<string> {
  return new Promise((resolve, reject) => {
    const sock = net.createConnection({ host: '127.0.0.1', port }, () => {
      sock.write(
        `GET ${reqPath} HTTP/1.1\r\nHost: 127.0.0.1:${port}\r\nCookie: ${cookie}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n`,
      );
    });
    const chunks: Buffer[] = [];
    sock.on('data', (c) => chunks.push(c));
    sock.on('end', () => resolve(Buffer.concat(chunks).toString('utf8')));
    sock.on('error', reject);
  });
}

function rawUpgradeEcho(
  port: number,
  reqPath: string,
  cookie: string,
): Promise<{ head: string; echoed: Buffer }> {
  return new Promise((resolve, reject) => {
    const sock = net.createConnection({ host: '127.0.0.1', port }, () => {
      sock.write(
        `GET ${reqPath} HTTP/1.1\r\nHost: 127.0.0.1:${port}\r\nCookie: ${cookie}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n`,
      );
    });
    let stage: 'head' | 'echo' = 'head';
    let head = '';
    const frame = Buffer.from([0x81, 0x02, 0x6f, 0x6b]);
    sock.on('data', (chunk: Buffer) => {
      if (stage === 'head') {
        head += chunk.toString('latin1');
        if (head.includes('\r\n\r\n')) {
          stage = 'echo';
          sock.write(frame);
        }
      } else {
        sock.destroy();
        resolve({ head, echoed: chunk });
      }
    });
    sock.on('error', reject);
  });
}
