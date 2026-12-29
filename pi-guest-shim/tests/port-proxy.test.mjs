import assert from 'node:assert/strict';
import http from 'node:http';
import net from 'node:net';
import test from 'node:test';

import {
  PORTS_PATH,
  PORT_PROXY_PREFIX,
  PORT_WS_PATH,
  PREVIEW_ERROR_HEADER,
  PREVIEW_PATH_HEADER,
  PREVIEW_PORT_HEADER,
  parsePortProxyPath,
  parsePreviewPort,
} from '../port-proxy.mjs';
import { createShimServer } from '../server.mjs';

const TEST_SECRET = '0123456789abcdef0123456789abcdef0123456789ab';

function startHttpServer(handler) {
  return new Promise((resolve) => {
    const srv = http.createServer(handler);
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      resolve({ server: srv, port: addr.port });
    });
  });
}

test('parsePreviewPort enforces range and reserved platform ports', () => {
  assert.equal(parsePreviewPort('80'), null);
  assert.equal(parsePreviewPort('1023'), null);
  assert.equal(parsePreviewPort('3080'), null);
  assert.equal(parsePreviewPort('30141'), null);
  assert.equal(parsePreviewPort('8799'), null);
  assert.equal(parsePreviewPort('49983'), null);
  assert.equal(parsePreviewPort('65536'), null);
  assert.equal(parsePreviewPort('abc'), null);
  assert.equal(parsePreviewPort('5173'), 5173);
  assert.equal(parsePreviewPort('5173', new Set([5173])), null);
});

test('parsePortProxyPath extracts port and preserves subpath + query', () => {
  const parsed = parsePortProxyPath('/_dsh_cloud/port/5173/assets/app.js?v=2');
  assert.deepEqual(parsed, { port: 5173, forwardPath: '/assets/app.js?v=2' });

  const root = parsePortProxyPath('/_dsh_cloud/port/5173');
  assert.deepEqual(root, { port: 5173, forwardPath: '/' });

  const blocked = parsePortProxyPath('/_dsh_cloud/port/3080/secret');
  assert.deepEqual(blocked, { port: null, forwardPath: '/' });
});

