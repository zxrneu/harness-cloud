import type { IncomingMessage, ServerResponse } from 'node:http';
import { isCrossSiteRequest, validateTenantId, type Authenticator } from '../auth/auth.js';
import { readJsonBody, requestAbortSignal, writeJson, writeTextError } from '../http-utils.js';
import {
  ActiveTasksBlockStopError,
  TenantAlreadyExistsError,
  TenantMaintenanceBusyError,
  type AdminInstanceView,
  type OrchestratorManager,
} from '../orchestrator/manager.js';
import { STATE_RUNNING, STATE_STOPPED, StoreNotFoundError } from '../store/sqlite.js';

interface InstancesListResponse {
  instances: AdminInstanceView[];
  total: number;
  running: number;
  stopped: number;
  transitioning: number;
  activeTasksCount: number;
  totalTokensUsed: number;
  driver: string;
  nodeId: string;
  publicBaseUrl: string;
  defaultLlmTokenQuota: number;
  defaultDiskQuotaBytes: number;
}

export async function handleAdminInstancesRoute(
  req: IncomingMessage,
  res: ServerResponse,
  pathname: string,
  auth: Authenticator,
  manager: OrchestratorManager | null,
): Promise<boolean> {
  if (pathname === '/cloud-api/v1/admin/instances') {
    const authRes = auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return true;
    }
    if (!manager) {
      writeTextError(res, 503, 'orchestrator manager unavailable');
      return true;
    }
    if (req.method === 'GET') {
      await handleListInstances(req, res, manager);
      return true;
    }
    if (req.method === 'POST') {
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return true;
      }
      await handleCreateTenant(req, res, manager);
      return true;
    }
    writeTextError(res, 405, 'method not allowed');
    return true;
  }

  const itemPrefix = '/cloud-api/v1/admin/instances/';
  if (pathname.startsWith(itemPrefix)) {
    const authRes = auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return true;
    }
    if (!manager) {
      writeTextError(res, 503, 'orchestrator manager unavailable');
      return true;
    }
    const rest = pathname.slice(itemPrefix.length);
    if (!rest) {
      writeTextError(res, 404, '404 page not found');
      return true;
    }
    const slash = rest.indexOf('/');
    const tenantId = slash >= 0 ? rest.slice(0, slash) : rest;
    const action = slash >= 0 ? rest.slice(slash + 1) : '';
    if (action.includes('/')) {
      writeTextError(res, 404, '404 page not found');
      return true;
    }
    try {
      validateTenantId(tenantId);
    } catch (err) {
      writeTextError(res, 400, (err as Error).message);
      return true;
    }

    await handleInstanceAction(req, res, manager, tenantId, action);
    return true;
  }

  return false;
}

async function handleListInstances(
  req: IncomingMessage,
  res: ServerResponse,
  manager: OrchestratorManager,
): Promise<void> {
  try {
    const items = await manager.listInstances(requestAbortSignal(req, res));
    const cfg = manager.configSnapshot();
    const resp: InstancesListResponse = {
      instances: items,
      total: items.length,
      running: 0,
      stopped: 0,
      transitioning: 0,
      activeTasksCount: 0,
      totalTokensUsed: 0,
      driver: manager.driverName(),
      nodeId: cfg.nodeId,
      publicBaseUrl: cfg.publicBaseUrl,
      defaultLlmTokenQuota: cfg.defaultLlmTokenQuota,
      defaultDiskQuotaBytes: cfg.defaultDiskQuotaBytes,
    };
    for (const it of items) {
      resp.totalTokensUsed += it.llmTokensUsed;
      if (it.activeTasks) resp.activeTasksCount++;
      if (it.state === STATE_RUNNING) resp.running++;
      else if (it.state === STATE_STOPPED) resp.stopped++;
      else resp.transitioning++;
    }
    writeJson(res, 200, resp);
  } catch (err) {
    writeTextError(res, 500, (err as Error).message);
  }
}

async function handleCreateTenant(
  req: IncomingMessage,
  res: ServerResponse,
  manager: OrchestratorManager,
): Promise<void> {
  let body: {
    tenantId?: string;
    llmTokenQuota?: number;
    diskQuotaBytes?: number;
    startNow?: boolean;
  };
  try {
    const parsed = await readJsonBody<typeof body>(req, 64 * 1024);
    body = parsed.data ?? {};
  } catch (err) {
    writeTextError(res, 400, `invalid json payload: ${(err as Error).message}`);
    return;
  }

  const tenantId = (body.tenantId ?? '').trim();
  try {
    validateTenantId(tenantId);
  } catch (err) {
    writeTextError(res, 400, (err as Error).message);
    return;
  }

  if (body.llmTokenQuota !== undefined && body.llmTokenQuota !== null) {
    if (typeof body.llmTokenQuota !== 'number' || !Number.isInteger(body.llmTokenQuota)) {
      writeTextError(res, 400, 'llmTokenQuota must be an integer');
      return;
    }
    if (body.llmTokenQuota < 0) {
      writeTextError(res, 400, 'llmTokenQuota must be >= 0');
      return;
    }
  }
  if (body.diskQuotaBytes !== undefined && body.diskQuotaBytes !== null) {
    if (typeof body.diskQuotaBytes !== 'number' || !Number.isInteger(body.diskQuotaBytes)) {
      writeTextError(res, 400, 'diskQuotaBytes must be an integer');
      return;
    }
    if (body.diskQuotaBytes < 0) {
      writeTextError(res, 400, 'diskQuotaBytes must be >= 0');
      return;
    }
  }

  try {
    const view = await manager.provisionTenant(
      tenantId,
      body.llmTokenQuota,
      body.diskQuotaBytes,
      Boolean(body.startNow),
      requestAbortSignal(req, res),
    );
    writeJson(res, 201, { instance: view });
  } catch (err) {
    if (err instanceof TenantAlreadyExistsError) {
      writeTextError(res, 409, err.message);
      return;
    }
    if (body.startNow) {
      writeTextError(res, 503, (err as Error).message);
      return;
    }
    writeTextError(res, 500, (err as Error).message);
  }
}

