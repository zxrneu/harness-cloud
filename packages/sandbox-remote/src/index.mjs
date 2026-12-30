/**
 * @deepseek-ai/dsh-sandbox-remote — Cordis Host plugin replacing local fs/subprocess/sandbox/spillStore
 * with harness-cloud SandboxBroker RPCs (shared by Solution 1 Slim Host and Solution 2 Multi-Tenant Host).
 * @module @deepseek-ai/dsh-sandbox-remote
 */

import { SandboxBrokerClient } from './client.mjs';
import { RemoteSandboxExecutionBackend } from './backend.mjs';

export { SandboxBrokerClient, SandboxBrokerError, signBrokerHmac } from './client.mjs';
export { RemoteSandboxExecutionBackend, COLD_RECREATE_DRIFT_NOTICE } from './backend.mjs';

export const name = 'sandbox-remote';

/**
 * Mounts remote FileSystem, Subprocess, SandboxService, and SpillStore onto a Cordis Context.
 * @param {any} ctx - Cordis Context (either per-tenant Slim Host root ctx or Solution 2 TenantScopedContext)
 * @param {object} config
 */
export function apply(ctx, config = {}) {
  const baseUrl = config.brokerUrl || process.env.DSH_SANDBOX_BROKER_URL;
  const tenantId = config.tenantId || process.env.DSH_TENANT_ID;
  const bearerToken = config.brokerToken || process.env.DSH_SANDBOX_BROKER_TOKEN || '';
  const hmacSecret = config.hmacSecret || process.env.DSH_SANDBOX_BROKER_HMAC_SECRET || '';
  const hostWorkspaceRoot = config.hostWorkspaceRoot || process.env.DSH_HOST_WORKSPACE_ROOT || '';
  const virtualWorkspaceRoot = config.workspaceRoot || '/workspace';

  const client = new SandboxBrokerClient({
    baseUrl,
    bearerToken,
    hmacSecret,
    tenantId,
    fetchImpl: config.fetchImpl,
  });

  const backend = new RemoteSandboxExecutionBackend({
    client,
    tenantId,
    hostWorkspaceRoot,
    virtualWorkspaceRoot,
    defaultMaxOutputBytes: config.maxOutputBytes,
    leaseTtlSeconds: config.leaseTtlSeconds,
  });

  const provide = (key, value) => {
    if (typeof ctx?.provide === 'function') {
      ctx.provide(key, value);
    } else if (ctx && typeof ctx === 'object') {
      ctx[key] = value;
    }
  };

  provide('fs', backend.createFileSystem());
  provide('subprocess', backend.createSubprocess());
  provide('sandbox', backend.createSandboxService());
  provide('spillStore', backend.createSpillStore());
  provide('sandboxRemoteBackend', backend);

  if (typeof ctx?.effect === 'function') {
    ctx.effect(() => () => {
      void backend.dispose();
    });
  }
  return backend;
}
