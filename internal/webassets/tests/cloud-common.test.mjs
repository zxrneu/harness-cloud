import { describe, it } from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

import common from '../assets/cloud-common.js';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const commonSource = fs.readFileSync(path.join(__dirname, '../assets/cloud-common.js'), 'utf8');

describe('cloud-common module contract & UMD isolation', () => {
  it('exports all expected functions and THEME_KEY', () => {
    assert.equal(common.THEME_KEY, 'dsh-cloud-color-scheme');
    const expectedFns = [
      'normalizeTheme',
      'safeStorageGet',
      'safeStorageSet',
      'safeStorageRemove',
      'getStoredTheme',
      'setStoredTheme',
      'syncThemeButtons',
      'applyDocumentTheme',
      'bindThemeSwitcher',
      'formatBytes',
      'formatDurationSec',
      'formatTime',
      'stateLabel',
      'driverLabel',
      'computeQuotaState',
      'computeLiveTimers',
      'buildDiagnosticsSummary',
      'formatFriendlyWakeError',
      'legacyCopy',
      'copyToClipboard',
      'downloadBlob',
      'downloadTextFile',
    ];
    for (const name of expectedFns) {
      assert.equal(typeof common[name], 'function', `expected ${name} to be a function`);
    }
  });

  it('isolates exports inside private CJS module scope without touching globalThis', () => {
    const sandbox = { globalThis: {} };
    sandbox.globalThis = sandbox;
    const wrapped = `(function () {\nconst module = { exports: {} };\nconst exports = module.exports;\n${commonSource}\nreturn module.exports;\n})();`;
    const exported = vm.runInNewContext(wrapped, sandbox);
    assert.equal(exported.THEME_KEY, 'dsh-cloud-color-scheme');
    assert.equal(typeof exported.formatBytes, 'function');
    assert.equal(sandbox.DshCloudCommon, undefined);
    assert.equal(sandbox.globalThis.DshCloudCommon, undefined);
  });

  it('attaches DshCloudCommon to globalThis when module is undefined (browser script mode)', () => {
    const sandbox = { globalThis: {} };
    sandbox.globalThis = sandbox;
    vm.runInNewContext(commonSource, sandbox);
    assert.ok(sandbox.globalThis.DshCloudCommon);
    assert.equal(sandbox.globalThis.DshCloudCommon.THEME_KEY, 'dsh-cloud-color-scheme');
    assert.equal(typeof sandbox.globalThis.DshCloudCommon.driverLabel, 'function');
  });
});

describe('formatBytes', () => {
  it('handles zero, negative, non-finite, and missing values as 0 B', () => {
    for (const v of [0, -1, -1024, null, undefined, '', NaN, Infinity, -Infinity]) {
      assert.equal(common.formatBytes(v), '0 B');
    }
  });

  it('formats B through TiB with exact precision thresholds', () => {
    assert.equal(common.formatBytes(1), '1 B');
    assert.equal(common.formatBytes(512), '512 B');
    assert.equal(common.formatBytes(1023), '1023 B');
    assert.equal(common.formatBytes(1024), '1.00 KiB');
    assert.equal(common.formatBytes(1536), '1.50 KiB');
    assert.equal(common.formatBytes(10240), '10.0 KiB');
    assert.equal(common.formatBytes(102400), '100 KiB');
    assert.equal(common.formatBytes(1048576), '1.00 MiB');
    assert.equal(common.formatBytes(536870912), '512 MiB');
    assert.equal(common.formatBytes(1073741824), '1.00 GiB');
    assert.equal(common.formatBytes(1024 ** 4 * 2.5), '2.50 TiB');
    assert.equal(common.formatBytes(1024 ** 4 * 1500), '1500 TiB');
  });
});