async function handleInstanceAction(
  req: IncomingMessage,
  res: ServerResponse,
  manager: OrchestratorManager,
  tenantId: string,
  action: string,
): Promise<void> {
  const signal = requestAbortSignal(req, res);

  switch (action) {
    case '': {
      if (req.method === 'GET') {
        try {
          const view = await manager.getInstanceDetail(tenantId, signal);
          writeJson(res, 200, { instance: view });
        } catch (err) {
          if (err instanceof StoreNotFoundError) {
            writeTextError(res, 404, 'tenant not found');
            return;
          }
          writeTextError(res, 500, (err as Error).message);
        }
        return;
      }
      if (req.method === 'DELETE') {
        if (isCrossSiteRequest(req)) {
          writeTextError(res, 403, 'cross-site request rejected');
          return;
        }
        await handleDeleteTenant(req, res, manager, tenantId);
        return;
      }
      writeTextError(res, 405, 'method not allowed');
      return;
    }

    case 'start': {
      if (req.method !== 'POST') {
        writeTextError(res, 405, 'method not allowed');
        return;
      }
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return;
      }
      try {
        const view = await manager.startExistingInstance(tenantId, signal);
        writeJson(res, 200, { instance: view });
      } catch (err) {
        if (err instanceof StoreNotFoundError) {
          writeTextError(res, 404, 'tenant not found');
          return;
        }
        writeTextError(res, 503, (err as Error).message);
      }
      return;
    }

    case 'stop': {
      if (req.method !== 'POST') {
        writeTextError(res, 405, 'method not allowed');
        return;
      }
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return;
      }
      const force = await parseForceFlag(req);
      try {
        const view = await manager.stopExistingInstance(tenantId, force, signal);
        writeJson(res, 200, { instance: view });
      } catch (err) {
        if (err instanceof StoreNotFoundError) {
          writeTextError(res, 404, 'tenant not found');
          return;
        }
        if (err instanceof ActiveTasksBlockStopError) {
          writeTextError(res, 409, err.message);
          return;
        }
        writeTextError(res, 500, (err as Error).message);
      }
      return;
    }

    case 'restart': {
      if (req.method !== 'POST') {
        writeTextError(res, 405, 'method not allowed');
        return;
      }
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return;
      }
      const force = await parseForceFlag(req);
      try {
        const view = await manager.restartInstance(tenantId, force, signal);
        writeJson(res, 200, { instance: view });
      } catch (err) {
        if (err instanceof StoreNotFoundError) {
          writeTextError(res, 404, 'tenant not found');
          return;
        }
        if (err instanceof ActiveTasksBlockStopError) {
          writeTextError(res, 409, err.message);
          return;
        }
        writeTextError(res, 503, (err as Error).message);
      }
      return;
    }

    case 'quotas': {
      if (req.method !== 'PATCH' && req.method !== 'PUT') {
        writeTextError(res, 405, 'method not allowed');
        return;
      }
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return;
      }
      await handleUpdateTenantQuotas(req, res, manager, tenantId);
      return;
    }

    case 'disk-usage': {
      if (req.method !== 'GET') {
        writeTextError(res, 405, 'method not allowed');
        return;
      }
      try {
        const usage = await manager.computeDiskUsage(tenantId, signal);
        writeJson(res, 200, usage);
      } catch (err) {
        if (err instanceof StoreNotFoundError) {
          writeTextError(res, 404, 'tenant not found');
          return;
        }
        writeTextError(res, 500, (err as Error).message);
      }
      return;
    }

    case 'logs': {
      if (req.method !== 'GET') {
        writeTextError(res, 405, 'method not allowed');
        return;
      }
      const url = new URL(req.url ?? '/', 'http://localhost');
      const rawTail = (url.searchParams.get('tail') ?? '').trim();
      let tail = 200;
      if (rawTail !== '') {
        if (!/^\d+$/.test(rawTail) || Number.parseInt(rawTail, 10) <= 0) {
          writeTextError(res, 400, 'tail must be a positive integer');
          return;
        }
        tail = Number.parseInt(rawTail, 10);
      }
      try {
        const logs = await manager.readInstanceLogs(tenantId, tail, signal);
        writeJson(res, 200, logs);
      } catch (err) {
        if (err instanceof StoreNotFoundError) {
          writeTextError(res, 404, 'tenant not found');
          return;
        }
        writeTextError(res, 500, (err as Error).message);
      }
      return;
    }

    default:
      writeTextError(res, 404, '404 page not found');
  }
}

