/**
 * @deepseek-ai/dsh-browser-bridge — Cordis Host plugin bridging a user's real local Chrome
 * browser to DSH (`dsh --profile web`) over outbound WebSocket with switchable `native`
 * Cordis tools and `cdp-relay` (Playwright/Chrome DevTools MCP) modes.
 * @module @deepseek-ai/dsh-browser-bridge
 */
import { existsSync, readFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  DEFAULT_MAX_FILE_BYTES,
  DEFAULT_TRANSFER_PREFIX,
  DEFAULT_WS_PATH,
  deriveTransferBaseUrl,
  encodePairingCode,
} from './protocol.js';
import { PairingTokenStore, defaultTokenFilePath } from './token-store.js';
import { FileTransferManager } from './file-transfer.js';
import { GuardrailEngine } from './guard.js';
import { BridgeSessionManager } from './ws-bridge.js';
import { mountNativeBrowserTools } from './native-tools.js';
import { VirtualCdpRelayServer } from './cdp-relay.js';

export const name = 'browser-bridge';

/**
 * Required Cordis Host services. Optional services (`tools`, `approval`, `agents`,
 * `workingDirectory`, `webStartup`) are resolved dynamically via `ctx.get?.(...)`
 * so the plugin always activates cleanly across standalone and cloud profiles.
 */
export const inject = ['webServer'];

const PLUGIN_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const BUNDLED_EXTENSION_ZIP = resolve(PLUGIN_ROOT, 'assets', 'dsh-browser-bridge-extension.zip');

function getOptionalService(ctx, key) {
  if (!ctx) return undefined;
  if (typeof ctx.get === 'function') {
    const val = ctx.get(key);
    if (val !== undefined) return val;
  }
  return ctx[key];
}

function resolveConfig(config = {}) {
  const mode = config.mode === 'cdp-relay' ? 'cdp-relay' : 'native';
  const cdpProvider =
    config.cdpProvider === 'chrome-devtools-mcp' || config.cdpProvider === 'external'
      ? config.cdpProvider
      : 'playwright-mcp';
  const wsPath = typeof config.wsPath === 'string' && config.wsPath.startsWith('/') ? config.wsPath : DEFAULT_WS_PATH;
  const transferPathPrefix =
    typeof config.transferPathPrefix === 'string' && config.transferPathPrefix.startsWith('/')
      ? (config.transferPathPrefix.endsWith('/') ? config.transferPathPrefix : config.transferPathPrefix + '/')
      : DEFAULT_TRANSFER_PREFIX;
  const approvalPolicy =
    config.approvalPolicy === 'strict' || config.approvalPolicy === 'off' ? config.approvalPolicy : 'ask';
  const maxFileBytes =
    typeof config.maxFileBytes === 'number' && config.maxFileBytes > 0 ? config.maxFileBytes : DEFAULT_MAX_FILE_BYTES;
  const toolTimeoutMs =
    typeof config.toolTimeoutMs === 'number' && config.toolTimeoutMs > 0 ? config.toolTimeoutMs : 30_000;

  return {
    mode,
    cdpProvider,
    wsPath,
    transferPathPrefix,
    stateDir: typeof config.stateDir === 'string' ? config.stateDir : undefined,
    workspaceRoot: typeof config.workspaceRoot === 'string' ? config.workspaceRoot : undefined,
    staticToken: typeof config.staticToken === 'string' ? config.staticToken : undefined,
    approvalPolicy,
    maxFileBytes,
    toolTimeoutMs,
    allowMissingOrigin: config.allowMissingOrigin === true,
  };
}