describe('formatDurationSec', () => {
  it('guards negative, missing, NaN, and infinite inputs to 0 秒', () => {
    for (const v of [0, -5, null, undefined, 'bad', NaN, Infinity, -Infinity]) {
      assert.equal(common.formatDurationSec(v), '0 秒');
    }
  });

  it('formats seconds, minutes, hours, and days cleanly', () => {
    assert.equal(common.formatDurationSec(1), '1 秒');
    assert.equal(common.formatDurationSec(59.9), '59 秒');
    assert.equal(common.formatDurationSec(60), '1 分钟');
    assert.equal(common.formatDurationSec(61), '1 分 1 秒');
    assert.equal(common.formatDurationSec(3599), '59 分 59 秒');
    assert.equal(common.formatDurationSec(3600), '1 小时');
    assert.equal(common.formatDurationSec(3659), '1 小时');
    assert.equal(common.formatDurationSec(3660), '1 小时 1 分');
    assert.equal(common.formatDurationSec(86400), '1 天');
    assert.equal(common.formatDurationSec(90000), '1 天 1 小时');
    assert.equal(common.formatDurationSec(172800), '2 天');
  });
});

describe('formatTime', () => {
  it('returns em-dash for falsy inputs and raw string for invalid dates', () => {
    assert.equal(common.formatTime(''), '—');
    assert.equal(common.formatTime(null), '—');
    assert.equal(common.formatTime(undefined), '—');
    assert.equal(common.formatTime('not-a-date'), 'not-a-date');
  });

  it('formats valid ISO timestamps using Date#toLocaleString', () => {
    const iso = '2026-01-15T12:34:56.000Z';
    assert.equal(common.formatTime(iso), new Date(iso).toLocaleString());
  });
});

describe('stateLabel & driverLabel', () => {
  it('maps known states, unknown values, and custom empty fallbacks', () => {
    assert.equal(common.stateLabel('running'), '运行中');
    assert.equal(common.stateLabel('starting'), '启动中');
    assert.equal(common.stateLabel('stopping'), '停止中');
    assert.equal(common.stateLabel('stopped'), '已休眠');
    assert.equal(common.stateLabel('paused'), 'paused');
    assert.equal(common.stateLabel(''), '未知');
    assert.equal(common.stateLabel(null), '未知');
    assert.equal(common.stateLabel(undefined), '未知');
    assert.equal(common.stateLabel('', 'stopped'), 'stopped');
  });

  it('maps all runtime drivers including Firecracker MicroVM', () => {
    assert.equal(common.driverLabel('podman'), 'Podman 容器');
    assert.equal(common.driverLabel('cubesandbox'), 'CubeSandbox MicroVM');
    assert.equal(common.driverLabel('firecracker'), 'Firecracker MicroVM');
    assert.equal(common.driverLabel('local'), '本地进程');
    assert.equal(common.driverLabel('custom'), 'custom');
    assert.equal(common.driverLabel(''), '—');
    assert.equal(common.driverLabel(null), '—');
  });
});

describe('computeQuotaState', () => {
  it('handles unlimited or invalid quotas safely', () => {
    for (const q of [0, -10, NaN, null, undefined]) {
      const res = common.computeQuotaState(500, q);
      assert.deepEqual(res, {
        used: 500,
        quota: 0,
        hasQuota: false,
        ratio: 0,
        pct: 0,
        barPct: 0,
        level: '',
      });
    }
  });

  it('computes normal, warn, danger, over-quota, and custom thresholds', () => {
    const ok = common.computeQuotaState(79, 100);
    assert.equal(ok.hasQuota, true);
    assert.equal(ok.ratio, 0.79);
    assert.equal(ok.pct, 79);
    assert.equal(ok.barPct, 79);
    assert.equal(ok.level, '');

    const warn = common.computeQuotaState(80, 100);
    assert.equal(warn.pct, 80);
    assert.equal(warn.barPct, 80);
    assert.equal(warn.level, 'warn');

    const danger = common.computeQuotaState(100, 100);
    assert.equal(danger.pct, 100);
    assert.equal(danger.barPct, 100);
    assert.equal(danger.level, 'danger');

    const over = common.computeQuotaState(125, 100);
    assert.equal(over.ratio, 1.25);
    assert.equal(over.pct, 125);
    assert.equal(over.barPct, 100);
    assert.equal(over.level, 'danger');

    assert.equal(common.computeQuotaState(84, 100, 0.85).level, '');
    assert.equal(common.computeQuotaState(85, 100, 0.85).level, 'warn');

    const negUsed = common.computeQuotaState(-20, 100);
    assert.equal(negUsed.used, 0);
    assert.equal(negUsed.ratio, 0);
  });
});

