import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { createServer } from 'node:http';
import { mkdtempSync, mkdirSync, readFileSync, symlinkSync, writeFileSync, rmSync } from 'node:fs';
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
import { PairingTokenStore } from '../lib/token-store.js';
import { FileTransferManager } from '../lib/file-transfer.js';
import { GuardrailEngine } from '../lib/guard.js';
import { createBrowserBridgeController } from '../lib/index.js';
import { buildAccessibilitySnapshot } from '../lib/ax-snapshot.js';
import { ServerWebSocket } from '../lib/rfc6455.js';

function makeTmpDir() {
  return mkdtempSync(join(tmpdir(), 'dsh-bridge-test-'));
}

/**
 * Minimal mock Cordis context wired to a real Node HTTP server so we can test
 * real RFC 6455 WebSocket connections, Origin checks, transfer tickets, and tools end-to-end.
 */
async function createTestHost({ workspaceRoot, stateDir, approvalDecision = 'allowed-once', mode = 'native' }) {
  const authListeners = [];
  const exactRoutes = new Map();
  const prefixRoutes = new Map();
  const upgradeRoutes = new Map();
  const registeredTools = new Map();
  const approvalCalls = [];

  const server = createServer(async (req, res) => {
    const urlObj = new URL(req.url || '/', `http://${req.headers.host || '127.0.0.1'}`);
    for (const listener of authListeners) {
      const decision = listener({ headers: req.headers, method: req.method, url: urlObj, transport: 'http' }, 'anonymous');
      if (decision) {
        if (decision.kind === 'deny') {
          res.writeHead(decision.status || 403);
          res.end('denied');
          return;
        }
        break;
      }
    }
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
    for (const listener of authListeners) {
      const decision = listener({ headers: req.headers, method: req.method, url: urlObj, transport: 'upgrade' }, 'anonymous');
      if (decision) {
        if (decision.kind === 'deny') {
          socket.write(`HTTP/1.1 ${decision.status || 403} Denied\r\nConnection: close\r\n\r\n`);
          socket.destroy();
          return;
        }
        break;
      }
    }
    const route = upgradeRoutes.get(urlObj.pathname);
    if (!route) {
      socket.destroy();
      return;
    }
    await route.handler(req, socket, head);
  });

  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const { port } = server.address();

  const ctx = {
    webStartup: { host: '127.0.0.1', port, publicUrl: `http://127.0.0.1:${port}` },
    webServer: {
      protocol: 'http:',
      register(route) {
        const map = route.kind === 'exact' ? exactRoutes : prefixRoutes;
        map.set(route.path, route);
        return () => map.delete(route.path);
      },
      registerUpgrade(route) {
        upgradeRoutes.set(route.path, route);
        return () => upgradeRoutes.delete(route.path);
      },
    },
    on(event, fn, opts) {
      if (event === 'webserver/authorize') {
        if (opts?.prepend) authListeners.unshift(fn);
        else authListeners.push(fn);
        return () => {
          const idx = authListeners.indexOf(fn);
          if (idx >= 0) authListeners.splice(idx, 1);
        };
      }
      return () => {};
    },
    tools: {
      register(tool) {
        registeredTools.set(tool.name, tool);
        return () => registeredTools.delete(tool.name);
      },
    },
    approval: {
      async request(req) {
        approvalCalls.push(req);
        return typeof approvalDecision === 'function' ? approvalDecision(req) : approvalDecision;
      },
    },
    attachments: {
      async saveImage({ data, mediaType, name }) {
        const digest = createHash('sha256').update(data).digest('hex');
        return {
          attachmentId: `sha256:${digest}`,
          mediaType,
          bytes: data.length,
          width: 1280,
          height: 720,
          ...(name ? { name } : {}),
        };
      },
    },
  };

  // Simulate upstream client-connection rejecting chrome-extension:// unless prepended bridge listener allows it!
  authListeners.push((req) => {
    const origin = req.headers.origin;
    if (origin && String(origin).startsWith('chrome-extension://')) {
      return { kind: 'deny', status: 403 };
    }
    return { kind: 'allow' };
  });

  const controller = createBrowserBridgeController(ctx, {
    stateDir,
    workspaceRoot,
    mode,
    cdpProvider: 'external',
    allowMissingOrigin: true, // Node globalThis.WebSocket omits Origin header by default in unit tests
  });
  await controller.mount();

  return {
    port,
    server,
    controller,
    tools: registeredTools,
    approvalCalls,
    async close() {
      await controller.dispose();
      await new Promise((r) => server.close(() => r()));
    },
  };
}

