// Composed into /cloud-assets/workspace-shell.js by internal/gateway/shell_assets.go.
// Receives private (Common, STYLES, TEMPLATE_HTML, FilesUI) inside an outer IIFE so zero globals
// leak onto the upstream host page's window/globalThis.
function initDshCloudShell(Common, STYLES, TEMPLATE_HTML, FilesUI) {
  'use strict';

  if (window.__dshCloudShellMounted) return;
  window.__dshCloudShellMounted = true;

  const THEME_KEY = Common.THEME_KEY;
  const POS_KEY = 'dsh-cloud-shell-pos-v1';

  const currentScript =
    document.getElementById('dsh-cloud-shell-script') ||
    document.currentScript;
  const tenantFromAttr = currentScript ? (currentScript.getAttribute('data-tenant') || '').trim() : '';
  const workspaceFromAttr = currentScript ? (currentScript.getAttribute('data-workspace') || '').trim() : '';
  const agentFromAttr = currentScript ? (currentScript.getAttribute('data-agent') || '').trim() : '';
  const collabTargetFromAttr = currentScript ? (currentScript.getAttribute('data-collab-target') || '').trim() : '';

  function resolveTenantId() {
    if (tenantFromAttr) return tenantFromAttr;
    const m = window.location.pathname.match(/^\/[us]\/([^/]+)/);
    return m ? decodeURIComponent(m[1]) : 'workspace';
  }

  const TENANT_ID = resolveTenantId();
  const COLLAB_TARGET = collabTargetFromAttr;
  const IS_COLLAB = Boolean(COLLAB_TARGET && COLLAB_TARGET !== TENANT_ID);
  const WORKSPACE_KIND = workspaceFromAttr || (window.location.pathname.startsWith('/s/') ? 'superagent' : (window.location.pathname.startsWith('/u/') ? 'dsh' : 'pi-web'));
  const AGENT_TYPE = agentFromAttr || (WORKSPACE_KIND === 'superagent' ? 'superagent' : (WORKSPACE_KIND === 'dsh' ? 'dsh' : 'pi'));
  const AGENT_QUERY = 'agent=' + encodeURIComponent(AGENT_TYPE);
  const WORKSPACE_LABELS = {
    dsh: 'DSH',
    'pi-web': 'Pi Web',
    'pi-roam': 'Pi Roam',
    superagent: 'SuperAgent',
  };
  const WORKSPACE_LABEL = WORKSPACE_LABELS[WORKSPACE_KIND] || 'DSH';

  if (WORKSPACE_KIND === 'superagent' && typeof window.fetch === 'function') {
    const pathMatch = window.location.pathname.match(/^(\/s\/[^/]+)/);
    const superAgentMountPrefix = pathMatch ? pathMatch[1] : ('/s/' + encodeURIComponent(IS_COLLAB ? COLLAB_TARGET : TENANT_ID));
    const origFetch = window.fetch.bind(window);
    window.fetch = function (input, init) {
      try {
        if (typeof input === 'string' && input.startsWith('/orchestrator/api/')) {
          return origFetch(superAgentMountPrefix + input, init);
        }
        if (typeof URL !== 'undefined' && input instanceof URL) {
          if (input.origin === window.location.origin && input.pathname.startsWith('/orchestrator/api/')) {
            return origFetch(superAgentMountPrefix + input.pathname + input.search, init);
          }
        }
        if (typeof Request !== 'undefined' && input instanceof Request) {
          const parsed = new URL(input.url, window.location.origin);
          if (parsed.origin === window.location.origin && parsed.pathname.startsWith('/orchestrator/api/')) {
            const rewritten = new Request(superAgentMountPrefix + parsed.pathname + parsed.search, input);
            return origFetch(rewritten, init);
          }
        }
      } catch (_) {}
      return origFetch(input, init);
    };
  }

  let roamNeedsManualReauth = false;
  let mountedShellInstance = null;

  if (WORKSPACE_KIND === 'pi-roam') {
    const TOKEN_KEY = 'pi.sign-in';
    const PAGE_KEY = 'pi-roam.page-sign-in';
    const ACTIVE_KEY = 'dsh_cloud_roam_active_target';
    const STASH_PREFIX = 'dsh_cloud_roam_token:';
    const AUTO_SSO_TS_KEY = 'dsh_cloud_roam_auto_sso_ts';
    const RESTORE_RELOAD_TS_KEY = 'dsh_cloud_roam_restore_ts';
    const AUTO_SSO_COOLDOWN_MS = 15000;
    const activeTarget = IS_COLLAB ? COLLAB_TARGET : TENANT_ID;

    const safeLSGet = (k) => {
      try { return typeof localStorage !== 'undefined' ? localStorage.getItem(k) : null; } catch (_) { return null; }
    };
    const safeLSSet = (k, v) => {
      try { if (typeof localStorage !== 'undefined') localStorage.setItem(k, v); } catch (_) {}
    };
    const safeLSRemove = (k) => {
      try { if (typeof localStorage !== 'undefined') localStorage.removeItem(k); } catch (_) {}
    };
    const safeSSGet = (k) => {
      try { return typeof sessionStorage !== 'undefined' ? sessionStorage.getItem(k) : null; } catch (_) { return null; }
    };
    const safeSSRemove = (k) => {
      try { if (typeof sessionStorage !== 'undefined') sessionStorage.removeItem(k); } catch (_) {}
    };

    const claimCooldownSlot = (storageKey) => {
      try {
        if (typeof sessionStorage === 'undefined') return false;
        const now = Date.now();
        const lastTs = Number(sessionStorage.getItem(storageKey) || '0');
        if (Number.isFinite(lastTs) && lastTs > 0 && now - lastTs < AUTO_SSO_COOLDOWN_MS) {
          return false;
        }
        sessionStorage.setItem(storageKey, String(now));
        return true;
      } catch (_) {
        return false;
      }
    };

    const showRoamReauthPrompt = () => {
      roamNeedsManualReauth = true;
      if (mountedShellInstance && typeof mountedShellInstance.promptRoamReauth === 'function') {
        mountedShellInstance.promptRoamReauth();
      }
    };

    const triggerOwnerRoamSSO = (clearStashedOwnerToken) => {
      if (IS_COLLAB) return false;
      safeSSRemove(PAGE_KEY);
      safeLSRemove(TOKEN_KEY);
      if (clearStashedOwnerToken) {
        safeLSRemove(STASH_PREFIX + TENANT_ID);
      }
      safeLSSet(ACTIVE_KEY, TENANT_ID);
      if (!claimCooldownSlot(AUTO_SSO_TS_KEY)) {
        showRoamReauthPrompt();
        return false;
      }
      if (typeof window !== 'undefined' && window.location && typeof window.location.replace === 'function') {
        window.location.replace('/w/pi-roam');
        return true;
      }
      return false;
    };

    const stashCurrentRoamToken = (forceClaimActive) => {
      const currentActive = (safeLSGet(ACTIVE_KEY) || '').trim();
      if (!forceClaimActive && currentActive && currentActive !== activeTarget) {
        // Another tab switched the single-domain active tenant; never overwrite ACTIVE_KEY or steal its token.
        return;
      }
      safeLSSet(ACTIVE_KEY, activeTarget);
      const tok = safeLSGet(TOKEN_KEY);
      if (tok) {
        safeLSSet(STASH_PREFIX + activeTarget, tok);
      }
    };

    if (!IS_COLLAB) {
      const prevTarget = (safeLSGet(ACTIVE_KEY) || '').trim();
      const curToken = safeLSGet(TOKEN_KEY);
      const pageToken = safeSSGet(PAGE_KEY);

      if (prevTarget && prevTarget !== TENANT_ID) {
        if (curToken) safeLSSet(STASH_PREFIX + prevTarget, curToken);
        else safeLSRemove(STASH_PREFIX + prevTarget);
        safeSSRemove(PAGE_KEY);
        const restored = safeLSGet(STASH_PREFIX + TENANT_ID);
        safeLSSet(ACTIVE_KEY, TENANT_ID);
        if (restored) {
          safeLSSet(TOKEN_KEY, restored);
          if (restored !== curToken && claimCooldownSlot(RESTORE_RELOAD_TS_KEY) && typeof window !== 'undefined' && window.location && typeof window.location.reload === 'function') {
            window.location.reload();
            return;
          }
        } else if (triggerOwnerRoamSSO(false)) {
          return;
        }
      } else if (!curToken && !pageToken) {
        if (triggerOwnerRoamSSO(false)) {
          return;
        }
      } else {
        stashCurrentRoamToken(true);
      }

      const readVisibleBodyText = () => {
        if (typeof document === 'undefined' || !document.body) return '';
        try {
          const raw = typeof document.body.innerText === 'string'
            ? document.body.innerText
            : document.body.textContent;
          return (raw || '').replace(/\s+/g, ' ').trim();
        } catch (_) {
          return '';
        }
      };

      const isSignedOutScreen = () => {
        const text = readVisibleBodyText();
        if (!text || text.length > 480) return false;
        return /^Signed out\b/i.test(text) &&
          text.indexOf('Open a sign-in link to use Pi here') !== -1 &&
          text.indexOf('pi-roam login') !== -1;
      };

      let signedOutObserver = null;
      let signedOutStopTimer = null;
      let signedOutDone = false;
      const stopSignedOutWatch = () => {
        signedOutDone = true;
        if (signedOutObserver) {
          try { signedOutObserver.disconnect(); } catch (_) {}
          signedOutObserver = null;
        }
        if (signedOutStopTimer) {
          clearTimeout(signedOutStopTimer);
          signedOutStopTimer = null;
        }
        if (typeof document !== 'undefined' && typeof document.removeEventListener === 'function') {
          document.removeEventListener('visibilitychange', onSignedOutVisibility);
        }
      };

      const armStopTimerIfVisible = () => {
        if (signedOutDone || signedOutStopTimer) return;
        if (typeof document !== 'undefined' && document.hidden) return;
        signedOutStopTimer = setTimeout(stopSignedOutWatch, 15000);
      };

      const checkSignedOut = () => {
        if (signedOutDone) return;
        if (typeof document !== 'undefined' && document.hidden) return;
        armStopTimerIfVisible();
        if (isSignedOutScreen()) {
          stopSignedOutWatch();
          triggerOwnerRoamSSO(true);
          return;
        }
        const text = readVisibleBodyText();
        if (text.length > 600 && safeLSGet(TOKEN_KEY)) {
          stopSignedOutWatch();
        }
      };

      const onSignedOutVisibility = () => {
        if (typeof document !== 'undefined' && !document.hidden) {
          checkSignedOut();
        }
      };

      const startSignedOutWatch = () => {
        checkSignedOut();
        if (signedOutDone) return;
        if (typeof MutationObserver === 'function' && typeof document !== 'undefined' && document.body) {
          signedOutObserver = new MutationObserver(checkSignedOut);
          signedOutObserver.observe(document.body, { childList: true, subtree: true, characterData: true });
          armStopTimerIfVisible();
        }
        if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
          document.addEventListener('visibilitychange', onSignedOutVisibility);
        }
      };

      if (typeof document !== 'undefined') {
        if (document.readyState === 'loading') {
          document.addEventListener('DOMContentLoaded', startSignedOutWatch, { once: true });
        } else {
          startSignedOutWatch();
        }
      }
    } else {
      stashCurrentRoamToken(true);
    }

    window.addEventListener('pagehide', () => stashCurrentRoamToken(false));
    window.addEventListener('storage', (ev) => {
      if (ev && ev.key === TOKEN_KEY) stashCurrentRoamToken(false);
    });
  }

  const TEMPLATE = document.createElement('template');
  TEMPLATE.innerHTML = TEMPLATE_HTML;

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
      this.copyDiagTimer = null;
      this.pendingForceAction = null;
      this.dismissedStoppedCycle = false;
      this.userInitiatedStop = false;
      this.seenTokenAlertLevel = 0;
      this.seenDiskAlertLevel = 0;
      this.authExpired = false;
      this.dragActive = false;
      this.posState = this.loadPosition();
      this._cleanups = [];
      this._cancelDrag = null;
      this._rendered = false;
      this._roamReauthPrompted = false;
    }

    promptRoamReauth() {
      if (this._roamReauthPrompted || !this._rendered) return;
      this._roamReauthPrompted = true;
      this.showToast('warn', 'Pi Roam 登录状态未同步', '点击下方按钮重新建立当前工作区的自动登录会话。', {
        label: '重新登录 Pi Roam',
        onClick: () => {
          window.location.assign('/w/pi-roam');
        },
      });
    }

    connectedCallback() {
      mountedShellInstance = this;
      if (!this._rendered) {
        this.render();
        this.bindShadowEvents();
        this._rendered = true;
      }
      this.bindGlobalEvents();
      this.applyPosition();
      if (roamNeedsManualReauth) {
        this.promptRoamReauth();
      }
      if (!IS_COLLAB) {
        this.pollStatus(true);
        this.startTickLoop();
      }
    }

    disconnectedCallback() {
      if (this.pollTimer) {
        clearTimeout(this.pollTimer);
        this.pollTimer = null;
      }
      if (this.tickTimer) {
        clearInterval(this.tickTimer);
        this.tickTimer = null;
      }
      if (this.copyDiagTimer) {
        clearTimeout(this.copyDiagTimer);
        this.copyDiagTimer = null;
      }
      if (this._cancelDrag) {
        this._cancelDrag();
      }
      this._cleanups.forEach((fn) => fn());
      this._cleanups = [];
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
      if (IS_COLLAB) {
        this.$('pill-dot').className = 'dot ok';
        this.$('edge-dot').className = 'dot ok';
        this.$('pill-ws').textContent = '协作中';
        this.$('pill-tenant').textContent = COLLAB_TARGET;
        const collabProduct = WORKSPACE_KIND === 'superagent' ? 'SuperAgent' : 'Pi Roam';
        this.$('drawer-title').textContent = '协作中 · ' + COLLAB_TARGET + ' 的 ' + collabProduct;
        this.$('drawer-tenant').textContent = '我的账号 @' + TENANT_ID;
        this.$('drawer-state-badge').textContent = '协作会话';
        this.$('drawer-state-badge').className = 'badge ok';
        const switcher = this.$('ws-switcher-section');
        if (switcher) {
          switcher.hidden = false;
          const title = switcher.querySelector('.section-title');
          if (title) title.textContent = '返回我的工作区';
        }
        ['tab-logs', 'tab-ports', 'tab-files'].forEach((id) => {
          const el = this.$(id);
          if (el) el.hidden = true;
        });
        const overviewPanel = this.$('panel-overview');
        if (overviewPanel) {
          overviewPanel.querySelectorAll('section.section').forEach((sec) => {
            if (sec.id !== 'ws-switcher-section') sec.hidden = true;
          });
        }
        this.shadowRoot.querySelectorAll('.ws-chip').forEach((chip) => {
          chip.classList.remove('is-active');
          chip.removeAttribute('aria-current');
        });
        return;
      }
      this.$('pill-ws').textContent = WORKSPACE_LABEL;
      this.$('pill-tenant').textContent = TENANT_ID;
      this.$('drawer-title').textContent =
        WORKSPACE_KIND === 'dsh'
          ? 'DeepSeek Harness'
          : WORKSPACE_KIND === 'superagent'
            ? 'DeepSeek Super-agent'
            : ('Pi Agent · ' + WORKSPACE_LABEL);
      this.$('drawer-tenant').textContent = '@' + TENANT_ID;
      this.shadowRoot.querySelectorAll('.ws-chip').forEach((chip) => {
        const isCurrent = chip.getAttribute('data-ws') === WORKSPACE_KIND;
        chip.classList.toggle('is-active', isCurrent);
        if (isCurrent) chip.setAttribute('aria-current', 'page');
      });
    }

    applyTheme(pref) {
      const val = Common.normalizeTheme(pref);
      if (val === 'system') {
        this.removeAttribute('data-theme');
      } else {
        this.setAttribute('data-theme', val);
      }
      Common.syncThemeButtons(this.shadowRoot, val);
    }

    loadPosition() {
      try {
        const raw = Common.safeStorageGet(POS_KEY);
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
      Common.safeStorageSet(POS_KEY, JSON.stringify(this.posState));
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

    bindShadowEvents() {
      const wrap = this.$('pill-wrap');
      const pill = this.$('pill');
      const openBtn = this.$('pill-open');
      const collapseBtn = this.$('pill-collapse');
      const edgeTab = this.$('edge-tab');
      const drawer = this.$('drawer');
      const drawerSheet = this.$('drawer-sheet');
      const closeBtn = this.$('drawer-close');
      const wakeDialog = this.$('wake-dialog');

      // Pointer drag on floating pill; bind move/up/cancel dynamically on window during drag
      // so fast drags leaving the pill hitbox never drop or leak sticky pointerDown state,
      // while deferring pointer capture until movement > 6px so normal clicks reach openBtn.
      let pointerDown = false;
      let activePointerId = null;
      let moved = false;
      let suppressNextClick = false;
      let windowListenersAttached = false;
      let startX = 0, startY = 0, origLeft = 0, origTop = 0;

      const detachDragWindowListeners = () => {
        if (!windowListenersAttached) return;
        windowListenersAttached = false;
        window.removeEventListener('pointermove', onWindowPointerMove);
        window.removeEventListener('pointerup', endDrag);
        window.removeEventListener('pointercancel', endDrag);
      };

      const attachDragWindowListeners = () => {
        if (windowListenersAttached) return;
        windowListenersAttached = true;
        window.addEventListener('pointermove', onWindowPointerMove);
        window.addEventListener('pointerup', endDrag);
        window.addEventListener('pointercancel', endDrag);
      };

      const endDrag = (e, commit = true) => {
        if (!pointerDown) {
          detachDragWindowListeners();
          return;
        }
        if (e && activePointerId !== null && typeof e.pointerId === 'number' && e.pointerId !== activePointerId) {
          return;
        }
        const pid = activePointerId;
        const didMove = moved;
        pointerDown = false;
        activePointerId = null;
        moved = false;
        detachDragWindowListeners();
        this.dragActive = false;
        wrap.classList.remove('dragging');
        if (didMove) {
          try { if (typeof pid === 'number') pill.releasePointerCapture(pid); } catch (_) {}
          if (commit) {
            suppressNextClick = true;
            setTimeout(() => { suppressNextClick = false; }, 0);
            const rect = wrap.getBoundingClientRect();
            const vw = window.innerWidth || 1280;
            const vh = window.innerHeight || 720;
            this.posState.side = rect.left + rect.width / 2 >= vw / 2 ? 'right' : 'left';
            this.posState.yRatio = (rect.top + rect.height / 2) / vh;
            this.savePosition();
            this.applyPosition();
          }
        }
      };

      const onWindowPointerMove = (e) => {
        if (!pointerDown) return;
        if (activePointerId !== null && e.pointerId !== activePointerId) return;
        if (e.pointerType === 'mouse' && (e.buttons & 1) === 0) {
          endDrag(e);
          return;
        }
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
      };

      this._cancelDrag = () => {
        if (pointerDown) {
          endDrag(null, false);
        } else {
          detachDragWindowListeners();
        }
      };

      pill.addEventListener('pointerdown', (e) => {
        if (e.button !== 0 || e.target === collapseBtn) return;
        if (pointerDown) endDrag();
        pointerDown = true;
        activePointerId = e.pointerId;
        moved = false;
        suppressNextClick = false;
        const rect = wrap.getBoundingClientRect();
        startX = e.clientX;
        startY = e.clientY;
        origLeft = rect.left;
        origTop = rect.top;
        attachDragWindowListeners();
      });

      openBtn.addEventListener('click', () => {
        if (suppressNextClick) { suppressNextClick = false; return; }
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
      this.$('tab-ports').addEventListener('click', () => this.switchTab('ports'));
      this.$('tab-files').addEventListener('click', () => this.switchTab('files'));
      this.$('tab-logs').addEventListener('click', () => this.switchTab('logs'));

      // Ports & Preview Shares
      this.$('btn-refresh-ports').addEventListener('click', () => this.loadPorts());
      this.$('btn-open-manual-port').addEventListener('click', () => this.openManualPort());
      this.$('btn-share-manual-port').addEventListener('click', () => this.shareManualPort());
      this.$('manual-port-input').addEventListener('keydown', (e) => {
        if (e.key === 'Enter') {
          e.preventDefault();
          this.openManualPort();
        }
      });
      this.$('ports-list').addEventListener('click', (e) => {
        const openBtn = e.target.closest('[data-port-open]');
        if (openBtn) {
          const href = openBtn.getAttribute('data-port-open');
          if (href) window.open(href, '_blank', 'noopener');
          return;
        }
        const shareBtn = e.target.closest('[data-port-share]');
        if (shareBtn) {
          const p = Number(shareBtn.getAttribute('data-port-share'));
          if (p) this.openShareCreator(p);
        }
      });
      this.$('btn-share-cancel').addEventListener('click', () => {
        this.$('share-create-section').hidden = true;
        this.$('share-created-box').hidden = true;
        this.pendingSharePort = 0;
      });
      this.$('btn-share-submit').addEventListener('click', () => this.submitPreviewShare());
      this.$('btn-share-copy').addEventListener('click', async () => {
        const val = this.$('share-created-url').value;
        if (val) {
          await Common.copyToClipboard(val);
          this.showToast('ok', '已复制分享链接', '');
        }
      });
      this.$('shares-list').addEventListener('click', (e) => {
        const revBtn = e.target.closest('[data-revoke-share]');
        if (revBtn) {
          const id = revBtn.getAttribute('data-revoke-share');
          if (id) this.revokePreviewShare(id);
        }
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
    }

    bindGlobalEvents() {
      const drawer = this.$('drawer');

      const cleanupTheme = Common.bindThemeSwitcher({
        key: THEME_KEY,
        root: this.shadowRoot,
        onApply: (v) => this.applyTheme(v),
      });
      this._cleanups.push(cleanupTheme);

      const onResize = () => this.applyPosition();
      const onVisibility = () => {
        if (!IS_COLLAB && !document.hidden && !this.authExpired) {
          this.pollStatus(true);
        }
      };
      const onOnline = () => {
        if (!IS_COLLAB && !this.authExpired) this.pollStatus(true);
      };
      const onKeydown = (e) => {
        if (e.altKey && e.shiftKey && !e.ctrlKey && !e.metaKey && (e.key === 'C' || e.key === 'c')) {
          e.preventDefault();
          if (drawer.open) this.closeDrawer();
          else this.openDrawer();
        }
      };

      window.addEventListener('resize', onResize);
      document.addEventListener('visibilitychange', onVisibility);
      window.addEventListener('online', onOnline);
      window.addEventListener('keydown', onKeydown);

      this._cleanups.push(
        () => window.removeEventListener('resize', onResize),
        () => document.removeEventListener('visibilitychange', onVisibility),
        () => window.removeEventListener('online', onOnline),
        () => window.removeEventListener('keydown', onKeydown)
      );
    }

    openDrawer() {
      const drawer = this.$('drawer');
      if (!drawer.open) {
        drawer.showModal();
        this.$('pill-open').setAttribute('aria-expanded', 'true');
      }
      if (!IS_COLLAB) {
        this.pollStatus(true);
        if (!this.diskData) this.loadDiskUsage(false);
      }
    }

    closeDrawer() {
      const drawer = this.$('drawer');
      if (drawer.open) drawer.close();
    }

    switchTab(tab) {
      const tabs = ['overview', 'ports', 'files', 'logs'];
      for (const name of tabs) {
        const active = tab === name;
        const btn = this.$('tab-' + name);
        const panel = this.$('panel-' + name);
        if (btn) btn.setAttribute('aria-selected', String(active));
        if (panel) panel.hidden = !active;
      }
      if (tab === 'ports') {
        this.loadPorts();
      } else if (tab === 'files') {
        this.ensureFilesWidget();
      } else if (tab === 'logs' && !this.logsLoaded) {
        this.loadLogs();
      }
    }

    ensureFilesWidget() {
      if (!this.filesWidget && FilesUI && typeof FilesUI.mount === 'function') {
        const mountEl = this.$('shell-files-mount');
        if (mountEl) {
          this.filesWidget = FilesUI.mount(mountEl, {
            compact: true,
            initialPath: '/default',
            onToast: (msg, kind) => this.showToast(kind === 'error' ? 'danger' : 'ok', msg, ''),
          });
        }
      }
      if (this.filesWidget) {
        this.filesWidget.refresh();
      }
    }

    async loadPorts() {
      const listEl = this.$('ports-list');
      const modeNote = this.$('ports-mode-note');
      const errEl = this.$('ports-err');
      const shareManualBtn = this.$('btn-share-manual-port');
      const sharesSec = this.$('shares-section');
      const sharesList = this.$('shares-list');
      errEl.hidden = true;
      listEl.innerHTML = '<div class="note note-flush">正在扫描容器内监听端口…</div>';
      try {
        const res = await fetch('/cloud-api/v1/me/ports?' + AGENT_QUERY, {
          credentials: 'same-origin',
          cache: 'no-store',
        });
        if (!res.ok) {
          const parsed = await Common.parseApiError(res, '获取端口列表失败');
          errEl.textContent = parsed.error || '获取端口列表失败';
          errEl.hidden = false;
          listEl.innerHTML = '';
          return;
        }
        const data = await res.json();
        this.portsData = data;
        shareManualBtn.hidden = !data.sharingEnabled;

        if (data.mode === 'subdomain' || data.mode === 'local_subdomain') {
          modeNote.className = 'note';
          modeNote.textContent = '独立子域安全隔离模式（*.' + (data.previewBaseDomain || 'localhost') + '），完整支持 Vite/Next.js 根路径与 HMR。';
          modeNote.hidden = false;
        } else if (data.mode === 'path_fallback') {
          modeNote.className = 'note warn';
          modeNote.textContent = '当前为同域路径回退模式：若前端应用使用绝对路径（如 /assets/）导致 404，建议由管理员配置 --preview-base-domain 切换为独立子域。';
          modeNote.hidden = false;
        } else {
          modeNote.className = 'note warn';
          modeNote.textContent = '尚未配置预览泛域名（--preview-base-domain），且未开启同域路径回退。请联系管理员在 /admin#config 配置。';
          modeNote.hidden = false;
        }

        if (!data.running) {
          listEl.innerHTML = '<div class="note note-flush">实例当前未运行，无法扫描监听端口；也可在上方手动输入端口号（本人打开将自动唤醒实例）。</div>';
        } else if (!Array.isArray(data.ports) || data.ports.length === 0) {
          listEl.innerHTML = '<div class="note note-flush">暂未检测到用户应用监听端口（1024–65535）。在终端启动服务后点击「重新扫描」，或在上方手动输入端口号。</div>';
        } else {
          listEl.innerHTML = '';
          for (const p of data.ports) {
            const card = document.createElement('div');
            card.className = 'port-card';
            const meta = document.createElement('div');
            meta.className = 'port-meta';
            const num = document.createElement('div');
            num.className = 'port-num';
            num.textContent = ':' + p.port + (p.process ? ' · ' + p.process : '');
            meta.appendChild(num);
            if (p.command || p.address) {
              const cmd = document.createElement('div');
              cmd.className = 'port-cmd';
              cmd.textContent = p.command || p.address;
              cmd.title = p.command || p.address;
              meta.appendChild(cmd);
            }
            const actions = document.createElement('div');
            actions.className = 'port-actions';
            if (p.openUrl) {
              const openBtn = document.createElement('button');
              openBtn.type = 'button';
              openBtn.className = 'btn btn-sm btn-primary';
              openBtn.setAttribute('data-port-open', p.openUrl);
              openBtn.textContent = '打开 ↗';
              actions.appendChild(openBtn);
            }
            if (data.mode !== 'path_fallback' && p.pathFallbackUrl) {
              const pathBtn = document.createElement('button');
              pathBtn.type = 'button';
              pathBtn.className = 'btn btn-sm';
              pathBtn.setAttribute('data-port-open', p.pathFallbackUrl);
              pathBtn.title = '使用同域路径前缀直接打开';
              pathBtn.textContent = '路径 ↗';
              actions.appendChild(pathBtn);
            }
            if (data.sharingEnabled && data.mode !== 'unconfigured') {
              const sBtn = document.createElement('button');
              sBtn.type = 'button';
              sBtn.className = 'btn btn-sm';
              sBtn.setAttribute('data-port-share', String(p.port));
              sBtn.textContent = '分享';
              actions.appendChild(sBtn);
            }
            card.appendChild(meta);
            card.appendChild(actions);
            listEl.appendChild(card);
          }
        }

        const shares = Array.isArray(data.shares) ? data.shares : [];
        if (shares.length > 0) {
          sharesSec.hidden = false;
          sharesList.innerHTML = '';
          for (const s of shares) {
            const card = document.createElement('div');
            card.className = 'share-card';
            const meta = document.createElement('div');
            meta.className = 'share-meta';
            const title = document.createElement('div');
            title.className = 'port-num';
            title.textContent = ':' + s.port + (s.label ? ' · ' + s.label : '');
            const exp = document.createElement('div');
            exp.className = 'share-exp';
            exp.textContent = '到期：' + new Date(s.expiresAt).toLocaleString();
            meta.appendChild(title);
            meta.appendChild(exp);
            const revBtn = document.createElement('button');
            revBtn.type = 'button';
            revBtn.className = 'btn btn-sm btn-danger';
            revBtn.setAttribute('data-revoke-share', s.shareId);
            revBtn.textContent = '撤销';
            card.appendChild(meta);
            card.appendChild(revBtn);
            sharesList.appendChild(card);
          }
        } else {
          sharesSec.hidden = true;
          sharesList.innerHTML = '';
        }
      } catch (e) {
        errEl.textContent = '端口探测异常：' + (e && e.message ? e.message : String(e));
        errEl.hidden = false;
        listEl.innerHTML = '';
      }
    }

    parseManualPortInput() {
      const raw = (this.$('manual-port-input').value || '').trim();
      const port = Number(raw);
      if (!Number.isInteger(port) || port < 1024 || port > 65535) {
        this.$('ports-err').textContent = '请输入 1024–65535 之间的合法端口号';
        this.$('ports-err').hidden = false;
        return null;
      }
      if (port === 3080 || port === 30141 || port === 8799 || port === 49983) {
        this.$('ports-err').textContent = '端口 :' + port + ' 为平台内部保留端口，不可直接预览';
        this.$('ports-err').hidden = false;
        return null;
      }
      this.$('ports-err').hidden = true;
      return port;
    }

    async openManualPort() {
      const port = this.parseManualPortInput();
      if (!port) return;
      if (this.portsData && (this.portsData.mode === 'subdomain' || this.portsData.mode === 'local_subdomain')) {
        window.open('/preview/open?' + AGENT_QUERY + '&port=' + encodeURIComponent(String(port)), '_blank', 'noopener');
        return;
      }
      if (this.portsData && this.portsData.mode === 'path_fallback') {
        const prefix = AGENT_TYPE === 'pi'
          ? '/u/' + encodeURIComponent(TENANT_ID) + '/p/pi/' + encodeURIComponent(String(port)) + '/'
          : (AGENT_TYPE === 'superagent'
            ? '/u/' + encodeURIComponent(TENANT_ID) + '/p/superagent/' + encodeURIComponent(String(port)) + '/'
            : '/u/' + encodeURIComponent(TENANT_ID) + '/p/' + encodeURIComponent(String(port)) + '/');
        window.open(prefix, '_blank', 'noopener');
        return;
      }
      if (this.portsData && this.portsData.mode === 'unconfigured') {
        this.$('ports-err').textContent = '当前节点未配置预览域名，且未启用同域路径回退';
        this.$('ports-err').hidden = false;
        return;
      }
      try {
        const res = await fetch('/cloud-api/v1/me/ports/resolve', {
          method: 'POST',
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ agent: AGENT_TYPE, port }),
        });
        if (!res.ok) {
          const parsed = await Common.parseApiError(res, '解析端口预览地址失败');
          this.$('ports-err').textContent = parsed.error || '解析失败';
          this.$('ports-err').hidden = false;
          return;
        }
        const data = await res.json();
        if (!data.openUrl) {
          this.$('ports-err').textContent = '当前节点未配置预览域名，且未启用同域路径回退';
          this.$('ports-err').hidden = false;
          return;
        }
        window.open(data.openUrl, '_blank', 'noopener');
      } catch (e) {
        this.$('ports-err').textContent = '打开失败：' + (e && e.message ? e.message : String(e));
        this.$('ports-err').hidden = false;
      }
    }

    shareManualPort() {
      const port = this.parseManualPortInput();
      if (port) this.openShareCreator(port);
    }

    openShareCreator(port) {
      this.pendingSharePort = port;
      this.$('share-create-title').textContent = '为端口 :' + port + ' 生成临时分享链接';
      this.$('share-label-input').value = '';
      this.$('share-created-box').hidden = true;
      this.$('share-create-section').hidden = false;
    }

    async submitPreviewShare() {
      const port = this.pendingSharePort;
      if (!port) return;
      const ttl = this.$('share-ttl-select').value || '24h';
      const label = (this.$('share-label-input').value || '').trim();
      const errEl = this.$('ports-err');
      errEl.hidden = true;
      try {
        const res = await fetch('/cloud-api/v1/me/preview-shares', {
          method: 'POST',
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ agent: AGENT_TYPE, port, ttl, label }),
        });
        if (!res.ok) {
          const parsed = await Common.parseApiError(res, '生成分享链接失败');
          errEl.textContent = parsed.error || '生成分享链接失败';
          errEl.hidden = false;
          return;
        }
        const data = await res.json();
        this.$('share-created-url').value = data.shareUrl || '';
        this.$('share-created-box').hidden = false;
        this.showToast('ok', '临时分享链接已生成', '端口 :' + port + '（' + ttl + '）');
        this.loadPorts();
      } catch (e) {
        errEl.textContent = '生成分享失败：' + (e && e.message ? e.message : String(e));
        errEl.hidden = false;
      }
    }

    async revokePreviewShare(shareId) {
      try {
        const res = await fetch('/cloud-api/v1/me/preview-shares/' + encodeURIComponent(shareId), {
          method: 'DELETE',
          credentials: 'same-origin',
        });
        if (!res.ok) {
          const parsed = await Common.parseApiError(res, '撤销失败');
          this.showToast('danger', '撤销失败', parsed.error || '');
          return;
        }
        this.showToast('ok', '已撤销临时分享链接', '访客会话将立即失效');
        this.loadPorts();
      } catch (e) {
        this.showToast('danger', '撤销请求异常', e && e.message ? e.message : String(e));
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
        const res = await fetch('/cloud-api/v1/me/status?' + AGENT_QUERY, {
          credentials: 'same-origin',
          cache: 'no-store',
        });
        if (res.status === 401) {
          this.authExpired = true;
          this.showToast('danger', '登录会话已过期', '请重新登录以继续使用云端工作区。', {
            label: '重新登录',
            onClick: () => {
              const nextPath = (WORKSPACE_KIND === 'pi-roam' && !IS_COLLAB && window.location.pathname === '/')
                ? '/w/pi-roam'
                : (window.location.pathname + window.location.search);
              window.location.href = '/auth/login?next=' + encodeURIComponent(nextPath);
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
      const swSection = this.$('ws-switcher-section');
      if (swSection) {
        const hasPi = Boolean(s.piEnabled);
        const hasSA = Boolean(s.superAgentEnabled);
        swSection.hidden = !(hasPi || hasSA);
        const piWebChip = swSection.querySelector('[data-ws="pi-web"]');
        const piRoamChip = swSection.querySelector('[data-ws="pi-roam"]');
        const saChip = swSection.querySelector('[data-ws="superagent"]');
        if (piWebChip) piWebChip.hidden = !hasPi;
        if (piRoamChip) piRoamChip.hidden = !hasPi;
        if (saChip) saChip.hidden = !hasSA;
      }
      const state = s.state || 'stopped';
      if (state === 'running') {
        this.dismissedStoppedCycle = false;
        this.userInitiatedStop = false;
        const wakeDialog = this.$('wake-dialog');
        if (wakeDialog.open) wakeDialog.close();
      }

      const tokenQ = Common.computeQuotaState(s.llmTokensUsed, s.llmTokenQuota);
      const diskQ = this.diskData
        ? Common.computeQuotaState(this.diskData.usedBytes, this.diskData.quotaBytes)
        : Common.computeQuotaState(0, 0);

      // Pill dot + compact tag
      let dotLevel = 'ok';
      let tagText = '';
      if (state === 'stopped') {
        dotLevel = s.lastError ? 'danger' : '';
        tagText = '已休眠';
      } else if (state === 'starting' || state === 'stopping') {
        dotLevel = 'warn';
        tagText = state === 'starting' ? '启动中' : '停止中';
      } else if (tokenQ.ratio >= 1 || diskQ.ratio >= 1) {
        dotLevel = 'danger';
        tagText = '配额已满';
      } else if (tokenQ.ratio >= 0.8 || diskQ.ratio >= 0.8) {
        dotLevel = 'warn';
        tagText = '额度 ' + Math.round(Math.max(tokenQ.ratio, diskQ.ratio) * 100) + '%';
      } else if (s.activeTasks) {
        dotLevel = 'ok';
        tagText = '任务运行中';
      }
      this.updatePillIndicator(dotLevel, tagText);

      // Quota alert toasts (once per threshold per session)
      if (tokenQ.level === 'danger' && this.seenTokenAlertLevel < 2) {
        this.seenTokenAlertLevel = 2;
        this.showToast('danger', 'LLM Token 配额已用尽', '平台托管额度已达 100%，请联系管理员调整配额或在 DSH Settings → Models 中配置个人 BYOK 密钥。', {
          label: '查看详情',
          onClick: () => this.openDrawer(),
        });
      } else if (tokenQ.level === 'warn' && this.seenTokenAlertLevel < 1) {
        this.seenTokenAlertLevel = 1;
        this.showToast('warn', 'LLM Token 配额接近上限', '当前已使用 ' + tokenQ.pct + '% 平台额度，请注意合理规划或提前联系管理员扩容。');
      }

      // Drawer state badge & fields
      const badge = this.$('drawer-state-badge');
      badge.textContent = Common.stateLabel(state);
      badge.className = 'badge ' + (state === 'running' ? 'ok' : (state === 'starting' || state === 'stopping') ? 'warn' : s.lastError ? 'danger' : '');

      this.$('ov-driver').textContent = Common.driverLabel(s.driver);
      this.$('ov-sched').textContent = s.nextScheduledAt ? Common.formatTime(s.nextScheduledAt) : '无';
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
      this.$('ov-tokens').textContent = tokenQ.hasQuota
        ? tokenQ.used.toLocaleString() + ' / ' + tokenQ.quota.toLocaleString() + ' (' + tokenQ.pct + '%)'
        : tokenQ.used.toLocaleString() + '（无上限）';
      const tokenBar = this.$('ov-token-bar');
      tokenBar.style.width = tokenQ.barPct + '%';
      tokenBar.className = 'progress-bar' + (tokenQ.level ? ' ' + tokenQ.level : '');
      const tokenHint = this.$('ov-token-hint');
      if (tokenQ.level === 'danger') {
        tokenHint.className = 'note danger';
        tokenHint.textContent = '平台 LLM Token 额度已达上限，托管模型调用将被限流。可联系管理员扩容，或在 DSH 设置 → Models 中配置个人 BYOK 密钥。';
        tokenHint.hidden = false;
      } else if (tokenQ.level === 'warn') {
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
      if (this.tickTimer) clearInterval(this.tickTimer);
      this.tickTimer = setInterval(() => this.renderLiveTimers(), 1000);
    }

    renderLiveTimers() {
      const timers = Common.computeLiveTimers(this.statusData);
      if (!timers) return;
      this.$('ov-uptime').textContent = timers.uptimeText;
      this.$('ov-idle').textContent = timers.idleText;
    }

    openWakeOverlay(s) {
      const dlg = this.$('wake-dialog');
      if (dlg.open) return;
      const iconWrap = this.$('wake-icon');
      const sleepIcon = this.$('wake-icon-sleep');
      const errorIcon = this.$('wake-icon-error');
      const title = this.$('wake-title');
      const desc = this.$('wake-desc');
      const meta = this.$('wake-meta');
      const err = this.$('wake-err');
      const wakeBtn = this.$('btn-wake-now');
      const hasError = Boolean(s && s.lastError);

      if (iconWrap) iconWrap.classList.toggle('danger', hasError);
      if (sleepIcon) sleepIcon.hidden = hasError;
      if (errorIcon) errorIcon.hidden = !hasError;

      if (hasError) {
        if (title) title.textContent = '工作区实例异常停止';
        if (desc) desc.textContent = '当前云端实例因异常退出或失去响应已停止，你的所有文件、配置与历史对话均已安全保存在持久化数据卷中。';
      } else {
        if (title) title.textContent = '工作区已进入省电休眠';
        if (desc) desc.textContent = '当前云端实例因空闲已自动暂停释放资源，你的所有文件、配置与历史对话均已安全保存在持久化数据卷中。';
      }

      if (s && s.nextScheduledAt) {
        meta.textContent = '下次定时任务自动唤醒时间：' + Common.formatTime(s.nextScheduledAt);
        meta.hidden = false;
      } else {
        meta.hidden = true;
      }
      if (hasError) {
        err.textContent = '异常原因：' + s.lastError;
        err.hidden = false;
      } else {
        err.hidden = true;
      }
      wakeBtn.disabled = false;
      wakeBtn.textContent = hasError ? '重新启动工作区' : '立即唤醒工作区';
      dlg.showModal();
    }

    async wakeFromOverlay() {
      const btn = this.$('btn-wake-now');
      const err = this.$('wake-err');
      const isAbnormal = Boolean(this.statusData && this.statusData.lastError);
      btn.disabled = true;
      btn.textContent = isAbnormal ? '正在重启工作区…' : '正在唤醒工作区…';
      err.hidden = true;
      try {
        const res = await fetch('/cloud-api/v1/me/start?' + AGENT_QUERY, {
          method: 'POST',
          credentials: 'same-origin',
        });
        if (!res.ok) {
          const parsed = await Common.parseApiError(res, isAbnormal ? '重启失败，请稍后重试' : '唤醒失败，请稍后重试');
          err.textContent = Common.formatFriendlyWakeError(parsed.error, {
            emptyMessage: isAbnormal ? '重启失败，请稍后重试' : '唤醒失败，请稍后重试',
            capacityMessage: '当前节点并发工作区已达上限，请稍后再试或联系管理员。',
            prefix: '',
          });
          err.hidden = false;
          btn.disabled = false;
          btn.textContent = isAbnormal ? '重试启动' : '重试唤醒';
          return;
        }
        btn.textContent = '已就绪，正在刷新连接…';
        if (WORKSPACE_KIND === 'pi-roam' && !IS_COLLAB && window.location.pathname === '/') {
          window.location.assign('/w/pi-roam');
        } else {
          window.location.reload();
        }
      } catch (e) {
        err.textContent = '网络请求失败：' + (e && e.message ? e.message : String(e));
        err.hidden = false;
        btn.disabled = false;
        btn.textContent = isAbnormal ? '重试启动' : '重试唤醒';
      }
    }

    async loadDiskUsage(showFeedback) {
      const diskEl = this.$('ov-disk');
      const btn = this.$('btn-refresh-disk');
      diskEl.textContent = '统计中…';
      btn.disabled = true;
      try {
        const res = await fetch('/cloud-api/v1/me/disk-usage?' + AGENT_QUERY, {
          credentials: 'same-origin',
          cache: 'no-store',
        });
        if (!res.ok) {
          diskEl.textContent = '统计失败';
          return;
        }
        const d = await res.json();
        this.diskData = d;
        const diskQ = Common.computeQuotaState(d.usedBytes, d.quotaBytes);
        diskEl.textContent = diskQ.hasQuota
          ? Common.formatBytes(diskQ.used) + ' / ' + Common.formatBytes(diskQ.quota) + ' (' + (d.fileCount || 0) + ' 文件)'
          : Common.formatBytes(diskQ.used) + ' (' + (d.fileCount || 0) + ' 文件)';
        const bar = this.$('ov-disk-bar');
        bar.style.width = diskQ.barPct + '%';
        bar.className = 'progress-bar' + (diskQ.level ? ' ' + diskQ.level : '');
        const hint = this.$('ov-disk-hint');
        if (diskQ.level === 'danger') {
          hint.className = 'note danger';
          hint.textContent = '工作区磁盘已达配额上限，请清理冗余文件或联系管理员扩容。';
          hint.hidden = false;
          if (this.seenDiskAlertLevel < 2) {
            this.seenDiskAlertLevel = 2;
            this.showToast('danger', '工作区磁盘空间已满', '请清理工作区冗余文件或联系管理员扩容。');
          }
        } else if (diskQ.level === 'warn') {
          hint.className = 'note warn';
          hint.textContent = '工作区磁盘占用已超过 80%。';
          hint.hidden = false;
          if (this.seenDiskAlertLevel < 1) {
            this.seenDiskAlertLevel = 1;
            this.showToast('warn', '工作区磁盘空间接近上限', '当前磁盘使用率已达 ' + diskQ.pct + '%。');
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
        const url = '/cloud-api/v1/me/' + action + '?' + AGENT_QUERY + (force ? '&force=1' : '');
        const res = await fetch(url, { method: 'POST', credentials: 'same-origin' });
        if (res.status === 409) {
          this.pendingForceAction = action;
          this.$('force-text').textContent = '当前工作区存在运行中的 Agent、Job 或终端任务，直接' + map[action] + '将中断它们。确认要强制执行吗？';
          const forceBox = this.$('force-box');
          forceBox.hidden = false;
          this.$('action-msg').hidden = true;
          if (typeof forceBox.scrollIntoView === 'function') {
            requestAnimationFrame(() => forceBox.scrollIntoView({ block: 'nearest', behavior: 'smooth' }));
          }
          await this.pollStatus(true);
          return;
        }
        if (!res.ok) {
          const parsed = await Common.parseApiError(res, map[action] + '失败');
          this.setActionMsg('danger', parsed.error || (map[action] + '失败'));
          await this.pollStatus(true);
          return;
        }
        if (action === 'stop') {
          this.userInitiatedStop = true;
          this.setActionMsg('ok', '工作区已停止。如需继续使用，点击「启动」即可重新唤醒。');
        } else {
          this.setActionMsg('ok', '工作区已' + map[action] + '，正在同步连接…');
          if (action === 'restart' || action === 'start') {
            setTimeout(() => {
              if (WORKSPACE_KIND === 'pi-roam' && !IS_COLLAB && window.location.pathname === '/') {
                window.location.assign('/w/pi-roam');
              } else {
                window.location.reload();
              }
            }, 600);
          }
        }
        await this.pollStatus(true);
      } catch (e) {
        this.setActionMsg('danger', '请求失败：' + (e && e.message ? e.message : String(e)));
        await this.pollStatus(true);
      } finally {
        if (this.statusData) {
          const st = this.statusData.state || 'stopped';
          this.$('btn-start').disabled = st === 'running' || st === 'starting';
          this.$('btn-stop').disabled = st === 'stopped' || st === 'stopping';
          this.$('btn-restart').disabled = st === 'starting' || st === 'stopping';
        } else {
          this.$('btn-start').disabled = false;
          this.$('btn-stop').disabled = false;
          this.$('btn-restart').disabled = false;
        }
      }
    }

    async loadLogs() {
      const out = this.$('log-output');
      const note = this.$('log-note');
      const tail = this.$('log-tail').value || '200';
      out.textContent = '正在读取运行日志…';
      note.hidden = true;
      try {
        const res = await fetch('/cloud-api/v1/me/logs?' + AGENT_QUERY + '&tail=' + encodeURIComponent(tail), {
          credentials: 'same-origin',
          cache: 'no-store',
        });
        if (res.status === 403) {
          const parsed = await Common.parseApiError(res, '无权查看运行日志');
          this.lastLogsText = '';
          if (parsed.disabled === true || parsed.code === 'LOGS_DISABLED') {
            note.className = 'note warn';
            note.textContent = '管理员已关闭用户自助查看原始日志功能；你仍可使用上方「复制诊断信息」向管理员反馈问题。';
            note.hidden = false;
            out.textContent = '（未开放原始日志查看）';
            this.logsLoaded = true;
            return;
          }
          if (parsed.code === 'PASSWORD_CHANGE_REQUIRED') {
            note.className = 'note warn';
            note.textContent = '请先修改初始密码后再查看工作区日志。';
            note.hidden = false;
            out.textContent = '（需先完成初始密码修改）';
            return;
          }
          note.className = 'note danger';
          note.textContent = parsed.error || '无权查看运行日志';
          note.hidden = false;
          out.textContent = '';
          return;
        }
        if (!res.ok) {
          const parsed = await Common.parseApiError(res, '读取日志失败');
          note.className = 'note danger';
          note.textContent = parsed.error || '读取日志失败';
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
      const filename = 'dsh-cloud-' + TENANT_ID + '-' + AGENT_TYPE + '-' + new Date().toISOString().replace(/[:.]/g, '-') + '.log';
      Common.downloadTextFile(filename, this.lastLogsText);
    }

    async copyDiagnostics() {
      const text = Common.buildDiagnosticsSummary({
        tenant: TENANT_ID,
        status: this.statusData,
        disk: this.diskData,
        pageUrl: window.location.href,
      });
      await Common.copyToClipboard(text);
      const btn = this.$('btn-copy-diag');
      if (!btn.dataset.defaultLabel) btn.dataset.defaultLabel = btn.textContent;
      btn.textContent = '已复制 ✓';
      if (this.copyDiagTimer) clearTimeout(this.copyDiagTimer);
      this.copyDiagTimer = setTimeout(() => {
        this.copyDiagTimer = null;
        btn.textContent = btn.dataset.defaultLabel || '复制诊断信息';
      }, 2200);
    }

    submitLogout() {
      if (typeof Common.clearPiRoamBrowserAuth === 'function') {
        Common.clearPiRoamBrowserAuth();
      }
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
}