describe('computeLiveTimers', () => {
  const baseNow = Date.parse('2026-06-01T12:00:00.000Z');

  it('returns null when status is missing', () => {
    assert.equal(common.computeLiveTimers(null, baseNow), null);
    assert.equal(common.computeLiveTimers(undefined, baseNow), null);
  });

  it('handles non-running states cleanly', () => {
    assert.deepEqual(common.computeLiveTimers({ state: 'stopped' }, baseNow), {
      uptimeText: '未运行',
      idleText: '已休眠',
    });
    assert.deepEqual(common.computeLiveTimers({ state: 'starting' }, baseNow), {
      uptimeText: '未运行',
      idleText: '启动中',
    });
    assert.deepEqual(common.computeLiveTimers({ state: '' }, baseNow, { emptyStateFallback: 'stopped' }), {
      uptimeText: '未运行',
      idleText: 'stopped',
    });
  });

  it('computes running uptime and idle countdown with minAwakeUntil', () => {
    const active = common.computeLiveTimers({ state: 'running', activeTasks: true }, baseNow);
    assert.deepEqual(active, {
      uptimeText: '运行中',
      idleText: '存在活跃任务（暂缓休眠）',
    });

    const invalidStarted = common.computeLiveTimers({
      state: 'running',
      startedAt: 'invalid',
      idleTimeoutSeconds: 0,
    }, baseNow);
    assert.deepEqual(invalidStarted, {
      uptimeText: '运行中',
      idleText: '按策略回收',
    });

    const counting = common.computeLiveTimers({
      state: 'running',
      startedAt: '2026-06-01T11:55:00.000Z',
      lastTrafficAt: '2026-06-01T11:58:00.000Z',
      idleTimeoutSeconds: 300,
    }, baseNow);
    assert.deepEqual(counting, {
      uptimeText: '5 分钟',
      idleText: '约 3 分钟 后休眠',
    });

    const minAwakeLater = common.computeLiveTimers({
      state: 'running',
      startedAt: '2026-06-01T11:55:00.000Z',
      lastTrafficAt: '2026-06-01T11:58:00.000Z',
      idleTimeoutSeconds: 300,
      minAwakeUntil: '2026-06-01T12:10:00.000Z',
    }, baseNow);
    assert.equal(minAwakeLater.idleText, '约 10 分钟 后休眠');

    const minAwakeEarlier = common.computeLiveTimers({
      state: 'running',
      startedAt: '2026-06-01T11:55:00.000Z',
      lastTrafficAt: '2026-06-01T11:58:00.000Z',
      idleTimeoutSeconds: 300,
      minAwakeUntil: '2026-06-01T12:01:00.000Z',
    }, baseNow);
    assert.equal(minAwakeEarlier.idleText, '约 3 分钟 后休眠');

    const imminent = common.computeLiveTimers({
      state: 'running',
      startedAt: '2026-06-01T11:00:00.000Z',
      lastTrafficAt: '2026-06-01T11:50:00.000Z',
      idleTimeoutSeconds: 300,
    }, baseNow);
    assert.equal(imminent.uptimeText, '1 小时');
    assert.equal(imminent.idleText, '即将进入休眠');
  });
});

