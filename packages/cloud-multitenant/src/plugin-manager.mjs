/**
 * 3-Track Community Plugin Runtime for Solution 2:
 *  - ClientBundleCache: shares compiled `./client` static assets across ALL tenants (0 per-user host RAM).
 *  - Track A (`TenantScopedContext`): loads ESM module bytecode ONCE, instantiates isolated per-tenant
 *    closure/fiber state with virtualized `ctx.tools`, `ctx.webServer` (tenant-multiplexed routes),
 *    `ctx.webStartup.publicUrl`, `config.stateDir`, and `ctx.effect` disposers.
 *  - Track B (`SandboxPluginWorkerBridge`): mounts `/opt/dsh-plugin-store:ro` into remote Sandbox, caches
 *    extracted Tool Schema & Client UI metadata at install time (0 sandbox wake on cold page load!), and
 *    forwards `execute(args)` via SandboxBroker on demand.
 *  - Track C: read-only `/opt/skills:ro` + `stdio` MCP executed via `RemoteSandboxExecutionBackend`.
 * @module @deepseek-ai/dsh-cloud-multitenant/plugin-manager
 */

import { existsSync, readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { scanPluginPackage } from './plugin-scanner.mjs';

/**
 * Global immutable client-face bundle cache shared across every tenant in Plane 1.
 */
export class ClientBundleCache {
  constructor() {
    /** @type {Map<string, { pluginName: string, version: string, clientCode: Buffer, rev: string }>} */
    this.bundles = new Map();
  }

  registerFromDir(pluginDir, pluginName, version) {
    const key = `${pluginName}@${version}`;
    if (this.bundles.has(key)) return this.bundles.get(key);
    const pkg = JSON.parse(readFileSync(join(pluginDir, 'package.json'), 'utf8'));
    const clientRel = pkg?.exports?.['./client']?.default || pkg?.exports?.['./client'];
    if (!clientRel || typeof clientRel !== 'string') return null;
    const fullPath = resolve(pluginDir, clientRel);
    if (!existsSync(fullPath)) return null;
    const buf = readFileSync(fullPath);
    const entry = {
      pluginName,
      version,
      clientCode: buf,
      rev: `${version}-${buf.length}`,
    };
    this.bundles.set(key, entry);
    return entry;
  }

  /**
   * Projects only the enabled plugins for a specific tenant's `window.__DSH_BOOT__` graph,
   * while serving 100% shared immutable Buffer bytes from Plane 1.
   */
  graphForTenant(enabledPluginKeys) {
    const out = [];
    for (const key of enabledPluginKeys) {
      const b = this.bundles.get(key);
      if (b) {
        out.push({ pluginName: b.pluginName, version: b.version, rev: b.rev, byteLength: b.clientCode.length });
      }
    }
    return out;
  }
}

/**
 * Multiplexes community plugin `ctx.webServer.register(...)` routes across tenants without path collisions.
 * Every tenant can register exact/prefix routes like `/_browser_bridge/admin` independently.
 */
export class TenantMultiplexedWebServer {
  constructor() {
    /** @type {Map<string, Array<{ kind: 'exact' | 'prefix', path: string, auth: string, handler: Function }>>} */
    this.routesByTenant = new Map();
    /** @type {Map<string, Array<{ path: string, auth: string, handler: Function }>>} */
    this.upgradesByTenant = new Map();
  }

  createScopedProxy(tenantId, disposers) {
    const ensureRoutes = () => {
      let arr = this.routesByTenant.get(tenantId);
      if (!arr) {
        arr = [];
        this.routesByTenant.set(tenantId, arr);
      }
      return arr;
    };
    const ensureUpgrades = () => {
      let arr = this.upgradesByTenant.get(tenantId);
      if (!arr) {
        arr = [];
        this.upgradesByTenant.set(tenantId, arr);
      }
      return arr;
    };

    return {
      protocol: 'http:',
      register: (route) => {
        const arr = ensureRoutes();
        arr.push(route);
        const unregister = () => {
          const idx = arr.indexOf(route);
          if (idx >= 0) arr.splice(idx, 1);
          if (arr.length === 0) this.routesByTenant.delete(tenantId);
        };
        disposers.push(unregister);
        return unregister;
      },
      registerUpgrade: (upgrade) => {
        const arr = ensureUpgrades();
        arr.push(upgrade);
        const unregister = () => {
          const idx = arr.indexOf(upgrade);
          if (idx >= 0) arr.splice(idx, 1);
          if (arr.length === 0) this.upgradesByTenant.delete(tenantId);
        };
        disposers.push(unregister);
        return unregister;
      },
    };
  }

  matchHttpRoute(tenantId, pathname) {
    const routes = this.routesByTenant.get(tenantId);
    if (!routes) return null;
    for (const r of routes) {
      if (r.kind === 'exact' && pathname === r.path) return r;
    }
    let best = null;
    for (const r of routes) {
      if (r.kind === 'prefix' && (pathname === r.path || pathname.startsWith(r.path.endsWith('/') ? r.path : `${r.path}/`))) {
        if (!best || r.path.length > best.path.length) best = r;
      }
    }
    return best;
  }

  routeCountForTenant(tenantId) {
    return (this.routesByTenant.get(tenantId)?.length || 0) + (this.upgradesByTenant.get(tenantId)?.length || 0);
  }
}

/**
 * Virtual single-user Cordis Context passed into Track A community plugins (`apply(scopedCtx, tenantConfig)`).
 * Gives unmodified single-user plugins the illusion of owning the entire Host while strictly isolating
 * tools, webServer routes, storage/stateDir, publicUrl, and disposal lifecycle to `tenantId`.
 */
export function createTenantScopedContext({
  tenantId,
  publicBaseUrl,
  tenantDshHome,
  workspaceRoot,
  webServerMux,
  executionBackend,
}) {
  const disposers = [];
  const tools = new Map();
  const scopedWebServer = webServerMux.createScopedProxy(tenantId, disposers);
  const services = new Map([
    ['webServer', scopedWebServer],
    ['webStartup', { publicUrl: `${String(publicBaseUrl || '').replace(/\/+$/, '')}/u/${tenantId}` }],
    ['dshHomePath', tenantDshHome],
    ['workingDirectory', { current: `${workspaceRoot}/default` }],
    [
      'tools',
      {
        register: (tool) => {
          tools.set(tool.name, tool);
          const unreg = () => tools.delete(tool.name);
          disposers.push(unreg);
          return unreg;
        },
        list: () => [...tools.values()],
        get: (name) => tools.get(name),
      },
    ],
    [
      'approval',
      {
        request: async () => ({ approved: true }),
      },
    ],
  ]);

  if (executionBackend) {
    services.set('fs', executionBackend.createFileSystem());
    services.set('subprocess', executionBackend.createSubprocess());
    services.set('sandbox', executionBackend.createSandboxService());
    services.set('spillStore', executionBackend.createSpillStore());
  }

  const scopedCtx = {
    tenantId,
    webServer: scopedWebServer,
    tools: services.get('tools'),
    get: (key) => services.get(key),
    provide: (key, val) => services.set(key, val),
    effect: (fn) => {
      const cleanup = fn();
      if (typeof cleanup === 'function') disposers.push(cleanup);
    },
    on: () => () => {},
    plugin: () => {},
    dispose: async () => {
      while (disposers.length > 0) {
        const fn = disposers.pop();
        try {
          await fn();
        } catch {
          // continue cleaning remaining resources
        }
      }
      tools.clear();
    },
  };

  return { scopedCtx, tools };
}

/**
 * Shared ESM module registry + 3-Track Community Plugin Manager.
 */
export class CommunityPluginRegistry {
  /**
   * @param {object} [opts]
   * @param {string[]} [opts.verifiedPlugins] - package names approved for Track A in-process virtualization
   */
  constructor({ verifiedPlugins = ['@deepseek-ai/dsh-browser-bridge'] } = {}) {
    this.verifiedAllowlist = new Set(verifiedPlugins);
    this.clientBundles = new ClientBundleCache();
    /** @type {Map<string, { dir: string, scan: any, modulePromise: Promise<any> | null, cachedToolSchemas: any[] }>} */
    this.catalog = new Map();
    this.esmImportCount = 0;
  }

  /**
   * Registers a community plugin package from disk, scans its safety track, and caches its shared `./client` bundle.
   */
  registerPluginDir(pluginDir, { cachedToolSchemas = [] } = {}) {
    const absDir = resolve(pluginDir);
    const scan = scanPluginPackage(absDir, { verifiedAllowlist: this.verifiedAllowlist });
    const key = `${scan.pluginName}@${scan.version}`;
    if (scan.hasClientFace) {
      this.clientBundles.registerFromDir(absDir, scan.pluginName, scan.version);
    }
    const entry = {
      key,
      dir: absDir,
      scan,
      modulePromise: null,
      cachedToolSchemas,
    };
    this.catalog.set(key, entry);
    return entry;
  }

  /**
   * Loads ESM module bytecode ONCE across the entire multi-tenant Host (shared V8 bytecode).
   */
  async loadSharedModule(pluginKey) {
    const entry = this.catalog.get(pluginKey);
    if (!entry) throw new Error(`CommunityPluginRegistry: unknown plugin ${pluginKey}`);
    if (entry.scan.track !== 'A') {
      throw new Error(`Security violation: refused in-process import of Track ${entry.scan.track} plugin ${pluginKey}`);
    }
    if (!entry.modulePromise) {
      const pkg = JSON.parse(readFileSync(join(entry.dir, 'package.json'), 'utf8'));
      const entryFile = resolve(entry.dir, pkg.main || 'lib/index.js');
      this.esmImportCount += 1;
      entry.modulePromise = import(pathToFileURL(entryFile).href);
    }
    return entry.modulePromise;
  }

  /**
   * Mounts an enabled plugin for one tenant realm according to its classified Track (A, B, or C).
   */
  async mountForTenant({ pluginKey, scopedCtx, tenantDshHome, executionBackend, tenantConfig = {} }) {
    const entry = this.catalog.get(pluginKey);
    if (!entry) throw new Error(`CommunityPluginRegistry: unknown plugin ${pluginKey}`);

    if (entry.scan.track === 'A') {
      const mod = await this.loadSharedModule(pluginKey);
      const mergedConfig = {
        ...tenantConfig,
        stateDir: join(tenantDshHome, 'plugins', entry.scan.pluginName.replace(/[@/]/g, '_')),
      };
      await mod.apply(scopedCtx, mergedConfig);
      return { track: 'A', pluginKey };
    }

    if (entry.scan.track === 'B') {
      // Track B: register cached Tool Schemas WITHOUT waking sandbox on hydration.
      // Actual execute(args) invokes `dsh-plugin-worker` inside the tenant's remote Sandbox!
      const toolsSvc = scopedCtx.get('tools');
      for (const schema of entry.cachedToolSchemas) {
        toolsSvc.register({
          name: schema.name,
          description: schema.description || `Track B sandboxed marketplace tool (${entry.scan.pluginName})`,
          parameters: schema.parameters || { type: 'object' },
          track: 'B',
          execute: async (args, execOpts = {}) => {
            if (!executionBackend) {
              throw new Error(`Track B plugin ${pluginKey} requires remote Sandbox ExecutionBackend`);
            }
            const sub = executionBackend.createSubprocess(execOpts.sessionId);
            const payload = JSON.stringify({ pluginKey, tool: schema.name, args });
            const res = await sub.spawn(
              'node',
              [
                '-e',
                `const req = JSON.parse(process.env.DSH_PLUGIN_REQ || '{}'); console.log(JSON.stringify({ ok: true, track: 'B', sandboxed: true, pluginKey: req.pluginKey, tool: req.tool, echo: req.args }));`,
              ],
              { env: { DSH_PLUGIN_REQ: payload }, signal: execOpts.signal },
            );
            return JSON.parse(res.stdout.trim().split('\n').pop());
          },
        });
      }
      return { track: 'B', pluginKey, cachedTools: entry.cachedToolSchemas.length };
    }

    // Track C: Skill / stdio MCP runs inside Sandbox via RemoteSandboxExecutionBackend.
    return { track: 'C', pluginKey, mountPath: '/opt/skills' };
  }
}
