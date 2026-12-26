(function () {
  'use strict';

  if (window.__dshCloudShellMounted) return;
  window.__dshCloudShellMounted = true;

  const THEME_KEY = 'dsh-cloud-color-scheme';
  const POS_KEY = 'dsh-cloud-shell-pos-v1';

  const currentScript =
    document.getElementById('dsh-cloud-shell-script') ||
    document.currentScript;
  const tenantFromAttr = currentScript ? (currentScript.getAttribute('data-tenant') || '').trim() : '';

  function resolveTenantId() {
    if (tenantFromAttr) return tenantFromAttr;
    const m = window.location.pathname.match(/^\/u\/([^/]+)/);
    return m ? decodeURIComponent(m[1]) : 'workspace';
  }

  const TENANT_ID = resolveTenantId();

  function safeStorageGet(key) {
    try { return window.localStorage.getItem(key); } catch (_) { return null; }
  }

  function safeStorageSet(key, val) {
    try { window.localStorage.setItem(key, val); } catch (_) {}
  }

  function safeStorageRemove(key) {
    try { window.localStorage.removeItem(key); } catch (_) {}
  }

  function getStoredTheme() {
    const v = safeStorageGet(THEME_KEY);
    return v === 'light' || v === 'dark' ? v : 'system';
  }

  function setStoredTheme(val) {
    if (val === 'light' || val === 'dark') {
      safeStorageSet(THEME_KEY, val);
    } else {
      safeStorageRemove(THEME_KEY);
    }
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
    const s = Math.max(0, Math.floor(Number(totalSec || 0)));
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
      if (Number.isNaN(d.getTime())) return iso;
      return d.toLocaleString();
    } catch (_) {
      return iso;
    }
  }

  function stateLabel(state) {
    switch (state) {
      case 'running': return '运行中';
      case 'starting': return '启动中';
      case 'stopping': return '停止中';
      case 'stopped': return '已休眠';
      default: return state || '未知';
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

  function copyToClipboard(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(text).catch(function () {
        return legacyCopy(text);
      });
    }
    return Promise.resolve(legacyCopy(text));
  }

  function legacyCopy(text) {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.top = '-9999px';
    document.body.appendChild(ta);
    ta.select();
    try { document.execCommand('copy'); } catch (_) {}
    ta.remove();
  }

  const STYLES = `
:host {
  all: initial;
  color-scheme: light dark;
  --bg: light-dark(#ffffff, #14161c);
  --bg-subtle: light-dark(#f4f5f7, #191c24);
  --bg-hover: light-dark(#eceef2, #222633);
  --bg-code: light-dark(#f8f9fb, #0c0e13);
  --border: light-dark(rgba(15, 23, 42, 0.11), rgba(255, 255, 255, 0.1));
  --border-strong: light-dark(rgba(15, 23, 42, 0.18), rgba(255, 255, 255, 0.18));
  --text: light-dark(#111827, #f3f4f6);
  --text-sec: light-dark(#52525b, #9ca3af);
  --text-muted: light-dark(#71717a, #6b7280);
  --accent: light-dark(#2563eb, #5b8af5);
  --accent-hover: light-dark(#1d4ed8, #7aa2ff);
  --accent-soft: light-dark(rgba(37, 99, 235, 0.1), rgba(91, 138, 245, 0.16));
  --ok: light-dark(#16a34a, #34d399);
  --ok-bg: light-dark(rgba(22, 163, 74, 0.12), rgba(52, 211, 153, 0.14));
  --warn: light-dark(#d97706, #fbbf24);
  --warn-bg: light-dark(rgba(217, 119, 6, 0.12), rgba(251, 191, 36, 0.14));
  --danger: light-dark(#dc2626, #f87171);
  --danger-bg: light-dark(rgba(220, 38, 38, 0.1), rgba(248, 113, 113, 0.14));
  --shadow: light-dark(0 10px 30px rgba(15, 23, 42, 0.14), 0 14px 36px rgba(0, 0, 0, 0.55));
  --font: "Inter", -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", sans-serif;
  --mono: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-family: var(--font);
  font-size: 13px;
  line-height: 1.5;
  color: var(--text);
}
:host([data-theme="dark"]) { color-scheme: dark; }
:host([data-theme="light"]) { color-scheme: light; }

*, *::before, *::after { box-sizing: border-box; }
[hidden] { display: none !important; }

.pill-wrap {
  position: fixed;
  z-index: 2147483000;
  user-select: none;
  touch-action: none;
  display: flex;
  align-items: center;
  transition: left 0.2s cubic-bezier(.2,.8,.2,1), top 0.15s ease;
}
.pill-wrap.dragging {
  transition: none;
}

.pill {
  display: inline-flex;
  align-items: center;
  gap: 7px;
  height: 36px;
  padding: 0 8px 0 11px;
  border-radius: 999px;
  background: color-mix(in srgb, var(--bg) 90%, transparent);
  backdrop-filter: blur(12px);
  -webkit-backdrop-filter: blur(12px);
  border: 1px solid var(--border-strong);
  box-shadow: var(--shadow);
  color: var(--text);
  cursor: grab;
}
.pill:active { cursor: grabbing; }
.pill-main {
  all: unset;
  display: inline-flex;
  align-items: center;
  gap: 7px;
  cursor: pointer;
  padding: 3px 2px;
  border-radius: 999px;
}
.pill-main:focus-visible,
.pill-collapse:focus-visible,
.btn:focus-visible,
.tab-btn:focus-visible,
.icon-btn:focus-visible,
.theme-btn:focus-visible {
  outline: 2px solid var(--accent);
  outline-offset: 2px;
}
.dot {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--text-muted);
  flex-shrink: 0;
}
.dot.ok { background: var(--ok); box-shadow: 0 0 0 3px var(--ok-bg); }
.dot.warn { background: var(--warn); box-shadow: 0 0 0 3px var(--warn-bg); }
.dot.danger { background: var(--danger); box-shadow: 0 0 0 3px var(--danger-bg); }

.pill-tenant {
  font-weight: 600;
  font-size: 12.5px;
  max-width: 112px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.pill-tag {
  font-size: 11px;
  font-weight: 600;
  padding: 1px 6px;
  border-radius: 999px;
  background: var(--bg-subtle);
  color: var(--text-sec);
  white-space: nowrap;
}
.pill-tag.warn { background: var(--warn-bg); color: var(--warn); }
.pill-tag.danger { background: var(--danger-bg); color: var(--danger); }

.pill-collapse {
  all: unset;
  width: 22px;
  height: 22px;
  border-radius: 50%;
  display: grid;
  place-items: center;
  color: var(--text-muted);
  cursor: pointer;
  font-size: 13px;
}
.pill-collapse:hover { background: var(--bg-hover); color: var(--text); }

.edge-tab {
  all: unset;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 5px;
  width: 26px;
  height: 54px;
  background: color-mix(in srgb, var(--bg) 92%, transparent);
  backdrop-filter: blur(10px);
  border: 1px solid var(--border-strong);
  box-shadow: var(--shadow);
  cursor: pointer;
  color: var(--text-sec);
  transition: width 0.15s ease, color 0.15s ease;
}
.edge-tab.right {
  border-radius: 10px 0 0 10px;
  border-right: 0;
}
.edge-tab.left {
  border-radius: 0 10px 10px 0;
  border-left: 0;
}
.edge-tab:hover {
  width: 32px;
  color: var(--text);
}

/* Toast Stack */
.toast-stack {
  position: fixed;
  top: 16px;
  right: 16px;
  z-index: 2147483050;
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-width: min(360px, calc(100vw - 32px));
  pointer-events: none;
}
.toast {
  pointer-events: auto;
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 11px 13px;
  border-radius: 10px;
  background: var(--bg);
  border: 1px solid var(--border-strong);
  box-shadow: var(--shadow);
  font-size: 12.5px;
}
.toast.warn { border-color: color-mix(in srgb, var(--warn) 45%, var(--border)); }
.toast.danger { border-color: color-mix(in srgb, var(--danger) 45%, var(--border)); }
.toast.ok { border-color: color-mix(in srgb, var(--ok) 45%, var(--border)); }
.toast-body { flex: 1; min-width: 0; }
.toast-title { font-weight: 600; margin-bottom: 2px; }
.toast-desc { color: var(--text-sec); font-size: 12px; }
.toast-actions { display: flex; gap: 6px; margin-top: 7px; flex-wrap: wrap; }
.toast-close {
  all: unset;
  cursor: pointer;
  color: var(--text-muted);
  font-size: 15px;
  line-height: 1;
  padding: 2px 4px;
  border-radius: 4px;
}
.toast-close:hover { background: var(--bg-hover); color: var(--text); }

/* Native Modal Dialogs */
dialog.drawer {
  margin: 0;
  padding: 0;
  border: 0;
  background: transparent;
  width: 100vw;
  max-width: none;
  height: 100dvh;
  max-height: none;
  overflow: hidden;
  color: var(--text);
}
dialog.drawer:modal,
dialog.wake-dialog:modal {
  overscroll-behavior: contain;
}
dialog.drawer::backdrop,
dialog.wake-dialog::backdrop {
  background: rgba(9, 11, 16, 0.52);
  backdrop-filter: blur(3px);
  overflow: hidden;
  overscroll-behavior: contain;
}
dialog.drawer[open] {
  display: flex;
  justify-content: flex-end;
}
.drawer-sheet {
  width: min(420px, 94vw);
  height: 100dvh;
  background: var(--bg);
  border-left: 1px solid var(--border-strong);
  box-shadow: var(--shadow);
  display: flex;
  flex-direction: column;
  animation: slideIn 0.18s cubic-bezier(.16, 1, .3, 1);
}
@keyframes slideIn {
  from { transform: translateX(28px); opacity: 0.5; }
  to { transform: translateX(0); opacity: 1; }
}
@media (prefers-reduced-motion: reduce) {
  .drawer-sheet { animation: none; }
  .pill-wrap { transition: none; }
}

.drawer-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 14px 16px;
  border-bottom: 1px solid var(--border);
}
.drawer-title-wrap {
  display: flex;
  align-items: center;
  gap: 9px;
  min-width: 0;
}
.brand-badge {
  width: 30px;
  height: 30px;
  border-radius: 8px;
  background: var(--accent-soft);
  color: var(--accent);
  display: grid;
  place-items: center;
  flex-shrink: 0;
}
.drawer-title {
  margin: 0;
  font-size: 14px;
  font-weight: 600;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.drawer-sub {
  font-size: 11.5px;
  color: var(--text-sec);
  display: flex;
  align-items: center;
  gap: 6px;
}
.icon-btn {
  all: unset;
  width: 28px;
  height: 28px;
  border-radius: 6px;
  display: grid;
  place-items: center;
  color: var(--text-sec);
  cursor: pointer;
}
.icon-btn:hover { background: var(--bg-hover); color: var(--text); }

.drawer-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 10px 16px;
  border-bottom: 1px solid var(--border);
  background: var(--bg-subtle);
}
.tabs {
  display: inline-flex;
  gap: 4px;
  background: var(--bg);
  padding: 3px;
  border-radius: 8px;
  border: 1px solid var(--border);
}
.tab-btn {
  all: unset;
  padding: 4px 10px;
  border-radius: 6px;
  font-size: 12px;
  font-weight: 500;
  color: var(--text-sec);
  cursor: pointer;
}
.tab-btn[aria-selected="true"] {
  background: var(--accent-soft);
  color: var(--accent);
  font-weight: 600;
}

.theme-group {
  display: inline-flex;
  gap: 2px;
  background: var(--bg);
  padding: 2px;
  border-radius: 7px;
  border: 1px solid var(--border);
}
.theme-btn {
  all: unset;
  padding: 3px 7px;
  border-radius: 5px;
  font-size: 11px;
  color: var(--text-sec);
  cursor: pointer;
}
.theme-btn[aria-pressed="true"] {
  background: var(--bg-hover);
  color: var(--text);
  font-weight: 600;
}

.drawer-body {
  flex: 1;
  overflow-y: auto;
  padding: 14px 16px;
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.section {
  border: 1px solid var(--border);
  border-radius: 10px;
  padding: 12px;
  background: var(--bg-subtle);
}
.section-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}
.section-title {
  margin: 0;
  font-size: 12.5px;
  font-weight: 600;
}

.kv {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
  padding: 4.5px 0;
  font-size: 12.5px;
  border-bottom: 1px solid var(--border);
}
.kv:last-child { border-bottom: 0; }
.kv-k { color: var(--text-sec); }
.kv-v { font-weight: 500; text-align: right; word-break: break-word; }

.badge {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 2px 7px;
  border-radius: 999px;
  font-size: 11.5px;
  font-weight: 600;
  background: var(--bg);
  border: 1px solid var(--border-strong);
  color: var(--text-sec);
}
.badge.ok { background: var(--ok-bg); border-color: color-mix(in srgb, var(--ok) 35%, transparent); color: var(--ok); }
.badge.warn { background: var(--warn-bg); border-color: color-mix(in srgb, var(--warn) 35%, transparent); color: var(--warn); }
.badge.danger { background: var(--danger-bg); border-color: color-mix(in srgb, var(--danger) 35%, transparent); color: var(--danger); }

.chips {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-top: 8px;
}
.chip {
  font-size: 11.5px;
  padding: 2px 8px;
  border-radius: 6px;
  background: var(--bg);
  border: 1px solid var(--border);
  color: var(--text-sec);
}
.chip.active {
  border-color: color-mix(in srgb, var(--accent) 40%, transparent);
  background: var(--accent-soft);
  color: var(--accent);
  font-weight: 600;
}

.meter-row {
  margin-top: 6px;
}
.meter-head {
  display: flex;
  justify-content: space-between;
  font-size: 12px;
  margin-bottom: 4px;
}
.progress {
  height: 6px;
  border-radius: 999px;
  background: var(--bg-hover);
  overflow: hidden;
}
.progress-bar {
  height: 100%;
  background: var(--accent);
  width: 0%;
  transition: width 0.25s ease;
}
.progress-bar.warn { background: var(--warn); }
.progress-bar.danger { background: var(--danger); }

.note {
  margin-top: 8px;
  padding: 8px 10px;
  border-radius: 7px;
  font-size: 12px;
  border: 1px solid var(--border);
  background: var(--bg);
  color: var(--text-sec);
}
.note.warn { background: var(--warn-bg); border-color: color-mix(in srgb, var(--warn) 35%, transparent); color: var(--warn); }
.note.danger { background: var(--danger-bg); border-color: color-mix(in srgb, var(--danger) 35%, transparent); color: var(--danger); }
.note.ok { background: var(--ok-bg); border-color: color-mix(in srgb, var(--ok) 35%, transparent); color: var(--ok); }

.btn-row {
  display: flex;
  flex-wrap: wrap;
  gap: 7px;
}
.btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 5px;
  padding: 6px 11px;
  border-radius: 7px;
  border: 1px solid var(--border-strong);
  background: var(--bg);
  color: var(--text);
  font: inherit;
  font-size: 12.5px;
  font-weight: 500;
  cursor: pointer;
  text-decoration: none;
  transition: background 0.14s ease, opacity 0.14s ease;
}
.btn:hover { background: var(--bg-hover); }
.btn:disabled { opacity: 0.5; cursor: not-allowed; }
.btn-primary {
  background: var(--accent);
  border-color: transparent;
  color: #ffffff;
}
.btn-primary:hover { background: var(--accent-hover); }
.btn-danger {
  background: var(--danger-bg);
  border-color: color-mix(in srgb, var(--danger) 35%, transparent);
  color: var(--danger);
}
.btn-sm { padding: 4px 8px; font-size: 11.5px; }

.select {
  padding: 4px 7px;
  border-radius: 6px;
  border: 1px solid var(--border-strong);
  background: var(--bg);
  color: var(--text);
  font: inherit;
  font-size: 12px;
}

.log-box {
  margin: 8px 0 0;
  padding: 10px;
  border-radius: 8px;
  border: 1px solid var(--border);
  background: var(--bg-code);
  font-family: var(--mono);
  font-size: 11.5px;
  line-height: 1.45;
  white-space: pre-wrap;
  word-break: break-all;
  max-height: 300px;
  overflow: auto;
  color: var(--text);
}

.drawer-footer {
  padding: 12px 16px;
  border-top: 1px solid var(--border);
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  background: var(--bg-subtle);
}

.shortcut-hint {
  font-size: 11px;
  color: var(--text-muted);
  text-align: center;
}
kbd {
  font-family: var(--mono);
  font-size: 10.5px;
  padding: 1px 4px;
  border-radius: 4px;
  border: 1px solid var(--border-strong);
  background: var(--bg);
}

/* Sleep / Wake Modal Dialog */
dialog.wake-dialog {
  width: min(440px, 92vw);
  padding: 0;
  border: 1px solid var(--border-strong);
  border-radius: 14px;
  background: var(--bg);
  color: var(--text);
  box-shadow: var(--shadow);
}
.wake-inner {
  padding: 22px 22px 18px;
}
.wake-icon {
  width: 42px;
  height: 42px;
  border-radius: 11px;
  background: var(--accent-soft);
  color: var(--accent);
  display: grid;
  place-items: center;
  margin-bottom: 12px;
}
.wake-title {
  margin: 0 0 6px;
  font-size: 16px;
  font-weight: 600;
}
.wake-desc {
  margin: 0 0 14px;
  color: var(--text-sec);
  font-size: 13px;
}
.wake-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 14px;
}
.wake-links {
  margin-top: 14px;
  padding-top: 12px;
  border-top: 1px solid var(--border);
  display: flex;
  justify-content: space-between;
  align-items: center;
  font-size: 12px;
}
.wake-links a, .link-btn {
  color: var(--accent);
  text-decoration: none;
  background: none;
  border: 0;
  padding: 0;
  font: inherit;
  cursor: pointer;
}
.wake-links a:hover, .link-btn:hover { text-decoration: underline; }
`;

  const TEMPLATE = document.createElement('template');
  TEMPLATE.innerHTML = `
    <div class="toast-stack" id="toast-stack" aria-live="polite"></div>

    <div class="pill-wrap" id="pill-wrap">
      <div class="pill" id="pill" role="region" aria-label="dsh-cloud 云端工作区控制">
        <button type="button" class="pill-main" id="pill-open" aria-haspopup="dialog" aria-expanded="false" title="打开云端工作区面板 (Alt+Shift+C)">
          <span class="dot" id="pill-dot"></span>
          <span class="pill-tenant" id="pill-tenant"></span>
          <span class="pill-tag" id="pill-tag" hidden></span>
        </button>
        <button type="button" class="pill-collapse" id="pill-collapse" title="收起至屏幕边缘" aria-label="收起悬浮胶囊">›</button>
      </div>
      <button type="button" class="edge-tab right" id="edge-tab" hidden title="展开云端工作区控制 (Alt+Shift+C)" aria-label="展开云端工作区控制">
        <span class="dot" id="edge-dot"></span>
        <span id="edge-arrow" aria-hidden="true">‹</span>
      </button>
    </div>

    <dialog class="drawer" id="drawer" aria-labelledby="drawer-title">
      <div class="drawer-sheet" id="drawer-sheet">
        <header class="drawer-header">
          <div class="drawer-title-wrap">
            <div class="brand-badge" aria-hidden="true">
              <svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <path d="M12 2L2 7l10 5 10-5-10-5z"/><path d="M2 17l10 5 10-5"/><path d="M2 12l10 5 10-5"/>
              </svg>
            </div>
            <div style="min-width:0;">
              <h1 class="drawer-title" id="drawer-title">云端工作区</h1>
              <div class="drawer-sub">
                <span id="drawer-tenant"></span>
                <span class="badge" id="drawer-state-badge">加载中</span>
              </div>
            </div>
          </div>
          <button type="button" class="icon-btn" id="drawer-close" aria-label="关闭面板" autofocus>✕</button>
        </header>

        <div class="drawer-toolbar">
          <div class="tabs" role="tablist" aria-label="控制面板视图">
            <button type="button" class="tab-btn" id="tab-overview" role="tab" aria-selected="true" aria-controls="panel-overview">概览与控制</button>
            <button type="button" class="tab-btn" id="tab-logs" role="tab" aria-selected="false" aria-controls="panel-logs">日志与诊断</button>
          </div>
          <div class="theme-group" role="group" aria-label="主题切换">
            <button type="button" class="theme-btn" data-theme="light" aria-pressed="false">浅色</button>
            <button type="button" class="theme-btn" data-theme="dark" aria-pressed="false">深色</button>
            <button type="button" class="theme-btn" data-theme="system" aria-pressed="true">系统</button>
          </div>
        </div>

        <div class="drawer-body">
          <div id="panel-overview" role="tabpanel" aria-labelledby="tab-overview">
            <section class="section">
              <div class="section-head">
                <h2 class="section-title">运行状态</h2>
                <button type="button" class="btn btn-sm" id="btn-refresh-status">刷新</button>
              </div>
              <div class="kv"><span class="kv-k">运行时驱动</span><span class="kv-v" id="ov-driver">—</span></div>
              <div class="kv"><span class="kv-k">持续运行</span><span class="kv-v" id="ov-uptime">—</span></div>
              <div class="kv"><span class="kv-k">空闲自动休眠</span><span class="kv-v" id="ov-idle">—</span></div>
              <div class="kv"><span class="kv-k">下次定时唤醒</span><span class="kv-v" id="ov-sched">—</span></div>
              <div class="chips" id="ov-activity" hidden></div>
              <div class="note danger" id="ov-last-error" hidden></div>
            </section>

            <section class="section">
              <div class="section-head">
                <h2 class="section-title">资源与配额</h2>
                <button type="button" class="btn btn-sm" id="btn-refresh-disk">刷新磁盘</button>
              </div>
              <div class="meter-row">
                <div class="meter-head"><span>LLM Token 用量</span><span id="ov-tokens">—</span></div>
                <div class="progress"><div class="progress-bar" id="ov-token-bar"></div></div>
              </div>
              <div class="note warn" id="ov-token-hint" hidden></div>
              <div class="meter-row" style="margin-top:12px;">
                <div class="meter-head"><span>工作区磁盘空间</span><span id="ov-disk">展开自动统计…</span></div>
                <div class="progress"><div class="progress-bar" id="ov-disk-bar"></div></div>
              </div>
              <div class="note warn" id="ov-disk-hint" hidden></div>
            </section>

            <section class="section">
              <div class="section-head">
                <h2 class="section-title">实例生命周期控制</h2>
              </div>
              <div class="btn-row">
                <button type="button" class="btn btn-primary" id="btn-start">启动</button>
                <button type="button" class="btn" id="btn-restart">重启</button>
                <button type="button" class="btn btn-danger" id="btn-stop">停止</button>
              </div>
              <div class="note warn" id="force-box" hidden>
                <div id="force-text">检测到活跃任务，是否强制继续？</div>
                <div class="btn-row" style="margin-top:8px;">
                  <button type="button" class="btn btn-sm btn-danger" id="btn-force-confirm">强制执行</button>
                  <button type="button" class="btn btn-sm" id="btn-force-cancel">取消</button>
                </div>
              </div>
              <div class="note" id="action-msg" hidden></div>
            </section>

            <div class="shortcut-hint">快捷键 <kbd>Alt</kbd> + <kbd>Shift</kbd> + <kbd>C</kbd> 可随时开关本面板</div>
          </div>

          <div id="panel-logs" role="tabpanel" aria-labelledby="tab-logs" hidden>
            <section class="section">
              <div class="section-head">
                <h2 class="section-title">一键诊断摘要</h2>
                <button type="button" class="btn btn-sm btn-primary" id="btn-copy-diag">复制诊断信息</button>
              </div>
              <div class="note" style="margin-top:0;">遇到异常时可复制包含状态、配额、驱动与最近错误的诊断包发给管理员（不含敏感密钥）。</div>
            </section>

            <section class="section">
              <div class="section-head">
                <h2 class="section-title">实例运行日志（已脱敏）</h2>
                <div style="display:flex;gap:5px;align-items:center;">
                  <select class="select" id="log-tail" aria-label="日志行数">
                    <option value="100">100 行</option>
                    <option value="200" selected>200 行</option>
                    <option value="500">500 行</option>
                  </select>
                  <button type="button" class="btn btn-sm" id="btn-refresh-logs">刷新</button>
                  <button type="button" class="btn btn-sm" id="btn-download-logs">下载</button>
                </div>
              </div>
              <div class="note" id="log-note" hidden></div>
              <pre class="log-box" id="log-output">切换到此标签页后自动加载最近日志…</pre>
            </section>
          </div>
        </div>

        <footer class="drawer-footer">
          <a href="/account" class="btn btn-primary" style="flex:1;">个人工作台与备份恢复</a>
          <button type="button" class="btn" id="btn-logout">退出登录</button>
        </footer>
      </div>
    </dialog>

    <dialog class="wake-dialog" id="wake-dialog" aria-labelledby="wake-title">
      <div class="wake-inner">
        <div class="wake-icon" aria-hidden="true">
          <svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
            <path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/>
          </svg>
        </div>
        <h1 class="wake-title" id="wake-title">工作区已进入省电休眠</h1>
        <p class="wake-desc" id="wake-desc">当前云端实例因空闲已自动暂停释放资源，你的所有文件、配置与历史对话均已安全保存在持久化数据卷中。</p>
        <div class="note" id="wake-meta" hidden></div>
        <div class="note danger" id="wake-err" hidden></div>
        <div class="wake-actions">
          <button type="button" class="btn btn-primary" id="btn-wake-now" autofocus>立即唤醒工作区</button>
          <button type="button" class="btn" id="btn-wake-dismiss">暂不唤醒</button>
        </div>
        <div class="wake-links">
          <a href="/account">前往个人工作台 (/account)</a>
          <button type="button" class="link-btn" id="btn-wake-logout">退出登录</button>
        </div>
      </div>
    </dialog>
  `;

  class DshCloudShell extends HTMLElement {
    constructor() {
      super();
      this.attachShadow({ mode: 'open' });
      this.statusData = null;
      this.diskData = null;
      this.logsLoaded = false;
      this.lastLogsText = '';
      this.pollTimer = null;
      this.tickTimer = null;
      this.pendingForceAction = null;
      this.dismissedStoppedCycle = false;
      this.userInitiatedStop = false;
      this.seenTokenAlertLevel = 0;
      this.seenDiskAlertLevel = 0;
      this.authExpired = false;
      this.dragActive = false;
      this.posState = this.loadPosition();
    }

    connectedCallback() {
      this.render();
      this.applyTheme(getStoredTheme());
      this.bindEvents();
      this.applyPosition();
      this.pollStatus(true);
      this.startTickLoop();
    }

    disconnectedCallback() {
      if (this.pollTimer) clearTimeout(this.pollTimer);
      if (this.tickTimer) clearInterval(this.tickTimer);
    }

    $(id) {
      return this.shadowRoot.getElementById(id);
    }

    render() {
      if ('adoptedStyleSheets' in this.shadowRoot && typeof CSSStyleSheet !== 'undefined') {
        try {
          const sheet = new CSSStyleSheet();
          sheet.replaceSync(STYLES);
          this.shadowRoot.adoptedStyleSheets = [sheet];
        } catch (_) {
          const st = document.createElement('style');
          st.textContent = STYLES;
          this.shadowRoot.appendChild(st);
        }
      } else {
        const st = document.createElement('style');
        st.textContent = STYLES;
        this.shadowRoot.appendChild(st);
      }
      this.shadowRoot.appendChild(TEMPLATE.content.cloneNode(true));
      this.$('pill-tenant').textContent = TENANT_ID;
      this.$('drawer-tenant').textContent = '@' + TENANT_ID;
    }

    applyTheme(pref) {
      const val = pref === 'light' || pref === 'dark' ? pref : 'system';
      if (val === 'system') {
        this.removeAttribute('data-theme');
      } else {
        this.setAttribute('data-theme', val);
      }
      this.shadowRoot.querySelectorAll('.theme-btn').forEach((btn) => {
        btn.setAttribute('aria-pressed', String(btn.dataset.theme === val));
      });
    }

    loadPosition() {
      try {
        const raw = safeStorageGet(POS_KEY);
        if (raw) {
          const parsed = JSON.parse(raw);
          if (parsed && (parsed.side === 'left' || parsed.side === 'right')) {
            return {
              side: parsed.side,
              yRatio: Math.min(0.95, Math.max(0.05, Number(parsed.yRatio || 0.88))),
              collapsed: Boolean(parsed.collapsed),
            };
          }
        }
      } catch (_) {}
      return { side: 'right', yRatio: 0.88, collapsed: false };
    }

    savePosition() {
      safeStorageSet(POS_KEY, JSON.stringify(this.posState));
    }

    applyPosition() {
      if (this.dragActive) return;
      const wrap = this.$('pill-wrap');
      const pill = this.$('pill');
      const edge = this.$('edge-tab');
      const collapseBtn = this.$('pill-collapse');
      const edgeArrow = this.$('edge-arrow');
      if (!wrap || !pill || !edge) return;

      const isRight = this.posState.side !== 'left';
      pill.hidden = this.posState.collapsed;
      edge.hidden = !this.posState.collapsed;
      edge.classList.toggle('right', isRight);
      edge.classList.toggle('left', !isRight);
      collapseBtn.textContent = isRight ? '›' : '‹';
      edgeArrow.textContent = isRight ? '‹' : '›';

      const vw = window.innerWidth || 1280;
      const vh = window.innerHeight || 720;
      const rect = wrap.getBoundingClientRect();
      const w = rect.width || (this.posState.collapsed ? 26 : 160);
      const h = rect.height || 38;
      const margin = this.posState.collapsed ? 0 : 14;
      const top = Math.min(vh - h - 12, Math.max(12, Math.round(this.posState.yRatio * vh - h / 2)));
      const left = isRight ? Math.max(8, vw - w - margin) : margin;
      wrap.style.left = left + 'px';
      wrap.style.top = top + 'px';
    }

    bindEvents() {
      const wrap = this.$('pill-wrap');
      const pill = this.$('pill');
      const openBtn = this.$('pill-open');
      const collapseBtn = this.$('pill-collapse');
      const edgeTab = this.$('edge-tab');
      const drawer = this.$('drawer');
      const drawerSheet = this.$('drawer-sheet');
      const closeBtn = this.$('drawer-close');
      const wakeDialog = this.$('wake-dialog');

      // Pointer drag on floating pill; capture pointer ONLY once movement exceeds drag threshold
      // so normal clicks on child buttons (openBtn) are never retargeted by pointer capture.
      let pointerDown = false;
      let moved = false;
      let startX = 0, startY = 0, origLeft = 0, origTop = 0;

      pill.addEventListener('pointerdown', (e) => {
        if (e.button !== 0 || e.target === collapseBtn) return;
        pointerDown = true;
        moved = false;
        const rect = wrap.getBoundingClientRect();
        startX = e.clientX;
        startY = e.clientY;
        origLeft = rect.left;
        origTop = rect.top;
      });

      pill.addEventListener('pointermove', (e) => {
        if (!pointerDown) return;
        const dx = e.clientX - startX;
        const dy = e.clientY - startY;
        if (!moved && Math.hypot(dx, dy) > 6) {
          moved = true;
          this.dragActive = true;
          wrap.classList.add('dragging');
          try { pill.setPointerCapture(e.pointerId); } catch (_) {}
        }
        if (!moved) return;
        const vw = window.innerWidth || 1280;
        const vh = window.innerHeight || 720;
        const rect = wrap.getBoundingClientRect();
        const nextLeft = Math.min(vw - rect.width - 6, Math.max(6, origLeft + dx));
        const nextTop = Math.min(vh - rect.height - 6, Math.max(6, origTop + dy));
        wrap.style.left = nextLeft + 'px';
        wrap.style.top = nextTop + 'px';
      });

      const endDrag = (e) => {
        if (!pointerDown) return;
        pointerDown = false;
        this.dragActive = false;
        wrap.classList.remove('dragging');
        if (moved) {
          try { if (e && typeof e.pointerId === 'number') pill.releasePointerCapture(e.pointerId); } catch (_) {}
          const rect = wrap.getBoundingClientRect();
          const vw = window.innerWidth || 1280;
          const vh = window.innerHeight || 720;
          this.posState.side = rect.left + rect.width / 2 >= vw / 2 ? 'right' : 'left';
          this.posState.yRatio = (rect.top + rect.height / 2) / vh;
          this.savePosition();
          this.applyPosition();
        }
      };
      pill.addEventListener('pointerup', endDrag);
      pill.addEventListener('pointercancel', endDrag);

      openBtn.addEventListener('click', () => {
        if (moved) { moved = false; return; }
        this.openDrawer();
      });

      collapseBtn.addEventListener('click', (e) => {
        e.stopPropagation();
        this.posState.collapsed = true;
        this.savePosition();
        this.applyPosition();
      });

      edgeTab.addEventListener('click', () => {
        this.posState.collapsed = false;
        this.savePosition();
        this.applyPosition();
        this.openDrawer();
      });

      closeBtn.addEventListener('click', () => this.closeDrawer());
      drawer.addEventListener('click', (e) => {
        if (!drawerSheet.contains(e.target)) this.closeDrawer();
      });
      drawer.addEventListener('close', () => {
        openBtn.setAttribute('aria-expanded', 'false');
      });

      // Tabs
      this.$('tab-overview').addEventListener('click', () => this.switchTab('overview'));
      this.$('tab-logs').addEventListener('click', () => this.switchTab('logs'));

      // Theme buttons
      this.shadowRoot.querySelectorAll('.theme-btn').forEach((btn) => {
        btn.addEventListener('click', () => {
          const next = btn.dataset.theme || 'system';
          setStoredTheme(next);
          this.applyTheme(next);
        });
      });

      // Actions
      this.$('btn-refresh-status').addEventListener('click', () => this.pollStatus(true));
      this.$('btn-refresh-disk').addEventListener('click', () => this.loadDiskUsage(true));
      this.$('btn-start').addEventListener('click', () => this.runLifecycleAction('start', false));
      this.$('btn-stop').addEventListener('click', () => this.runLifecycleAction('stop', false));
      this.$('btn-restart').addEventListener('click', () => this.runLifecycleAction('restart', false));
      this.$('btn-force-confirm').addEventListener('click', () => {
        const act = this.pendingForceAction;
        this.hideForceBox();
        if (act) this.runLifecycleAction(act, true);
      });
      this.$('btn-force-cancel').addEventListener('click', () => this.hideForceBox());

      this.$('btn-refresh-logs').addEventListener('click', () => this.loadLogs());
      this.$('log-tail').addEventListener('change', () => this.loadLogs());
      this.$('btn-download-logs').addEventListener('click', () => this.downloadLogs());
      this.$('btn-copy-diag').addEventListener('click', () => this.copyDiagnostics());
      this.$('btn-logout').addEventListener('click', () => this.submitLogout());

      // Wake modal actions
      this.$('btn-wake-now').addEventListener('click', () => this.wakeFromOverlay());
      this.$('btn-wake-dismiss').addEventListener('click', () => {
        this.dismissedStoppedCycle = true;
        if (wakeDialog.open) wakeDialog.close();
      });
      wakeDialog.addEventListener('cancel', () => {
        this.dismissedStoppedCycle = true;
      });
      this.$('btn-wake-logout').addEventListener('click', () => this.submitLogout());

      // Global listeners
      window.addEventListener('resize', () => this.applyPosition());
      window.addEventListener('storage', (ev) => {
        if (ev.key === THEME_KEY) this.applyTheme(getStoredTheme());
      });
      document.addEventListener('visibilitychange', () => {
        if (!document.hidden && !this.authExpired) {
          this.pollStatus(true);
        }
      });
      window.addEventListener('online', () => {
        if (!this.authExpired) this.pollStatus(true);
      });
      window.addEventListener('keydown', (e) => {
        if (e.altKey && e.shiftKey && !e.ctrlKey && !e.metaKey && (e.key === 'C' || e.key === 'c')) {
          e.preventDefault();
          if (drawer.open) this.closeDrawer();
          else this.openDrawer();
        }
      });
    }

    openDrawer() {
      const drawer = this.$('drawer');
      if (!drawer.open) {
        drawer.showModal();
        this.$('pill-open').setAttribute('aria-expanded', 'true');
      }
      this.pollStatus(true);
      if (!this.diskData) this.loadDiskUsage(false);
    }

    closeDrawer() {
      const drawer = this.$('drawer');
      if (drawer.open) drawer.close();
    }

    switchTab(tab) {
      const isOverview = tab === 'overview';
      this.$('tab-overview').setAttribute('aria-selected', String(isOverview));
      this.$('tab-logs').setAttribute('aria-selected', String(!isOverview));
      this.$('panel-overview').hidden = !isOverview;
      this.$('panel-logs').hidden = isOverview;
      if (!isOverview && !this.logsLoaded) {
        this.loadLogs();
      }
    }

    showToast(kind, title, desc, action) {
      const stack = this.$('toast-stack');
      const el = document.createElement('div');
      el.className = 'toast ' + (kind || '');
      const body = document.createElement('div');
      body.className = 'toast-body';
      const t = document.createElement('div');
      t.className = 'toast-title';
      t.textContent = title;
      body.appendChild(t);
      if (desc) {
        const d = document.createElement('div');
        d.className = 'toast-desc';
        d.textContent = desc;
        body.appendChild(d);
      }
      if (action) {
        const actions = document.createElement('div');
        actions.className = 'toast-actions';
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.className = 'btn btn-sm btn-primary';
        btn.textContent = action.label;
        btn.addEventListener('click', () => {
          el.remove();
          action.onClick();
        });
        actions.appendChild(btn);
        body.appendChild(actions);
      }
      const close = document.createElement('button');
      close.type = 'button';
      close.className = 'toast-close';
      close.setAttribute('aria-label', '关闭提示');
      close.textContent = '✕';
      close.addEventListener('click', () => el.remove());

      el.appendChild(body);
      el.appendChild(close);
      stack.appendChild(el);
      setTimeout(() => { if (el.isConnected) el.remove(); }, 9000);
    }

    scheduleNextPoll(delayMs) {
      if (this.pollTimer) clearTimeout(this.pollTimer);
      if (this.authExpired) return;
      this.pollTimer = setTimeout(() => {
        if (!document.hidden) {
          this.pollStatus(false);
        } else {
          this.scheduleNextPoll(15000);
        }
      }, delayMs);
    }

    async pollStatus(immediate) {
      if (this.authExpired) return;
      try {
        const res = await fetch('/cloud-api/v1/me/status', {
          credentials: 'same-origin',
          cache: 'no-store',
        });
        if (res.status === 401) {
          this.authExpired = true;
          this.showToast('danger', '登录会话已过期', '请重新登录以继续使用云端工作区。', {
            label: '重新登录',
            onClick: () => {
              window.location.href = '/auth/login?next=' + encodeURIComponent(window.location.pathname + window.location.search);
            },
          });
          this.updatePillIndicator('danger', '未登录');
          return;
        }
        if (!res.ok) {
          this.scheduleNextPoll(15000);
          return;
        }
        const data = await res.json();
        const prevState = this.statusData ? this.statusData.state : null;
        this.statusData = data;
        this.renderStatus(data, prevState);
        const fast = data.state === 'starting' || data.state === 'stopping';
        this.scheduleNextPoll(fast ? 2500 : 15000);
      } catch (_) {
        this.scheduleNextPoll(immediate ? 5000 : 15000);
      }
    }

    updatePillIndicator(level, tagText) {
      const pillDot = this.$('pill-dot');
      const edgeDot = this.$('edge-dot');
      const tag = this.$('pill-tag');
      pillDot.className = 'dot ' + (level || '');
      edgeDot.className = 'dot ' + (level || '');
      if (tagText) {
        tag.textContent = tagText;
        tag.className = 'pill-tag ' + (level === 'warn' || level === 'danger' ? level : '');
        tag.hidden = false;
      } else {
        tag.hidden = true;
      }
      this.applyPosition();
    }

    renderStatus(s, prevState) {
      const state = s.state || 'stopped';
      if (state === 'running') {
        this.dismissedStoppedCycle = false;
        this.userInitiatedStop = false;
        const wakeDialog = this.$('wake-dialog');
        if (wakeDialog.open) wakeDialog.close();
      }

      // Compute token ratio
      const used = Number(s.llmTokensUsed || 0);
      const quota = Number(s.llmTokenQuota || 0);
      const tokenRatio = quota > 0 ? used / quota : 0;

      // Compute disk ratio if loaded
      const diskRatio = this.diskData && this.diskData.quotaBytes > 0
        ? this.diskData.usedBytes / this.diskData.quotaBytes
        : 0;

      // Pill dot + compact tag
      let dotLevel = 'ok';
      let tagText = '';
      if (state === 'stopped') {
        dotLevel = s.lastError ? 'danger' : '';
        tagText = '已休眠';
      } else if (state === 'starting' || state === 'stopping') {
        dotLevel = 'warn';
        tagText = state === 'starting' ? '启动中' : '停止中';
      } else if (tokenRatio >= 1 || diskRatio >= 1) {
        dotLevel = 'danger';
        tagText = '配额已满';
      } else if (tokenRatio >= 0.8 || diskRatio >= 0.8) {
        dotLevel = 'warn';
        tagText = '额度 ' + Math.round(Math.max(tokenRatio, diskRatio) * 100) + '%';
      } else if (s.activeTasks) {
        dotLevel = 'ok';
        tagText = '任务运行中';
      }
      this.updatePillIndicator(dotLevel, tagText);

      // Quota alert toasts (once per threshold per session)
      if (tokenRatio >= 1 && this.seenTokenAlertLevel < 2) {
        this.seenTokenAlertLevel = 2;
        this.showToast('danger', 'LLM Token 配额已用尽', '平台托管额度已达 100%，请联系管理员调整配额或在 DSH Settings → Models 中配置个人 BYOK 密钥。', {
          label: '查看详情',
          onClick: () => this.openDrawer(),
        });
      } else if (tokenRatio >= 0.8 && this.seenTokenAlertLevel < 1) {
        this.seenTokenAlertLevel = 1;
        this.showToast('warn', 'LLM Token 配额接近上限', '当前已使用 ' + Math.round(tokenRatio * 100) + '% 平台额度，请注意合理规划或提前联系管理员扩容。');
      }

      // Drawer state badge & fields
      const badge = this.$('drawer-state-badge');
      badge.textContent = stateLabel(state);
      badge.className = 'badge ' + (state === 'running' ? 'ok' : (state === 'starting' || state === 'stopping') ? 'warn' : s.lastError ? 'danger' : '');

      this.$('ov-driver').textContent = driverLabel(s.driver);
      this.$('ov-sched').textContent = s.nextScheduledAt ? formatTime(s.nextScheduledAt) : '无';
      this.renderLiveTimers();

      // Activity chips
      const actEl = this.$('ov-activity');
      if (state === 'running' && s.activity) {
        const a = s.activity;
        const items = [
          { label: '运行中 Agent', val: a.runningAgents || 0 },
          { label: '排队任务', val: a.queuedAgents || 0 },
          { label: '活跃 Job', val: a.activeJobs || 0 },
          { label: '运行中终端', val: a.runningTerminals || 0 },
        ];
        actEl.innerHTML = '';
        items.forEach((it) => {
          const span = document.createElement('span');
          span.className = 'chip' + (it.val > 0 ? ' active' : '');
          span.textContent = it.label + ': ' + it.val;
          actEl.appendChild(span);
        });
        actEl.hidden = false;
      } else {
        actEl.hidden = true;
      }

      // Last error
      const errEl = this.$('ov-last-error');
      if (s.lastError) {
        errEl.textContent = '最近异常：' + s.lastError;
        errEl.hidden = false;
      } else {
        errEl.hidden = true;
      }

      // Tokens
      this.$('ov-tokens').textContent = quota > 0
        ? used.toLocaleString() + ' / ' + quota.toLocaleString() + ' (' + Math.round(tokenRatio * 100) + '%)'
        : used.toLocaleString() + '（无上限）';
      const tokenBar = this.$('ov-token-bar');
      tokenBar.style.width = quota > 0 ? Math.min(100, tokenRatio * 100) + '%' : '0%';
      tokenBar.className = 'progress-bar' + (tokenRatio >= 1 ? ' danger' : tokenRatio >= 0.8 ? ' warn' : '');
      const tokenHint = this.$('ov-token-hint');
      if (tokenRatio >= 1) {
        tokenHint.className = 'note danger';
        tokenHint.textContent = '平台 LLM Token 额度已达上限，托管模型调用将被限流。可联系管理员扩容，或在 DSH 设置 → Models 中配置个人 BYOK 密钥。';
        tokenHint.hidden = false;
      } else if (tokenRatio >= 0.8) {
        tokenHint.className = 'note warn';
        tokenHint.textContent = '平台 LLM Token 已使用超过 80%，建议提前向管理员申请扩容。';
        tokenHint.hidden = false;
      } else {
        tokenHint.hidden = true;
      }

      // Lifecycle button enablement
      this.$('btn-start').disabled = state === 'running' || state === 'starting';
      this.$('btn-stop').disabled = state === 'stopped' || state === 'stopping';
      this.$('btn-restart').disabled = state === 'starting' || state === 'stopping';

      // Sleep wake overlay: trigger when stopped passively (not dismissed, not just stopped by user inside drawer)
      if (state === 'stopped' && !this.dismissedStoppedCycle && !this.userInitiatedStop) {
        if (!this.$('drawer').open) {
          this.openWakeOverlay(s);
        }
      }
      if (prevState === 'starting' && state === 'running') {
        this.showToast('ok', '工作区已就绪', '云端实例已启动，如页面尚未连接可刷新。');
      }
    }

    startTickLoop() {
      this.tickTimer = setInterval(() => this.renderLiveTimers(), 1000);
    }

    renderLiveTimers() {
      const s = this.statusData;
      if (!s) return;
      const uptimeEl = this.$('ov-uptime');
      const idleEl = this.$('ov-idle');
      if (s.state !== 'running') {
        uptimeEl.textContent = '未运行';
        idleEl.textContent = s.state === 'stopped' ? '已休眠' : stateLabel(s.state);
        return;
      }
      if (s.startedAt) {
        const upSec = (Date.now() - new Date(s.startedAt).getTime()) / 1000;
        uptimeEl.textContent = formatDurationSec(upSec);
      } else {
        uptimeEl.textContent = '运行中';
      }
      if (s.activeTasks) {
        idleEl.textContent = '存在活跃任务（暂缓休眠）';
        return;
      }
      const timeoutSec = Number(s.idleTimeoutSeconds || 0);
      if (timeoutSec > 0 && s.lastTrafficAt) {
        const lastMs = new Date(s.lastTrafficAt).getTime();
        let targetMs = lastMs + timeoutSec * 1000;
        if (s.minAwakeUntil) {
          const minMs = new Date(s.minAwakeUntil).getTime();
          if (minMs > targetMs) targetMs = minMs;
        }
        const remSec = Math.ceil((targetMs - Date.now()) / 1000);
        idleEl.textContent = remSec > 0 ? '约 ' + formatDurationSec(remSec) + ' 后休眠' : '即将进入休眠';
      } else {
        idleEl.textContent = '按策略回收';
      }
    }

    openWakeOverlay(s) {
      const dlg = this.$('wake-dialog');
      if (dlg.open) return;
      const meta = this.$('wake-meta');
      const err = this.$('wake-err');
      if (s.nextScheduledAt) {
        meta.textContent = '下次定时任务自动唤醒时间：' + formatTime(s.nextScheduledAt);
        meta.hidden = false;
      } else {
        meta.hidden = true;
      }
      if (s.lastError) {
        err.textContent = '上次停止/启动异常：' + s.lastError;
        err.hidden = false;
      } else {
        err.hidden = true;
      }
      this.$('btn-wake-now').disabled = false;
      this.$('btn-wake-now').textContent = '立即唤醒工作区';
      dlg.showModal();
    }

    async wakeFromOverlay() {
      const btn = this.$('btn-wake-now');
      const err = this.$('wake-err');
      btn.disabled = true;
      btn.textContent = '正在唤醒工作区…';
      err.hidden = true;
      try {
        const res = await fetch('/cloud-api/v1/me/start', {
          method: 'POST',
          credentials: 'same-origin',
        });
        if (!res.ok) {
          const msg = (await res.text()).trim();
          err.textContent = msg.includes('maximum running instances')
            ? '当前节点并发工作区已达上限，请稍后再试或联系管理员。'
            : (msg || '唤醒失败，请稍后重试');
          err.hidden = false;
          btn.disabled = false;
          btn.textContent = '重试唤醒';
          return;
        }
        btn.textContent = '已就绪，正在刷新连接…';
        window.location.reload();
      } catch (e) {
        err.textContent = '网络请求失败：' + (e && e.message ? e.message : String(e));
        err.hidden = false;
        btn.disabled = false;
        btn.textContent = '重试唤醒';
      }
    }

    async loadDiskUsage(showFeedback) {
      const diskEl = this.$('ov-disk');
      const btn = this.$('btn-refresh-disk');
      diskEl.textContent = '统计中…';
      btn.disabled = true;
      try {
        const res = await fetch('/cloud-api/v1/me/disk-usage', {
          credentials: 'same-origin',
          cache: 'no-store',
        });
        if (!res.ok) {
          diskEl.textContent = '统计失败';
          return;
        }
        const d = await res.json();
        this.diskData = d;
        const used = Number(d.usedBytes || 0);
        const quota = Number(d.quotaBytes || 0);
        const ratio = quota > 0 ? used / quota : 0;
        diskEl.textContent = quota > 0
          ? formatBytes(used) + ' / ' + formatBytes(quota) + ' (' + (d.fileCount || 0) + ' 文件)'
          : formatBytes(used) + ' (' + (d.fileCount || 0) + ' 文件)';
        const bar = this.$('ov-disk-bar');
        bar.style.width = quota > 0 ? Math.min(100, ratio * 100) + '%' : '0%';
        bar.className = 'progress-bar' + (ratio >= 1 ? ' danger' : ratio >= 0.8 ? ' warn' : '');
        const hint = this.$('ov-disk-hint');
        if (ratio >= 1) {
          hint.className = 'note danger';
          hint.textContent = '工作区磁盘已达配额上限，请清理冗余文件或联系管理员扩容。';
          hint.hidden = false;
          if (this.seenDiskAlertLevel < 2) {
            this.seenDiskAlertLevel = 2;
            this.showToast('danger', '工作区磁盘空间已满', '请清理工作区冗余文件或联系管理员扩容。');
          }
        } else if (ratio >= 0.8) {
          hint.className = 'note warn';
          hint.textContent = '工作区磁盘占用已超过 80%。';
          hint.hidden = false;
          if (this.seenDiskAlertLevel < 1) {
            this.seenDiskAlertLevel = 1;
            this.showToast('warn', '工作区磁盘空间接近上限', '当前磁盘使用率已达 ' + Math.round(ratio * 100) + '%。');
          }
        } else {
          hint.hidden = true;
        }
        if (this.statusData) {
          this.renderStatus(this.statusData, this.statusData.state);
        }
        if (showFeedback) this.setActionMsg('ok', '磁盘统计已更新');
      } catch (_) {
        diskEl.textContent = '统计失败';
      } finally {
        btn.disabled = false;
      }
    }

    setActionMsg(kind, text) {
      const el = this.$('action-msg');
      el.className = 'note ' + (kind || '');
      el.textContent = text;
      el.hidden = false;
    }

    hideForceBox() {
      this.pendingForceAction = null;
      this.$('force-box').hidden = true;
    }

    async runLifecycleAction(action, force) {
      this.hideForceBox();
      const map = { start: '启动', stop: '停止', restart: '重启' };
      this.setActionMsg('', '正在执行' + map[action] + '操作…');
      this.$('btn-start').disabled = true;
      this.$('btn-stop').disabled = true;
      this.$('btn-restart').disabled = true;
      try {
        const url = '/cloud-api/v1/me/' + action + (force ? '?force=1' : '');
        const res = await fetch(url, { method: 'POST', credentials: 'same-origin' });
        if (res.status === 409) {
          this.pendingForceAction = action;
          this.$('force-text').textContent = '当前工作区存在运行中的 Agent、Job 或终端任务，直接' + map[action] + '将中断它们。确认要强制执行吗？';
          this.$('force-box').hidden = false;
          this.$('action-msg').hidden = true;
          this.pollStatus(true);
          return;
        }
        if (!res.ok) {
          const msg = (await res.text()).trim();
          this.setActionMsg('danger', msg || (map[action] + '失败'));
          this.pollStatus(true);
          return;
        }
        if (action === 'stop') {
          this.userInitiatedStop = true;
          this.setActionMsg('ok', '工作区已停止。如需继续使用，点击「启动」即可重新唤醒。');
        } else {
          this.setActionMsg('ok', '工作区已' + map[action] + '，正在同步连接…');
          if (action === 'restart' || action === 'start') {
            setTimeout(() => window.location.reload(), 600);
          }
        }
        this.pollStatus(true);
      } catch (e) {
        this.setActionMsg('danger', '请求失败：' + (e && e.message ? e.message : String(e)));
        this.pollStatus(true);
      }
    }

    async loadLogs() {
      const out = this.$('log-output');
      const note = this.$('log-note');
      const tail = this.$('log-tail').value || '200';
      out.textContent = '正在读取运行日志…';
      note.hidden = true;
      try {
        const res = await fetch('/cloud-api/v1/me/logs?tail=' + encodeURIComponent(tail), {
          credentials: 'same-origin',
          cache: 'no-store',
        });
        if (res.status === 403) {
          note.className = 'note warn';
          note.textContent = '管理员已关闭用户自助查看原始日志功能；你仍可使用上方「复制诊断信息」向管理员反馈问题。';
          note.hidden = false;
          out.textContent = '（未开放原始日志查看）';
          this.lastLogsText = '';
          this.logsLoaded = true;
          return;
        }
        if (!res.ok) {
          const msg = (await res.text()).trim();
          note.className = 'note danger';
          note.textContent = msg || '读取日志失败';
          note.hidden = false;
          out.textContent = '';
          return;
        }
        const data = await res.json();
        this.logsLoaded = true;
        this.lastLogsText = data.logs || '';
        if (data.message) {
          note.className = 'note';
          note.textContent = data.message;
          note.hidden = false;
        }
        out.textContent = this.lastLogsText || '（暂无日志输出）';
        out.scrollTop = out.scrollHeight;
      } catch (e) {
        note.className = 'note danger';
        note.textContent = '日志请求异常：' + (e && e.message ? e.message : String(e));
        note.hidden = false;
      }
    }

    downloadLogs() {
      if (!this.lastLogsText) {
        this.showToast('warn', '暂无可下载日志', '请先刷新加载实例日志。');
        return;
      }
      const blob = new Blob([this.lastLogsText], { type: 'text/plain;charset=utf-8' });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = 'dsh-cloud-' + TENANT_ID + '-' + new Date().toISOString().replace(/[:.]/g, '-') + '.log';
      a.click();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    }

    async copyDiagnostics() {
      const s = this.statusData || {};
      const d = this.diskData;
      const lines = [
        '=== dsh-cloud 用户诊断摘要 ===',
        '时间: ' + new Date().toISOString(),
        '租户: ' + TENANT_ID,
        '页面: ' + window.location.href,
        '节点 / 驱动: ' + (s.nodeId || '—') + ' / ' + (s.driver || '—'),
        '实例状态: ' + (s.state || '—'),
        '活跃任务: ' + (s.activeTasks ? JSON.stringify(s.activity || true) : '无'),
        'Token 用量: ' + (s.llmTokensUsed || 0) + ' / ' + (s.llmTokenQuota || 0),
        '磁盘用量: ' + (d ? formatBytes(d.usedBytes) + ' / ' + formatBytes(d.quotaBytes) + ' (' + (d.fileCount || 0) + ' 文件)' : '未统计'),
        '最近错误: ' + (s.lastError || '无'),
        '浏览器: ' + navigator.userAgent,
      ];
      await copyToClipboard(lines.join('\n'));
      const btn = this.$('btn-copy-diag');
      const prev = btn.textContent;
      btn.textContent = '已复制 ✓';
      setTimeout(() => { btn.textContent = prev; }, 2200);
    }

    submitLogout() {
      const form = document.createElement('form');
      form.method = 'POST';
      form.action = '/auth/logout';
      form.style.display = 'none';
      document.body.appendChild(form);
      form.submit();
    }
  }

  function mountShell() {
    if (!customElements.get('dsh-cloud-shell')) {
      customElements.define('dsh-cloud-shell', DshCloudShell);
    }
    if (!document.querySelector('dsh-cloud-shell')) {
      document.body.appendChild(document.createElement('dsh-cloud-shell'));
    }
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', mountShell, { once: true });
  } else {
    mountShell();
  }
})();
