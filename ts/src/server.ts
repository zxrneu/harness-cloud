import fs from 'node:fs';
import http, { type IncomingMessage, type ServerResponse } from 'node:http';
import path from 'node:path';
import { AdminHandler } from './admin/api.js';
import { Authenticator } from './auth/auth.js';
import { isPublicHttps, type Config } from './config/config.js';
import { RuntimeStore } from './config/runtime-store.js';
import { GatewayProxy } from './gateway/proxy.js';
import { parseListenAddr, writeTextError } from './http-utils.js';
import { LlmProxy } from './llmproxy/proxy.js';
import {
  OrchestratorManager,
  createStderrLogger,
  type Logger,
} from './orchestrator/manager.js';
import { PortalHandler } from './portal/api.js';
import type { RuntimeDriver } from './runtime/driver.js';
import { FirecrackerDriver } from './runtime/firecracker.js';
import { LocalProcessDriver } from './runtime/local.js';
import { PodmanDriver } from './runtime/podman.js';
import { Store } from './store/sqlite.js';

/**
 * Locates the standalone dsh-cloud root containing images/ and guest-plugin/.
 * Handles running from either the repo root or the ts/ subdirectory.
 */
export function resolveDefaultCloudRoot(cwd: string = process.cwd()): string {
  const candidates = [cwd, path.dirname(cwd)];
  for (const dir of candidates) {
    if (
      fs.existsSync(path.join(dir, 'images', 'cloud-guest.patch.yml')) &&
      fs.existsSync(path.join(dir, 'guest-plugin'))
    ) {
      return dir;
    }
  }
  return cwd;
}

/**
 * Locates the unmodified deepseek-harness checkout for local driver mode.
 * Prefers the Git submodule at <cloudRoot>/third_party/deepseek-harness and falls back
 * to a sibling ../deepseek-harness checkout if the submodule has not been initialized.
 */
export function resolveDefaultRepoRoot(cloudRoot: string): string {
  const submodulePath = path.join(cloudRoot, 'third_party', 'deepseek-harness');
  if (fs.existsSync(path.join(submodulePath, 'package.json'))) {
    return submodulePath;
  }
  const siblingPath = path.join(path.dirname(cloudRoot), 'deepseek-harness');
  if (fs.existsSync(path.join(siblingPath, 'package.json'))) {
    return siblingPath;
  }
  return submodulePath;
}

export interface ControlPlaneApp {
  runtimeCfg: RuntimeStore;
  store: Store;
  llmProxy: LlmProxy;
  driver: RuntimeDriver;
  manager: OrchestratorManager;
  authenticator: Authenticator;
  gatewayProxy: GatewayProxy;
  portalHandler: PortalHandler;
  adminHandler: AdminHandler;
  publicServer: http.Server;
  llmServer: http.Server;
  start(): Promise<{ publicAddress: string; llmAddress: string }>;
  shutdown(): Promise<void>;
}

export interface ControlPlaneOptions {
  driver?: RuntimeDriver;
  logger?: Logger;
  adminAssetsDir?: string;
}

