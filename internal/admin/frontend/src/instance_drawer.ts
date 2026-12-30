import { askConfirm, byId, copyText, fetchJSON, showToast } from './dom.js';
import {
  errorMessage,
  esc,
  formatAbsoluteTime,
  formatBytesCompact,
  formatUptime,
  splitBytesDisplay,
} from './format.js';
import {
  agentBadgeLabel,
  computeQuotaBar,
  instanceKey,
  normalizeAgentType,
  stateBadgeClass,
  stateLabel,
  validateQuotaUpdateInput,
} from './instances_model.js';
import type {
  AdminInstanceView,
  AgentType,
  ByteUnit,
  DiskUsageView,
  DrawerTab,
  InstanceLogsView,
} from './types';

export interface InstanceDrawerDeps {
  getInstance: (tenantId: string, agentType: AgentType) => AdminInstanceView | null;
  getPublicBaseUrl: () => string;
  isBusy: (tenantId: string, agentType: AgentType) => boolean;
  onInstanceUpdated: (inst: AdminInstanceView) => void;
  onLifecycleAction: (tenantId: string, agentType: AgentType, action: 'start' | 'stop' | 'restart') => Promise<void>;
  onRequestDelete: (inst: AdminInstanceView) => void;
  onReloadList: (opts?: { silent?: boolean }) => Promise<void>;
  onClosed: () => void;
  onSelectionChanged: () => void;
}

export interface InstanceDrawerController {
  open: (tenantId: string, agentType?: AgentType) => Promise<void>;
  closeIfShowing: (tenantId: string) => void;
  isOpenFor: (tenantId: string, agentType?: AgentType) => boolean;
  syncFromList: () => void;
  refreshRendering: (tenantId: string, agentType?: AgentType) => void;
  invalidateDiskCache: (tenantId: string) => void;
  notify: (msg: string, ok: boolean) => void;
}

