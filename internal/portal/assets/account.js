// Portal /account workbench script (depends on /account/assets/cloud-common.js and account-backup.js).
(function () {
  'use strict';

  const Common = globalThis.DshCloudCommon;
  const USERNAME = (document.body && document.body.dataset.username) || '';
  const byId = (id) => document.getElementById(id);

  let mustChange = false;
  let piEnabled = false;
  let superAgentEnabled = false;
  let superAgentLoaded = false;
  let currentAgent = 'dsh';
  let agentGen = 0;
  let statusAbort = null;
  let diskAbort = null;
  let logsAbort = null;
  let statusData = null;
  let diskData = null;
  let lastLogsText = '';
  let toastTimer = null;
  let copyDiagTimer = null;

  function agentQuery() {
    return 'agent=' + encodeURIComponent(currentAgent);
  }

  function isAbortError(err) {
    return Boolean(err && (err.name === 'AbortError' || err.code === 20));
  }

  function redirectToLogin() {
    window.location.href = '/auth/login?next=/account';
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

  let superAgentSettingsState = null;
  let lastGeneratedSecretRaw = '';
  let backupController = null;

  function applyLinkDisabled(el, disabled) {
    if (!el) return;
    if (disabled) {
      el.setAttribute('aria-disabled', 'true');
      el.setAttribute('tabindex', '-1');
      el.style.pointerEvents = 'none';
      el.style.opacity = '0.5';
    } else {
      el.removeAttribute('aria-disabled');
      el.removeAttribute('tabindex');
      el.style.pointerEvents = '';
      el.style.opacity = '';
    }
  }

  function syncMustChangeUI() {
    byId('force-change-banner').hidden = !mustChange;
    ['btn-open-workspace', 'btn-open-pi-web', 'btn-open-pi-roam', 'btn-open-superagent', 'btn-sa-card-open'].forEach((id) => {
      applyLinkDisabled(byId(id), mustChange);
    });
    const sharedList = byId('shared-sa-list');
    if (sharedList) {
      sharedList.querySelectorAll('a').forEach((a) => applyLinkDisabled(a, mustChange));
    }
  }

  function syncAgentAvailabilityUI(piOn, saOn) {
    if (typeof piOn === 'boolean') piEnabled = piOn;
    if (typeof saOn === 'boolean') superAgentEnabled = saOn;
    const piWeb = byId('btn-open-pi-web');
    const piRoam = byId('btn-open-pi-roam');
    const saBtn = byId('btn-open-superagent');
    const tabs = byId('agent-tabs');
    const wsField = byId('default-workspace-field');
    const shareField = byId('pi-roam-sharing-field');
    const saCard = byId('superagent-card');
    if (piWeb) piWeb.hidden = !piEnabled;
    if (piRoam) piRoam.hidden = !piEnabled;
    if (saBtn) saBtn.hidden = !superAgentEnabled;
    if (tabs) {
      tabs.hidden = !(piEnabled || superAgentEnabled);
      const piTab = tabs.querySelector('[data-agent="pi"]');
      const saTab = tabs.querySelector('[data-agent="superagent"]');
      if (piTab) piTab.hidden = !piEnabled;
      if (saTab) saTab.hidden = !superAgentEnabled;
    }
    if (wsField) wsField.hidden = !(piEnabled || superAgentEnabled);
    const optPiWeb = byId('opt-ws-pi-web');
    const optPiRoam = byId('opt-ws-pi-roam');
    const optSA = byId('opt-ws-superagent');
    if (optPiWeb) optPiWeb.hidden = !piEnabled;
    if (optPiRoam) optPiRoam.hidden = !piEnabled;
    if (optSA) optSA.hidden = !superAgentEnabled;
    if (shareField) shareField.hidden = !piEnabled;
    if (saCard) saCard.hidden = !superAgentEnabled;
    if (superAgentEnabled && !superAgentLoaded && !mustChange) {
      loadSuperAgentPanel();
    }
    if ((!piEnabled && currentAgent === 'pi') || (!superAgentEnabled && currentAgent === 'superagent')) {
      setActiveAgent('dsh', false);
    }
  }

  function syncPiUI(enabled) {
    syncAgentAvailabilityUI(Boolean(enabled), undefined);
  }

  function setActiveAgent(agent, reload) {
    const next = (agent === 'pi' && piEnabled) ? 'pi' : (agent === 'superagent' && superAgentEnabled) ? 'superagent' : 'dsh';
    const changed = next !== currentAgent;
    currentAgent = next;
    if (changed) {
      agentGen += 1;
      if (statusAbort) { statusAbort.abort(); statusAbort = null; }
      if (diskAbort) { diskAbort.abort(); diskAbort = null; }
      if (logsAbort) { logsAbort.abort(); logsAbort = null; }
      statusData = null;
      diskData = null;
      lastLogsText = '';
      if (backupController && typeof backupController.resetSelection === 'function') {
        backupController.resetSelection();
      }
      const out = byId('logs-output');
      const notice = byId('logs-notice');
      if (out) out.textContent = '点击「加载/刷新日志」查看本人实例最近输出…';
      if (notice) {
        delete notice.dataset.reason;
        notice.hidden = true;
      }
    }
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
    } else if (next === 'superagent') {
      if (heading) heading.textContent = 'SuperAgent (~/.dsh + stateDir) 数据备份与迁移';
      if (sub) sub.textContent = '导出或恢复 SuperAgent 状态（~/.dsh 下的 Tickets、游标、配置与规则）。提示：容器内 gh/glab/lark-cli 登录凭据独立存放于 ~/.config 与 ~/.lark-cli*，不包含在此归档中。';
      if (dirCode) dirCode.textContent = '~/.dsh (superagent)';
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

  function renderSharedSuperAgents(list) {
    const card = byId('shared-superagents-card');
    const mount = byId('shared-sa-list');
    if (!card || !mount) return;
    if (!Array.isArray(list) || list.length === 0) {
      card.hidden = true;
      mount.innerHTML = '';
      return;
    }
    card.hidden = false;
    mount.innerHTML = '';
    list.forEach((item) => {
      const row = document.createElement('div');
      row.className = 'session-item';
      const left = document.createElement('div');
      const strong = document.createElement('strong');
      strong.textContent = item.tenantId + (item.ownerDisplayName ? ' (' + item.ownerDisplayName + ')' : '');
      const meta = document.createElement('div');
      meta.className = 'muted-text';
      meta.textContent = '角色：' + item.role + ' · 状态：' + Common.stateLabel(item.state, 'stopped') + (item.keepAlive ? ' · 常驻' : '');
      left.appendChild(strong);
      left.appendChild(meta);
      const link = document.createElement('a');
      link.className = 'btn btn-primary btn-sm';
      link.href = item.path || ('/s/' + encodeURIComponent(item.tenantId) + '/');
      link.textContent = '打开面板';
      applyLinkDisabled(link, mustChange);
      row.appendChild(left);
      row.appendChild(link);
      mount.appendChild(row);
    });
  }

  function applySecretBadge(id, configured, configuredLabel, unsetLabel) {
    const el = byId(id);
    if (!el) return;
    el.className = configured ? 'badge badge-ok' : 'badge';
    el.textContent = configured ? configuredLabel : unsetLabel;
  }

  async function loadSuperAgentPanel() {
    try {
      const [sRes, cRes] = await Promise.all([
        fetch('/cloud-api/v1/me/superagent/settings', { credentials: 'same-origin' }),
        fetch('/cloud-api/v1/me/superagent/collaborators', { credentials: 'same-origin' }),
      ]);
      if (sRes.status === 401 || cRes.status === 401) {
        redirectToLogin();
        return;
      }
      if (sRes.ok) {
        superAgentLoaded = true;
        const sd = await sRes.json();
        const st = sd.settings || {};
        superAgentSettingsState = st;
        const ka = byId('sa-keep-alive');
        const wh = byId('sa-webhook-enabled');
        if (ka) ka.checked = Boolean(st.keepAlive);
        if (wh) wh.checked = Boolean(st.webhookEnabled);
        const kaHint = byId('sa-keep-alive-hint');
        if (kaHint) {
          if (Number(st.maxKeepAlive) > 0) {
            kaHint.textContent = `当前节点全局常驻上限：${st.maxKeepAlive} 个 SuperAgent 实例。`;
            kaHint.hidden = false;
          } else {
            kaHint.hidden = true;
          }
        }
        if (byId('sa-gh-url')) byId('sa-gh-url').textContent = st.githubWebhookUrl || '—';
        if (byId('sa-gl-url')) byId('sa-gl-url').textContent = st.gitlabWebhookUrl || '—';
        if (byId('sa-fs-url')) byId('sa-fs-url').textContent = st.feishuWebhookUrl || '—';
        applySecretBadge('sa-gh-status', Boolean(st.hasGitHubWebhookSecret), '已配置 Secret', '未配置 Secret');
        applySecretBadge('sa-gl-status', Boolean(st.hasGitLabWebhookSecret), '已配置 Token', '未配置 Token');
        applySecretBadge('sa-fs-tok-status', Boolean(st.hasFeishuVerificationToken), '已配置 Token', '未配置 Token');
        applySecretBadge('sa-fs-enc-status', Boolean(st.hasFeishuEncryptKey), '已配置 Encrypt Key', '未配置 Encrypt Key');
        if (byId('sa-last-wh')) {
          byId('sa-last-wh').textContent = st.lastWebhookAt
            ? `${Common.formatTime(st.lastWebhookAt)} (${st.lastWebhookSource || ''}/${st.lastWebhookEvent || ''})`
            : '无';
        }
      }
      if (cRes.ok) {
        const cd = await cRes.json();
        renderSuperAgentCollaborators(cd.collaborators || []);
      }
    } catch (_) {}
  }

  function renderSuperAgentCollaborators(list) {
    const mount = byId('sa-collab-list');
    if (!mount) return;
    mount.innerHTML = '';
    if (!Array.isArray(list) || list.length === 0) {
      const p = document.createElement('p');
      p.className = 'muted-text';
      p.textContent = '尚未添加任何协作者。';
      mount.appendChild(p);
      return;
    }
    list.forEach((c) => {
      const row = document.createElement('div');
      row.className = 'session-item';
      const left = document.createElement('div');
      const strong = document.createElement('strong');
      strong.textContent = c.username + (c.displayName ? ' (' + c.displayName + ')' : '');
      const meta = document.createElement('div');
      meta.className = 'muted-text';
      meta.textContent = '角色：' + c.role + (c.addedBy ? ' · 添加人：' + c.addedBy : '');
      left.appendChild(strong);
      left.appendChild(meta);
      const rmBtn = document.createElement('button');
      rmBtn.type = 'button';
      rmBtn.className = 'btn btn-danger btn-sm';
      rmBtn.textContent = '移除';
      rmBtn.addEventListener('click', async () => {
        rmBtn.disabled = true;
        try {
          const res = await fetch('/cloud-api/v1/me/superagent/collaborators/' + encodeURIComponent(c.username), {
            method: 'DELETE',
            credentials: 'same-origin',
          });
          if (res.status === 401) {
            redirectToLogin();
            return;
          }
          if (res.ok) {
            showToast('ok', '已移除协作者 ' + c.username + ' 并吊销其活跃连接');
            loadSuperAgentPanel();
          } else {
            const err = await Common.parseApiError(res, '移除失败');
            showToast('err', err.error || '移除失败');
          }
        } catch (e) {
          showToast('err', '移除协作者失败：' + (e && e.message ? e.message : String(e)));
        } finally {
          rmBtn.disabled = false;
        }
      });
      row.appendChild(left);
      row.appendChild(rmBtn);
      mount.appendChild(row);
    });
  }

  async function saveSuperAgentSettings(extra, triggerBtn) {
    const ka = byId('sa-keep-alive');
    const wh = byId('sa-webhook-enabled');
    const payload = Object.assign({
      keepAlive: ka ? ka.checked : false,
      webhookEnabled: wh ? wh.checked : false,
      startIfKeepAlive: Boolean(ka && ka.checked),
    }, extra || {});
    if (triggerBtn) triggerBtn.disabled = true;
    try {
      const res = await fetch('/cloud-api/v1/me/superagent/settings', {
        method: 'PUT',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (res.status === 401) {
        redirectToLogin();
        return false;
      }
      if (!res.ok) {
        const err = await Common.parseApiError(res, '保存 SuperAgent 设置失败');
        showMsg(byId('sa-msg'), 'err', err.error || '保存失败');
        return false;
      }
      const data = await res.json();
      const st = data.settings || {};
      showMsg(byId('sa-msg'), 'ok', 'SuperAgent 设置已保存');
      const genBox = byId('sa-gen-secret-box');
      const genText = byId('sa-gen-secret-text');
      if (genBox && genText) {
        const lines = [];
        const rawSecrets = [];
        if (st.generatedGitHubWebhookSecret) {
          lines.push('新 GitHub Webhook Secret（仅展示一次）：' + st.generatedGitHubWebhookSecret);
          rawSecrets.push(st.generatedGitHubWebhookSecret);
        }
        if (st.generatedGitLabWebhookSecret) {
          lines.push('新 GitLab Webhook Token（仅展示一次）：' + st.generatedGitLabWebhookSecret);
          rawSecrets.push(st.generatedGitLabWebhookSecret);
        }
        if (st.generatedFeishuVerificationToken) {
          lines.push('新飞书 Verification Token（仅展示一次）：' + st.generatedFeishuVerificationToken);
          rawSecrets.push(st.generatedFeishuVerificationToken);
        }
        if (st.generatedFeishuEncryptKey) {
          lines.push('新飞书 Encrypt Key（仅展示一次）：' + st.generatedFeishuEncryptKey);
          rawSecrets.push(st.generatedFeishuEncryptKey);
        }
        if (lines.length > 0) {
          lastGeneratedSecretRaw = rawSecrets.join('\n');
          genText.textContent = lines.join('\n');
          genBox.hidden = false;
        }
      }
      loadSuperAgentPanel();
      loadStatus();
      return true;
    } catch (e) {
      showMsg(byId('sa-msg'), 'err', '保存 SuperAgent 设置请求失败：' + (e && e.message ? e.message : String(e)));
      return false;
    } finally {
      if (triggerBtn) triggerBtn.disabled = false;
    }
  }

  // ---------- Data Loaders ----------
  async function loadProfile() {
    try {
      const res = await fetch('/cloud-api/v1/me/profile', { credentials: 'same-origin' });
      if (res.status === 401) {
        redirectToLogin();
        return;
      }
      if (!res.ok) {
        const err = await Common.parseApiError(res, '加载个人资料失败');
        showToast('err', err.error || '加载个人资料失败');
        return;
      }
      const data = await res.json();
      const p = data.profile || {};
      byId('display-name').value = p.displayName || '';
      byId('email').value = p.email || '';
      if (typeof p.piEnabled === 'boolean' || typeof p.superAgentEnabled === 'boolean') {
        syncAgentAvailabilityUI(p.piEnabled, p.superAgentEnabled);
      }
      renderSharedSuperAgents(p.sharedSuperAgents || []);
      const wsSel = byId('default-workspace');
      if (wsSel && p.defaultWorkspace) {
        wsSel.value = p.defaultWorkspace;
      }
      const shareCb = byId('pi-roam-sharing');
      const shareHint = byId('pi-roam-sharing-hint');
      if (shareCb) {
        shareCb.checked = Boolean(p.piRoamSharingEnabled);
        const nodeAllowed = Boolean(p.nodePiRoamSharingEnabled);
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
    } catch (e) {
      if (isAbortError(e)) return;
      showToast('err', '加载个人资料失败：' + (e && e.message ? e.message : String(e)));
    }
  }

  function renderLiveTimers() {
    const timers = Common.computeLiveTimers(statusData, undefined, { emptyStateFallback: 'stopped' });
    if (!timers) return;
    byId('ws-uptime').textContent = timers.uptimeText;
    byId('ws-idle').textContent = timers.idleText;
  }

  async function loadStatus() {
    const gen = agentGen;
    if (statusAbort) statusAbort.abort();
    const ctrl = new AbortController();
    statusAbort = ctrl;
    try {
      const res = await fetch('/cloud-api/v1/me/status?' + agentQuery(), {
        credentials: 'same-origin',
        cache: 'no-store',
        signal: ctrl.signal,
      });
      if (gen !== agentGen) return;
      if (res.status === 401) {
        redirectToLogin();
        return;
      }
      if (!res.ok) {
        const err = await Common.parseApiError(res, '刷新工作区状态失败');
        showToast('err', err.error || '刷新工作区状态失败');
        return;
      }
      const s = await res.json();
      if (gen !== agentGen) return;
      statusData = s;
      if (typeof s.piEnabled === 'boolean' || typeof s.superAgentEnabled === 'boolean') {
        syncAgentAvailabilityUI(s.piEnabled, s.superAgentEnabled);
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
    } catch (e) {
      if (isAbortError(e) || gen !== agentGen) return;
      showToast('err', '刷新工作区状态失败：' + (e && e.message ? e.message : String(e)));
    } finally {
      if (statusAbort === ctrl) statusAbort = null;
    }
  }

  async function loadDiskUsage() {
    const gen = agentGen;
    if (diskAbort) diskAbort.abort();
    const ctrl = new AbortController();
    diskAbort = ctrl;
    byId('ws-disk').textContent = '统计中…';
    byId('btn-refresh-disk').disabled = true;
    try {
      const res = await fetch('/cloud-api/v1/me/disk-usage?' + agentQuery(), {
        credentials: 'same-origin',
        cache: 'no-store',
        signal: ctrl.signal,
      });
      if (gen !== agentGen) return;
      if (res.status === 401) {
        redirectToLogin();
        return;
      }
      if (!res.ok) {
        byId('ws-disk').textContent = '统计失败';
        return;
      }
      const d = await res.json();
      if (gen !== agentGen) return;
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
    } catch (e) {
      if (isAbortError(e) || gen !== agentGen) return;
      byId('ws-disk').textContent = '统计失败';
    } finally {
      if (diskAbort === ctrl) {
        diskAbort = null;
        byId('btn-refresh-disk').disabled = false;
      }
    }
  }

  async function loadLogs() {
    const gen = agentGen;
    if (logsAbort) logsAbort.abort();
    const ctrl = new AbortController();
    logsAbort = ctrl;
    const tail = byId('log-tail-select').value || '200';
    const out = byId('logs-output');
    const notice = byId('logs-notice');
    out.textContent = '正在加载运行日志…';
    notice.hidden = true;
    try {
      const res = await fetch('/cloud-api/v1/me/logs?' + agentQuery() + '&tail=' + encodeURIComponent(tail), {
        credentials: 'same-origin',
        cache: 'no-store',
        signal: ctrl.signal,
      });
      if (gen !== agentGen) return;
      if (res.status === 401) {
        redirectToLogin();
        return;
      }
      if (res.status === 403) {
        const err = await Common.parseApiError(res, '无权查看运行日志');
        if (gen !== agentGen) return;
        lastLogsText = '';
        if (err.disabled === true || err.code === 'LOGS_DISABLED') {
          notice.className = 'alert alert-warn';
          notice.dataset.reason = 'disabled';
          notice.textContent = '管理员已关闭用户自助查看原始日志功能；你仍可点击「一键复制诊断摘要」向管理员反馈问题。';
          notice.hidden = false;
          out.textContent = '（未开放原始日志查看）';
          return;
        }
        delete notice.dataset.reason;
        if (err.code === 'PASSWORD_CHANGE_REQUIRED') {
          notice.className = 'alert alert-warn';
          notice.textContent = '请先修改初始密码后再查看工作区日志。';
          notice.hidden = false;
          out.textContent = '（需先完成初始密码修改）';
          return;
        }
        notice.className = 'alert alert-danger';
        notice.textContent = err.error || '无权查看运行日志';
        notice.hidden = false;
        out.textContent = '';
        return;
      }
      if (!res.ok) {
        const err = await Common.parseApiError(res, '读取日志失败');
        if (gen !== agentGen) return;
        delete notice.dataset.reason;
        notice.className = 'alert alert-danger';
        notice.textContent = err.error || '读取日志失败';
        notice.hidden = false;
        out.textContent = '';
        return;
      }
      const data = await res.json();
      if (gen !== agentGen) return;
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
      if (isAbortError(e) || gen !== agentGen) return;
      delete notice.dataset.reason;
      notice.className = 'alert alert-danger';
      notice.textContent = '日志请求异常：' + (e && e.message ? e.message : String(e));
      notice.hidden = false;
    } finally {
      if (logsAbort === ctrl) logsAbort = null;
    }
  }

  async function loadSessions() {
    try {
      const res = await fetch('/cloud-api/v1/me/sessions', { credentials: 'same-origin' });
      if (res.status === 401) {
        redirectToLogin();
        return;
      }
      if (!res.ok) {
        const err = await Common.parseApiError(res, '加载会话列表失败');
        showToast('err', err.error || '加载会话列表失败');
        return;
      }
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
            if (r.status === 401) {
              redirectToLogin();
              return;
            }
            if (r.ok) {
              if (s.isCurrent) {
                window.location.href = '/auth/login';
                return;
              }
              showToast('ok', '已下线指定设备');
              loadSessions();
            } else {
              const err = await Common.parseApiError(r, '下线失败');
              showToast('err', err.error || '下线失败');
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
    } catch (e) {
      if (isAbortError(e)) return;
      showToast('err', '加载会话列表失败：' + (e && e.message ? e.message : String(e)));
    }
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
      if (r.status === 401) {
        redirectToLogin();
        return;
      }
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
        const err = await Common.parseApiError(r, `${label}失败`);
        showToast('err', err.error || `${label}失败`);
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
      if ((piEnabled || superAgentEnabled) && wsSel && wsSel.value) {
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
      if (r.status === 401) {
        redirectToLogin();
        return;
      }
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
        const err = await Common.parseApiError(r, '保存失败');
        showMsg(byId('profile-msg'), 'err', err.error || '保存失败');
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
      if (r.status === 401) {
        redirectToLogin();
        return;
      }
      if (r.ok) {
        const updated = await r.json().catch(() => null);
        if (updated && updated.workspaceUrl) {
          byId('btn-open-workspace').href = updated.workspaceUrl;
        }
        form.reset();
        mustChange = false;
        syncMustChangeUI();
        showMsg(byId('password-msg'), 'ok', '密码已更新，其他设备会话已自动下线');
        loadSessions();
        if (superAgentEnabled && !superAgentLoaded) {
          loadSuperAgentPanel();
        }
      } else {
        const err = await Common.parseApiError(r, '密码更新失败');
        showMsg(byId('password-msg'), 'err', err.error || '密码更新失败');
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
      if (r.status === 401) {
        redirectToLogin();
        return;
      }
      if (r.ok) {
        const d = await r.json();
        showToast('ok', `已下线 ${d.revoked || 0} 个其他设备`);
        loadSessions();
      } else {
        const err = await Common.parseApiError(r, '下线其他设备失败');
        showToast('err', err.error || '下线其他设备失败');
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
      if (r.status === 401 || r.ok) {
        Common.clearPiRoamBrowserAuth();
        window.location.href = '/auth/login';
        return;
      }
      const err = await Common.parseApiError(r, '退出全部设备失败');
      showToast('err', err.error || '退出全部设备失败');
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
    const copied = await Common.copyToClipboard(text);
    if (!copied) {
      showToast('warn', '浏览器限制剪贴板访问，复制失败，请手动复制或切换到 HTTPS 环境');
      return;
    }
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
    backupController = globalThis.DshAccountBackup.initBackupSection({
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

  const logoutForm = document.querySelector('form[action="/auth/logout"]');
  if (logoutForm) {
    logoutForm.addEventListener('submit', () => {
      Common.clearPiRoamBrowserAuth();
    });
  }

  async function copyCodeText(elId, label) {
    const el = byId(elId);
    const val = el ? (el.textContent || '').trim() : '';
    if (!val || val === '—') {
      showToast('warn', label + ' 尚未加载');
      return;
    }
    const ok = await Common.copyToClipboard(val);
    showToast(ok ? 'ok' : 'warn', ok ? '已复制 ' + label : '浏览器限制剪贴板访问，请手动复制');
  }

  if (byId('btn-sa-copy-gh-url')) {
    byId('btn-sa-copy-gh-url').addEventListener('click', () => { copyCodeText('sa-gh-url', 'GitHub Webhook URL'); });
  }
  if (byId('btn-sa-copy-gl-url')) {
    byId('btn-sa-copy-gl-url').addEventListener('click', () => { copyCodeText('sa-gl-url', 'GitLab Webhook URL'); });
  }
  if (byId('btn-sa-copy-fs-url')) {
    byId('btn-sa-copy-fs-url').addEventListener('click', () => { copyCodeText('sa-fs-url', '飞书 Webhook URL'); });
  }
  if (byId('btn-sa-copy-secret')) {
    byId('btn-sa-copy-secret').addEventListener('click', async () => {
      if (!lastGeneratedSecretRaw) return;
      const ok = await Common.copyToClipboard(lastGeneratedSecretRaw);
      showToast(ok ? 'ok' : 'warn', ok ? '已复制新生成的密钥' : '复制失败，请手动选中复制');
    });
  }
  if (byId('btn-sa-save')) {
    byId('btn-sa-save').addEventListener('click', (ev) => { saveSuperAgentSettings({}, ev.currentTarget); });
  }
  if (byId('btn-sa-gen-gh')) {
    byId('btn-sa-gen-gh').addEventListener('click', async (ev) => {
      if (superAgentSettingsState && superAgentSettingsState.hasGitHubWebhookSecret) {
        const ok = await askConfirm('确认轮换 GitHub Webhook Secret？', '生成新 Secret 后，旧 Secret 将立即失效，需同步更新 GitHub 仓库 Webhook 配置。', '确认轮换', true);
        if (!ok) return;
      }
      saveSuperAgentSettings({ githubWebhookSecretAction: 'generate' }, ev.currentTarget);
    });
  }
  if (byId('btn-sa-clear-gh')) {
    byId('btn-sa-clear-gh').addEventListener('click', async (ev) => {
      const ok = await askConfirm('确认清除 GitHub Webhook Secret？', '清除后将拒绝所有 GitHub Webhook 唤醒请求，直到重新配置 Secret。', '确认清除', true);
      if (!ok) return;
      saveSuperAgentSettings({ githubWebhookSecretAction: 'clear' }, ev.currentTarget);
    });
  }
  if (byId('btn-sa-gen-gl')) {
    byId('btn-sa-gen-gl').addEventListener('click', async (ev) => {
      if (superAgentSettingsState && superAgentSettingsState.hasGitLabWebhookSecret) {
        const ok = await askConfirm('确认轮换 GitLab Webhook Token？', '生成新 Token 后，旧 Token 将立即失效，需同步更新 GitLab 项目 Webhook 配置。', '确认轮换', true);
        if (!ok) return;
      }
      saveSuperAgentSettings({ gitlabWebhookSecretAction: 'generate' }, ev.currentTarget);
    });
  }
  if (byId('btn-sa-clear-gl')) {
    byId('btn-sa-clear-gl').addEventListener('click', async (ev) => {
      const ok = await askConfirm('确认清除 GitLab Webhook Token？', '清除后将拒绝所有 GitLab Webhook 唤醒请求，直到重新配置 Token。', '确认清除', true);
      if (!ok) return;
      saveSuperAgentSettings({ gitlabWebhookSecretAction: 'clear' }, ev.currentTarget);
    });
  }
  if (byId('btn-sa-set-fs-tok')) {
    byId('btn-sa-set-fs-tok').addEventListener('click', async (ev) => {
      const input = byId('sa-fs-token-input');
      const val = input ? input.value.trim() : '';
      if (val.length < 8) {
        showMsg(byId('sa-msg'), 'warn', '飞书 Verification Token 长度需至少 8 位');
        return;
      }
      const ok = await saveSuperAgentSettings({ feishuVerificationTokenAction: 'set', feishuVerificationToken: val }, ev.currentTarget);
      if (ok && input) input.value = '';
    });
  }
  if (byId('btn-sa-clear-fs-tok')) {
    byId('btn-sa-clear-fs-tok').addEventListener('click', async (ev) => {
      const ok = await askConfirm('确认清除飞书 Verification Token？', '清除后将拒绝飞书 HTTP Webhook 唤醒请求。', '确认清除', true);
      if (!ok) return;
      saveSuperAgentSettings({ feishuVerificationTokenAction: 'clear' }, ev.currentTarget);
    });
  }
  if (byId('btn-sa-set-fs-enc')) {
    byId('btn-sa-set-fs-enc').addEventListener('click', async (ev) => {
      const input = byId('sa-fs-enc-input');
      const val = input ? input.value.trim() : '';
      if (val.length < 8) {
        showMsg(byId('sa-msg'), 'warn', '飞书 Encrypt Key 长度需至少 8 位');
        return;
      }
      const ok = await saveSuperAgentSettings({ feishuEncryptKeyAction: 'set', feishuEncryptKey: val }, ev.currentTarget);
      if (ok && input) input.value = '';
    });
  }
  if (byId('btn-sa-clear-fs-enc')) {
    byId('btn-sa-clear-fs-enc').addEventListener('click', async (ev) => {
      const ok = await askConfirm('确认清除飞书 Encrypt Key？', '清除后仅允许未加密且带有效 Verification Token 的飞书事件回调。', '确认清除', true);
      if (!ok) return;
      saveSuperAgentSettings({ feishuEncryptKeyAction: 'clear' }, ev.currentTarget);
    });
  }
  if (byId('btn-sa-add-collab')) {
    byId('btn-sa-add-collab').addEventListener('click', async (ev) => {
      const btn = ev.currentTarget;
      const userEl = byId('sa-collab-username');
      const roleEl = byId('sa-collab-role');
      const username = userEl ? userEl.value.trim().toLowerCase() : '';
      const role = roleEl ? roleEl.value : 'write';
      if (!username) {
        showMsg(byId('sa-msg'), 'warn', '请输入要添加的平台用户名');
        return;
      }
      btn.disabled = true;
      try {
        const res = await fetch('/cloud-api/v1/me/superagent/collaborators', {
          method: 'POST',
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ username, role }),
        });
        if (res.status === 401) {
          redirectToLogin();
          return;
        }
        if (!res.ok) {
          const err = await Common.parseApiError(res, '添加协作者失败');
          showMsg(byId('sa-msg'), 'err', err.error || '添加协作者失败');
          return;
        }
        if (userEl) userEl.value = '';
        showMsg(byId('sa-msg'), 'ok', '已更新协作者 ' + username + '（' + role + '）');
        loadSuperAgentPanel();
      } catch (e) {
        showMsg(byId('sa-msg'), 'err', '添加协作者请求失败：' + (e && e.message ? e.message : String(e)));
      } finally {
        btn.disabled = false;
      }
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
  if (new URLSearchParams(window.location.search).get('superAgentUnavailable') === '1') {
    showToast('warn', '当前节点未启用或不支持 SuperAgent 工作区，请联系管理员开启 --enable-superagent。');
  }
  Promise.all([loadProfile(), loadStatus(), loadDiskUsage(), loadSessions()]);
})();
