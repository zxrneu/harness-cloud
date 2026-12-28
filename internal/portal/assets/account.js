// Portal /account workbench script (depends on /account/assets/cloud-common.js and account-backup.js).
(function () {
  'use strict';

  const Common = globalThis.DshCloudCommon;
  const USERNAME = (document.body && document.body.dataset.username) || '';
  const byId = (id) => document.getElementById(id);

  let mustChange = false;
  let piEnabled = false;
  let currentAgent = 'dsh';
  let statusData = null;
  let diskData = null;
  let lastLogsText = '';
  let toastTimer = null;
  let copyDiagTimer = null;

  function agentQuery() {
    return 'agent=' + encodeURIComponent(currentAgent);
  }

  // ---------- UI Helpers ----------
  function showMsg(el, kind, text) {
    el.className = 'alert ' + (kind === 'ok' ? 'alert-ok' : kind === 'warn' ? 'alert-warn' : 'alert-danger') + ' inline-msg';
    el.textContent = text;
    el.hidden = false;
  }

  function showToast(kind, text) {
    const el = byId('global-toast');
    el.className = 'alert ' + (kind === 'ok' ? 'alert-ok' : kind === 'warn' ? 'alert-warn' : 'alert-danger');
    el.textContent = text;
    el.hidden = false;
    if (toastTimer) clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { el.hidden = true; }, 5000);
  }

  function askConfirm(title, body, okLabel, danger) {
    return new Promise((resolve) => {
      const dlg = byId('confirm-dialog');
      byId('confirm-title').textContent = title;
      byId('confirm-body').textContent = body;
      const okBtn = byId('confirm-ok-btn');
      okBtn.textContent = okLabel || '确认继续';
      okBtn.className = 'btn ' + (danger === false ? 'btn-primary' : 'btn-danger');
      dlg.returnValue = '';
      const onClose = () => {
        dlg.removeEventListener('close', onClose);
        const confirmed = dlg.returnValue === 'confirm';
        dlg.returnValue = '';
        resolve(confirmed);
      };
      dlg.addEventListener('close', onClose);
      dlg.showModal();
    });
  }

  function syncMustChangeUI() {
    byId('force-change-banner').hidden = !mustChange;
    ['btn-open-workspace', 'btn-open-pi-web', 'btn-open-pi-roam'].forEach((id) => {
      const btn = byId(id);
      if (!btn) return;
      if (mustChange) {
        btn.setAttribute('aria-disabled', 'true');
        btn.setAttribute('tabindex', '-1');
        btn.style.pointerEvents = 'none';
        btn.style.opacity = '0.5';
      } else {
        btn.removeAttribute('aria-disabled');
        btn.removeAttribute('tabindex');
        btn.style.pointerEvents = '';
        btn.style.opacity = '';
      }
    });
  }

  function syncPiUI(enabled) {
    piEnabled = Boolean(enabled);
    const piWeb = byId('btn-open-pi-web');
    const piRoam = byId('btn-open-pi-roam');
    const tabs = byId('agent-tabs');
    const wsField = byId('default-workspace-field');
    const shareField = byId('pi-roam-sharing-field');
    if (piWeb) piWeb.hidden = !piEnabled;
    if (piRoam) piRoam.hidden = !piEnabled;
    if (tabs) tabs.hidden = !piEnabled;
    if (wsField) wsField.hidden = !piEnabled;
    if (shareField) shareField.hidden = !piEnabled;
    if (!piEnabled && currentAgent !== 'dsh') {
      setActiveAgent('dsh', false);
    }
  }

  function setActiveAgent(agent, reload) {
    const next = agent === 'pi' && piEnabled ? 'pi' : 'dsh';
    currentAgent = next;
    const tabs = byId('agent-tabs');
    if (tabs) {
      tabs.querySelectorAll('[data-agent]').forEach((btn) => {
        btn.setAttribute('aria-pressed', String(btn.dataset.agent === next));
      });
    }
    const heading = byId('backup-heading');
    const sub = byId('backup-sub');
    const dirCode = byId('backup-dir-code');
    if (next === 'pi') {
      if (heading) heading.textContent = 'Pi Agent (~/.pi) 数据备份与迁移';
      if (sub) sub.textContent = '导出或恢复 Pi Agent 的 ~/.pi 配置、技能与会话历史；操作前会自动静默停止运行中的 Pi 实例。';
      if (dirCode) dirCode.textContent = '~/.pi';
    } else {
      if (heading) heading.textContent = '$DSH_HOME 数据备份与迁移';
      if (sub) sub.textContent = '与 DeepSeek Harness 桌面端 ~/.dsh 100% 兼容。导出或恢复时会自动静默停止运行中的实例以确保数据一致性。';
      if (dirCode) dirCode.textContent = '~/.dsh';
    }
    if (reload) {
      loadStatus();
      loadDiskUsage();
    }
  }

  // ---------- Data Loaders ----------
  async function loadProfile() {
    const res = await fetch('/cloud-api/v1/me/profile', { credentials: 'same-origin' });
    if (res.status === 401) {
      window.location.href = '/auth/login?next=/account';
      return;
    }
    if (!res.ok) return;
    const data = await res.json();
    const p = data.profile || {};
    byId('display-name').value = p.displayName || '';
    byId('email').value = p.email || '';
    if (typeof p.piEnabled === 'boolean') {
      syncPiUI(p.piEnabled);
    }
    const wsSel = byId('default-workspace');
    if (wsSel && p.defaultWorkspace) {
      wsSel.value = p.defaultWorkspace;
    }
    const shareCb = byId('pi-roam-sharing');
    const shareHint = byId('pi-roam-sharing-hint');
    if (shareCb) {
      shareCb.checked = p.piRoamSharingEnabled !== false;
      const nodeAllowed = p.nodePiRoamSharingEnabled !== false;
      shareCb.disabled = !nodeAllowed;
      if (shareHint) {
        shareHint.textContent = nodeAllowed
          ? '关闭后将立即阻断外部与跨租户访问你的 Pi Roam 实例；修改昵称后重启 Pi 实例将同步到 Pi Roam。'
          : '管理员已全局关闭本节点的 Pi Roam 外部邀请协作功能。';
      }
    }
    const wsBtn = byId('btn-open-workspace');
    if (wsBtn && p.workspaceUrl) {
      wsBtn.href = p.workspaceUrl;
    }
    mustChange = Boolean(p.mustChangePassword);
    syncMustChangeUI();
  }

  function renderLiveTimers() {
    const timers = Common.computeLiveTimers(statusData, undefined, { emptyStateFallback: 'stopped' });
    if (!timers) return;
    byId('ws-uptime').textContent = timers.uptimeText;
    byId('ws-idle').textContent = timers.idleText;
  }

  async function loadStatus() {
    const res = await fetch('/cloud-api/v1/me/status?' + agentQuery(), { credentials: 'same-origin', cache: 'no-store' });
    if (!res.ok) return;
    const s = await res.json();
    statusData = s;
    if (typeof s.piEnabled === 'boolean') {
      syncPiUI(s.piEnabled);
    }

    const badge = byId('ws-state');
    badge.textContent = Common.stateLabel(s.state, 'stopped');
    badge.className = 'badge ' + (s.state === 'running' ? 'badge-ok' : (s.state === 'starting' || s.state === 'stopping') ? 'badge-warn' : s.lastError ? 'badge-danger' : '');

    byId('ws-driver').textContent = Common.driverLabel(s.driver);
    byId('ws-sched').textContent = s.nextScheduledAt ? Common.formatTime(s.nextScheduledAt) : '无';
    renderLiveTimers();

    // Activity breakdown
    const actEl = byId('ws-activity');
    if (s.state === 'running' && s.activity) {
      const a = s.activity;
      const items = [
        ['运行中 Agent', a.runningAgents || 0],
        ['排队任务', a.queuedAgents || 0],
        ['活跃 Job', a.activeJobs || 0],
        ['运行中终端', a.runningTerminals || 0],
      ];
      actEl.innerHTML = '';
      items.forEach(([label, val]) => {
        const chip = document.createElement('span');
        chip.className = 'chip' + (val > 0 ? ' is-active' : '');
        chip.textContent = `${label}: ${val}`;
        actEl.appendChild(chip);
      });
      actEl.hidden = false;
    } else {
      actEl.hidden = true;
    }

    // Last error
    const errEl = byId('ws-last-error');
    if (s.lastError) {
      errEl.textContent = '最近异常：' + s.lastError;
      errEl.hidden = false;
    } else {
      errEl.hidden = true;
    }

    // Tokens
    const tokenQ = Common.computeQuotaState(s.llmTokensUsed, s.llmTokenQuota);
    byId('ws-tokens').textContent = tokenQ.hasQuota
      ? `${tokenQ.used.toLocaleString()} / ${tokenQ.quota.toLocaleString()} (${tokenQ.pct}%)`
      : `${tokenQ.used.toLocaleString()}（无上限）`;
    const tBar = byId('ws-token-bar');
    tBar.style.width = tokenQ.barPct + '%';
    tBar.className = 'progress-bar' + (tokenQ.level ? ' is-' + tokenQ.level : '');
    const tHint = byId('ws-token-hint');
    if (tokenQ.level === 'danger') {
      tHint.textContent = '平台额度已用尽，可联系管理员扩容或在 DSH Settings → Models 配置个人 BYOK 密钥。';
      tHint.hidden = false;
    } else if (tokenQ.level === 'warn') {
      tHint.textContent = '平台额度使用已超过 80%，建议提前关注余量。';
      tHint.hidden = false;
    } else {
      tHint.hidden = true;
    }

    // Import limit hint
    const maxBytes = Number(s.maxImportArchiveBytes || 536870912);
    byId('import-limit-hint').textContent = `支持 .tar.gz / .tgz 归档，单次最大 ${Common.formatBytes(maxBytes)}`;

    // Buttons
    syncLifecycleButtons(s);

    // Logs availability banner
    const ln = byId('logs-notice');
    if (s.allowUserLogs === false) {
      ln.className = 'alert alert-warn';
      ln.dataset.reason = 'disabled';
      ln.textContent = '管理员已关闭原始日志查看功能；你仍可点击右上角「一键复制诊断摘要」反馈问题给管理员。';
      ln.hidden = false;
    } else if (ln.dataset.reason === 'disabled') {
      delete ln.dataset.reason;
      ln.hidden = true;
    }
  }

  async function loadDiskUsage() {
    byId('ws-disk').textContent = '统计中…';
    byId('btn-refresh-disk').disabled = true;
    try {
      const res = await fetch('/cloud-api/v1/me/disk-usage?' + agentQuery(), { credentials: 'same-origin', cache: 'no-store' });
      if (!res.ok) {
        byId('ws-disk').textContent = '统计失败';
        return;
      }
      const d = await res.json();
      diskData = d;
      const diskQ = Common.computeQuotaState(d.usedBytes, d.quotaBytes);
      byId('ws-disk').textContent = diskQ.hasQuota
        ? `${Common.formatBytes(diskQ.used)} / ${Common.formatBytes(diskQ.quota)}（${d.fileCount || 0} 文件）`
        : `${Common.formatBytes(diskQ.used)}（${d.fileCount || 0} 文件）`;
      const bar = byId('ws-disk-bar');
      bar.style.width = diskQ.barPct + '%';
      bar.className = 'progress-bar' + (diskQ.level ? ' is-' + diskQ.level : '');
      const hint = byId('ws-disk-hint');
      if (diskQ.level === 'danger') {
        hint.textContent = '磁盘已达配额上限，请清理冗余文件或联系管理员扩容。';
        hint.hidden = false;
      } else if (diskQ.level === 'warn') {
        hint.textContent = '磁盘空间占用已超过 80%。';
        hint.hidden = false;
      } else {
        hint.hidden = true;
      }
    } catch (_) {
      byId('ws-disk').textContent = '统计失败';
    } finally {
      byId('btn-refresh-disk').disabled = false;
    }
  }

  async function loadLogs() {
    const tail = byId('log-tail-select').value || '200';
    const out = byId('logs-output');
    const notice = byId('logs-notice');
    out.textContent = '正在加载运行日志…';
    notice.hidden = true;
    try {
      const res = await fetch('/cloud-api/v1/me/logs?' + agentQuery() + '&tail=' + encodeURIComponent(tail), {
        credentials: 'same-origin',
        cache: 'no-store',
      });
      if (res.status === 403) {
        const text = (await res.text()).trim();
        let parsed = null;
        if (text.startsWith('{')) {
          try { parsed = JSON.parse(text); } catch (_) {}
        }
        lastLogsText = '';
        if (parsed && parsed.disabled === true) {
          notice.className = 'alert alert-warn';
          notice.dataset.reason = 'disabled';
          notice.textContent = '管理员已关闭用户自助查看原始日志功能；你仍可点击「一键复制诊断摘要」向管理员反馈问题。';
          notice.hidden = false;
          out.textContent = '（未开放原始日志查看）';
          return;
        }
        delete notice.dataset.reason;
        if (text.toLowerCase().includes('password change required')) {
          notice.className = 'alert alert-warn';
          notice.textContent = '请先修改初始密码后再查看工作区日志。';
          notice.hidden = false;
          out.textContent = '（需先完成初始密码修改）';
          return;
        }
        const errMsg = (parsed && typeof parsed.error === 'string' && parsed.error.trim()) || text || '无权查看运行日志';
        notice.className = 'alert alert-danger';
        notice.textContent = errMsg;
        notice.hidden = false;
        out.textContent = '';
        return;
      }
      if (!res.ok) {
        delete notice.dataset.reason;
        notice.className = 'alert alert-danger';
        notice.textContent = (await res.text()).trim() || '读取日志失败';
        notice.hidden = false;
        out.textContent = '';
        return;
      }
      const data = await res.json();
      lastLogsText = data.logs || '';
      if (data.message) {
        delete notice.dataset.reason;
        notice.className = 'alert alert-warn';
        notice.textContent = data.message;
        notice.hidden = false;
      }
      out.textContent = lastLogsText || '（暂无输出日志）';
      out.scrollTop = out.scrollHeight;
    } catch (e) {
      delete notice.dataset.reason;
      notice.className = 'alert alert-danger';
      notice.textContent = '日志请求异常：' + (e && e.message ? e.message : String(e));
      notice.hidden = false;
    }
  }

  async function loadSessions() {
    const res = await fetch('/cloud-api/v1/me/sessions', { credentials: 'same-origin' });
    if (!res.ok) return;
    const data = await res.json();
    const list = byId('session-list');
    const sessions = data.sessions || [];
    if (sessions.length === 0) {
      list.innerHTML = '<p class="muted-text">暂无活跃会话</p>';
      return;
    }
    list.innerHTML = '';
    sessions.forEach((s) => {
      const item = document.createElement('div');
      item.className = 'session-item';
      const left = document.createElement('div');
      const ua = document.createElement('div');
      ua.className = 'session-ua';
      ua.textContent = s.userAgent || '未知浏览器/客户端';
      if (s.isCurrent) {
        const b = document.createElement('span');
        b.className = 'badge badge-ok';
        b.style.marginLeft = '0.5rem';
        b.textContent = '当前设备';
        ua.appendChild(b);
      }
      if (s.rememberMe) {
        const b = document.createElement('span');
        b.className = 'badge';
        b.style.marginLeft = '0.4rem';
        b.textContent = '记住我';
        ua.appendChild(b);
      }
      const meta = document.createElement('div');
      meta.className = 'session-meta';
      meta.textContent = `IP: ${s.ipAddr || '—'} · 最近活跃: ${Common.formatTime(s.lastSeenAt)} · 过期时间: ${Common.formatTime(s.expiresAt)}`;
      left.appendChild(ua);
      left.appendChild(meta);

      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'btn btn-secondary btn-sm';
      btn.textContent = s.isCurrent ? '退出此设备' : '下线';
      btn.addEventListener('click', async () => {
        btn.disabled = true;
        try {
          const r = await fetch('/cloud-api/v1/me/sessions/' + encodeURIComponent(s.sessionId), {
            method: 'DELETE',
            credentials: 'same-origin',
          });
          if (r.ok) {
            if (s.isCurrent) {
              window.location.href = '/auth/login';
              return;
            }
            showToast('ok', '已下线指定设备');
            loadSessions();
          } else {
            showToast('err', (await r.text()).trim() || '下线失败');
          }
        } catch (e) {
          showToast('err', '下线请求失败：' + (e && e.message ? e.message : String(e)));
        } finally {
          btn.disabled = false;
        }
      });

      item.appendChild(left);
      item.appendChild(btn);
      list.appendChild(item);
    });
  }

  // ---------- Lifecycle Actions ----------
  function syncLifecycleButtons(s) {
    if (!s) {
      byId('btn-ws-start').disabled = false;
      byId('btn-ws-stop').disabled = false;
      byId('btn-ws-restart').disabled = false;
      return;
    }
    byId('btn-ws-start').disabled = s.state === 'running' || s.state === 'starting';
    byId('btn-ws-stop').disabled = s.state === 'stopped' || s.state === 'stopping';
    byId('btn-ws-restart').disabled = s.state === 'starting' || s.state === 'stopping';
  }

  async function runLifecycle(action, force) {
    const labels = { start: '启动', stop: '停止', restart: '重启' };
    const label = labels[action] || action;
    byId('btn-ws-start').disabled = true;
    byId('btn-ws-stop').disabled = true;
    byId('btn-ws-restart').disabled = true;
    let retrying = false;
    try {
      const url = `/cloud-api/v1/me/${action}?` + agentQuery() + (force ? '&force=1' : '');
      const r = await fetch(url, { method: 'POST', credentials: 'same-origin' });
      if (r.status === 409 && !force) {
        const act = statusData && statusData.activity;
        const detail = act
          ? `（运行中 Agent: ${act.runningAgents || 0}，排队: ${act.queuedAgents || 0}，活跃 Job: ${act.activeJobs || 0}，终端: ${act.runningTerminals || 0}）`
          : '';
        const ok = await askConfirm(
          `检测到活跃任务，是否强制${label}？`,
          `当前工作区仍有正在执行的任务${detail}。强制${label}将会立即中断这些任务。`,
          `强制${label}`,
          true
        );
        if (ok) {
          retrying = true;
          return await runLifecycle(action, true);
        }
        await loadStatus();
        return;
      }
      if (r.ok) {
        showToast('ok', `工作区已${label}`);
        await loadStatus();
      } else {
        const errText = (await r.text()).trim();
        showToast('err', errText || (r.status === 401 ? '登录会话已过期，请重新登录' : `${label}失败`));
        await loadStatus();
      }
    } catch (e) {
      showToast('err', `${label}请求失败：` + (e && e.message ? e.message : String(e)));
      try {
        await loadStatus();
      } catch (_) {
        // Restore buttons in finally using cached statusData.
      }
    } finally {
      if (!retrying) {
        syncLifecycleButtons(statusData);
      }
    }
  }

  // ---------- Event Wiring ----------
  byId('profile-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    const submitBtn = e.submitter || form.querySelector('button[type="submit"]');
    if (submitBtn) submitBtn.disabled = true;
    try {
      const payload = {
        displayName: byId('display-name').value,
        email: byId('email').value,
      };
      const wsSel = byId('default-workspace');
      if (piEnabled && wsSel && wsSel.value) {
        payload.defaultWorkspace = wsSel.value;
      }
      const shareCb = byId('pi-roam-sharing');
      if (piEnabled && shareCb && !shareCb.disabled) {
        payload.piRoamSharingEnabled = Boolean(shareCb.checked);
      }
      const r = await fetch('/cloud-api/v1/me/profile', {
        method: 'PATCH',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (r.ok) {
        const updated = await r.json().catch(() => null);
        if (updated && updated.profile && updated.profile.workspaceUrl) {
          byId('btn-open-workspace').href = updated.profile.workspaceUrl;
        }
        const okMsg = updated && updated.piRestartRecommended
          ? '个人资料已保存；Pi 实例正在运行，重启 Pi 实例后将同步新昵称到 Pi Roam'
          : '个人资料已保存';
        showMsg(byId('profile-msg'), 'ok', okMsg);
      } else {
        showMsg(byId('profile-msg'), 'err', (await r.text()).trim() || '保存失败');
      }
    } catch (err) {
      showMsg(byId('profile-msg'), 'err', '保存请求失败：' + (err && err.message ? err.message : String(err)));
    } finally {
      if (submitBtn) submitBtn.disabled = false;
    }
  });

  byId('password-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    const submitBtn = e.submitter || form.querySelector('button[type="submit"]');
    if (submitBtn) submitBtn.disabled = true;
    try {
      const r = await fetch('/cloud-api/v1/me/password', {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          currentPassword: byId('current-password').value,
          newPassword: byId('new-password').value,
          confirmPassword: byId('confirm-password').value,
        }),
      });
      if (r.ok) {
        form.reset();
        mustChange = false;
        syncMustChangeUI();
        showMsg(byId('password-msg'), 'ok', '密码已更新，其他设备会话已自动下线');
        loadSessions();
      } else {
        showMsg(byId('password-msg'), 'err', (await r.text()).trim() || '密码更新失败');
      }
    } catch (err) {
      showMsg(byId('password-msg'), 'err', '密码更新请求失败：' + (err && err.message ? err.message : String(err)));
    } finally {
      if (submitBtn) submitBtn.disabled = false;
    }
  });

  byId('btn-revoke-others').addEventListener('click', async () => {
    const btn = byId('btn-revoke-others');
    btn.disabled = true;
    try {
      const r = await fetch('/cloud-api/v1/me/sessions/revoke-others', { method: 'POST', credentials: 'same-origin' });
      if (r.ok) {
        const d = await r.json();
        showToast('ok', `已下线 ${d.revoked || 0} 个其他设备`);
        loadSessions();
      } else {
        showToast('err', (await r.text()).trim() || '下线其他设备失败');
      }
    } catch (err) {
      showToast('err', '下线其他设备请求失败：' + (err && err.message ? err.message : String(err)));
    } finally {
      btn.disabled = false;
    }
  });

  byId('btn-logout-all').addEventListener('click', async () => {
    const ok = await askConfirm(
      '确认退出全部设备？',
      '所有已登录浏览器和设备会话都将立即失效，当前页面也将返回登录页。',
      '退出全部设备',
      true
    );
    if (!ok) return;
    const btn = byId('btn-logout-all');
    btn.disabled = true;
    try {
      const r = await fetch('/cloud-api/v1/me/logout-all', { method: 'POST', credentials: 'same-origin' });
      if (r.ok) {
        window.location.href = '/auth/login';
        return;
      }
      showToast('err', (await r.text()).trim() || '退出全部设备失败');
    } catch (err) {
      showToast('err', '退出全部设备请求失败：' + (err && err.message ? err.message : String(err)));
    } finally {
      btn.disabled = false;
    }
  });

  const agentTabs = byId('agent-tabs');
  if (agentTabs) {
    agentTabs.querySelectorAll('[data-agent]').forEach((btn) => {
      btn.addEventListener('click', () => setActiveAgent(btn.dataset.agent, true));
    });
  }

  byId('btn-refresh-status').addEventListener('click', loadStatus);
  byId('btn-refresh-disk').addEventListener('click', loadDiskUsage);
  byId('btn-ws-start').addEventListener('click', () => runLifecycle('start', false));
  byId('btn-ws-restart').addEventListener('click', () => runLifecycle('restart', false));
  byId('btn-ws-stop').addEventListener('click', () => runLifecycle('stop', false));

  byId('btn-refresh-logs').addEventListener('click', loadLogs);
  byId('log-tail-select').addEventListener('change', loadLogs);
  byId('btn-download-logs').addEventListener('click', () => {
    if (!lastLogsText) {
      showToast('warn', '请先加载运行日志');
      return;
    }
    const filename = `dsh-cloud-${USERNAME}-${currentAgent}-${new Date().toISOString().replace(/[:.]/g, '-')}.log`;
    Common.downloadTextFile(filename, lastLogsText);
  });

  byId('btn-copy-diag').addEventListener('click', async () => {
    const text = Common.buildDiagnosticsSummary({
      tenant: USERNAME,
      status: statusData,
      disk: diskData,
    });
    await Common.copyToClipboard(text);
    const btn = byId('btn-copy-diag');
    if (!btn.dataset.defaultLabel) btn.dataset.defaultLabel = btn.textContent;
    btn.textContent = '已复制 ✓';
    if (copyDiagTimer) clearTimeout(copyDiagTimer);
    copyDiagTimer = setTimeout(() => {
      copyDiagTimer = null;
      btn.textContent = btn.dataset.defaultLabel || '一键复制诊断摘要';
    }, 2200);
  });

  if (globalThis.DshAccountBackup) {
    globalThis.DshAccountBackup.initBackupSection({
      username: USERNAME,
      byId: byId,
      showMsg: showMsg,
      askConfirm: askConfirm,
      getMaxImportArchiveBytes: () => Number((statusData && statusData.maxImportArchiveBytes) || 536870912),
      getAgent: () => currentAgent,
      loadStatus: loadStatus,
      loadDiskUsage: loadDiskUsage,
    });
  }

  Common.bindThemeSwitcher();
  setInterval(renderLiveTimers, 1000);
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden) loadStatus();
  });
  if (new URLSearchParams(window.location.search).get('piUnavailable') === '1') {
    showToast('warn', '当前节点未启用或不支持 Pi Agent 工作区，请使用 DeepSeek Harness 或联系管理员。');
  }
  Promise.all([loadProfile(), loadStatus(), loadDiskUsage(), loadSessions()]);
})();