export function createInstanceDrawer(deps: InstanceDrawerDeps): InstanceDrawerController {
  let selectedTenantId: string | null = null;
  let selectedAgent: AgentType = 'dsh';
  let drawerTab: DrawerTab = 'overview';
  let quotaDirty = false;
  let drawerFeedbackTimer: number | null = null;
  const diskCache = new Map<string, DiskUsageView>();

  const drawerDialog = byId<HTMLDialogElement>('instance-drawer');
  const drawerFeedbackEl = byId<HTMLDivElement>('drawer-feedback');
  const drawerOverviewPanel = byId<HTMLDivElement>('drawer-panel-overview');
  const drawerLogsPanel = byId<HTMLDivElement>('drawer-panel-logs');
  const drawerQuotaForm = byId<HTMLFormElement>('drawer-quota-form');
  const dqTokenInput = byId<HTMLInputElement>('dq-token-quota');
  const dqDiskNumInput = byId<HTMLInputElement>('dq-disk-num');
  const dqDiskUnitSelect = byId<HTMLSelectElement>('dq-disk-unit');

  const logsTailSelect = byId<HTMLSelectElement>('logs-tail-select');
  const logsViewerEl = byId<HTMLPreElement>('logs-viewer');
  const logsNoticeEl = byId<HTMLDivElement>('logs-notice');
  const logsNoticeTextEl = byId<HTMLSpanElement>('logs-notice-text');

  function notify(msg: string, ok: boolean): void {
    showToast(msg, ok);
    if (drawerDialog.open) {
      drawerFeedbackEl.textContent = msg;
      drawerFeedbackEl.className = `drawer-feedback ${ok ? 'is-ok' : 'is-err'}`;
      drawerFeedbackEl.hidden = false;
      if (drawerFeedbackTimer !== null) {
        window.clearTimeout(drawerFeedbackTimer);
      }
      drawerFeedbackTimer = window.setTimeout(() => {
        drawerFeedbackEl.hidden = true;
      }, ok ? 4500 : 7500);
    }
  }

  function getSelectedInstance(): AdminInstanceView | null {
    return selectedTenantId ? deps.getInstance(selectedTenantId, selectedAgent) : null;
  }

  function renderDiskUsageSection(inst: AdminInstanceView): void {
    const body = byId<HTMLDivElement>('drawer-disk-body');
    const agent = normalizeAgentType(inst.agentType);
    const cached = diskCache.get(instanceKey(inst.tenantId, agent));
    const quotaLabel = inst.diskQuotaBytes > 0 ? formatBytesCompact(inst.diskQuotaBytes) : '不限制';

    if (!cached) {
      body.innerHTML =
        `<div class="disk-stat-row"><span>已配置磁盘配额</span><strong>${esc(quotaLabel)}</strong></div>` +
        `<span class="muted-text">点击右上角「计算当前占用」按需扫描数据卷大小。</span>`;
      return;
    }
    if (!cached.exists) {
      body.innerHTML =
        `<div class="disk-stat-row"><span>数据卷目录尚未创建</span><strong>0 B / ${esc(quotaLabel)}</strong></div>`;
      return;
    }

    const usedText = formatBytesCompact(cached.usedBytes);
    const bar = computeQuotaBar(cached.usedBytes, inst.diskQuotaBytes, 85);
    const barHTML = bar
      ? `<div class="quota-bar"><div class="${bar.fillClass}" style="width:${bar.pct}%"></div></div>`
      : '';
    body.innerHTML =
      `<div class="disk-stat-row">` +
        `<span>已使用 <strong>${esc(usedText)}</strong>（${cached.fileCount.toLocaleString('en-US')} 个文件）</span>` +
        `<span class="muted-text">配额 ${esc(quotaLabel)}</span>` +
      `</div>` +
      barHTML +
      `<span class="muted-text">统计时间：${esc(formatAbsoluteTime(cached.computedAt))}</span>`;
  }

  function renderDrawer(inst: AdminInstanceView, hydrateQuotaInputs: boolean): void {
    const agent = normalizeAgentType(inst.agentType);
    byId<HTMLHeadingElement>('drawer-tenant-id').textContent = `${inst.tenantId} (${agentBadgeLabel(agent)})`;
    const badge = byId<HTMLSpanElement>('drawer-state-badge');
    badge.className = stateBadgeClass(inst.state);
    badge.textContent = stateLabel(inst.state);

    byId<HTMLSpanElement>('drawer-active-badge').hidden = !inst.activeTasks;
    byId<HTMLSpanElement>('drawer-subtitle').textContent = `${agentBadgeLabel(agent)} · ${inst.driver} · 节点 ${inst.nodeId}`;

    const busy = deps.isBusy(inst.tenantId, agent) || Boolean(inst.quiesced);
    const btnStart = byId<HTMLButtonElement>('drawer-btn-start');
    const btnStop = byId<HTMLButtonElement>('drawer-btn-stop');
    const btnRestart = byId<HTMLButtonElement>('drawer-btn-restart');
    btnStart.hidden = inst.state !== 'stopped';
    btnStop.hidden = inst.state !== 'running';
    btnRestart.hidden = inst.state !== 'running';
    btnStart.disabled = busy;
    btnStop.disabled = busy;
    btnRestart.disabled = busy;

    const errCallout = byId<HTMLDivElement>('drawer-error-callout');
    if (inst.lastError) {
      errCallout.hidden = false;
      byId<HTMLSpanElement>('drawer-error-text').textContent = inst.lastError;
    } else {
      errCallout.hidden = true;
    }

    const actSection = byId<HTMLElement>('drawer-activity-section');
    if (inst.state === 'running') {
      actSection.hidden = false;
      const probeChip = byId<HTMLSpanElement>('drawer-probe-status');
      if (inst.probeOk === false) {
        probeChip.className = 'chip chip-override';
        probeChip.textContent = '探针未响应';
      } else {
        probeChip.className = 'chip chip-immediate';
        probeChip.textContent = '探针正常';
      }
      const a = inst.activity ?? { runningAgents: 0, queuedAgents: 0, activeJobs: 0, runningTerminals: 0 };
      const tile = (label: string, val: number): string =>
        `<div class="activity-tile">` +
          `<span class="activity-tile-val${val > 0 ? ' is-active' : ''}">${val}</span>` +
          `<span class="activity-tile-lbl">${label}</span>` +
        `</div>`;
      byId<HTMLDivElement>('drawer-activity-grid').innerHTML =
        tile('运行中 Agent', a.runningAgents) +
        tile('排队 Agent', a.queuedAgents) +
        tile('活跃 Job', a.activeJobs) +
        tile('运行中终端', a.runningTerminals);
    } else {
      actSection.hidden = true;
    }

    const kvRow = (k: string, v: string): string =>
      `<div class="kv-row"><span class="kv-key">${esc(k)}</span><span class="kv-val">${esc(v)}</span></div>`;

    const baseUrl = deps.getPublicBaseUrl().replace(/\/$/, '');
    const publicUrl =
      agent === 'pi'
        ? `${baseUrl || ''}/w/pi-web  |  ${baseUrl || ''}/w/pi-roam`
        : agent === 'superagent'
          ? baseUrl
            ? `${baseUrl}/s/${inst.tenantId}/`
            : `/s/${inst.tenantId}/`
          : baseUrl
            ? `${baseUrl}/u/${inst.tenantId}/`
            : `/u/${inst.tenantId}/`;
    const engineLabel =
      agent === 'pi'
        ? 'Pi Agent (Pi Web / Pi Roam)'
        : agent === 'superagent'
          ? 'DeepSeek Super-agent (superagent)'
          : 'DeepSeek Harness (DSH)';
    const saMetaRows =
      agent === 'superagent'
        ? kvRow('常驻模式 (Keep-Alive)', inst.keepAlive ? '已开启（免空闲休眠）' : '关闭（按空闲策略休眠）') +
          kvRow('Webhook 唤醒', inst.webhookEnabled ? '已启用' : '未启用') +
          kvRow('最近 Webhook', inst.lastWebhookAt ? formatAbsoluteTime(inst.lastWebhookAt) : '无') +
          kvRow('授权协作者数', `${inst.collaboratorCount ?? 0} 人`)
        : '';
    byId<HTMLDivElement>('drawer-meta-kv').innerHTML =
      kvRow('引擎类型', engineLabel) +
      kvRow('访问入口', publicUrl) +
      saMetaRows +
      kvRow('Runtime ID', inst.runtimeId || '—') +
      kvRow('内部 Endpoint', inst.endpoint || '—') +
      kvRow('数据卷路径', inst.volumePath || '—') +
      kvRow('启动时间', inst.startedAt ? `${formatAbsoluteTime(inst.startedAt)} (${formatUptime(inst.startedAt)})` : '—') +
      kvRow('最近流量', formatAbsoluteTime(inst.lastTrafficAt)) +
      kvRow('最短保活截止', inst.minAwakeUntil ? formatAbsoluteTime(inst.minAwakeUntil) : '—') +
      kvRow('下次定时唤醒', inst.nextScheduledAt ? formatAbsoluteTime(inst.nextScheduledAt) : '—') +
      kvRow('创建时间', formatAbsoluteTime(inst.createdAt));

    renderDiskUsageSection(inst);

    byId<HTMLSpanElement>('dq-used-hint').textContent =
      `已消耗 ${(inst.llmTokensUsed || 0).toLocaleString('en-US')} tokens`;
    byId<HTMLButtonElement>('drawer-btn-reset-tokens').disabled = (inst.llmTokensUsed || 0) === 0;

    if (hydrateQuotaInputs && !quotaDirty) {
      dqTokenInput.value = String(inst.llmTokenQuota || 0);
      const split = splitBytesDisplay(inst.diskQuotaBytes || 0, 'GiB');
      dqDiskNumInput.value = String(split.num);
      dqDiskUnitSelect.value = split.unit;
    }
  }

  function switchDrawerTab(tab: DrawerTab): void {
    drawerTab = tab;
    drawerDialog.querySelectorAll<HTMLButtonElement>('[data-drawer-tab]').forEach((btn) => {
      const active = btn.dataset.drawerTab === tab;
      btn.classList.toggle('is-active', active);
      btn.setAttribute('aria-selected', String(active));
    });
    drawerOverviewPanel.hidden = tab !== 'overview';
    drawerLogsPanel.hidden = tab !== 'logs';
    if (tab === 'logs' && selectedTenantId) {
      void loadLogs(selectedTenantId, selectedAgent);
    }
  }

  async function refreshSingleDetail(tenantId: string, agent: AgentType, hydrateQuotaInputs: boolean): Promise<void> {
    try {
      const res = await fetchJSON<{ instance: AdminInstanceView }>(
        `/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}?agent=${encodeURIComponent(agent)}`,
      );
      deps.onInstanceUpdated(res.instance);
      if (selectedTenantId === tenantId && selectedAgent === agent && drawerDialog.open) {
        renderDrawer(res.instance, hydrateQuotaInputs);
      }
    } catch (err) {
      notify(`加载实例详情失败：${errorMessage(err)}`, false);
    }
  }

  async function loadLogs(tenantId: string, agent: AgentType): Promise<void> {
    const tail = Number(logsTailSelect.value) || 200;
    logsNoticeEl.hidden = true;
    logsViewerEl.textContent = '正在加载日志…';
    try {
      const res = await fetchJSON<InstanceLogsView>(
        `/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/logs?agent=${encodeURIComponent(agent)}&tail=${tail}`,
      );
      if (selectedTenantId !== tenantId || selectedAgent !== agent) return;
      if (!res.supported || res.message) {
        logsNoticeEl.hidden = false;
        logsNoticeTextEl.textContent = res.message || '当前驱动暂不支持在线日志查看。';
      } else {
        logsNoticeEl.hidden = true;
      }
      logsViewerEl.textContent = res.logs || (res.supported ? '（暂无日志输出）' : '（当前驱动不支持在线日志）');
      logsViewerEl.scrollTop = logsViewerEl.scrollHeight;
    } catch (err) {
      if (selectedTenantId !== tenantId || selectedAgent !== agent) return;
      logsNoticeEl.hidden = false;
      logsNoticeTextEl.textContent = `日志加载失败：${errorMessage(err)}`;
      logsViewerEl.textContent = '';
    }
  }

  async function loadDiskUsage(tenantId: string, agent: AgentType): Promise<void> {
    const btn = byId<HTMLButtonElement>('drawer-btn-disk');
    btn.disabled = true;
    btn.textContent = '统计中…';
    try {
      const usage = await fetchJSON<DiskUsageView>(
        `/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/disk-usage?agent=${encodeURIComponent(agent)}`,
      );
      diskCache.set(instanceKey(tenantId, agent), usage);
      const inst = getSelectedInstance();
      if (inst && inst.tenantId === tenantId && normalizeAgentType(inst.agentType) === agent) {
        renderDiskUsageSection(inst);
      }
    } catch (err) {
      notify(`统计磁盘占用失败：${errorMessage(err)}`, false);
    } finally {
      btn.disabled = false;
      btn.textContent = '计算当前占用';
    }
  }

  async function open(tenantId: string, agentType: AgentType = 'dsh'): Promise<void> {
    const agent = normalizeAgentType(agentType);
    selectedTenantId = tenantId;
    selectedAgent = agent;
    quotaDirty = false;
    drawerFeedbackEl.hidden = true;
    switchDrawerTab('overview');
    const existing = getSelectedInstance();
    if (existing) {
      renderDrawer(existing, true);
    }
    if (!drawerDialog.open) {
      drawerDialog.showModal();
    }
    deps.onSelectionChanged();
    await refreshSingleDetail(tenantId, agent, true);
  }

  function bindEvents(): void {
    // Standards-compliant light-dismiss fallback for browsers without closedby="any"
    if (!('closedBy' in HTMLDialogElement.prototype)) {
      drawerDialog.addEventListener('click', (ev: MouseEvent) => {
        if (ev.target !== drawerDialog) return;
        const rect = drawerDialog.getBoundingClientRect();
        const inside =
          rect.top <= ev.clientY &&
          ev.clientY <= rect.top + rect.height &&
          rect.left <= ev.clientX &&
          ev.clientX <= rect.left + rect.width;
        if (!inside) {
          drawerDialog.close();
        }
      });
    }

    drawerDialog.addEventListener('close', () => {
      selectedTenantId = null;
      selectedAgent = 'dsh';
      quotaDirty = false;
      deps.onSelectionChanged();
      deps.onClosed();
    });
    byId<HTMLButtonElement>('drawer-btn-close').addEventListener('click', () => drawerDialog.close());

    drawerDialog.querySelectorAll<HTMLButtonElement>('[data-drawer-tab]').forEach((btn) => {
      btn.addEventListener('click', () => {
        switchDrawerTab((btn.dataset.drawerTab ?? 'overview') as DrawerTab);
      });
    });

    byId<HTMLButtonElement>('drawer-btn-refresh').addEventListener('click', () => {
      if (!selectedTenantId) return;
      if (drawerTab === 'logs') {
        void loadLogs(selectedTenantId, selectedAgent);
      } else {
        quotaDirty = false;
        void refreshSingleDetail(selectedTenantId, selectedAgent, true);
      }
    });

    byId<HTMLButtonElement>('drawer-btn-start').addEventListener('click', () => {
      if (selectedTenantId) void deps.onLifecycleAction(selectedTenantId, selectedAgent, 'start');
    });
    byId<HTMLButtonElement>('drawer-btn-stop').addEventListener('click', () => {
      if (selectedTenantId) void deps.onLifecycleAction(selectedTenantId, selectedAgent, 'stop');
    });
    byId<HTMLButtonElement>('drawer-btn-restart').addEventListener('click', () => {
      if (selectedTenantId) void deps.onLifecycleAction(selectedTenantId, selectedAgent, 'restart');
    });

    byId<HTMLButtonElement>('drawer-btn-disk').addEventListener('click', () => {
      if (selectedTenantId) void loadDiskUsage(selectedTenantId, selectedAgent);
    });

    // Quota editor dirty tracking
    [dqTokenInput, dqDiskNumInput, dqDiskUnitSelect].forEach((el) => {
      el.addEventListener('input', () => {
        quotaDirty = true;
      });
      el.addEventListener('change', () => {
        quotaDirty = true;
      });
    });

    drawerQuotaForm.addEventListener('submit', async (ev: SubmitEvent) => {
      ev.preventDefault();
      if (!selectedTenantId) return;
      const tenantId = selectedTenantId;
      const agent = selectedAgent;
      const checked = validateQuotaUpdateInput(
        dqTokenInput.value,
        dqDiskNumInput.value,
        dqDiskUnitSelect.value as ByteUnit,
      );
      if (!checked.ok) {
        notify(checked.error, false);
        return;
      }

      const saveBtn = byId<HTMLButtonElement>('drawer-btn-save-quotas');
      saveBtn.disabled = true;
      try {
        const res = await fetchJSON<{ instance: AdminInstanceView }>(
          `/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/quotas?agent=${encodeURIComponent(agent)}`,
          {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              llmTokenQuota: checked.llmTokenQuota,
              diskQuotaBytes: checked.diskQuotaBytes,
            }),
          },
        );
        notify(`已更新租户 ${tenantId} 配额`, true);
        deps.onInstanceUpdated(res.instance);
        if (selectedTenantId === tenantId && selectedAgent === agent && drawerDialog.open) {
          quotaDirty = false;
          await refreshSingleDetail(tenantId, agent, true);
        }
        await deps.onReloadList({ silent: true });
      } catch (err) {
        notify(`保存配额失败：${errorMessage(err)}`, false);
      } finally {
        saveBtn.disabled = false;
      }
    });

    byId<HTMLButtonElement>('drawer-btn-reset-tokens').addEventListener('click', async () => {
      if (!selectedTenantId) return;
      const tenantId = selectedTenantId;
      const agent = selectedAgent;
      const res = await askConfirm({
        title: `重置租户 ${tenantId} 的已用 Token？`,
        message: '将累计已消耗的 LLM Token 计数归零，对运行中实例立即生效。',
        confirmText: '确认归零',
      });
      if (!res.confirmed) return;
      try {
        const updated = await fetchJSON<{ instance: AdminInstanceView }>(
          `/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/quotas?agent=${encodeURIComponent(agent)}`,
          {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ resetUsedTokens: true }),
          },
        );
        notify(`已将租户 ${tenantId} 的 Token 计数归零`, true);
        deps.onInstanceUpdated(updated.instance);
        if (selectedTenantId === tenantId && selectedAgent === agent && drawerDialog.open) {
          await refreshSingleDetail(tenantId, agent, !quotaDirty);
        }
        await deps.onReloadList({ silent: true });
      } catch (err) {
        notify(`重置 Token 失败：${errorMessage(err)}`, false);
      }
    });

    byId<HTMLButtonElement>('drawer-btn-delete').addEventListener('click', () => {
      const inst = getSelectedInstance();
      if (inst) deps.onRequestDelete(inst);
    });

    // Logs controls
    logsTailSelect.addEventListener('change', () => {
      if (selectedTenantId && drawerTab === 'logs') {
        void loadLogs(selectedTenantId, selectedAgent);
      }
    });
    byId<HTMLButtonElement>('logs-btn-refresh').addEventListener('click', () => {
      if (selectedTenantId) void loadLogs(selectedTenantId, selectedAgent);
    });
    byId<HTMLButtonElement>('logs-btn-copy').addEventListener('click', async () => {
      const txt = logsViewerEl.textContent ?? '';
      if (!txt) return;
      const ok = await copyText(txt);
      notify(ok ? '已复制日志内容' : '复制失败，请手动选中复制', ok);
    });
    byId<HTMLButtonElement>('logs-btn-bottom').addEventListener('click', () => {
      logsViewerEl.scrollTop = logsViewerEl.scrollHeight;
    });
  }

  bindEvents();

  return {
    open,
    closeIfShowing(tenantId: string) {
      if (selectedTenantId === tenantId && drawerDialog.open) {
        drawerDialog.close();
      }
    },
    isOpenFor(tenantId: string, agentType: AgentType = 'dsh') {
      return drawerDialog.open && selectedTenantId === tenantId && selectedAgent === normalizeAgentType(agentType);
    },
    syncFromList() {
      if (!drawerDialog.open || !selectedTenantId) return;
      const inst = getSelectedInstance();
      if (inst) {
        renderDrawer(inst, !quotaDirty);
      } else {
        drawerDialog.close();
        selectedTenantId = null;
      }
    },
    refreshRendering(tenantId: string, agentType: AgentType = 'dsh') {
      const cur = getSelectedInstance();
      if (cur && cur.tenantId === tenantId && normalizeAgentType(cur.agentType) === normalizeAgentType(agentType) && drawerDialog.open) {
        renderDrawer(cur, false);
      }
    },
    invalidateDiskCache(tenantId: string) {
      diskCache.delete(instanceKey(tenantId, 'dsh'));
      diskCache.delete(instanceKey(tenantId, 'pi'));
    },
    notify,
  };
}