test('PairingTokenStore persists across reloads, enforces constant-time verify, rotate, and revoke', () => {
  const dir = makeTmpDir();
  try {
    const file = join(dir, 'auth.json');
    const store1 = new PairingTokenStore(file);
    const tok1 = store1.getActiveToken();
    assert.ok(tok1.startsWith('dshbb_v1_'));
    assert.equal(store1.verify(tok1), true);
    assert.equal(store1.verify(tok1.slice(0, -1) + (tok1.endsWith('a') ? 'b' : 'a')), false);

    // Reload from disk simulates container restart
    const store2 = new PairingTokenStore(file);
    assert.equal(store2.getActiveToken(), tok1);
    assert.equal(store2.verify(tok1), true);

    // Rotate invalidates old token immediately
    const tok2 = store2.rotate();
    assert.notEqual(tok2, tok1);
    assert.equal(store2.verify(tok1), false);
    assert.equal(store2.verify(tok2), true);

    // Revoke persists across reload
    store2.revoke();
    assert.equal(store2.getActiveToken(), null);
    assert.equal(store2.verify(tok2), false);
    const store3 = new PairingTokenStore(file);
    assert.equal(store3.getActiveToken(), null);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('FileTransferManager blocks path traversal, symlink escapes, and sensitive files, and enforces single-use tickets', async () => {
  const dir = makeTmpDir();
  const wsDir = join(dir, 'workspace');
  const outsideFile = join(dir, 'secret.txt');
  mkdirSync(wsDir, { recursive: true });
  writeFileSync(outsideFile, 'top-secret');
  writeFileSync(join(wsDir, 'report.pdf'), 'PDF-CONTENT-12345');
  writeFileSync(join(wsDir, '.env'), 'API_KEY=secret');
  symlinkSync(outsideFile, join(wsDir, 'escape-link.txt'));

  const tokenStore = new PairingTokenStore(join(dir, 'auth.json'));
  const mgr = new FileTransferManager({
    workspaceRoot: wsDir,
    tokenStore,
    transferPathPrefix: DEFAULT_TRANSFER_PREFIX,
  });

  try {
    assert.throws(() => mgr.resolveWorkspaceFile('../secret.txt'), (e) => e.code === BridgeErrorCode.PATH_OUTSIDE_WORKSPACE);
    assert.throws(() => mgr.resolveWorkspaceFile('escape-link.txt'), (e) => e.code === BridgeErrorCode.PATH_OUTSIDE_WORKSPACE);
    assert.throws(() => mgr.resolveWorkspaceFile('.env'), (e) => e.code === BridgeErrorCode.FORBIDDEN);

    const prepared = mgr.prepareRemoteToLocal('report.pdf');
    assert.equal(prepared.transfer.kind, 'inline-chunks');
    assert.equal(prepared.chunks.length, 1);

    // Test single-use HTTP ticket GET + replay rejection
    const ticketed = mgr.prepareRemoteToLocal('report.pdf', { forceHttpTicket: true });
    assert.equal(ticketed.transfer.kind, 'http-ticket');

    const srv = createServer((req, res) => mgr.handleHttpRequest(req, res));
    await new Promise((r) => srv.listen(0, '127.0.0.1', r));
    const { port } = srv.address();
    try {
      const url = `http://127.0.0.1:${port}${ticketed.transfer.url}`;
      const r1 = await fetch(url, {
        headers: {
          [TRANSFER_TOKEN_HEADER]: tokenStore.getActiveToken(),
          [TRANSFER_TICKET_HEADER]: ticketed.transfer.ticket,
        },
      });
      assert.equal(r1.status, 200);
      assert.equal(await r1.text(), 'PDF-CONTENT-12345');

      // Replay must fail (single-use)
      const r2 = await fetch(url, {
        headers: {
          [TRANSFER_TOKEN_HEADER]: tokenStore.getActiveToken(),
          [TRANSFER_TICKET_HEADER]: ticketed.transfer.ticket,
        },
      });
      assert.equal(r2.status, 404);

      // PUT upload ticket + SHA-256 verification -> saved into <workspace>/downloads/
      const csvBytes = Buffer.from('a,b\n1,2\n');
      const sha = createHash('sha256').update(csvBytes).digest('hex');
      const ul = mgr.createUploadTicket({ filename: '../export.csv', mimeType: 'text/csv', size: csvBytes.length, sha256: sha });
      const putUrl = `http://127.0.0.1:${port}${DEFAULT_TRANSFER_PREFIX}${ul.transferId}`;
      const rPut = await fetch(putUrl, {
        method: 'PUT',
        headers: {
          [TRANSFER_TOKEN_HEADER]: tokenStore.getActiveToken(),
          [TRANSFER_TICKET_HEADER]: ul.ticket,
        },
        body: csvBytes,
      });
      assert.equal(rPut.status, 200);
      const saved = mgr.recordCapturedDownload({
        tabId: 1,
        downloadId: 'd1',
        filename: '../export.csv',
        mimeType: 'text/csv',
        size: csvBytes.length,
        sha256: sha,
        sourceKind: 'http',
        transfer: { kind: 'http-ticket', transferId: ul.transferId },
      });
      assert.equal(readFileSync(saved.workspacePath, 'utf8'), 'a,b\n1,2\n');
    } finally {
      await new Promise((r) => srv.close(() => r()));
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('buildAccessibilitySnapshot assigns @eN refs and redacts password values', () => {
  const { snapshot, refs } = buildAccessibilitySnapshot([
    { nodeId: '1', role: { value: 'RootWebArea' }, name: { value: 'Login' }, childIds: ['2', '3', '4'] },
    { nodeId: '2', parentId: '1', role: { value: 'textbox' }, name: { value: 'Username' }, value: { value: 'alice' }, backendDOMNodeId: 10 },
    { nodeId: '3', parentId: '1', role: { value: 'textbox' }, name: { value: 'Password' }, value: { value: 's3cr3t!' }, properties: [{ name: 'type', value: { value: 'password' } }], backendDOMNodeId: 11 },
    { nodeId: '4', parentId: '1', role: { value: 'button' }, name: { value: 'Pay Now' }, backendDOMNodeId: 12 },
  ]);
  assert.ok(snapshot.includes('[@e1] textbox "Username" value="alice"'));
  assert.ok(snapshot.includes('[REDACTED_PASSWORD]'));
  assert.ok(!snapshot.includes('s3cr3t!'));
  assert.equal(refs.get('@e3').name, 'Pay Now');
});

test('GuardrailEngine enforces extension toggles and DSH ctx.approval.request fail-closed', async () => {
  let outcome = 'denied';
  const guard = new GuardrailEngine({
    approvalService: { request: async () => outcome },
    approvalPolicy: 'ask',
  });

  // Layer 1 blocks disabled capability
  await assert.rejects(
    () => guard.enforceTool({ capabilities: { allowEval: false }, risk: 'high', requiredCapability: 'allowEval', toolName: 'browser_evaluate', reason: 'eval' }),
    (e) => e.code === BridgeErrorCode.CAPABILITY_DISABLED,
  );

  // Layer 2 fail-closed when denied
  await assert.rejects(
    () => guard.enforceTool({ capabilities: { allowEval: true }, risk: 'high', requiredCapability: 'allowEval', toolName: 'browser_evaluate', reason: 'eval' }),
    (e) => e.code === BridgeErrorCode.APPROVAL_DENIED,
  );

  outcome = 'allowed-once';
  const ok = await guard.enforceTool({ capabilities: { allowEval: true }, risk: 'high', requiredCapability: 'allowEval', toolName: 'browser_evaluate', reason: 'eval' });
  assert.equal(ok.allowed, true);
  assert.equal(guard.isSensitiveInteraction({ label: '确认支付' }).sensitive, true);
  assert.equal(guard.isSensitiveInteraction({ label: 'View Docs' }).sensitive, false);
});

test('End-to-end WS bridge: auth handshake, native tools, file upload/download, and hot switch to cdp-relay', async () => {
  const dir = makeTmpDir();
  const wsDir = join(dir, 'workspace');
  mkdirSync(wsDir, { recursive: true });
  writeFileSync(join(wsDir, 'invoice.pdf'), 'INVOICE-DATA-2026');

  const host = await createTestHost({ workspaceRoot: wsDir, stateDir: join(dir, 'state'), approvalDecision: 'allowed-once' });
  try {
    const token = host.controller.tokenStore.getActiveToken();

    // 1. Verify authorizeWebRequest admits chrome-extension:// with valid token and denies evil.com / bad token
    const badOrigin = host.controller.bridge.authorizeWebRequest({
      transport: 'upgrade',
      url: new URL(`http://127.0.0.1:${host.port}${DEFAULT_WS_PATH}`),
      headers: {
        host: `127.0.0.1:${host.port}`,
        origin: 'https://evil.example.com',
        'sec-websocket-protocol': `${WS_SUBPROTOCOL}, ${WS_AUTH_SUBPROTOCOL_PREFIX}${token}`,
      },
    });
    assert.equal(badOrigin.kind, 'deny');
    assert.equal(badOrigin.status, 403);

    const extOk = host.controller.bridge.authorizeWebRequest({
      transport: 'upgrade',
      url: new URL(`http://127.0.0.1:${host.port}${DEFAULT_WS_PATH}`),
      headers: {
        host: `127.0.0.1:${host.port}`,
        origin: 'chrome-extension://abcdefghijklmnop',
        'sec-websocket-protocol': `${WS_SUBPROTOCOL}, ${WS_AUTH_SUBPROTOCOL_PREFIX}${token}`,
      },
    });
    assert.equal(extOk.kind, 'allow');

    // 2. Connect real Node 22 WebSocket client simulating Chrome extension
    const uploadedCalls = [];
    const extWs = new WebSocket(`ws://127.0.0.1:${host.port}${DEFAULT_WS_PATH}`, [
      WS_SUBPROTOCOL,
      WS_AUTH_SUBPROTOCOL_PREFIX + token,
    ]);

    await new Promise((resolve, reject) => {
      extWs.addEventListener('open', resolve, { once: true });
      extWs.addEventListener('error', reject, { once: true });
    });

    // Server must echo ONLY version protocol, never the bearer token!
    assert.equal(extWs.protocol, WS_SUBPROTOCOL);

    // Extension sends hello
    extWs.send(
      JSON.stringify(
        createRpcNotification('bridge/hello', {
          extensionVersion: '0.1.0',
          browserInfo: 'Chrome/136 Test',
          capabilities: { allowNavigation: true, allowInteraction: true, allowDebugRead: true, allowEval: false, allowCookies: false, allowFileTransfer: true },
          tabs: [{ tabId: 42, title: 'OA Portal', url: 'https://oa.internal/submit', active: true, attached: false }],
        }),
      ),
    );

    // Mock extension RPC responder
    extWs.addEventListener('message', (ev) => {
      const frame = parseRpcFrame(String(ev.data));
      if (!frame || frame.kind !== 'request') return;
      if (frame.method === 'tab/list') {
        extWs.send(JSON.stringify(createRpcResult(frame.id, { tabs: [{ tabId: 42, title: 'OA Portal', url: 'https://oa.internal/submit', active: true, attached: true }] })));
      } else if (frame.method === 'cdp/attach') {
        extWs.send(JSON.stringify(createRpcResult(frame.id, { tabId: 42, targetId: 'dsh-tab-42' })));
      } else if (frame.method === 'cdp/send' && frame.params?.method === 'Accessibility.getFullAXTree') {
        extWs.send(JSON.stringify(createRpcResult(frame.id, {
          nodes: [
            { nodeId: '1', role: { value: 'RootWebArea' }, name: { value: 'OA' }, childIds: ['2'] },
            { nodeId: '2', parentId: '1', role: { value: 'button' }, name: { value: 'Submit Order' }, backendDOMNodeId: 99 },
          ],
        })));
      } else if (frame.method === 'cdp/send' && frame.params?.method === 'DOM.getBoxModel') {
        extWs.send(JSON.stringify(createRpcResult(frame.id, { model: { content: [10, 10, 50, 10, 50, 30, 10, 30] } })));
      } else if (frame.method === 'cdp/send' && frame.params?.method === 'Page.captureScreenshot') {
        extWs.send(JSON.stringify(createRpcResult(frame.id, { data: Buffer.from('fake-png').toString('base64') })));
      } else if (frame.method === 'file/chunk') {
        extWs.send(JSON.stringify(createRpcResult(frame.id, { ok: true })));
      } else if (frame.method === 'file/uploadToElement') {
        uploadedCalls.push(frame.params);
        extWs.send(JSON.stringify(createRpcResult(frame.id, { ok: true, filename: frame.params.filename, injectedMode: 'input' })));
      } else {
        extWs.send(JSON.stringify(createRpcResult(frame.id, { ok: true })));
      }
    });

    await new Promise((r) => setTimeout(r, 40));

    // 3. Exercise native tools
    const tabsRes = await host.tools.get('browser_tabs').execute({}, {});
    assert.equal(tabsRes.connected, true);
    assert.equal(tabsRes.tabs[0].tabId, 42);

    const snapRes = await host.tools.get('browser_snapshot').execute({ tabId: 42 }, {});
    assert.ok(snapRes.snapshot.includes('[@e1] button "Submit Order"'));

    // Sensitive click triggers ctx.approval.request!
    const beforeApprovals = host.approvalCalls.length;
    await host.tools.get('browser_click').execute({ tabId: 42, ref: '@e1' }, {});
    assert.equal(host.approvalCalls.length, beforeApprovals + 1);

    // Screenshot saves via ctx.attachments.saveImage and returns a DSH ImageAttachmentRef ContentBlock
    const shotTool = host.tools.get('browser_screenshot');
    const shotVal = await shotTool.execute({ tabId: 42 }, {});
    assert.ok(shotVal.attachment?.attachmentId?.startsWith('sha256:'));
    const blocks = shotTool.projectContent({}, { value: shotVal });
    assert.equal(blocks[1].type, 'image');
    assert.equal(blocks[1].attachment.attachmentId, shotVal.attachment.attachmentId);
    assert.equal(blocks[1].attachment.mediaType, 'image/png');

    // Remote -> Local file upload triggers approval and sends chunks + uploadToElement
    const uploadRes = await host.tools.get('browser_upload_file').execute(
      { tabId: 42, ref: '@e1', workspacePath: 'invoice.pdf' },
      {},
    );
    assert.equal(uploadRes.ok, true);
    assert.equal(uploadedCalls.length, 1);
    assert.equal(uploadedCalls[0].filename, 'invoice.pdf');

    // Reverse capture: extension pushes a captured download into remote /workspace/downloads/
    const dlBytes = Buffer.from('k,v\nx,1\n');
    const dlSha = createHash('sha256').update(dlBytes).digest('hex');
    extWs.send(JSON.stringify(createRpcNotification('file/chunk', { transferId: 'cap1', index: 0, total: 1, base64: dlBytes.toString('base64') })));
    extWs.send(JSON.stringify(createRpcNotification('file/capturedDownload', {
      tabId: 42,
      downloadId: 'cap1',
      filename: 'exported.csv',
      mimeType: 'text/csv',
      size: dlBytes.length,
      sha256: dlSha,
      sourceKind: 'blob',
      transfer: { kind: 'inline-chunks', transferId: 'cap1' },
    })));
    await new Promise((r) => setTimeout(r, 40));
    const dlList = await host.tools.get('browser_downloads').execute({ action: 'list', tabId: 42 }, {});
    assert.equal(dlList.downloads.length, 1);
    assert.equal(readFileSync(dlList.downloads[0].workspacePath, 'utf8'), 'k,v\nx,1\n');

    // 4. Hot-switch to `cdp-relay` mode WITHOUT disconnecting extension!
    const switched = await host.controller.activateMode('cdp-relay', 'external');
    assert.equal(switched.mode, 'cdp-relay');
    assert.ok(switched.cdpEndpoint.startsWith('http://127.0.0.1:'));
    assert.equal(host.tools.size, 0);

    // Query virtual CDP /json/version & connect real WS client to test Target.* + DOM.setFileInputFiles bridge
    const verResp = await fetch(`${switched.cdpEndpoint}/json/version`);
    const ver = await verResp.json();
    assert.ok(ver.webSocketDebuggerUrl.startsWith('ws://127.0.0.1:'));

    const cdpWs = new WebSocket(ver.webSocketDebuggerUrl);
    await new Promise((resolve, reject) => {
      cdpWs.addEventListener('open', resolve, { once: true });
      cdpWs.addEventListener('error', reject, { once: true });
    });

    const cdpRpc = (payload) =>
      new Promise((resolve) => {
        const handler = (ev) => {
          const parsed = JSON.parse(String(ev.data));
          if (parsed.id === payload.id) {
            cdpWs.removeEventListener('message', handler);
            resolve(parsed);
          }
        };
        cdpWs.addEventListener('message', handler);
        cdpWs.send(JSON.stringify(payload));
      });

    const attached = await cdpRpc({ id: 1, method: 'Target.attachToTarget', params: { targetId: 'dsh-tab-42', flatten: true } });
    assert.ok(attached.result.sessionId.startsWith('dsh-sess-42-'));

    // Guardrail must block Runtime.evaluate in cdp-relay when allowEval=false!
    const evalDenied = await cdpRpc({ id: 2, sessionId: attached.result.sessionId, method: 'Runtime.evaluate', params: { expression: '1+1' } });
    assert.ok(evalDenied.error);

    // Transparent DOM.setFileInputFiles cross-network bridge in cdp-relay!
    const cdpUpload = await cdpRpc({
      id: 3,
      sessionId: attached.result.sessionId,
      method: 'DOM.setFileInputFiles',
      params: { backendNodeId: 99, files: [join(wsDir, 'invoice.pdf')] },
    });
    assert.equal(cdpUpload.error, undefined);
    assert.equal(uploadedCalls.length, 2);

    cdpWs.close();
    extWs.close();
  } finally {
    await host.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test('Regression: Cordis inject arrays, DSH __ModuleLoader__ client bundle, JSON schema subset, output.render(args, value), and extension.zip download', async () => {
  const vm = await import('node:vm');
  const hostMod = await import('../lib/index.js');
  assert.deepEqual(hostMod.inject, ['webServer']);

  // Validate lib/client.js executes as a classic <script> and registers via window.__ModuleLoader__.load
  const clientSrc = readFileSync(new URL('../lib/client.js', import.meta.url), 'utf8');
  let registered = null;
  vm.runInNewContext(clientSrc, {
    window: {
      __ModuleLoader__: {
        load(entry) {
          registered = entry;
        },
      },
    },
  });
  assert.ok(registered, 'client.js must call window.__ModuleLoader__.load');
  assert.equal(registered.id, '@deepseek-ai/dsh-browser-bridge');
  assert.equal(typeof registered.factory, 'function');
  const clientMod = registered.factory((id) => {
    if (id === 'react') {
      return {
        useRef: () => ({ current: null }),
        useEffect: () => {},
        createElement: (tag, props) => ({ tag, props }),
      };
    }
    throw new Error(`unexpected require(${id})`);
  });
  assert.equal(clientMod.name, 'client-ui-browser-bridge');
  assert.deepEqual(Array.from(clientMod.inject), ['slots']);
  assert.equal(typeof clientMod.apply, 'function');
  assert.equal(typeof clientMod.createBrowserBridgePanelElement, 'function');

  // Verify apply(ctx) uses slots.inject('plugins.item', () => slots.register({ name: 'plugins.item', id: 'browser-bridge', ... }, Component))
  let slotRegistration = null;
  let injectedSlotName = null;
  let effectRegistered = false;
  clientMod.apply({
    slots: {
      inject(slotName, fn) {
        injectedSlotName = slotName;
        return fn();
      },
      register(options, component) {
        slotRegistration = { options, component };
        return () => {};
      },
    },
    effect(fn) {
      effectRegistered = true;
      fn();
    },
  });
  assert.equal(effectRegistered, true);
  assert.equal(injectedSlotName, 'plugins.item');
  assert.equal(slotRegistration.options.name, 'plugins.item');
  assert.equal(slotRegistration.options.id, 'browser-bridge');
  assert.equal(typeof slotRegistration.component, 'function');
  assert.equal(typeof slotRegistration.component({ view: 'summary' }), 'string');

  const dir = makeTmpDir();
  const wsDir = join(dir, 'workspace');
  mkdirSync(wsDir, { recursive: true });
  writeFileSync(join(wsDir, 'secret-check.txt'), 'payload');

  const host = await createTestHost({ workspaceRoot: wsDir, stateDir: join(dir, 'state'), approvalDecision: 'denied' });
  try {
    // 1. Validate every native tool strictly conforms to upstream DSH JsonSchemaNode allowed keywords
    const ALLOWED_SCHEMA_KEYS = new Set([
      'type', 'oneOf', 'properties', 'required', 'additionalProperties', 'items', 'enum', 'const', 'description', 'title', 'default', 'examples',
    ]);
    function walkSchema(node, path) {
      if (!node || typeof node !== 'object') return;
      for (const key of Object.keys(node)) {
        assert.ok(ALLOWED_SCHEMA_KEYS.has(key), `unsupported DSH JSON schema keyword "${key}" at ${path}`);
      }
      if (node.properties) {
        for (const [k, v] of Object.entries(node.properties)) walkSchema(v, `${path}.properties.${k}`);
      }
      if (node.items) walkSchema(node.items, `${path}.items`);
      if (Array.isArray(node.oneOf)) node.oneOf.forEach((b, i) => walkSchema(b, `${path}.oneOf[${i}]`));
    }
    for (const [name, tool] of host.tools.entries()) {
      walkSchema(tool.parameters, `${name}.parameters`);
      walkSchema(tool.output.schema, `${name}.output.schema`);
      // Verify output.render(args, value) renders value, NOT args!
      const rendered = tool.output.render({ inputArg: 'WRONG' }, { outputVal: 'RIGHT' });
      assert.ok(rendered[0].text.includes('RIGHT') && !rendered[0].text.includes('WRONG'), `${name}.output.render rendered args instead of value`);
    }

    // 2. Verify GET /_browser_bridge/admin/extension.zip returns a valid ZIP archive
    const zipResp = await fetch(`http://127.0.0.1:${host.port}/_browser_bridge/admin/extension.zip`);
    assert.equal(zipResp.status, 200);
    assert.equal(zipResp.headers.get('content-type'), 'application/zip');
    const zipBuf = Buffer.from(await zipResp.arrayBuffer());
    assert.equal(zipBuf.subarray(0, 4).toString('hex'), '504b0304');
    assert.ok(zipBuf.includes(Buffer.from('dsh-browser-bridge-extension/manifest.json')));

    // 3. Verify browser_upload_file does NOT issue transfer tickets when approval is denied
    host.controller.bridge._capabilities = { ...host.controller.bridge.getCapabilities(), allowFileTransfer: true };
    const beforeTickets = host.controller.fileTransfer._tickets.size;
    await assert.rejects(
      () => host.tools.get('browser_upload_file').execute({ tabId: 1, workspacePath: 'secret-check.txt', mode: 'download-fallback' }, {}),
      (e) => e.code === BridgeErrorCode.APPROVAL_DENIED,
    );
    assert.equal(host.controller.fileTransfer._tickets.size, beforeTickets);
  } finally {
    await host.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test('ServerWebSocket parses large multi-chunk frames and byte-split headers without quadratic concat corruption', () => {
  function encodeClientMaskedFrame(opcode, payloadBuf, fin = true) {
    const mask = Buffer.from([0x12, 0x34, 0x56, 0x78]);
    const len = payloadBuf.length;
    let header;
    if (len < 126) {
      header = Buffer.allocUnsafe(2);
      header[0] = (fin ? 0x80 : 0x00) | (opcode & 0x0f);
      header[1] = 0x80 | len;
    } else if (len <= 0xffff) {
      header = Buffer.allocUnsafe(4);
      header[0] = (fin ? 0x80 : 0x00) | (opcode & 0x0f);
      header[1] = 0x80 | 126;
      header.writeUInt16BE(len, 2);
    } else {
      header = Buffer.allocUnsafe(10);
      header[0] = (fin ? 0x80 : 0x00) | (opcode & 0x0f);
      header[1] = 0x80 | 127;
      header.writeBigUInt64BE(BigInt(len), 2);
    }
    const masked = Buffer.allocUnsafe(len);
    for (let i = 0; i < len; i += 1) {
      masked[i] = payloadBuf[i] ^ mask[i & 3];
    }
    return Buffer.concat([header, mask, masked]);
  }

  const fakeSocket = new (class extends Object {
    constructor() {
      super();
      this.handlers = new Map();
      this.written = [];
      this.destroyed = false;
    }
    on(ev, fn) {
      this.handlers.set(ev, fn);
    }
    emit(ev, ...args) {
      this.handlers.get(ev)?.(...args);
    }
    write(buf) {
      this.written.push(buf);
      return true;
    }
    end(buf, cb) {
      if (buf) this.written.push(buf);
      cb?.();
    }
    destroy() {
      this.destroyed = true;
    }
  })();

  const ws = new ServerWebSocket(fakeSocket, null, { maxPayloadBytes: 8 * 1024 * 1024 });
  const messages = [];
  ws.on('message', (data, isBinary) => messages.push({ data, isBinary }));

  // 1. 2 MiB text payload split across 16 KiB TCP chunks (exercises 64-bit length + chunk queue + 4-byte XOR)
  const bigText = 'A'.repeat(2 * 1024 * 1024 + 13);
  const bigFrame = encodeClientMaskedFrame(0x1, Buffer.from(bigText, 'utf8'));
  const chunkSize = 16 * 1024;
  for (let off = 0; off < bigFrame.length; off += chunkSize) {
    fakeSocket.emit('data', bigFrame.subarray(off, Math.min(off + chunkSize, bigFrame.length)));
  }

  // 2. Small frame + empty frame + 16-bit-length frame coalesced and fed 1 byte at a time
  const small1 = encodeClientMaskedFrame(0x1, Buffer.from('hello', 'utf8'));
  const emptyFrame = encodeClientMaskedFrame(0x1, Buffer.alloc(0));
  const mediumText = 'M'.repeat(300);
  const medFrame = encodeClientMaskedFrame(0x1, Buffer.from(mediumText, 'utf8'));
  const combined = Buffer.concat([small1, emptyFrame, medFrame]);
  for (let i = 0; i < combined.length; i += 1) {
    fakeSocket.emit('data', combined.subarray(i, i + 1));
  }

  assert.equal(messages.length, 4);
  assert.equal(messages[0].isBinary, false);
  assert.equal(messages[0].data.length, bigText.length);
  assert.equal(messages[0].data, bigText);
  assert.equal(messages[1].data, 'hello');
  assert.equal(messages[2].data, '');
  assert.equal(messages[3].data, mediumText);
  assert.equal(ws._bufferedBytes, 0);
  assert.equal(ws._chunks.length, 0);
});