test('pi-guest-shim port discovery, HTTP proxy, header sanitization, and WebSocket tunnel', async (t) => {
  // Start a mock user app on an ephemeral loopback port.
  const { server: appSrv, port: appPort } = await startHttpServer((req, res) => {
    if (req.url === '/redirect') {
      res.writeHead(302, { location: `http://localhost:${appPort}/dashboard?ok=1` });
      res.end();
      return;
    }
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(
      JSON.stringify({
        url: req.url,
        host: req.headers.host,
        xfh: req.headers['x-forwarded-host'],
        xfp: req.headers['x-forwarded-proto'],
        leakedSecret: req.headers['x-dsh-cloud-gateway-secret'] || null,
      }),
    );
  });

  const upgradeSockets = new Set();
  appSrv.on('upgrade', (req, socket) => {
    upgradeSockets.add(socket);
    socket.on('close', () => upgradeSockets.delete(socket));
    socket.write(
      `HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Echo-Path: ${req.url}\r\nX-Echo-Host: ${req.headers.host}\r\n\r\n`,
    );
    socket.on('data', (chunk) => {
      socket.write(Buffer.concat([Buffer.from('echo:'), chunk]));
    });
  });

  t.after(async () => {
    for (const s of upgradeSockets) s.destroy();
    appSrv.closeAllConnections?.();
    await new Promise((resolve) => appSrv.close(resolve));
  });

  const { server: shimSrv } = createShimServer({
    expectedSecret: Buffer.from(TEST_SECRET, 'ascii'),
  });
  await new Promise((resolve) => shimSrv.listen(0, '127.0.0.1', resolve));
  const shimPort = shimSrv.address().port;
  t.after(async () => {
    shimSrv.closeAllConnections?.();
    await new Promise((resolve) => shimSrv.close(resolve));
  });

  // 1. Port discovery requires secret and discovers our running appPort.
  const unauthRes = await fetch(`http://127.0.0.1:${shimPort}${PORTS_PATH}`);
  assert.equal(unauthRes.status, 401);
  await unauthRes.text();

  const portsRes = await fetch(`http://127.0.0.1:${shimPort}${PORTS_PATH}`, {
    headers: { 'x-dsh-cloud-gateway-secret': TEST_SECRET },
  });
  assert.equal(portsRes.status, 200);
  const portsJson = await portsRes.json();
  assert.ok(Array.isArray(portsJson.ports));
  assert.ok(portsJson.ports.some((p) => p.port === appPort), `expected port ${appPort} in ${JSON.stringify(portsJson)}`);
  assert.ok(!portsJson.ports.some((p) => p.port === shimPort), 'shim own port must be filtered');

  // 2. HTTP proxy strips x-dsh-cloud-* headers and rewrites Host to localhost:<port>.
  const proxyRes = await fetch(`http://127.0.0.1:${shimPort}${PORT_PROXY_PREFIX}${appPort}/hello?x=1`, {
    headers: {
      'x-dsh-cloud-gateway-secret': TEST_SECRET,
      'x-forwarded-host': 'p5173-pi-alice.preview.example.com',
      'x-forwarded-proto': 'https',
    },
  });
  assert.equal(proxyRes.status, 200);
  const payload = await proxyRes.json();
  assert.equal(payload.url, '/hello?x=1');
  assert.equal(payload.host, `localhost:${appPort}`);
  assert.equal(payload.xfh, 'p5173-pi-alice.preview.example.com');
  assert.equal(payload.xfp, 'https');
  assert.equal(payload.leakedSecret, null);

  // 3. Loopback redirect Location is rewritten back to external host.
  const redirRes = await fetch(`http://127.0.0.1:${shimPort}${PORT_PROXY_PREFIX}${appPort}/redirect`, {
    redirect: 'manual',
    headers: {
      'x-dsh-cloud-gateway-secret': TEST_SECRET,
      'x-forwarded-host': 'p5173-pi-alice.preview.example.com',
      'x-forwarded-proto': 'https',
    },
  });
  assert.equal(redirRes.status, 302);
  assert.equal(redirRes.headers.get('location'), 'https://p5173-pi-alice.preview.example.com/dashboard?ok=1');
  await redirRes.text();

  // 4. Blocked port returns 400.
  const blockedRes = await fetch(`http://127.0.0.1:${shimPort}${PORT_PROXY_PREFIX}3080/`, {
    headers: { 'x-dsh-cloud-gateway-secret': TEST_SECRET },
  });
  assert.equal(blockedRes.status, 400);
  await blockedRes.text();

  // 5. Closed port returns 502 with X-Harness-Preview-Error: upstream_refused.
  const deadSrv = net.createServer();
  await new Promise((resolve) => deadSrv.listen(0, '127.0.0.1', resolve));
  const deadPort = deadSrv.address().port;
  await new Promise((resolve) => deadSrv.close(resolve));
  const refusedRes = await fetch(`http://127.0.0.1:${shimPort}${PORT_PROXY_PREFIX}${deadPort}/`, {
    headers: { 'x-dsh-cloud-gateway-secret': TEST_SECRET },
  });
  assert.equal(refusedRes.status, 502);
  assert.equal(refusedRes.headers.get(PREVIEW_ERROR_HEADER), 'upstream_refused');
  await refusedRes.text();

  // 6. WebSocket upgrade via /_dsh_cloud/port-ws tunnels bidirectionally.
  const wsResult = await new Promise((resolve, reject) => {
    const sock = net.createConnection({ host: '127.0.0.1', port: shimPort }, () => {
      sock.write(
        [
          `GET ${PORT_WS_PATH} HTTP/1.1`,
          `Host: 127.0.0.1:${shimPort}`,
          'Upgrade: websocket',
          'Connection: Upgrade',
          'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==',
          'Sec-WebSocket-Version: 13',
          `x-dsh-cloud-gateway-secret: ${TEST_SECRET}`,
          `${PREVIEW_PORT_HEADER}: ${appPort}`,
          `${PREVIEW_PATH_HEADER}: /hmr?token=abc`,
          '',
          '',
        ].join('\r\n'),
      );
    });
    let buf = '';
    let sentPing = false;
    const timer = setTimeout(() => {
      sock.destroy();
      reject(new Error('WS tunnel timed out: ' + buf));
    }, 3000);
    sock.on('data', (chunk) => {
      buf += chunk.toString('utf8');
      if (!sentPing && buf.includes('\r\n\r\n')) {
        sentPing = true;
        sock.write('ping-hmr');
      } else if (sentPing && buf.includes('echo:ping-hmr')) {
        clearTimeout(timer);
        sock.destroy();
        resolve(buf);
      }
    });
    sock.on('error', (err) => {
      clearTimeout(timer);
      reject(err);
    });
  });
  assert.ok(wsResult.includes('101 Switching Protocols'));
  assert.ok(wsResult.includes('X-Echo-Path: /hmr?token=abc'));
  assert.ok(wsResult.includes(`X-Echo-Host: localhost:${appPort}`));
  assert.ok(wsResult.includes('echo:ping-hmr'));
});