function derivePublicWsUrl(ctx, wsPath) {
  const webStartup = getOptionalService(ctx, 'webStartup');
  const rawPublic = webStartup?.publicUrl || process.env.DSH_CLOUD_PUBLIC_URL || '';
  if (rawPublic) {
    try {
      const parsed = new URL(rawPublic);
      parsed.protocol = parsed.protocol === 'https:' ? 'wss:' : 'ws:';
      const basePath = parsed.pathname.replace(/\/+$/, '');
      parsed.pathname = basePath + wsPath;
      parsed.search = '';
      parsed.hash = '';
      return parsed.toString();
    } catch {
      // Fallback below.
    }
  }
  const webServer = getOptionalService(ctx, 'webServer');
  const proto = webServer?.protocol === 'https:' ? 'wss:' : 'ws:';
  const host = webStartup?.host || '127.0.0.1';
  const port = webStartup?.port || 3080;
  return `${proto}//${host}:${port}${wsPath}`;
}

async function tryMountUpstreamCdpMcp(ctx, cdpProvider, cdpEndpoint, toolTimeoutMs) {
  if (cdpProvider === 'external') return () => {};
  try {
    const runtimeMod = await import('@deepseek-ai/dsh-experimental-browser-use-runtime/mcp');
    if (typeof runtimeMod?.mountSessionMcp !== 'function') return () => {};
    let cliPath;
    let args;
    if (cdpProvider === 'playwright-mcp') {
      const pkg = import.meta.resolve('@playwright/mcp/package.json');
      cliPath = join(dirname(fileURLToPath(pkg)), 'cli.js');
      args = [cliPath, '--browser', 'chromium', '--cdp-endpoint', cdpEndpoint];
    } else {
      const pkg = import.meta.resolve('chrome-devtools-mcp/package.json');
      cliPath = join(dirname(fileURLToPath(pkg)), 'build/src/index.js');
      args = [cliPath, '--browserUrl', cdpEndpoint];
    }
    const dispose = runtimeMod.mountSessionMcp(ctx, {
      name: `browser-bridge-${cdpProvider}`,
      exclusive: true,
      command: process.execPath,
      args,
      toolCallTimeoutMs: toolTimeoutMs,
    });
    return typeof dispose === 'function' ? dispose : () => {};
  } catch {
    // Upstream browser-use-runtime or MCP package not installed; CDP relay endpoint remains ready for manual attach.
    return () => {};
  }
}

async function readJsonBody(req, maxBytes = 64 * 1024) {
  const chunks = [];
  let total = 0;
  for await (const chunk of req) {
    total += chunk.length;
    if (total > maxBytes) throw new Error('request body too large');
    chunks.push(chunk);
  }
  const text = Buffer.concat(chunks, total).toString('utf8').trim();
  return text ? JSON.parse(text) : {};
}

function sendJson(res, status, data) {
  const body = JSON.stringify(data);
  res.writeHead(status, {
    'content-type': 'application/json; charset=utf-8',
    'content-length': String(Buffer.byteLength(body)),
    'cache-control': 'no-store',
  });
  res.end(body);
}

/**
 * Create a standalone or Cordis-mounted BrowserBridgeController.
 * Exported directly so tests and custom hosts can control every lifecycle method cleanly.
 */
