import type { IncomingMessage, ServerResponse } from 'node:http';
import { isCrossSiteRequest, type Authenticator } from '../auth/auth.js';
import { isPublicHttps, type Config } from '../config/config.js';
import { formatGoDuration } from '../config/duration.js';
import {
  clearOverrideField,
  cloneOverrides,
  mergeAndValidate,
  overriddenMap,
  type DynamicOverrides,
  type RuntimeSnapshot,
  type RuntimeStore,
} from '../config/runtime-store.js';
import { readJsonBody, writeJson, writeTextError } from '../http-utils.js';
import type { OrchestratorManager } from '../orchestrator/manager.js';

export interface StaticConfigView {
  nodeId: string;
  driver: string;
  listenAddr: string;
  llmProxyListenAddr: string;
  publicBaseUrl: string;
  isPublicHttps: boolean;
  dataDir: string;
  hostDataDir: string;
  containerNetwork: string;
  podmanBinary: string;
  cloudRoot: string;
  devRepoMount: string;
  firecrackerKernelPath: string;
  firecrackerRootfsPath: string;
  firecrackerJailerPath: string;
  firecrackerEnableSnap: boolean;
  adminUsername: string;
  hasAdminPassword: boolean;
  hasAdminToken: boolean;
  hasAuthSigningSecret: boolean;
}

export interface DynamicConfigView {
  idleTimeout: string;
  idleCheckInterval: string;
  scheduleWakeLead: string;
  scheduleMinAwake: string;
  bootTimeout: string;
  wakeHoldTimeout: string;
  stopGracePeriod: string;
  defaultCpuMilli: number;
  defaultMemoryBytes: number;
  nodeMaxOldSpacePercent: number;
  defaultDiskQuotaBytes: number;
  defaultLlmTokenQuota: number;
  maxImportArchiveBytes: number;
  outboundHttpProxy: string;
  containerImage: string;
  llmProxyContainerHost: string;
  allowDevLogin: boolean;
  oidcIssuer: string;
  oidcJwksUrl: string;
  upstreamLlmBaseUrl: string;
  hasMasterDeepSeekApiKey: boolean;
  masterDeepSeekApiKeyPreview?: string;
}

export interface AdminConfigResponse {
  filePath: string;
  fileExists: boolean;
  updatedAt?: string;
  runningInstances: number;
  static: StaticConfigView;
  dynamic: DynamicConfigView;
  defaults: DynamicConfigView;
  overriddenFields: Record<string, boolean>;
  requiresInstanceRefresh?: boolean;
  affectedContainerFields?: string[];
}

export function maskApiKey(key: string): string {
  if (!key) return '';
  if (key.length <= 8) return '****';
  return `${key.slice(0, 3)}****${key.slice(key.length - 4)}`;
}

export function sameUrlOrigin(a: string, b: string): boolean {
  try {
    const ua = new URL(a.trim());
    const ub = new URL(b.trim());
    return ua.protocol.toLowerCase() === ub.protocol.toLowerCase() && ua.host.toLowerCase() === ub.host.toLowerCase();
  } catch {
    return false;
  }
}