describe('buildDiagnosticsSummary', () => {
  it('emits pageUrl line when provided (workspace-shell format)', () => {
    const out = common.buildDiagnosticsSummary({
      tenant: 'alice',
      pageUrl: 'https://cloud.example.com/u/alice/',
      status: {
        nodeId: 'node-1',
        driver: 'firecracker',
        state: 'running',
        activeTasks: true,
        activity: { runningAgents: 1 },
        llmTokensUsed: 1200,
        llmTokenQuota: 10000,
        lastError: 'timeout',
      },
      disk: { usedBytes: 2048, quotaBytes: 1048576, fileCount: 7 },
      userAgent: 'TestBrowser/1.0',
      nowIso: '2026-06-01T12:00:00.000Z',
    });
    const lines = out.split('\n');
    assert.equal(lines[0], '=== Harness Cloud 用户诊断摘要 ===');
    assert.equal(lines[1], '时间: 2026-06-01T12:00:00.000Z');
    assert.equal(lines[2], '租户: alice');
    assert.equal(lines[3], '页面: https://cloud.example.com/u/alice/');
    assert.equal(lines[4], '节点 / 驱动: node-1 / firecracker');
    assert.equal(lines[5], '实例状态: running');
    assert.equal(lines[6], '活跃任务: {"runningAgents":1}');
    assert.equal(lines[7], 'Token 用量: 1200 / 10000');
    assert.equal(lines[8], '磁盘用量: 2.00 KiB / 1.00 MiB (7 文件)');
    assert.equal(lines[9], '最近错误: timeout');
    assert.equal(lines[10], '浏览器: TestBrowser/1.0');
  });

  it('omits pageUrl line when absent (account page format) and handles empty status/disk', () => {
    const out = common.buildDiagnosticsSummary({
      tenant: 'bob',
      status: { activeTasks: true },
      disk: null,
      userAgent: 'UA/2',
      nowIso: '2026-06-01T12:00:00.000Z',
    });
    assert.ok(!out.includes('页面:'));
    assert.ok(out.includes('节点 / 驱动: — / —'));
    assert.ok(out.includes('活跃任务: true'));
    assert.ok(out.includes('Token 用量: 0 / 0'));
    assert.ok(out.includes('磁盘用量: 未统计'));
    assert.ok(out.includes('最近错误: 无'));
  });
});

describe('formatFriendlyWakeError', () => {
  it('formats default waking errors cleanly', () => {
    assert.equal(common.formatFriendlyWakeError(''), '工作区启动超时或发生未知错误，请点击重试。');
    assert.equal(common.formatFriendlyWakeError('   '), '工作区启动超时或发生未知错误，请点击重试。');
    assert.equal(common.formatFriendlyWakeError(null), '工作区启动超时或发生未知错误，请点击重试。');
    assert.equal(
      common.formatFriendlyWakeError('reached maximum running instances limit'),
      '当前节点并发运行的工作区数量已达管理员设置的上限，请等待片刻后点击「重试唤醒」，或联系管理员扩容。'
    );
    assert.equal(common.formatFriendlyWakeError('container start failed'), '启动失败：container start failed');
  });

  it('supports custom options for workspace-shell copy', () => {
    const shellOpts = {
      emptyMessage: '唤醒失败，请稍后重试',
      capacityMessage: '当前节点并发工作区已达上限，请稍后再试或联系管理员。',
      prefix: '',
    };
    assert.equal(common.formatFriendlyWakeError('', shellOpts), '唤醒失败，请稍后重试');
    assert.equal(
      common.formatFriendlyWakeError('maximum running instances reached', shellOpts),
      '当前节点并发工作区已达上限，请稍后再试或联系管理员。'
    );
    assert.equal(common.formatFriendlyWakeError('boot error', shellOpts), 'boot error');
  });
});