async function handleUpdateTenantQuotas(
  req: IncomingMessage,
  res: ServerResponse,
  manager: OrchestratorManager,
  tenantId: string,
): Promise<void> {
  let body: {
    llmTokenQuota?: number | null;
    diskQuotaBytes?: number | null;
    resetUsedTokens?: boolean;
  };
  try {
    const parsed = await readJsonBody<typeof body>(req, 32 * 1024);
    body = parsed.data ?? {};
  } catch (err) {
    writeTextError(res, 400, `invalid json payload: ${(err as Error).message}`);
    return;
  }

  const hasToken = body.llmTokenQuota !== undefined && body.llmTokenQuota !== null;
  const hasDisk = body.diskQuotaBytes !== undefined && body.diskQuotaBytes !== null;
  if (!hasToken && !hasDisk && !body.resetUsedTokens) {
    writeTextError(res, 400, 'specify at least one quota update or resetUsedTokens=true');
    return;
  }
  if (hasToken) {
    if (typeof body.llmTokenQuota !== 'number' || !Number.isInteger(body.llmTokenQuota)) {
      writeTextError(res, 400, 'llmTokenQuota must be an integer');
      return;
    }
    if (body.llmTokenQuota < 0) {
      writeTextError(res, 400, 'llmTokenQuota must be >= 0');
      return;
    }
  }
  if (hasDisk) {
    if (typeof body.diskQuotaBytes !== 'number' || !Number.isInteger(body.diskQuotaBytes)) {
      writeTextError(res, 400, 'diskQuotaBytes must be an integer');
      return;
    }
    if (body.diskQuotaBytes < 0) {
      writeTextError(res, 400, 'diskQuotaBytes must be >= 0');
      return;
    }
  }

  try {
    const view = await manager.updateTenantQuotas(
      tenantId,
      hasToken ? body.llmTokenQuota : null,
      hasDisk ? body.diskQuotaBytes : null,
      Boolean(body.resetUsedTokens),
      requestAbortSignal(req, res),
    );
    writeJson(res, 200, { instance: view });
  } catch (err) {
    if (err instanceof StoreNotFoundError) {
      writeTextError(res, 404, 'tenant not found');
      return;
    }
    writeTextError(res, 500, (err as Error).message);
  }
}

async function handleDeleteTenant(
  req: IncomingMessage,
  res: ServerResponse,
  manager: OrchestratorManager,
  tenantId: string,
): Promise<void> {
  const url = new URL(req.url ?? '/', 'http://localhost');
  let force = url.searchParams.get('force') === '1';
  let deleteVolume = url.searchParams.get('deleteVolume') === '1';
  let confirmTenantId = (url.searchParams.get('confirmTenantId') ?? '').trim();

  try {
    const { data, empty } = await readJsonBody<{
      force?: boolean;
      deleteVolume?: boolean;
      confirmTenantId?: string;
    }>(req, 16 * 1024, true);
    if (!empty && data) {
      if (data.force) force = true;
      if (data.deleteVolume) deleteVolume = true;
      if (typeof data.confirmTenantId === 'string' && data.confirmTenantId.trim() !== '') {
        confirmTenantId = data.confirmTenantId.trim();
      }
    }
  } catch (err) {
    writeTextError(res, 400, `invalid json payload: ${(err as Error).message}`);
    return;
  }

  if (deleteVolume && confirmTenantId !== tenantId) {
    writeTextError(res, 400, 'deleting host volume requires confirmTenantId matching tenantId');
    return;
  }

  try {
    await manager.deleteTenant(tenantId, force, deleteVolume, requestAbortSignal(req, res));
    writeJson(res, 200, {
      deleted: true,
      tenantId,
      deletedVolume: deleteVolume,
    });
  } catch (err) {
    if (err instanceof StoreNotFoundError) {
      writeTextError(res, 404, 'tenant not found');
      return;
    }
    if (err instanceof ActiveTasksBlockStopError || err instanceof TenantMaintenanceBusyError) {
      writeTextError(res, 409, err.message);
      return;
    }
    writeTextError(res, 500, (err as Error).message);
  }
}

async function parseForceFlag(req: IncomingMessage): Promise<boolean> {
  const url = new URL(req.url ?? '/', 'http://localhost');
  if (url.searchParams.get('force') === '1') {
    return true;
  }
  try {
    const { data, empty } = await readJsonBody<{ force?: boolean }>(req, 8 * 1024, true);
    if (!empty && data && typeof data.force === 'boolean') {
      return data.force;
    }
  } catch {
    // ignore malformed optional body
  }
  return false;
}