export async function handleAdminConfigRoute(
  req: IncomingMessage,
  res: ServerResponse,
  pathname: string,
  auth: Authenticator,
  runtimeCfg: RuntimeStore | null,
  manager: OrchestratorManager | null,
): Promise<boolean> {
  if (pathname === '/cloud-api/v1/admin/config') {
    const authRes = auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return true;
    }
    if (!runtimeCfg) {
      writeTextError(res, 501, 'runtime configuration store is not enabled');
      return true;
    }
    if (req.method === 'GET') {
      const snap = runtimeCfg.snapshot();
      writeJson(res, 200, buildConfigResponse(snap, manager, null));
      return true;
    }
    if (req.method === 'PUT') {
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return true;
      }
      await handleUpdateAdminConfig(req, res, runtimeCfg, manager);
      return true;
    }
    writeTextError(res, 405, 'method not allowed');
    return true;
  }

  if (pathname === '/cloud-api/v1/admin/config/reload') {
    const authRes = auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return true;
    }
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return true;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return true;
    }
    if (!runtimeCfg) {
      writeTextError(res, 501, 'runtime configuration store is not enabled');
      return true;
    }
    try {
      const { before, after } = runtimeCfg.reloadFromDiskWithDiff();
      const affected = diffContainerFields(before.effective, after.effective);
      writeJson(res, 200, buildConfigResponse(after, manager, affected));
    } catch (err) {
      writeTextError(res, 400, (err as Error).message);
    }
    return true;
  }

  if (pathname === '/cloud-api/v1/admin/config/reset') {
    const authRes = auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return true;
    }
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return true;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return true;
    }
    if (!runtimeCfg) {
      writeTextError(res, 501, 'runtime configuration store is not enabled');
      return true;
    }
    let body: { all?: boolean; fields?: string[] };
    try {
      const parsed = await readJsonBody<{ all?: boolean; fields?: string[] }>(req, 64 * 1024);
      body = parsed.data ?? {};
    } catch (err) {
      writeTextError(res, 400, `invalid json payload: ${(err as Error).message}`);
      return true;
    }

    try {
      const { before, after } = runtimeCfg.update((cur) => {
        if (body.all) {
          return {};
        }
        if (!Array.isArray(body.fields) || body.fields.length === 0) {
          throw new Error('specify all=true or a non-empty fields list');
        }
        const next = cloneOverrides(cur.overrides);
        for (const field of body.fields) {
          if (!clearOverrideField(next, field)) {
            throw new Error(`unknown dynamic config field ${JSON.stringify(field)}`);
          }
        }
        const { merged } = mergeAndValidate(cur.base, next);
        validateMasterKeyOrigin(cur, next, merged, false);
        return next;
      });
      const affected = diffContainerFields(before.effective, after.effective);
      writeJson(res, 200, buildConfigResponse(after, manager, affected));
    } catch (err) {
      writeTextError(res, 400, (err as Error).message);
    }
    return true;
  }

  return false;
}

async function handleUpdateAdminConfig(
  req: IncomingMessage,
  res: ServerResponse,
  runtimeCfg: RuntimeStore,
  manager: OrchestratorManager | null,
): Promise<void> {
  let body: {
    overrides?: Record<string, unknown>;
    masterDeepSeekApiKeyAction?: string;
    masterDeepSeekApiKey?: string;
  };
  try {
    const parsed = await readJsonBody<typeof body>(req, 256 * 1024);
    if (!parsed.data || typeof parsed.data !== 'object' || Array.isArray(parsed.data)) {
      writeTextError(res, 400, 'invalid json payload: expected object');
      return;
    }
    body = parsed.data;
  } catch (err) {
    writeTextError(res, 400, `invalid json payload: ${(err as Error).message}`);
    return;
  }

  if (
    body.overrides !== undefined &&
    body.overrides !== null &&
    (typeof body.overrides !== 'object' || Array.isArray(body.overrides))
  ) {
    writeTextError(res, 400, 'invalid json payload: overrides must be an object');
    return;
  }

  const keyAction = (body.masterDeepSeekApiKeyAction ?? '').trim().toLowerCase();
  if (!['', 'keep', 'set', 'clear', 'reset'].includes(keyAction)) {
    writeTextError(res, 400, `unsupported masterDeepSeekApiKeyAction ${JSON.stringify(body.masterDeepSeekApiKeyAction)}`);
    return;
  }
  if (keyAction === 'set' && !(body.masterDeepSeekApiKey ?? '').trim()) {
    writeTextError(res, 400, 'masterDeepSeekApiKey must be non-empty when action is set');
    return;
  }

  try {
    const { before, after } = runtimeCfg.update((cur) => {
      const next = cloneOverrides(cur.overrides);
      let newKeySupplied = false;

      if (body.overrides && typeof body.overrides === 'object') {
        for (const [key, val] of Object.entries(body.overrides)) {
          if (val === null) {
            if (!clearOverrideField(next, key)) {
              throw new Error(`unknown dynamic config field ${JSON.stringify(key)}`);
            }
            continue;
          }
          applyOverrideValue(next, key, val);
          if (key === 'masterDeepSeekApiKey' && typeof next.masterDeepSeekApiKey === 'string' && next.masterDeepSeekApiKey.trim() !== '') {
            newKeySupplied = true;
          }
        }
      }

      if (keyAction === 'set') {
        next.masterDeepSeekApiKey = (body.masterDeepSeekApiKey ?? '').trim();
        newKeySupplied = true;
      } else if (keyAction === 'clear') {
        next.masterDeepSeekApiKey = '';
        newKeySupplied = false;
      } else if (keyAction === 'reset') {
        delete next.masterDeepSeekApiKey;
        newKeySupplied = false;
      }

      const { merged } = mergeAndValidate(cur.base, next);
      validateMasterKeyOrigin(cur, next, merged, newKeySupplied);
      return next;
    });

    const affected = diffContainerFields(before.effective, after.effective);
    writeJson(res, 200, buildConfigResponse(after, manager, affected));
  } catch (err) {
    writeTextError(res, 400, (err as Error).message);
  }
}