describe('theme normalization & localStorage helpers', () => {
  it('normalizes valid and invalid theme preferences', () => {
    assert.equal(common.normalizeTheme('light'), 'light');
    assert.equal(common.normalizeTheme('dark'), 'dark');
    assert.equal(common.normalizeTheme('system'), 'system');
    assert.equal(common.normalizeTheme('other'), 'system');
    assert.equal(common.normalizeTheme(null), 'system');
  });

  it('persists light/dark and removes key on system with mocked localStorage', () => {
    const store = new Map();
    const orig = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: {
        getItem: (k) => (store.has(k) ? store.get(k) : null),
        setItem: (k, v) => { store.set(k, String(v)); },
        removeItem: (k) => { store.delete(k); },
      },
    });
    try {
      assert.equal(common.getStoredTheme(), 'system');
      assert.equal(common.setStoredTheme('dark'), 'dark');
      assert.equal(store.get('dsh-cloud-color-scheme'), 'dark');
      assert.equal(common.getStoredTheme(), 'dark');

      assert.equal(common.setStoredTheme('light'), 'light');
      assert.equal(store.get('dsh-cloud-color-scheme'), 'light');
      assert.equal(common.getStoredTheme(), 'light');

      assert.equal(common.setStoredTheme('system'), 'system');
      assert.equal(store.has('dsh-cloud-color-scheme'), false);
      assert.equal(common.getStoredTheme(), 'system');
    } finally {
      if (orig) Object.defineProperty(globalThis, 'localStorage', orig);
      else delete globalThis.localStorage;
    }
  });

  it('handles throwing localStorage gracefully', () => {
    const orig = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: {
        getItem: () => { throw new Error('denied'); },
        setItem: () => { throw new Error('quota'); },
        removeItem: () => { throw new Error('denied'); },
      },
    });
    try {
      assert.equal(common.safeStorageGet('k'), null);
      assert.doesNotThrow(() => common.safeStorageSet('k', 'v'));
      assert.doesNotThrow(() => common.safeStorageRemove('k'));
      assert.equal(common.getStoredTheme(), 'system');
      assert.equal(common.setStoredTheme('dark'), 'dark');
    } finally {
      if (orig) Object.defineProperty(globalThis, 'localStorage', orig);
      else delete globalThis.localStorage;
    }
  });
});

describe('parseApiErrorText & parseApiError', () => {
  it('parses structured JSON API errors and preserves extra fields', async () => {
    const parsed = common.parseApiErrorText(
      '{"code":"DISK_QUOTA_EXCEEDED","error":"disk quota exceeded","disabled":true}',
      'fallback'
    );
    assert.equal(parsed.code, 'DISK_QUOTA_EXCEEDED');
    assert.equal(parsed.error, 'disk quota exceeded');
    assert.equal(parsed.disabled, true);

    const fromRes = await common.parseApiError({
      text: async () => '{"code":"MAINTENANCE_IN_PROGRESS","error":"busy"}',
    }, 'fallback');
    assert.equal(fromRes.code, 'MAINTENANCE_IN_PROGRESS');
    assert.equal(fromRes.error, 'busy');
  });

  it('falls back cleanly for plain text and empty bodies', () => {
    assert.deepEqual(common.parseApiErrorText('plain error', 'fallback'), {
      code: '',
      error: 'plain error',
      raw: 'plain error',
    });
    assert.deepEqual(common.parseApiErrorText('', 'fallback'), {
      code: '',
      error: 'fallback',
      raw: '',
    });
  });

  it('returns true from copyToClipboard when navigator.clipboard.writeText resolves', async () => {
    const origNav = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
    Object.defineProperty(globalThis, 'navigator', {
      configurable: true,
      value: {
        clipboard: {
          writeText: async () => undefined,
        },
      },
    });
    try {
      const ok = await common.copyToClipboard('hello');
      assert.equal(ok, true);
    } finally {
      if (origNav) Object.defineProperty(globalThis, 'navigator', origNav);
      else delete globalThis.navigator;
    }
  });
});

