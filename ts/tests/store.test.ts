import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import {
  STATE_RUNNING,
  STATE_STOPPED,
  Store,
  StoreNotFoundError,
  TenantAlreadyExistsError,
  formatSqliteTime,
} from '../src/store/sqlite.js';

const tmpDirs: string[] = [];
function openTempStore(): { store: Store; dbPath: string } {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-store-'));
  tmpDirs.push(dir);
  const dbPath = path.join(dir, 'dsh-cloud.sqlite');
  return { store: Store.open(dbPath), dbPath };
}

afterEach(() => {
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('SQLite Store', () => {
  it('formats timestamps with fixed 9-digit UTC nanoseconds for lexical ordering', () => {
    const wholeSec = new Date('2026-12-22T10:00:00.000Z');
    const subSec = new Date('2026-12-22T10:00:00.001Z');
    const a = formatSqliteTime(wholeSec);
    const b = formatSqliteTime(subSec);
    expect(a).toBe('2026-12-22T10:00:00.000000000Z');
    expect(b).toBe('2026-12-22T10:00:00.001000000Z');
    expect(a < b).toBe(true);
  });

  it('manages tenants, instances, schedules, quotas, and token accounting', () => {
    const { store, dbPath } = openTempStore();
    try {
      expect(fs.statSync(dbPath).mode & 0o777).toBe(0o600);

      const alice = store.createTenant({
        tenantId: 'alice',
        nodeId: 'node-1',
        driver: 'local',
        volumePath: '/tmp/alice',
        diskQuotaBytes: 1024,
        llmTokenQuota: 5000,
      });
      expect(alice.tenantId).toBe('alice');
      expect(alice.llmTokensUsed).toBe(0);

      expect(() =>
        store.createTenant({
          tenantId: 'alice',
          nodeId: 'node-1',
          driver: 'local',
          volumePath: '/tmp/alice',
          diskQuotaBytes: 1024,
          llmTokenQuota: 5000,
        }),
      ).toThrow(TenantAlreadyExistsError);

      store.addLlmTokens('alice', 1200);
      store.addLlmTokens('alice', 300);
      expect(store.getTenant('alice').llmTokensUsed).toBe(1500);

      const updated = store.updateTenantQuotas('alice', 9000, 2048, true);
      expect(updated.llmTokenQuota).toBe(9000);
      expect(updated.diskQuotaBytes).toBe(2048);
      expect(updated.llmTokensUsed).toBe(0);

      const dueAt = new Date(Date.now() + 5_000);
      store.updateInstance({
        tenantId: 'alice',
        state: STATE_STOPPED,
        lastTrafficAt: new Date(),
        nextScheduledAt: dueAt,
      });
      expect(store.listDueScheduledTenants(new Date(dueAt.getTime() - 1_000))).toEqual([]);
      expect(store.listDueScheduledTenants(new Date(dueAt.getTime() + 1_000))).toEqual(['alice']);

      // Running state + ResetTransientStates
      store.updateInstanceState('alice', STATE_RUNNING, 'rt-1', 'http://127.0.0.1:4000', new Date());
      expect(store.getInstance('alice').state).toBe(STATE_RUNNING);
      store.resetTransientStates();
      const afterReset = store.getInstance('alice');
      expect(afterReset.state).toBe(STATE_STOPPED);
      expect(afterReset.runtimeId).toBe('');

      // Cascade delete
      store.deleteTenant('alice');
      expect(() => store.getTenant('alice')).toThrow(StoreNotFoundError);
      expect(() => store.getInstance('alice')).toThrow(StoreNotFoundError);
    } finally {
      store.close();
    }
  });

  it('upserts LLM providers preserving stored apiKey and enforcing single default', () => {
    const { store } = openTempStore();
    try {
      const p1 = store.upsertLlmProvider({
        providerId: 'deepseek',
        displayName: 'DeepSeek',
        protocol: 'openai-completions',
        baseUrl: 'https://api.deepseek.com/v1',
        apiKey: 'sk-secret-123456',
        models: [{ id: 'deepseek-chat', input: ['text'] }],
        enabled: true,
        isDefault: true,
        defaultModelId: 'deepseek-chat',
      });
      expect(p1.apiKey).toBe('sk-secret-123456');
      expect(p1.isDefault).toBe(true);

      // Update with empty apiKey keeps existing secret
      const p1Updated = store.upsertLlmProvider({
        providerId: 'deepseek',
        displayName: 'DeepSeek Official',
        protocol: 'openai-completions',
        baseUrl: 'https://api.deepseek.com/v1',
        apiKey: '',
        models: [{ id: 'deepseek-chat', input: ['text'] }],
        enabled: true,
        isDefault: true,
        defaultModelId: 'deepseek-chat',
      });
      expect(p1Updated.apiKey).toBe('sk-secret-123456');

      // Second default clears first default
      store.upsertLlmProvider({
        providerId: 'anthropic',
        displayName: 'Anthropic',
        protocol: 'anthropic-messages',
        baseUrl: 'https://api.anthropic.com',
        apiKey: 'sk-ant-999999',
        models: [{ id: 'claude-sonnet', input: ['text', 'image'] }],
        enabled: true,
        isDefault: true,
      });

      const list = store.listLlmProviders();
      expect(list.map((p) => p.providerId)).toEqual(['anthropic', 'deepseek']);
      expect(list[0].isDefault).toBe(true);
      expect(list[1].isDefault).toBe(false);

      store.deleteLlmProvider('anthropic');
      expect(() => store.deleteLlmProvider('anthropic')).toThrow(StoreNotFoundError);
    } finally {
      store.close();
    }
  });
});