function buildConfigResponse(
  snap: RuntimeSnapshot,
  manager: OrchestratorManager | null,
  affected: string[] | null,
): AdminConfigResponse {
  const running = manager ? manager.runningCount() : 0;
  const resp: AdminConfigResponse = {
    filePath: snap.filePath,
    fileExists: snap.fileExists,
    runningInstances: running,
    static: toStaticConfigView(snap.base),
    dynamic: toDynamicConfigView(snap.effective),
    defaults: toDynamicConfigView(snap.base),
    overriddenFields: overriddenMap(snap.overrides),
  };
  if (snap.updatedAt) {
    resp.updatedAt = snap.updatedAt.toISOString();
  }
  if (affected && affected.length > 0) {
    resp.affectedContainerFields = affected;
    if (running > 0) {
      resp.requiresInstanceRefresh = true;
    }
  }
  return resp;
}

function toStaticConfigView(c: Config): StaticConfigView {
  return {
    nodeId: c.nodeId,
    driver: c.driver,
    listenAddr: c.listenAddr,
    llmProxyListenAddr: c.llmProxyListenAddr,
    publicBaseUrl: c.publicBaseUrl,
    isPublicHttps: isPublicHttps(c),
    dataDir: c.dataDir,
    hostDataDir: c.hostDataDir,
    containerNetwork: c.containerNetwork,
    podmanBinary: c.podmanBinary,
    cloudRoot: c.cloudRoot,
    devRepoMount: c.devRepoMount,
    firecrackerKernelPath: c.firecrackerKernelPath,
    firecrackerRootfsPath: c.firecrackerRootfsPath,
    firecrackerJailerPath: c.firecrackerJailerPath,
    firecrackerEnableSnap: c.firecrackerEnableSnap,
    adminUsername: c.adminUsername,
    hasAdminPassword: c.adminPassword !== '',
    hasAdminToken: c.adminToken !== '',
    hasAuthSigningSecret: c.authSigningSecret !== '',
  };
}

function toDynamicConfigView(c: Config): DynamicConfigView {
  const view: DynamicConfigView = {
    idleTimeout: formatGoDuration(c.idleTimeoutMs),
    idleCheckInterval: formatGoDuration(c.idleCheckIntervalMs),
    scheduleWakeLead: formatGoDuration(c.scheduleWakeLeadMs),
    scheduleMinAwake: formatGoDuration(c.scheduleMinAwakeMs),
    bootTimeout: formatGoDuration(c.bootTimeoutMs),
    wakeHoldTimeout: formatGoDuration(c.wakeHoldTimeoutMs),
    stopGracePeriod: formatGoDuration(c.stopGracePeriodMs),
    defaultCpuMilli: c.defaultCpuMilli,
    defaultMemoryBytes: c.defaultMemoryBytes,
    nodeMaxOldSpacePercent: c.nodeMaxOldSpacePercent,
    defaultDiskQuotaBytes: c.defaultDiskQuotaBytes,
    defaultLlmTokenQuota: c.defaultLlmTokenQuota,
    maxImportArchiveBytes: c.maxImportArchiveBytes,
    outboundHttpProxy: c.outboundHttpProxy,
    containerImage: c.containerImage,
    llmProxyContainerHost: c.llmProxyContainerHost,
    allowDevLogin: c.allowDevLogin,
    oidcIssuer: c.oidcIssuer,
    oidcJwksUrl: c.oidcJwksUrl,
    upstreamLlmBaseUrl: c.upstreamLlmBaseUrl,
    hasMasterDeepSeekApiKey: c.masterDeepSeekApiKey !== '',
  };
  const preview = maskApiKey(c.masterDeepSeekApiKey);
  if (preview) {
    view.masterDeepSeekApiKeyPreview = preview;
  }
  return view;
}

