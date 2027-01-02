// Shared pure & browser helper utilities for dsh-cloud web surfaces
// (gateway workspace shell and portal account workbench).
//
// Dual-mode UMD/CJS factory:
// - When evaluated with a CommonJS `module.exports` (Node `node --test`, or the
//   private sandbox inside /cloud-assets/workspace-shell.js), exports onto
//   `module.exports` without touching `globalThis` / `window`.
// - When loaded via classic `<script src="/account/assets/cloud-common.js">`,
//   publishes `globalThis.DshCloudCommon`.
(function (factory) {
  const api = factory();
  if (typeof module === 'object' && module !== null && typeof module.exports === 'object') {
    module.exports = api;
  } else if (typeof globalThis !== 'undefined') {
    globalThis.DshCloudCommon = api;
  }
})(function () {
  'use strict';

  const THEME_KEY = 'dsh-cloud-color-scheme';

  function normalizeTheme(val) {
    return val === 'light' || val === 'dark' ? val : 'system';
  }

  function safeStorageGet(key) {
    try {
      if (typeof localStorage === 'undefined') return null;
      return localStorage.getItem(key);
    } catch (_) {
      return null;
    }
  }

  function safeStorageSet(key, val) {
    try {
      if (typeof localStorage === 'undefined') return;
      localStorage.setItem(key, val);
    } catch (_) {}
  }

  function safeStorageRemove(key) {
    try {
      if (typeof localStorage === 'undefined') return;
      localStorage.removeItem(key);
    } catch (_) {}
  }

  function getStoredTheme(key) {
    const storageKey = key || THEME_KEY;
    return normalizeTheme(safeStorageGet(storageKey));
  }

  // Value-first signature: setStoredTheme('dark') or setStoredTheme('system', customKey).
  // Removes the storage key on 'system' so inline anti-FOUC scripts stay in sync.
  function setStoredTheme(val, key) {
    const storageKey = key || THEME_KEY;
    const normalized = normalizeTheme(val);
    if (normalized === 'light' || normalized === 'dark') {
      safeStorageSet(storageKey, normalized);
    } else {
      safeStorageRemove(storageKey);
    }
    return normalized;
  }

  function syncThemeButtons(root, pref) {
    if (!root || typeof root.querySelectorAll !== 'function') return;
    const val = normalizeTheme(pref);
    root.querySelectorAll('.theme-btn').forEach(function (btn) {
      btn.setAttribute('aria-pressed', String(btn.dataset.theme === val));
    });
  }

  function applyDocumentTheme(pref, root) {
    const val = normalizeTheme(pref);
    const doc = root && root.nodeType === 9 ? root : (typeof document !== 'undefined' ? document : null);
    if (doc && typeof doc.querySelector === 'function') {
      const meta = doc.querySelector('meta[name="color-scheme"]');
      if (meta) meta.content = val === 'system' ? 'light dark' : val;
    }
    syncThemeButtons(root || doc, val);
    return val;
  }

  // Binds `.theme-btn` click handlers and cross-tab `storage` sync.
  // Returns a cleanup function that removes all attached event listeners.
  function bindThemeSwitcher(options) {
    const opts = options || {};
    const storageKey = opts.key || THEME_KEY;
    const root = opts.root || (typeof document !== 'undefined' ? document : null);
    const onApply = typeof opts.onApply === 'function'
      ? opts.onApply
      : function (val) { applyDocumentTheme(val, root); };

    onApply(getStoredTheme(storageKey));

    const cleanups = [];
    if (root && typeof root.querySelectorAll === 'function') {
      root.querySelectorAll('.theme-btn').forEach(function (btn) {
        const onClick = function () {
          const next = normalizeTheme(btn.dataset.theme);
          setStoredTheme(next, storageKey);
          onApply(next);
        };
        btn.addEventListener('click', onClick);
        cleanups.push(function () {
          btn.removeEventListener('click', onClick);
        });
      });
    }

    if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
      const onStorage = function (ev) {
        if (ev && ev.key === storageKey) {
          onApply(getStoredTheme(storageKey));
        }
      };
      window.addEventListener('storage', onStorage);
      cleanups.push(function () {
        window.removeEventListener('storage', onStorage);
      });
    }

    return function cleanup() {
      cleanups.forEach(function (fn) { fn(); });
    };
  }

  function formatBytes(bytes) {
    const n = Number(bytes || 0);
    if (!Number.isFinite(n) || n <= 0) return '0 B';
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    let idx = 0;
    let val = n;
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024;
      idx++;
    }
    return (idx === 0 ? Math.round(val) : val.toFixed(val >= 100 ? 0 : val >= 10 ? 1 : 2)) + ' ' + units[idx];
  }

  function formatDurationSec(totalSec) {
    const raw = Number(totalSec || 0);
    const s = Number.isFinite(raw) ? Math.max(0, Math.floor(raw)) : 0;
    if (s < 60) return s + ' 秒';
    const mins = Math.floor(s / 60);
    const remSec = s % 60;
    if (mins < 60) return remSec > 0 ? mins + ' 分 ' + remSec + ' 秒' : mins + ' 分钟';
    const hrs = Math.floor(mins / 60);
    const remMin = mins % 60;
    if (hrs < 24) return remMin > 0 ? hrs + ' 小时 ' + remMin + ' 分' : hrs + ' 小时';
    const days = Math.floor(hrs / 24);
    const remHr = hrs % 24;
    return remHr > 0 ? days + ' 天 ' + remHr + ' 小时' : days + ' 天';
  }

  function formatTime(iso) {
    if (!iso) return '—';
    try {
      const d = new Date(iso);
      if (Number.isNaN(d.getTime())) return String(iso);
      return d.toLocaleString();
    } catch (_) {
      return String(iso);
    }
  }

  function stateLabel(state, emptyFallback) {
    switch (state) {
      case 'running': return '运行中';
      case 'starting': return '启动中';
      case 'stopping': return '停止中';
      case 'stopped': return '已休眠';
      default: return state || (emptyFallback !== undefined ? emptyFallback : '未知');
    }
  }

  function driverLabel(driver) {
    switch (driver) {
      case 'podman': return 'Podman 容器';
      case 'cubesandbox': return 'CubeSandbox MicroVM';
      case 'firecracker': return 'Firecracker MicroVM';
      case 'local': return '本地进程';
      default: return driver || '—';
    }
  }

  // Computes normalized quota ratios and semantic alert level ('', 'warn', 'danger').
  // `pct` is unclamped (rounded integer for display text, e.g. 125);
  // `barPct` is clamped to [0, 100] for CSS progress bar widths.
  function computeQuotaState(used, quota, warnThreshold) {
    const rawUsed = Number(used || 0);
    const rawQuota = Number(quota || 0);
    const safeUsed = Number.isFinite(rawUsed) && rawUsed > 0 ? rawUsed : 0;
    const safeQuota = Number.isFinite(rawQuota) && rawQuota > 0 ? rawQuota : 0;
    const warn = typeof warnThreshold === 'number' && Number.isFinite(warnThreshold) && warnThreshold > 0
      ? warnThreshold
      : 0.8;
    const hasQuota = safeQuota > 0;
    const ratio = hasQuota ? safeUsed / safeQuota : 0;
    const pct = Math.round(ratio * 100);
    const barPct = hasQuota ? Math.min(100, ratio * 100) : 0;
    const level = ratio >= 1 ? 'danger' : ratio >= warn ? 'warn' : '';
    return {
      used: safeUsed,
      quota: safeQuota,
      hasQuota: hasQuota,
      ratio: ratio,
      pct: pct,
      barPct: barPct,
      level: level,
    };
  }

  // Computes human-readable uptime and idle-sleep countdown labels for a tenant status snapshot.
  function computeLiveTimers(status, nowMs, options) {
    if (!status) return null;
    const opts = options || {};
    const now = typeof nowMs === 'number' && Number.isFinite(nowMs) ? nowMs : Date.now();
    if (status.state !== 'running') {
      return {
        uptimeText: '未运行',
        idleText: status.state === 'stopped' ? '已休眠' : stateLabel(status.state, opts.emptyStateFallback),
      };
    }

    let uptimeText = '运行中';
    if (status.startedAt) {
      const startedMs = new Date(status.startedAt).getTime();
      if (!Number.isNaN(startedMs)) {
        uptimeText = formatDurationSec((now - startedMs) / 1000);
      }
    }

    let idleText;
    if (status.keepAlive) {
      idleText = '常驻模式（免空闲休眠）';
    } else if (status.activeTasks) {
      idleText = '存在活跃任务（暂缓休眠）';
    } else {
      const timeoutSec = Number(status.idleTimeoutSeconds || 0);
      const lastMs = status.lastTrafficAt ? new Date(status.lastTrafficAt).getTime() : NaN;
      if (Number.isFinite(timeoutSec) && timeoutSec > 0 && !Number.isNaN(lastMs)) {
        let targetMs = lastMs + timeoutSec * 1000;
        if (status.minAwakeUntil) {
          const minMs = new Date(status.minAwakeUntil).getTime();
          if (!Number.isNaN(minMs) && minMs > targetMs) targetMs = minMs;
        }
        const remSec = Math.ceil((targetMs - now) / 1000);
        idleText = remSec > 0 ? '约 ' + formatDurationSec(remSec) + ' 后休眠' : '即将进入休眠';
      } else {
        idleText = '按策略回收';
      }
    }

    return { uptimeText: uptimeText, idleText: idleText };
  }

  // Builds the standardized plain-text user diagnostic report.
  // Emits the '页面: ...' line only when `pageUrl` is truthy.
  function buildDiagnosticsSummary(opts) {
    const cfg = opts || {};
    const s = cfg.status || {};
    const d = cfg.disk || null;
    const ua = cfg.userAgent !== undefined
      ? cfg.userAgent
      : (typeof navigator !== 'undefined' ? navigator.userAgent : '');
    const nowIso = cfg.nowIso || new Date().toISOString();
    const lines = [
      '=== Harness Cloud 用户诊断摘要 ===',
      '时间: ' + nowIso,
      '租户: ' + (cfg.tenant || ''),
    ];
    if (cfg.pageUrl) {
      lines.push('页面: ' + cfg.pageUrl);
    }
    lines.push(
      '节点 / 驱动: ' + (s.nodeId || '—') + ' / ' + (s.driver || '—'),
      '实例状态: ' + (s.state || '—'),
      '活跃任务: ' + (s.activeTasks ? JSON.stringify(s.activity || true) : '无'),
      'Token 用量: ' + (s.llmTokensUsed || 0) + ' / ' + (s.llmTokenQuota || 0),
      '磁盘用量: ' + (d ? formatBytes(d.usedBytes) + ' / ' + formatBytes(d.quotaBytes) + ' (' + (d.fileCount || 0) + ' 文件)' : '未统计'),
      '最近错误: ' + (s.lastError || '无'),
      '浏览器: ' + ua
    );
    return lines.join('\n');
  }

  // Maps raw wake/start error messages into user-friendly Chinese copy.
  function formatFriendlyWakeError(raw, options) {
    const opts = options || {};
    const text = raw == null ? '' : String(raw).trim();
    if (!text) {
      return opts.emptyMessage || '工作区启动超时或发生未知错误，请点击重试。';
    }
    if (text.indexOf('maximum running instances') !== -1) {
      return opts.capacityMessage || '当前节点并发运行的工作区数量已达管理员设置的上限，请等待片刻后点击「重试唤醒」，或联系管理员扩容。';
    }
    const prefix = opts.prefix !== undefined ? opts.prefix : '启动失败：';
    return prefix ? prefix + text : text;
  }

  function legacyCopy(text) {
    if (typeof document === 'undefined' || !document.body) return false;
    const ta = document.createElement('textarea');
    ta.value = String(text);
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.top = '-9999px';
    document.body.appendChild(ta);
    ta.select();
    let ok = false;
    try {
      ok = Boolean(document.execCommand('copy'));
    } catch (_) {
      ok = false;
    }
    ta.remove();
    return ok;
  }

  function parseApiErrorText(rawText, fallback) {
    const text = rawText == null ? '' : String(rawText).trim();
    const defMsg = fallback || '';
    if (!text) {
      return { code: '', error: defMsg, raw: '' };
    }
    if (text.charAt(0) === '{') {
      try {
        const parsed = JSON.parse(text);
        if (parsed && typeof parsed === 'object') {
          const code = typeof parsed.code === 'string' ? parsed.code.trim() : '';
          const msg = typeof parsed.error === 'string' && parsed.error.trim()
            ? parsed.error.trim()
            : (typeof parsed.message === 'string' && parsed.message.trim() ? parsed.message.trim() : '');
          return Object.assign({}, parsed, {
            code: code,
            error: msg || defMsg || text,
            raw: text,
          });
        }
      } catch (_) {}
    }
    return { code: '', error: text || defMsg, raw: text };
  }

  function parseApiError(res, fallback) {
    if (!res || typeof res.text !== 'function') {
      return Promise.resolve({ code: '', error: fallback || '', raw: '' });
    }
    return res.text().then(function (txt) {
      return parseApiErrorText(txt, fallback);
    }, function () {
      return { code: '', error: fallback || '', raw: '' };
    });
  }

  function copyToClipboard(text) {
    const str = String(text);
    if (typeof navigator !== 'undefined' && navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      return navigator.clipboard.writeText(str).then(function () {
        return true;
      }, function () {
        return legacyCopy(str);
      });
    }
    return Promise.resolve(legacyCopy(str));
  }

  function downloadBlob(filename, blob, revokeDelayMs) {
    if (typeof document === 'undefined' || typeof URL === 'undefined' || typeof URL.createObjectURL !== 'function') {
      return;
    }
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = filename;
    a.click();
    setTimeout(function () {
      URL.revokeObjectURL(url);
    }, revokeDelayMs || 1000);
  }

  function downloadTextFile(filename, text, mimeType) {
    if (typeof Blob === 'undefined') return;
    const blob = new Blob([String(text)], { type: mimeType || 'text/plain;charset=utf-8' });
    downloadBlob(filename, blob, 1000);
  }

  function clearPiRoamBrowserAuth() {
    try {
      if (typeof localStorage !== 'undefined') {
        localStorage.removeItem('pi.sign-in');
        localStorage.removeItem('dsh_cloud_roam_active_target');
        const prefix = 'dsh_cloud_roam_token:';
        const toRemove = [];
        for (let i = 0; i < localStorage.length; i++) {
          const k = localStorage.key(i);
          if (k && k.indexOf(prefix) === 0) toRemove.push(k);
        }
        for (let i = 0; i < toRemove.length; i++) {
          localStorage.removeItem(toRemove[i]);
        }
      }
    } catch (_) {}
    try {
      if (typeof sessionStorage !== 'undefined') {
        sessionStorage.removeItem('pi-roam.page-sign-in');
        sessionStorage.removeItem('dsh_cloud_roam_auto_sso_ts');
        sessionStorage.removeItem('dsh_cloud_roam_restore_ts');
        sessionStorage.removeItem('dsh_cloud_roam_pending_hash');
      }
    } catch (_) {}
  }

  return {
    THEME_KEY: THEME_KEY,
    normalizeTheme: normalizeTheme,
    safeStorageGet: safeStorageGet,
    safeStorageSet: safeStorageSet,
    safeStorageRemove: safeStorageRemove,
    getStoredTheme: getStoredTheme,
    setStoredTheme: setStoredTheme,
    syncThemeButtons: syncThemeButtons,
    applyDocumentTheme: applyDocumentTheme,
    bindThemeSwitcher: bindThemeSwitcher,
    formatBytes: formatBytes,
    formatDurationSec: formatDurationSec,
    formatTime: formatTime,
    stateLabel: stateLabel,
    driverLabel: driverLabel,
    computeQuotaState: computeQuotaState,
    computeLiveTimers: computeLiveTimers,
    buildDiagnosticsSummary: buildDiagnosticsSummary,
    formatFriendlyWakeError: formatFriendlyWakeError,
    parseApiErrorText: parseApiErrorText,
    parseApiError: parseApiError,
    legacyCopy: legacyCopy,
    copyToClipboard: copyToClipboard,
    downloadBlob: downloadBlob,
    downloadTextFile: downloadTextFile,
    clearPiRoamBrowserAuth: clearPiRoamBrowserAuth,
  };
});
