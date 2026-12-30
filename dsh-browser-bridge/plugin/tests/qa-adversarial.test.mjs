import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash, randomBytes } from 'node:crypto';
import { createServer } from 'node:http';
import { connect as netConnect } from 'node:net';
import { mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';

import {
  BridgeErrorCode,
  DEFAULT_TRANSFER_PREFIX,
  DEFAULT_WS_PATH,
  TRANSFER_TICKET_HEADER,
  TRANSFER_TOKEN_HEADER,
  WS_AUTH_SUBPROTOCOL_PREFIX,
  WS_SUBPROTOCOL,
  createRpcNotification,
  createRpcResult,
  parseRpcFrame,
} from '../lib/protocol.js';
import { acceptWebSocketUpgrade } from '../lib/rfc6455.js';
import { createBrowserBridgeController } from '../lib/index.js';
import { createOffscreenTransport } from '../../extension/offscreen/ws-client.js';

function makeTmpDir() {
  return mkdtempSync(join(tmpdir(), 'dsh-bridge-qa-'));
}

function encodeClientFrame(opcode, payloadBuf, { fin = true, masked = true } = {}) {
  const payload = Buffer.isBuffer(payloadBuf) ? payloadBuf : Buffer.from(payloadBuf);
  const len = payload.length;
  const b0 = (fin ? 0x80 : 0x00) | (opcode & 0x0f);
  const maskBit = masked ? 0x80 : 0x00;
  let header;
  if (len < 126) {
    header = Buffer.alloc(2);
    header[0] = b0;
    header[1] = maskBit | len;
  } else if (len <= 0xffff) {
    header = Buffer.alloc(4);
    header[0] = b0;
    header[1] = maskBit | 126;
    header.writeUInt16BE(len, 2);
  } else {
    header = Buffer.alloc(10);
    header[0] = b0;
    header[1] = maskBit | 127;
    header.writeBigUInt64BE(BigInt(len), 2);
  }
  if (!masked) {
    return Buffer.concat([header, payload]);
  }
  const maskKey = randomBytes(4);
  const maskedPayload = Buffer.allocUnsafe(len);
  for (let i = 0; i < len; i += 1) {
    maskedPayload[i] = payload[i] ^ maskKey[i & 3];
  }
  return Buffer.concat([header, maskKey, maskedPayload]);
}

function decodeFirstServerFrame(buf) {
  const opcode = buf[0] & 0x0f;
  let len = buf[1] & 0x7f;
  let offset = 2;
  if (len === 126) {
    len = buf.readUInt16BE(2);
    offset = 4;
  } else if (len === 127) {
    len = Number(buf.readBigUInt64BE(2));
    offset = 10;
  }
  return { opcode, payload: buf.subarray(offset, offset + len) };
}

test('QA RFC 6455: fragmented frames, 64-bit (>65KB) frames, ping/pong, unmasked rejection (1002), oversized rejection (1009)', async () => {
  const received = [];
  let lastClose = null;
  let lastWs = null;

  const srv = createServer();
  srv.on('upgrade', (req, socket, head) => {
    const ws = acceptWebSocketUpgrade(req, socket, head, {
      selectedProtocol: WS_SUBPROTOCOL,
      maxPayloadBytes: 512 * 1024,
    });
    lastWs = ws;
    ws.on('message', (msg) => received.push(msg));
    ws.on('close', (code, reason) => { lastClose = { code, reason }; });
  });
  await new Promise((r) => srv.listen(0, '127.0.0.1', r));
  const { port } = srv.address();

  async function dialRawWs() {
    const sock = netConnect(port, '127.0.0.1');
    await new Promise((r) => sock.once('connect', r));
    sock.write(
      `GET / HTTP/1.1\r\nHost: 127.0.0.1:${port}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n`,
    );
    await new Promise((resolve) => {
      let acc = Buffer.alloc(0);
      const onData = (c) => {
        acc = Buffer.concat([acc, c]);
        if (acc.includes('\r\n\r\n')) {
          sock.off('data', onData);
          resolve();
        }
      };
      sock.on('data', onData);
    });
    return sock;
  }

  try {
    // 1. Multi-frame fragmented text + 350KB 64-bit length frame + ping/pong
    const s1 = await dialRawWs();
    s1.write(encodeClientFrame(0x1, Buffer.from('hello '), { fin: false }));
    s1.write(encodeClientFrame(0x0, Buffer.from('fragmented '), { fin: false }));
    s1.write(encodeClientFrame(0x0, Buffer.from('world!'), { fin: true }));

    const bigPayload = 'A'.repeat(350 * 1024); // > 65535 bytes -> 64-bit extended length
    // Deliver in small TCP slices to stress partial-header reassembly
    const bigFrame = encodeClientFrame(0x1, Buffer.from(bigPayload), { fin: true });
    for (let i = 0; i < bigFrame.length; i += 4096) {
      s1.write(bigFrame.subarray(i, Math.min(i + 4096, bigFrame.length)));
    }

    // Ping frame -> expect Pong with exact payload
    const pongPromise = new Promise((resolve) => {
      s1.once('data', (d) => resolve(decodeFirstServerFrame(d)));
    });
    s1.write(encodeClientFrame(0x9, Buffer.from('hb-42'), { fin: true }));
    const pong = await pongPromise;
    assert.equal(pong.opcode, 0xA);
    assert.equal(pong.payload.toString('utf8'), 'hb-42');

    await new Promise((r) => setTimeout(r, 40));
    assert.equal(received[0], 'hello fragmented world!');
    assert.equal(received[1].length, 350 * 1024);
    assert.equal(received[1], bigPayload);
    s1.destroy();

    // 2. Unmasked client frame MUST close with 1002
    lastClose = null;
    const s2 = await dialRawWs();
    s2.write(encodeClientFrame(0x1, Buffer.from('unmasked'), { masked: false }));
    await new Promise((r) => setTimeout(r, 40));
    assert.equal(lastClose?.code, 1002);
    s2.destroy();

    // 3. Oversized frame (> 512KB maxPayloadBytes) MUST close with 1009
    lastClose = null;
    const s3 = await dialRawWs();
    s3.write(encodeClientFrame(0x1, Buffer.alloc(600 * 1024, 0x61), { masked: true }));
    await new Promise((r) => setTimeout(r, 40));
    assert.equal(lastClose?.code, 1009);
    s3.destroy();
    assert.ok(lastWs);
  } finally {
    await new Promise((r) => srv.close(() => r()));
  }
});

async function createFullHost({ workspaceRoot, stateDir, approvalDecision = 'allowed-once' }) {
  const exactRoutes = new Map();
  const prefixRoutes = new Map();
  const upgradeRoutes = new Map();
  const registeredTools = new Map();

  const server = createServer(async (req, res) => {
    const urlObj = new URL(req.url || '/', `http://${req.headers.host || '127.0.0.1'}`);
    if (exactRoutes.has(urlObj.pathname)) {
      await exactRoutes.get(urlObj.pathname).handler(req, res);
      return;
    }
    for (const [prefix, route] of prefixRoutes.entries()) {
      if (urlObj.pathname === prefix || urlObj.pathname.startsWith(`${prefix}/`)) {
        await route.handler(req, res);
        return;
      }
    }
    res.writeHead(404);
    res.end('not found');
  });
  server.on('upgrade', async (req, socket, head) => {
    const urlObj = new URL(req.url || '/', `http://${req.headers.host || '127.0.0.1'}`);
    const route = upgradeRoutes.get(urlObj.pathname);
    if (!route) {
      socket.destroy();
      return;
    }
    await route.handler(req, socket, head);
  });
  await new Promise((r) => server.listen(0, '127.0.0.1', r));
  const { port } = server.address();

  const ctx = {
    webStartup: { host: '127.0.0.1', port, publicUrl: `http://127.0.0.1:${port}` },
    webServer: {
      protocol: 'http:',
      register(route) {
        const m = route.kind === 'exact' ? exactRoutes : prefixRoutes;
        m.set(route.path, route);
        return () => m.delete(route.path);
      },
      registerUpgrade(route) {
        upgradeRoutes.set(route.path, route);
        return () => upgradeRoutes.delete(route.path);
      },
    },
    on() { return () => {}; },
    tools: {
      register(t) {
        registeredTools.set(t.name, t);
        return () => registeredTools.delete(t.name);
      },
    },
    approval: {
      async request() { return approvalDecision; },
    },
  };

  const controller = createBrowserBridgeController(ctx, {
    stateDir,
    workspaceRoot,
    cdpProvider: 'external',
    allowMissingOrigin: true,
    toolTimeoutMs: 5000,
  });
  await controller.mount();

  return {
    port,
    controller,
    tools: registeredTools,
    async close() {
      await controller.dispose();
      await new Promise((r) => server.close(() => r()));
    },
  };
}

test('QA Large Bidirectional Files: 350KB multi-chunk WSS + 5MB HTTPS streaming ticket + race/direction/tamper attacks', async () => {
  const dir = makeTmpDir();
  const wsDir = join(dir, 'workspace');
  mkdirSync(wsDir, { recursive: true });

  const mediumBuf = randomBytes(350 * 1024); // > 256KB -> 2 WSS chunks, each > 65KB base64!
  const largeBuf = randomBytes(5 * 1024 * 1024); // > 4MB -> HTTPS streaming ticket!
  writeFileSync(join(wsDir, 'medium.bin'), mediumBuf);
  writeFileSync(join(wsDir, 'large.bin'), largeBuf);

  const host = await createFullHost({ workspaceRoot: wsDir, stateDir: join(dir, 'state') });
  const offscreen = createOffscreenTransport({ sendToServiceWorker: async () => {} });

  try {
    const token = host.controller.tokenStore.getActiveToken();
    const extWs = new WebSocket(`ws://127.0.0.1:${host.port}${DEFAULT_WS_PATH}`, [
      WS_SUBPROTOCOL,
      WS_AUTH_SUBPROTOCOL_PREFIX + token,
    ]);
    await new Promise((resolve, reject) => {
      extWs.addEventListener('open', resolve, { once: true });
      extWs.addEventListener('error', reject, { once: true });
    });

    extWs.send(JSON.stringify(createRpcNotification('bridge/hello', {
      extensionVersion: '0.1.0',
      capabilities: { allowFileTransfer: true, allowInteraction: true, allowNavigation: true, allowDebugRead: true },
      tabs: [{ tabId: 7, title: 'Upload Page', url: 'https://upload.example.com', active: true, attached: true }],
    })));

    const chunkStore = new Map();
    const uploadedHashes = [];

    extWs.addEventListener('message', async (ev) => {
      const frame = parseRpcFrame(String(ev.data));
      if (!frame || frame.kind !== 'request') return;
      if (frame.method === 'file/chunk') {
        const { transferId, index, total, base64 } = frame.params;
        let st = chunkStore.get(transferId);
        if (!st) { st = new Array(total); chunkStore.set(transferId, st); }
        st[index] = Buffer.from(base64, 'base64');
        extWs.send(JSON.stringify(createRpcResult(frame.id, { ok: true })));
      } else if (frame.method === 'file/uploadToElement') {
        const { transfer, sha256 } = frame.params;
        let bytes;
        if (transfer.kind === 'inline-chunks') {
          bytes = Buffer.concat(chunkStore.get(transfer.transferId));
        } else {
          // Exercise the REAL OffscreenTransport.fetchTransfer over HTTP!
          const fetched = await offscreen.fetchTransfer({
            url: transfer.url,
            ticket: transfer.ticket,
            token,
            expectedSha256: sha256,
            maxBytes: 50 * 1024 * 1024,
          });
          assert.equal(fetched.ok, true, fetched.error);
          bytes = Buffer.from(fetched.base64, 'base64');
        }
        uploadedHashes.push({
          filename: frame.params.filename,
          kind: transfer.kind,
          size: bytes.length,
          sha256: createHash('sha256').update(bytes).digest('hex'),
        });
        extWs.send(JSON.stringify(createRpcResult(frame.id, { ok: true, injectedMode: 'input', size: bytes.length })));
      } else {
        extWs.send(JSON.stringify(createRpcResult(frame.id, { ok: true })));
      }
    });

    await new Promise((r) => setTimeout(r, 40));

    // 1. 350KB multi-chunk WSS transfer
    const rMed = await host.tools.get('browser_upload_file').execute(
      { tabId: 7, selector: 'input[type=file]', workspacePath: 'medium.bin' },
      {},
    );
    assert.equal(rMed.ok, true);
    assert.equal(uploadedHashes[0].kind, 'inline-chunks');
    assert.equal(uploadedHashes[0].size, mediumBuf.length);
    assert.equal(uploadedHashes[0].sha256, createHash('sha256').update(mediumBuf).digest('hex'));

    // 2. 5MB HTTPS streaming ticket transfer
    const rLarge = await host.tools.get('browser_upload_file').execute(
      { tabId: 7, selector: 'input[type=file]', workspacePath: 'large.bin' },
      {},
    );
    assert.equal(rLarge.ok, true);
    assert.equal(uploadedHashes[1].kind, 'http-ticket');
    assert.equal(uploadedHashes[1].size, largeBuf.length);
    assert.equal(uploadedHashes[1].sha256, createHash('sha256').update(largeBuf).digest('hex'));

    // 3. Reverse 5MB PUT streaming transfer + tampered SHA-256 rejection (422) + direction confusion (GET on PUT ticket -> 404)
    const revSha = createHash('sha256').update(largeBuf).digest('hex');
    const badTicket = host.controller.fileTransfer.createUploadTicket({
      filename: 'tampered.bin',
      mimeType: 'application/octet-stream',
      size: largeBuf.length,
      sha256: '0'.repeat(64),
    });
    // Direction confusion: GET on PUT ticket must return 404
    const dirConfuse = await fetch(`http://127.0.0.1:${host.port}${DEFAULT_TRANSFER_PREFIX}${badTicket.transferId}`, {
      method: 'GET',
      headers: { [TRANSFER_TOKEN_HEADER]: token, [TRANSFER_TICKET_HEADER]: badTicket.ticket },
    });
    assert.equal(dirConfuse.status, 404);

    // Tampered SHA-256 PUT must return 422
    const tamperRes = await fetch(`http://127.0.0.1:${host.port}${DEFAULT_TRANSFER_PREFIX}${badTicket.transferId}`, {
      method: 'PUT',
      headers: { [TRANSFER_TOKEN_HEADER]: token, [TRANSFER_TICKET_HEADER]: badTicket.ticket },
      body: Buffer.from('corrupted'),
    });
    assert.equal(tamperRes.status, 422);

    // Legit 5MB reverse PUT using real OffscreenTransport.putTransfer
    const goodTicket = host.controller.fileTransfer.createUploadTicket({
      filename: 'big-export.bin',
      mimeType: 'application/octet-stream',
      size: largeBuf.length,
      sha256: revSha,
    });
    const putRes = await offscreen.putTransfer({
      url: `http://127.0.0.1:${host.port}${DEFAULT_TRANSFER_PREFIX}${goodTicket.transferId}`,
      ticket: goodTicket.ticket,
      token,
      mimeType: 'application/octet-stream',
      base64: largeBuf.toString('base64'),
    });
    assert.equal(putRes.ok, true);
    const rec = host.controller.fileTransfer.recordCapturedDownload({
      tabId: 7,
      downloadId: 'big-dl',
      filename: 'big-export.bin',
      mimeType: 'application/octet-stream',
      size: largeBuf.length,
      sha256: revSha,
      sourceKind: 'http',
      transfer: { kind: 'http-ticket', transferId: goodTicket.transferId },
    });
    const diskBytes = readFileSync(rec.workspacePath);
    assert.equal(createHash('sha256').update(diskBytes).digest('hex'), revSha);

    // 4. Concurrent double-GET race condition on a single-use ticket: exactly ONE succeeds (200), ONE fails (404)!
    const raceTicket = host.controller.fileTransfer.createDownloadTicket({
      filePath: join(wsDir, 'medium.bin'),
      filename: 'medium.bin',
      mimeType: 'application/octet-stream',
      size: mediumBuf.length,
      sha256: createHash('sha256').update(mediumBuf).digest('hex'),
    });
    const raceUrl = `http://127.0.0.1:${host.port}${DEFAULT_TRANSFER_PREFIX}${raceTicket.transferId}`;
    const raceHeaders = { [TRANSFER_TOKEN_HEADER]: token, [TRANSFER_TICKET_HEADER]: raceTicket.ticket };
    const [resA, resB] = await Promise.all([
      fetch(raceUrl, { headers: raceHeaders }),
      fetch(raceUrl, { headers: raceHeaders }),
    ]);
    const statuses = [resA.status, resB.status].sort((a, b) => a - b);
    assert.deepEqual(statuses, [200, 404]);

    extWs.close();
  } finally {
    await host.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test('QA Concurrency, Chaos & Resource Safety: per-tab lock, mid-flight disconnect, AbortSignal, ring buffer cap & redaction, hot-switch stress', async () => {
  const dir = makeTmpDir();
  const wsDir = join(dir, 'workspace');
  mkdirSync(wsDir, { recursive: true });
  const host = await createFullHost({ workspaceRoot: wsDir, stateDir: join(dir, 'state') });

  try {
    const token = host.controller.tokenStore.getActiveToken();
    const ws1 = new WebSocket(`ws://127.0.0.1:${host.port}${DEFAULT_WS_PATH}`, [
      WS_SUBPROTOCOL,
      WS_AUTH_SUBPROTOCOL_PREFIX + token,
    ]);
    await new Promise((r) => ws1.addEventListener('open', r, { once: true }));
    ws1.send(JSON.stringify(createRpcNotification('bridge/hello', {
      extensionVersion: '0.1.0',
      capabilities: { allowInteraction: true, allowDebugRead: true, allowNavigation: true },
      tabs: [{ tabId: 9, title: 'App', url: 'https://app.example.com', active: true, attached: true }],
    })));

    // 1. Per-tab lock prevents interleaving across 5 concurrent clicks
    const timeline = [];
    let holdNextCall = false;
    ws1.addEventListener('message', (ev) => {
      const frame = parseRpcFrame(String(ev.data));
      if (!frame || frame.kind !== 'request') return;
      if (holdNextCall) return; // Simulate hung extension for abort/disconnect tests
      if (frame.params?.method === 'DOM.getDocument') {
        timeline.push('start');
        setTimeout(() => ws1.send(JSON.stringify(createRpcResult(frame.id, { root: { nodeId: 1 } }))), 5);
      } else if (frame.params?.method === 'DOM.querySelector') {
        ws1.send(JSON.stringify(createRpcResult(frame.id, { nodeId: 2 })));
      } else if (frame.params?.method === 'DOM.describeNode') {
        ws1.send(JSON.stringify(createRpcResult(frame.id, { node: { backendNodeId: 5 } })));
      } else if (frame.params?.method === 'DOM.getBoxModel') {
        ws1.send(JSON.stringify(createRpcResult(frame.id, { model: { content: [0, 0, 20, 0, 20, 20, 0, 20] } })));
      } else if (frame.params?.method === 'Input.dispatchMouseEvent' && frame.params?.params?.type === 'mouseReleased') {
        timeline.push('end');
        ws1.send(JSON.stringify(createRpcResult(frame.id, {})));
      } else {
        ws1.send(JSON.stringify(createRpcResult(frame.id, {})));
      }
    });
    await new Promise((r) => setTimeout(r, 30));

    await Promise.all(
      Array.from({ length: 5 }, () => host.tools.get('browser_click').execute({ tabId: 9, selector: '#btn' }, {})),
    );
    // Strict alternating start/end proves zero interleaving!
    assert.deepEqual(timeline, ['start', 'end', 'start', 'end', 'start', 'end', 'start', 'end', 'start', 'end']);

    // 2. Ring buffer cap (250 console + 250 network events -> capped at 200) and sensitive header redaction
    for (let i = 0; i < 250; i += 1) {
      ws1.send(JSON.stringify(createRpcNotification('cdp/event', {
        tabId: 9,
        method: 'Runtime.consoleAPICalled',
        params: { type: 'log', args: [{ value: `msg-${i}` }] },
      })));
      ws1.send(JSON.stringify(createRpcNotification('cdp/event', {
        tabId: 9,
        method: 'Network.requestWillBeSent',
        params: {
          requestId: `r-${i}`,
          request: {
            url: `https://api.example.com/${i}`,
            method: 'GET',
            headers: { Authorization: 'Bearer super-secret', Cookie: 'sid=topsecret', Accept: 'application/json' },
          },
        },
      })));
    }
    await new Promise((r) => setTimeout(r, 80));
    const logs = await host.tools.get('browser_console_logs').execute({ tabId: 9, limit: 200 }, {});
    assert.equal(logs.entries.length, 200);
    assert.equal(logs.entries[0].text, 'msg-50');
    assert.equal(logs.entries[199].text, 'msg-249');

    const netReqs = await host.tools.get('browser_network_requests').execute({ tabId: 9, limit: 200 }, {});
    assert.equal(netReqs.requests.length, 200);
    assert.equal(netReqs.requests[0].requestHeaders.Authorization, '[REDACTED]');
    assert.equal(netReqs.requests[0].requestHeaders.Cookie, '[REDACTED]');
    assert.equal(netReqs.requests[0].requestHeaders.Accept, 'application/json');

    // 3. AbortSignal mid-flight cancellation cleans up _pending immediately
    holdNextCall = true;
    const ac = new AbortController();
    const pAbort = host.controller.bridge.request('tab/list', {}, { signal: ac.signal });
    ac.abort();
    await assert.rejects(() => pAbort, (e) => e.code === BridgeErrorCode.TIMEOUT);
    assert.equal(host.controller.bridge._pending.size, 0);

    // 4. Stale connection takeover (2nd extension connects -> 1st gets close code 4001)
    const ws1Closed = new Promise((resolve) => ws1.addEventListener('close', (ev) => resolve(ev.code), { once: true }));
    const ws2 = new WebSocket(`ws://127.0.0.1:${host.port}${DEFAULT_WS_PATH}`, [
      WS_SUBPROTOCOL,
      WS_AUTH_SUBPROTOCOL_PREFIX + token,
    ]);
    await new Promise((r) => ws2.addEventListener('open', r, { once: true }));
    assert.equal(await ws1Closed, 4001);

    // 5. Mid-flight disconnect rejects pending RPC immediately (not waiting 5s timeout)
    const t0 = Date.now();
    const pDrop = host.controller.bridge.request('tab/list', {});
    ws2.close();
    await assert.rejects(() => pDrop, (e) => e.code === BridgeErrorCode.EXTENSION_DISCONNECTED);
    assert.ok(Date.now() - t0 < 1000, 'mid-flight disconnect took too long to reject pending RPC');

    // 6. Repeated hot-switch native <-> cdp-relay stress test (zero listener leaks)
    for (let i = 0; i < 4; i += 1) {
      await host.controller.activateMode('cdp-relay', 'external');
      assert.equal(host.controller.bridge.listenerCount('cdpEvent'), 1);
      await host.controller.activateMode('native');
      assert.equal(host.controller.bridge.listenerCount('cdpEvent'), 0);
    }
  } finally {
    await host.close();
    rmSync(dir, { recursive: true, force: true });
  }
});