function validateMasterKeyOrigin(
  cur: RuntimeSnapshot,
  next: DynamicOverrides,
  previewMerged: Config,
  newKeySupplied: boolean,
): void {
  if (!previewMerged.masterDeepSeekApiKey || newKeySupplied) {
    return;
  }
  if (
    next.masterDeepSeekApiKey === undefined &&
    !sameUrlOrigin(previewMerged.upstreamLlmBaseUrl, cur.base.upstreamLlmBaseUrl)
  ) {
    throw new Error(
      'cannot pair baseline masterDeepSeekApiKey with a different upstreamLlmBaseUrl origin; reset upstreamLlmBaseUrl or provide a new masterDeepSeekApiKey',
    );
  }
  if (
    cur.effective.masterDeepSeekApiKey !== '' &&
    previewMerged.masterDeepSeekApiKey === cur.effective.masterDeepSeekApiKey &&
    !sameUrlOrigin(previewMerged.upstreamLlmBaseUrl, cur.effective.upstreamLlmBaseUrl)
  ) {
    throw new Error(
      'changing upstreamLlmBaseUrl origin requires providing a new masterDeepSeekApiKey or clearing it',
    );
  }
}

function diffContainerFields(oldCfg: Config, newCfg: Config): string[] {
  const affected: string[] = [];
  if (oldCfg.defaultCpuMilli !== newCfg.defaultCpuMilli) affected.push('defaultCpuMilli');
  if (oldCfg.defaultMemoryBytes !== newCfg.defaultMemoryBytes) affected.push('defaultMemoryBytes');
  if (oldCfg.nodeMaxOldSpacePercent !== newCfg.nodeMaxOldSpacePercent) affected.push('nodeMaxOldSpacePercent');
  if (oldCfg.outboundHttpProxy !== newCfg.outboundHttpProxy) affected.push('outboundHttpProxy');
  if (oldCfg.containerImage !== newCfg.containerImage) affected.push('containerImage');
  if (oldCfg.llmProxyContainerHost !== newCfg.llmProxyContainerHost) affected.push('llmProxyContainerHost');
  return affected;
}

function applyOverrideValue(dst: DynamicOverrides, key: string, val: unknown): void {
  switch (key) {
    case 'idleTimeout':
    case 'idleCheckInterval':
    case 'scheduleWakeLead':
    case 'scheduleMinAwake':
    case 'bootTimeout':
    case 'wakeHoldTimeout':
    case 'stopGracePeriod':
      if (typeof val !== 'string') throw new Error(`${key} must be a duration string`);
      dst[key] = val;
      return;
    case 'defaultCpuMilli':
    case 'defaultMemoryBytes':
    case 'nodeMaxOldSpacePercent':
    case 'defaultDiskQuotaBytes':
    case 'defaultLlmTokenQuota':
    case 'maxImportArchiveBytes':
      if (typeof val !== 'number' || !Number.isInteger(val)) throw new Error(`${key} must be an integer`);
      dst[key] = val;
      return;
    case 'outboundHttpProxy':
    case 'containerImage':
    case 'llmProxyContainerHost':
    case 'oidcIssuer':
    case 'oidcJwksUrl':
    case 'upstreamLlmBaseUrl':
    case 'masterDeepSeekApiKey':
      if (typeof val !== 'string') throw new Error(`${key} must be a string`);
      dst[key] = val;
      return;
    case 'allowDevLogin':
      if (typeof val !== 'boolean') throw new Error('allowDevLogin must be a boolean');
      dst.allowDevLogin = val;
      return;
    default:
      throw new Error(`unknown dynamic config field ${JSON.stringify(key)}`);
  }
}