export function createControlPlane(
  baseConfig: Config,
  opts: ControlPlaneOptions = {},
): ControlPlaneApp {
  const logger = opts.logger ?? createStderrLogger();
  const runtimeCfg = new RuntimeStore(baseConfig);
  const effective = runtimeCfg.current();

  if (effective.allowDevLogin) {
    logger.warn(
      'dev login is enabled (/auth/login?user=<tenant>); disable with --allow-dev-login=false in production',
    );
  }

  const store = Store.open(path.join(effective.dataDir, 'dsh-cloud.sqlite'));
  const llmProxy = new LlmProxy(effective.upstreamLlmBaseUrl, effective.masterDeepSeekApiKey, store);
  try {
    llmProxy.reloadProviders();
  } catch (err) {
    logger.warn('failed to preload managed LLM providers', { error: err });
  }

  let driver: RuntimeDriver;
  if (opts.driver) {
    driver = opts.driver;
  } else if (effective.driver === 'podman') {
    driver = new PodmanDriver({
      binary: effective.podmanBinary,
      image: effective.containerImage,
      dataDir: effective.dataDir,
      hostDataDir: effective.hostDataDir,
      containerNetwork: effective.containerNetwork,
      devRepoMount: effective.devRepoMount,
    });
  } else if (effective.driver === 'firecracker') {
    driver = new FirecrackerDriver({
      dataDir: effective.dataDir,
      kernelImagePath: effective.firecrackerKernelPath,
      rootfsImagePath: effective.firecrackerRootfsPath,
      jailerBinary: effective.firecrackerJailerPath,
      enableSnapshotState: effective.firecrackerEnableSnap,
    });
  } else {
    const cloudRoot = effective.cloudRoot || resolveDefaultCloudRoot();
    const repoRoot = effective.devRepoMount || resolveDefaultRepoRoot(cloudRoot);
    driver = new LocalProcessDriver({
      dataDir: effective.dataDir,
      repoRoot,
      cloudRoot,
    });
  }

  const manager = new OrchestratorManager(effective, store, driver, llmProxy, logger);

  const authenticator = new Authenticator({
    signingSecret: effective.authSigningSecret,
    adminUsername: effective.adminUsername,
    adminPassword: effective.adminPassword,
    adminToken: effective.adminToken,
    oidcIssuer: effective.oidcIssuer,
    oidcJwksUrl: effective.oidcJwksUrl,
    secureCookie: isPublicHttps(effective),
    allowDevLogin: effective.allowDevLogin,
  });

  const gatewayProxy = new GatewayProxy(
    authenticator,
    manager,
    isPublicHttps(effective),
    effective.wakeHoldTimeoutMs,
  );
  const portalHandler = new PortalHandler(authenticator, manager, effective.maxImportArchiveBytes);
  const adminHandler = new AdminHandler(
    authenticator,
    store,
    llmProxy,
    manager,
    opts.adminAssetsDir,
  );
  adminHandler.setRuntimeConfig(runtimeCfg);

  runtimeCfg.subscribe((oldCfg, newCfg) => {
    manager.updateConfig(newCfg);
    gatewayProxy.setWakeHoldTimeout(newCfg.wakeHoldTimeoutMs);
    portalHandler.setMaxImportBytes(newCfg.maxImportArchiveBytes);
    authenticator.updateDynamicAuth(newCfg.allowDevLogin, newCfg.oidcIssuer, newCfg.oidcJwksUrl);
    if (
      oldCfg.upstreamLlmBaseUrl !== newCfg.upstreamLlmBaseUrl ||
      oldCfg.masterDeepSeekApiKey !== newCfg.masterDeepSeekApiKey
    ) {
      try {
        llmProxy.updateLegacyUpstream(newCfg.upstreamLlmBaseUrl, newCfg.masterDeepSeekApiKey);
      } catch (err) {
        logger.warn('failed to hot-reload legacy LLM upstream', { error: err });
      }
    }
    logger.info('runtime configuration updated', { file: runtimeCfg.filePath() });
  });

  const handlePublicRequest = async (req: IncomingMessage, res: ServerResponse) => {
    try {
      const rawUrl = req.url ?? '/';
      const qIdx = rawUrl.indexOf('?');
      const pathname = qIdx >= 0 ? rawUrl.slice(0, qIdx) : rawUrl;

      if (pathname === '/healthz') {
        res.writeHead(200, { 'Content-Type': 'text/plain; charset=utf-8' });
        res.end('ok\n');
        return;
      }
      if (pathname === '/auth/login') {
        authenticator.handleDevLogin(req, res);
        return;
      }
      if (pathname === '/auth/logout') {
        authenticator.handleLogout(req, res);
        return;
      }
      if (await adminHandler.handle(req, res, pathname)) {
        return;
      }
      if (await portalHandler.handle(req, res, pathname)) {
        return;
      }
      if (pathname.startsWith('/u/')) {
        await gatewayProxy.serveTenant(req, res);
        return;
      }
      await gatewayProxy.serveRoot(req, res);
    } catch (err) {
      logger.error('unhandled HTTP request error', { url: req.url, error: err });
      if (!res.headersSent) {
        writeTextError(res, 500, 'internal server error');
      } else if (!res.writableEnded) {
        res.end();
      }
    }
  };

  const publicServer = http.createServer((req, res) => {
    void handlePublicRequest(req, res);
  });
  publicServer.headersTimeout = 10_000;
  publicServer.on('upgrade', (req, socket, head) => {
    void gatewayProxy.handleUpgrade(req, socket, head).catch(() => {
      socket.destroy();
    });
  });

  const llmServer = http.createServer((req, res) => {
    llmProxy.handleRequest(req, res);
  });
  llmServer.headersTimeout = 10_000;

  let closed = false;

  const start = async () => {
    await manager.reconcileOnStartup();
    manager.startBackgroundLoops();

    const llmBind = parseListenAddr(baseConfig.llmProxyListenAddr);
    const pubBind = parseListenAddr(baseConfig.listenAddr);

    await listenServer(llmServer, llmBind.host, llmBind.port);
    const llmAddr = formatBoundAddress(llmServer);
    logger.info('dsh-cloud LLM egress proxy listening', {
      addr: llmAddr,
      upstream: effective.upstreamLlmBaseUrl,
    });

    try {
      await listenServer(publicServer, pubBind.host, pubBind.port);
    } catch (err) {
      await closeServer(llmServer, 2_000);
      manager.stopBackgroundLoops();
      store.close();
      throw err;
    }

    const pubAddr = formatBoundAddress(publicServer);
    logger.info('dsh-cloud gateway listening', {
      addr: pubAddr,
      publicUrl: baseConfig.publicBaseUrl,
      driver: driver.name(),
      dataDir: baseConfig.dataDir,
    });

    return { publicAddress: pubAddr, llmAddress: llmAddr };
  };

  const shutdown = async () => {
    if (closed) return;
    closed = true;
    logger.info('shutting down dsh-cloud...');

    await closeServer(publicServer, 5_000);

    const mgrController = new AbortController();
    const mgrTimer = setTimeout(() => mgrController.abort(), 15_000);
    try {
      await manager.shutdown(mgrController.signal);
    } finally {
      clearTimeout(mgrTimer);
    }

    await closeServer(llmServer, 5_000);
    store.close();
    logger.info('dsh-cloud shutdown complete');
  };

  return {
    runtimeCfg,
    store,
    llmProxy,
    driver,
    manager,
    authenticator,
    gatewayProxy,
    portalHandler,
    adminHandler,
    publicServer,
    llmServer,
    start,
    shutdown,
  };
}

function listenServer(server: http.Server, host: string, port: number): Promise<void> {
  return new Promise((resolve, reject) => {
    const onError = (err: Error) => {
      server.removeListener('listening', onListening);
      reject(err);
    };
    const onListening = () => {
      server.removeListener('error', onError);
      resolve();
    };
    server.once('error', onError);
    server.once('listening', onListening);
    server.listen(port, host);
  });
}

function closeServer(server: http.Server, timeoutMs: number): Promise<void> {
  if (!server.listening) return Promise.resolve();
  return new Promise((resolve) => {
    const timer = setTimeout(() => {
      server.closeAllConnections();
      resolve();
    }, timeoutMs);
    server.close(() => {
      clearTimeout(timer);
      resolve();
    });
    server.closeIdleConnections();
  });
}

function formatBoundAddress(server: http.Server): string {
  const addr = server.address();
  if (!addr) return '';
  if (typeof addr === 'string') return addr;
  return addr.family === 'IPv6' ? `[${addr.address}]:${addr.port}` : `${addr.address}:${addr.port}`;
}