export function createBrowserBridgeController(ctx, rawConfig = {}) {
  const resolved = resolveConfig(rawConfig);
  const workingDirectory = getOptionalService(ctx, 'workingDirectory');
  const workspaceRoot = resolve(
    resolved.workspaceRoot ||
      workingDirectory?.current ||
      process.env.DSH_CLOUD_DEFAULT_WORKSPACE ||
      process.cwd(),
  );

  const tokenStore = new PairingTokenStore(defaultTokenFilePath(resolved.stateDir), {
    staticToken: resolved.staticToken,
  });

  const fileTransfer = new FileTransferManager({
    workspaceRoot,
    tokenStore,
    transferPathPrefix: resolved.transferPathPrefix,
    maxFileBytes: resolved.maxFileBytes,
  });

  const guard = new GuardrailEngine({
    approvalService: {
      request: (req) => {
        const svc = getOptionalService(ctx, 'approval');
        if (!svc || typeof svc.request !== 'function') {
          return Promise.resolve('unavailable');
        }
        return svc.request(req);
      },
    },
    approvalPolicy: resolved.approvalPolicy,
  });

  const bridge = new BridgeSessionManager({
    tokenStore,
    fileTransfer,
    wsPath: resolved.wsPath,
    transferPathPrefix: resolved.transferPathPrefix,
    defaultTimeoutMs: resolved.toolTimeoutMs,
    allowMissingOrigin: resolved.allowMissingOrigin,
  });

  let activeMode = resolved.mode;
  let activeCdpProvider = resolved.cdpProvider;
  let nativeHandle = null;
  let cdpRelay = null;
  let disposeMcp = null;
  const adminDisposers = [];

  const getPublicTransferBaseUrl = () => {
    const wsUrl = derivePublicWsUrl(ctx, resolved.wsPath);
    return deriveTransferBaseUrl(wsUrl, resolved.wsPath, resolved.transferPathPrefix);
  };

  const getActiveAgent = () => {
    const agents = getOptionalService(ctx, 'agents');
    if (!agents) return undefined;
    const list = typeof agents.list === 'function' ? agents.list() : Array.isArray(agents.all) ? agents.all : [];
    return list.find((a) => a?.isRunning || a?.busy) ?? list[0];
  };

  async function deactivateCurrentMode() {
    if (nativeHandle) {
      nativeHandle.dispose();
      nativeHandle = null;
    }
    if (disposeMcp) {
      try { disposeMcp(); } catch { /* ignore */ }
      disposeMcp = null;
    }
    if (cdpRelay) {
      await cdpRelay.stop();
      cdpRelay = null;
    }
  }

  async function activateMode(nextMode, nextProvider = activeCdpProvider) {
    await deactivateCurrentMode();
    activeMode = nextMode === 'cdp-relay' ? 'cdp-relay' : 'native';
    activeCdpProvider = nextProvider;

    if (activeMode === 'native') {
      const toolsSvc = getOptionalService(ctx, 'tools');
      nativeHandle = mountNativeBrowserTools({
        ctx: toolsSvc ? { ...ctx, tools: toolsSvc } : ctx,
        bridge,
        guard,
        fileTransfer,
        getPublicTransferBaseUrl,
      });
    } else {
      cdpRelay = new VirtualCdpRelayServer({
        bridge,
        guard,
        fileTransfer,
        getPublicTransferBaseUrl,
        getActiveAgent,
      });
      const endpoint = await cdpRelay.start();
      disposeMcp = await tryMountUpstreamCdpMcp(ctx, activeCdpProvider, endpoint, resolved.toolTimeoutMs);
    }
    bridge.notify('bridge/modeChanged', { mode: activeMode, cdpProvider: activeCdpProvider });
    return getFullStatus();
  }

  function getFullStatus() {
    return {
      ...bridge.getStatus(),
      mode: activeMode,
      cdpProvider: activeCdpProvider,
      cdpEndpoint: cdpRelay ? cdpRelay.getEndpoint() : null,
      wsPath: resolved.wsPath,
      transferPathPrefix: resolved.transferPathPrefix,
      extensionDownloadAvailable: existsSync(BUNDLED_EXTENSION_ZIP),
      capturedDownloads: fileTransfer.listCapturedDownloads(),
    };
  }

  function getPairingBundle(requestHostOverride) {
    let token = tokenStore.getActiveToken();
    if (!token) token = tokenStore.rotate();
    const webStartup = getOptionalService(ctx, 'webStartup');
    const webServer = getOptionalService(ctx, 'webServer');
    let wsUrl = derivePublicWsUrl(ctx, resolved.wsPath);
    if (requestHostOverride && !webStartup?.publicUrl && !process.env.DSH_CLOUD_PUBLIC_URL) {
      const proto = webServer?.protocol === 'https:' ? 'wss:' : 'ws:';
      wsUrl = `${proto}//${requestHostOverride}${resolved.wsPath}`;
    }
    return {
      wsUrl,
      token,
      pairCode: encodePairingCode({ wsUrl, token, label: 'DSH Browser Bridge' }),
      tokenMeta: tokenStore.getMetadata(),
    };
  }

  function mountAdminRoutes() {
    const webServer = getOptionalService(ctx, 'webServer');
    if (!webServer?.register) return;
    const prefix = '/_browser_bridge/admin/';
    const unsub = webServer.register({
      kind: 'prefix',
      path: prefix,
      auth: 'required',
      handler: async (req, res) => {
        const urlObj = new URL(req.url || '/', 'http://localhost');
        const sub = urlObj.pathname.slice(prefix.length);
        try {
          if (req.method === 'GET' && sub === 'status') {
            sendJson(res, 200, getFullStatus());
            return;
          }
          if (req.method === 'GET' && sub === 'extension.zip') {
            if (!existsSync(BUNDLED_EXTENSION_ZIP)) {
              sendJson(res, 404, { error: 'bundled extension zip not available' });
              return;
            }
            const zipData = readFileSync(BUNDLED_EXTENSION_ZIP);
            res.writeHead(200, {
              'content-type': 'application/zip',
              'content-length': String(zipData.length),
              'content-disposition': 'attachment; filename="dsh-browser-bridge-extension.zip"',
              'cache-control': 'no-store',
            });
            res.end(zipData);
            return;
          }
          if (req.method === 'POST' && sub === 'pairing') {
            sendJson(res, 200, getPairingBundle(req.headers.host));
            return;
          }
          if (req.method === 'POST' && sub === 'token/rotate') {
            tokenStore.rotate();
            bridge.disconnectClient(4003, 'token rotated');
            sendJson(res, 200, getPairingBundle(req.headers.host));
            return;
          }
          if (req.method === 'POST' && sub === 'token/revoke') {
            tokenStore.revoke();
            bridge.disconnectClient(4003, 'token revoked');
            sendJson(res, 200, getFullStatus());
            return;
          }
          if (req.method === 'POST' && sub === 'mode') {
            const body = await readJsonBody(req);
            const nextStatus = await activateMode(body.mode, body.cdpProvider || activeCdpProvider);
            sendJson(res, 200, nextStatus);
            return;
          }
          if (req.method === 'POST' && sub === 'tab/detach') {
            const body = await readJsonBody(req);
            await bridge.request('tab/detach', { tabId: Number(body.tabId) });
            sendJson(res, 200, getFullStatus());
            return;
          }
          sendJson(res, 404, { error: 'unknown browser-bridge admin route' });
        } catch (err) {
          sendJson(res, 400, { error: err?.message || String(err) });
        }
      },
    });
    adminDisposers.push(unsub);
  }

  return {
    bridge,
    guard,
    tokenStore,
    fileTransfer,
    getFullStatus,
    getPairingBundle,
    activateMode,
    getNativeTools: () => nativeHandle?.tools ?? [],
    getCdpRelay: () => cdpRelay,
    mount() {
      if (ctx?.webServer) {
        bridge.mountOnWebServer(ctx);
        mountAdminRoutes();
      }
      return activateMode(activeMode, activeCdpProvider);
    },
    async dispose() {
      await deactivateCurrentMode();
      for (const d of adminDisposers.splice(0)) {
        try { d(); } catch { /* ignore */ }
      }
      bridge.dispose();
    },
  };
}

/**
 * Standard Cordis plugin entry point.
 */
export function apply(ctx, config = {}) {
  const controller = createBrowserBridgeController(ctx, config);
  const startPromise = controller.mount();
  if (typeof ctx.effect === 'function') {
    ctx.effect(() => () => {
      startPromise.catch(() => {}).finally(() => {
        controller.dispose().catch(() => {});
      });
    }, 'browser-bridge: lifecycle');
  }
  return controller;
}

export * from './protocol.js';
export { PairingTokenStore, generateBridgeToken } from './token-store.js';
export { FileTransferManager } from './file-transfer.js';
export { GuardrailEngine } from './guard.js';
export { BridgeSessionManager } from './ws-bridge.js';
export { buildAccessibilitySnapshot } from './ax-snapshot.js';
export { mountNativeBrowserTools } from './native-tools.js';
export { VirtualCdpRelayServer } from './cdp-relay.js';
