import { GIB, MIB } from './format.js';
import type { AdminInstanceView, AgentType, ByteUnit, InstanceFilter, InstanceState } from './types';

export const POLL_INTERVAL_MS = 5000;
export const TENANT_ID_RE = /^[a-z0-9][a-z0-9_-]{0,62}$/;

export function normalizeAgentType(agent?: string): AgentType {
  if (agent === 'pi') return 'pi';
  if (agent === 'superagent') return 'superagent';
  return 'dsh';
}

export function instanceKey(tenantId: string, agent?: string): string {
  return `${tenantId}:${normalizeAgentType(agent)}`;
}

export function agentBadgeLabel(agent?: string): string {
  const norm = normalizeAgentType(agent);
  if (norm === 'pi') return 'Pi';
  if (norm === 'superagent') return 'SuperAgent';
  return 'DSH';
}

export interface QuotaBarState {
  pct: number;
  level: '' | 'warn' | 'danger';
  fillClass: string;
}

export interface CreateTenantFormInput {
  tenantId: string;
  agentType?: AgentType;
  tokenQuotaRaw: string;
  diskNumRaw: string;
  diskUnit: ByteUnit;
  startNow: boolean;
}

export interface CreateTenantPayload {
  tenantId: string;
  agentType?: AgentType;
  llmTokenQuota?: number;
  diskQuotaBytes?: number;
  startNow: boolean;
}

export type CreateTenantValidationResult =
  | { ok: true; payload: CreateTenantPayload }
  | { ok: false; field: 'tenantId' | 'tokenQuota' | 'diskQuota'; error: string };

export type QuotaUpdateValidationResult =
  | { ok: true; llmTokenQuota: number; diskQuotaBytes: number }
  | { ok: false; error: string };

export function stateLabel(st: InstanceState): string {
  switch (st) {
    case 'running':
      return '运行中';
    case 'starting':
      return '启动中';
    case 'stopping':
      return '停止中';
    default:
      return '已停止';
  }
}

export function stateBadgeClass(st: InstanceState): string {
  switch (st) {
    case 'running':
      return 'state-badge state-running';
    case 'starting':
      return 'state-badge state-starting';
    case 'stopping':
      return 'state-badge state-stopping';
    default:
      return 'state-badge state-stopped';
  }
}

export function matchesInstanceFilter(
  inst: AdminInstanceView,
  filter: InstanceFilter,
  query: string,
): boolean {
  if (filter === 'running' && inst.state !== 'running') return false;
  if (filter === 'stopped' && inst.state !== 'stopped') return false;
  if (filter === 'transitioning' && inst.state !== 'starting' && inst.state !== 'stopping') return false;
  const q = query.trim().toLowerCase();
  if (!q) return true;
  const agent = normalizeAgentType(inst.agentType);
  return (
    inst.tenantId.toLowerCase().includes(q) ||
    agent.includes(q) ||
    (inst.runtimeId ?? '').toLowerCase().includes(q) ||
    inst.nodeId.toLowerCase().includes(q) ||
    inst.driver.toLowerCase().includes(q)
  );
}

export function computeQuotaBar(used: number, quota: number, warnThreshold = 80): QuotaBarState | null {
  if (!Number.isFinite(quota) || quota <= 0) return null;
  const safeUsed = Number.isFinite(used) && used > 0 ? used : 0;
  const pct = Math.min(100, Math.round((safeUsed / quota) * 100));
  const level = pct >= 100 ? 'danger' : pct >= warnThreshold ? 'warn' : '';
  const fillClass = level ? `quota-bar-fill is-${level}` : 'quota-bar-fill';
  return { pct, level, fillClass };
}

export function validateCreateTenantInput(input: CreateTenantFormInput): CreateTenantValidationResult {
  const tenantId = input.tenantId.trim();
  if (!TENANT_ID_RE.test(tenantId)) {
    return {
      ok: false,
      field: 'tenantId',
      error: '租户 ID 必须以小写字母或数字开头，仅包含小写字母、数字、- 和 _（最多 63 字符）',
    };
  }

  const payload: CreateTenantPayload = {
    tenantId,
    startNow: input.startNow,
  };
  if (input.agentType) {
    payload.agentType = normalizeAgentType(input.agentType);
  }

  if (input.tokenQuotaRaw.trim() !== '') {
    const v = Number(input.tokenQuotaRaw);
    if (!Number.isFinite(v) || v < 0 || !Number.isInteger(v)) {
      return { ok: false, field: 'tokenQuota', error: 'LLM Token 配额必须为非负整数' };
    }
    payload.llmTokenQuota = v;
  }

  if (input.diskNumRaw.trim() !== '') {
    const v = Number(input.diskNumRaw);
    if (!Number.isFinite(v) || v < 0) {
      return { ok: false, field: 'diskQuota', error: '磁盘配额必须为非负数值' };
    }
    const mult = input.diskUnit === 'GiB' ? GIB : MIB;
    payload.diskQuotaBytes = Math.round(v * mult);
  }

  return { ok: true, payload };
}

export function validateQuotaUpdateInput(
  tokenRaw: string,
  diskNumRaw: string,
  diskUnit: ByteUnit,
): QuotaUpdateValidationResult {
  const tokenVal = Number(tokenRaw);
  const diskNum = Number(diskNumRaw);
  if (!Number.isFinite(tokenVal) || tokenVal < 0 || !Number.isInteger(tokenVal)) {
    return { ok: false, error: 'LLM Token 配额必须为非负整数' };
  }
  if (!Number.isFinite(diskNum) || diskNum < 0) {
    return { ok: false, error: '磁盘配额必须为非负数值' };
  }
  const mult = diskUnit === 'GiB' ? GIB : MIB;
  return {
    ok: true,
    llmTokenQuota: tokenVal,
    diskQuotaBytes: Math.round(diskNum * mult),
  };
}
