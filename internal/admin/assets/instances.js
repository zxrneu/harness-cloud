import { askConfirm, byId, fetchJSON, onAuthExpired, showToast } from './dom.js';
import { errorMessage, esc, formatAbsoluteTime, formatRelativeTime, formatTokensCompact, formatUptime, } from './format.js';
import { createInstanceDrawer } from './instance_drawer.js';
import { createInstanceModals } from './instance_modals.js';
import { POLL_INTERVAL_MS, agentBadgeLabel, computeQuotaBar, instanceKey, matchesInstanceFilter, normalizeAgentType, stateBadgeClass, stateLabel, } from './instances_model.js';
function buildActivityChip(inst) {
    if (!inst.activeTasks)
        return '';
    const a = inst.activity;
    const total = a ? a.runningAgents + a.queuedAgents + a.activeJobs + a.runningTerminals : 0;
    const title = a
        ? `Agent ${a.runningAgents} 运行 / ${a.queuedAgents} 排队 · Job ${a.activeJobs} · 终端 ${a.runningTerminals}`
        : '实例存在活跃任务';
    return `<span class="chip chip-nextboot" title="${esc(title)}">活跃${total > 0 ? ` ${total}` : ''}</span>`;
}
function renderTokenQuotaCell(inst, sharedAcrossAgents) {
    const used = inst.llmTokensUsed || 0;
    const quota = inst.llmTokenQuota || 0;
    const usedText = formatTokensCompact(used);
    const limitText = quota > 0 ? `/ ${formatTokensCompact(quota)}` : '/ 不限';
    const title = `已用 ${used.toLocaleString('en-US')} / 配额 ${quota > 0 ? quota.toLocaleString('en-US') : '不限制'}` +
        (sharedAcrossAgents ? '（同租户多实例共享配额与用量）' : '');
    const bar = computeQuotaBar(used, quota, 80);
    const barHTML = bar
        ? `<div class="quota-bar"><div class="${bar.fillClass}" style="width:${bar.pct}%"></div></div>`
        : '';
    const sharedHTML = sharedAcrossAgents ? '<span class="time-secondary">租户共享</span>' : '';
    return (`<div class="quota-cell" title="${esc(title)}">` +
        `<div class="quota-numbers"><span class="quota-used">${esc(usedText)}</span><span class="quota-limit">${esc(limitText)}</span></div>` +
        barHTML +
        sharedHTML +
        `</div>`);
}
export function initInstancesModule(deps) {
    const { isViewActive, onCountsUpdated } = deps;
    let data = null;
    let activeFilter = 'all';
    let searchQuery = '';
    let pollPaused = false;
    let authExpired = false;
    let pollTimer = null;
    let loadingList = false;
    let reloadRequested = false;
    let reloadSilent = true;
    const busyInstances = new Set();
    let defaultTokenQuota = 0;
    let defaultDiskQuotaBytes = 0;
    const tbodyEl = byId('instances-tbody');
    const emptyEl = byId('instances-empty');
    const emptyTitleEl = byId('instances-empty-title');
    const emptyDescEl = byId('instances-empty-desc');
    const searchInput = byId('inst-search');
    const pollBtn = byId('btn-toggle-poll');
    const pollDot = byId('poll-dot');
    const pollLabel = byId('poll-label');
    function getInstance(tenantId, agentType = 'dsh') {
        if (!data)
            return null;
        const want = normalizeAgentType(agentType);
        return data.instances.find((it) => it.tenantId === tenantId && normalizeAgentType(it.agentType) === want) ?? null;
    }
    function replaceInstance(inst) {
        if (!data)
            return;
        const want = normalizeAgentType(inst.agentType);
        const idx = data.instances.findIndex((it) => it.tenantId === inst.tenantId && normalizeAgentType(it.agentType) === want);
        if (idx >= 0)
            data.instances[idx] = inst;
    }
    function clearPollTimer() {
        if (pollTimer !== null) {
            window.clearTimeout(pollTimer);
            pollTimer = null;
        }
    }
    function shouldPoll() {
        if (authExpired || pollPaused)
            return false;
        if (!isViewActive())
            return false;
        if (document.visibilityState !== 'visible')
            return false;
        if (modals.isAnyOpen())
            return false;
        return true;
    }
    function schedulePoll() {
        clearPollTimer();
        if (!shouldPoll())
            return;
        pollTimer = window.setTimeout(() => {
            pollTimer = null;
            if (!shouldPoll())
                return;
            void loadInstances({ silent: true }).finally(() => {
                schedulePoll();
            });
        }, POLL_INTERVAL_MS);
    }
    function updatePollButtonUI() {
        const stopped = authExpired || pollPaused;
        pollBtn.setAttribute('aria-pressed', String(!stopped));
        pollDot.classList.toggle('is-paused', stopped);
        pollLabel.textContent = authExpired ? '会话已过期' : pollPaused ? '轮询已暂停' : '自动刷新 5s';
    }
    function renderSummary() {
        if (!data)
            return;
        byId('kpi-total').textContent = String(data.total);
        byId('kpi-total-sub').textContent = `已停止 ${data.stopped}`;
        byId('kpi-running').textContent = String(data.running);
        byId('kpi-running-sub').textContent = `过渡态 ${data.transitioning}`;
        byId('kpi-active').textContent = String(data.activeTasksCount);
        byId('kpi-tokens').textContent = formatTokensCompact(data.totalTokensUsed);
        byId('kpi-tokens-sub').textContent =
            data.totalTokensUsed > 0 ? `${data.totalTokensUsed.toLocaleString('en-US')} tokens` : '全部租户合计';
        byId('inst-tab-all').textContent = String(data.total);
        byId('inst-tab-running').textContent = String(data.running);
        byId('inst-tab-stopped').textContent = String(data.stopped);
        byId('inst-tab-transitioning').textContent = String(data.transitioning);
        const navBadge = byId('nav-instance-count');
        navBadge.textContent = data.total > 0 ? `${data.running}/${data.total}` : '0';
        onCountsUpdated(data.running, data.total, data.driver);
    }
    function renderTable() {
        if (!data)
            return;
        const filtered = data.instances.filter((inst) => matchesInstanceFilter(inst, activeFilter, searchQuery));
        byId('inst-footer-meta').textContent =
            `显示 ${filtered.length} / ${data.total} 个实例 · 节点 ${data.nodeId || '—'} · 驱动 ${data.driver || '—'}`;
        if (filtered.length === 0) {
            tbodyEl.innerHTML = '';
            emptyEl.hidden = false;
            if (data.total === 0) {
                emptyTitleEl.textContent = '暂无租户实例';
                emptyDescEl.textContent = '点击右上角「新建租户」预创建实例，或等待用户首次登录自动拉起。';
            }
            else {
                emptyTitleEl.textContent = '没有匹配的实例';
                emptyDescEl.textContent = '请调整状态筛选或清空搜索关键词。';
            }
            return;
        }
        emptyEl.hidden = true;
        const tenantInstanceCounts = new Map();
        for (const item of data.instances) {
            tenantInstanceCounts.set(item.tenantId, (tenantInstanceCounts.get(item.tenantId) ?? 0) + 1);
        }
        tbodyEl.innerHTML = filtered
            .map((inst) => {
            const agent = normalizeAgentType(inst.agentType);
            const key = instanceKey(inst.tenantId, agent);
            const busy = busyInstances.has(key) || Boolean(inst.quiesced);
            const selected = drawer.isOpenFor(inst.tenantId, agent);
            const agentChipClass = agent === 'pi' ? 'chip chip-nextboot' : agent === 'superagent' ? 'chip chip-immediate' : 'chip chip-muted';
            const saBadges = agent === 'superagent'
                ? (inst.keepAlive ? '<span class="chip chip-immediate" title="已开启常驻（免空闲休眠）">常驻</span>' : '') +
                    (inst.webhookEnabled ? '<span class="chip chip-nextboot" title="已开启 Webhook 唤醒">Webhook</span>' : '') +
                    (inst.collaboratorCount && inst.collaboratorCount > 0
                        ? `<span class="chip chip-muted" title="已授权协作者人数">协作 ${inst.collaboratorCount}</span>`
                        : '')
                : '';
            const agentChip = `<span class="${agentChipClass}">${esc(agentBadgeLabel(agent))}</span>${saBadges}`;
            const actSummary = buildActivityChip(inst);
            const probeWarn = inst.state === 'running' && inst.probeOk === false
                ? '<span class="chip chip-override" title="状态探针超时或未响应">探针异常</span>'
                : '';
            const primaryTime = inst.state === 'running' && inst.startedAt
                ? `运行 ${formatUptime(inst.startedAt)}`
                : `流量 ${formatRelativeTime(inst.lastTrafficAt)}`;
            const secondaryTime = inst.state === 'running'
                ? `流量 ${formatRelativeTime(inst.lastTrafficAt)}`
                : formatAbsoluteTime(inst.lastTrafficAt);
            const timeTitle = `最近流量：${formatAbsoluteTime(inst.lastTrafficAt)}${inst.startedAt ? ` | 启动于：${formatAbsoluteTime(inst.startedAt)}` : ''}`;
            const schedHTML = inst.nextScheduledAt
                ? `<div class="time-cell" title="${esc(formatAbsoluteTime(inst.nextScheduledAt))}">` +
                    `<span class="time-primary">${esc(formatRelativeTime(inst.nextScheduledAt))}</span>` +
                    `<span class="time-secondary">${esc(formatAbsoluteTime(inst.nextScheduledAt))}</span>` +
                    `</div>`
                : '<span class="muted-text">—</span>';
            const sharedTenantQuota = (tenantInstanceCounts.get(inst.tenantId) ?? 0) > 1;
            const quotaHTML = renderTokenQuotaCell(inst, sharedTenantQuota);
            const actions = [];
            if (inst.state === 'stopped') {
                actions.push(`<button type="button" class="btn btn-primary btn-xs" data-inst-action="start" data-tenant="${esc(inst.tenantId)}" data-agent="${esc(agent)}"${busy ? ' disabled' : ''}>启动</button>`);
            }
            else if (inst.state === 'running') {
                actions.push(`<button type="button" class="btn btn-secondary btn-xs" data-inst-action="restart" data-tenant="${esc(inst.tenantId)}" data-agent="${esc(agent)}"${busy ? ' disabled' : ''}>重启</button>`);
                actions.push(`<button type="button" class="btn btn-danger btn-xs" data-inst-action="stop" data-tenant="${esc(inst.tenantId)}" data-agent="${esc(agent)}"${busy ? ' disabled' : ''}>停止</button>`);
            }
            else {
                actions.push(`<span class="muted-text">${esc(stateLabel(inst.state))}…</span>`);
            }
            actions.push(`<button type="button" class="btn btn-ghost btn-xs" data-inst-action="detail" data-tenant="${esc(inst.tenantId)}" data-agent="${esc(agent)}">详情</button>`);
            const errLine = inst.lastError
                ? `<span class="tenant-err-line" title="${esc(inst.lastError)}">错误：${esc(inst.lastError)}</span>`
                : '';
            return (`<tr class="inst-row${selected ? ' is-selected' : ''}" data-row-tenant="${esc(inst.tenantId)}" data-row-agent="${esc(agent)}">` +
                `<th scope="row">` +
                `<div class="tenant-cell">` +
                `<div class="tenant-name-line">` +
                `<button type="button" class="tenant-id-btn" data-inst-action="detail" data-tenant="${esc(inst.tenantId)}" data-agent="${esc(agent)}">${esc(inst.tenantId)}</button>` +
                agentChip +
                `</div>` +
                `<span class="tenant-sub">${esc(inst.driver)}${inst.runtimeId ? ` · ${esc(inst.runtimeId.slice(0, 14))}` : ''}</span>` +
                errLine +
                `</div>` +
                `</th>` +
                `<td data-label="状态">` +
                `<div class="state-stack">` +
                `<span class="${stateBadgeClass(inst.state)}">${esc(stateLabel(inst.state))}</span>` +
                actSummary +
                probeWarn +
                `</div>` +
                `</td>` +
                `<td data-label="运行 / 流量">` +
                `<div class="time-cell" title="${esc(timeTitle)}">` +
                `<span class="time-primary">${esc(primaryTime)}</span>` +
                `<span class="time-secondary">${esc(secondaryTime)}</span>` +
                `</div>` +
                `</td>` +
                `<td data-label="下次唤醒">${schedHTML}</td>` +
                `<td data-label="Token 用量">${quotaHTML}</td>` +
                `<td class="col-actions"><div class="row-actions">${actions.join('')}</div></td>` +
                `</tr>`);
        })
            .join('');
    }
    async function loadInstances(opts) {
        if (loadingList) {
            reloadRequested = true;
            if (!opts?.silent) {
                reloadSilent = false;
            }
            return;
        }
        loadingList = true;
        try {
            const resp = await fetchJSON('/cloud-api/v1/admin/instances');
            data = resp;
            defaultTokenQuota = resp.defaultLlmTokenQuota;
            defaultDiskQuotaBytes = resp.defaultDiskQuotaBytes;
            renderSummary();
            renderTable();
            byId('inst-last-sync').textContent =
                `同步于 ${new Date().toLocaleTimeString('zh-CN', { hour12: false })}`;
            drawer.syncFromList();
        }
        catch (err) {
            if (!opts?.silent) {
                showToast(`加载实例列表失败：${errorMessage(err)}`, false);
            }
        }
        finally {
            loadingList = false;
            if (reloadRequested && !authExpired) {
                const nextSilent = reloadSilent;
                reloadRequested = false;
                reloadSilent = true;
                void loadInstances({ silent: nextSilent });
            }
            else {
                reloadRequested = false;
                reloadSilent = true;
            }
        }
    }
    async function runLifecycleAction(tenantId, agentType, action, force = false) {
        const agent = normalizeAgentType(agentType);
        const key = instanceKey(tenantId, agent);
        if (busyInstances.has(key))
            return;
        busyInstances.add(key);
        renderTable();
        drawer.refreshRendering(tenantId, agent);
        const label = action === 'start' ? '启动' : action === 'stop' ? '停止' : '重启';
        try {
            const params = new URLSearchParams({ agent });
            if (force)
                params.set('force', '1');
            await fetchJSON(`/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/${action}?${params.toString()}`, { method: 'POST' });
            drawer.notify(`已${label}实例 ${tenantId} (${agentBadgeLabel(agent)})`, true);
            await loadInstances({ silent: true });
        }
        catch (err) {
            const httpErr = err;
            if (httpErr.status === 409 && (action === 'stop' || action === 'restart') && !force) {
                busyInstances.delete(key);
                renderTable();
                const confirm = await askConfirm({
                    title: `实例 ${tenantId} (${agentBadgeLabel(agent)}) 存在活跃任务`,
                    message: `该实例当前有正在运行的 Agent、定时任务或终端会话，优雅${label}已被拦截。是否强制中断活跃任务并${label}？`,
                    confirmText: `强制${label}`,
                    danger: true,
                });
                if (confirm.confirmed) {
                    await runLifecycleAction(tenantId, agent, action, true);
                }
                return;
            }
            drawer.notify(`${label}实例 ${tenantId} (${agentBadgeLabel(agent)}) 失败：${errorMessage(err)}`, false);
            await loadInstances({ silent: true });
        }
        finally {
            busyInstances.delete(key);
            renderTable();
            drawer.refreshRendering(tenantId, agent);
        }
    }
    const drawer = createInstanceDrawer({
        getInstance,
        getPublicBaseUrl: () => data?.publicBaseUrl ?? '',
        isBusy: (tenantId, agentType) => busyInstances.has(instanceKey(tenantId, agentType)),
        onInstanceUpdated: (inst) => {
            replaceInstance(inst);
            renderTable();
        },
        onLifecycleAction: (tenantId, agentType, action) => runLifecycleAction(tenantId, agentType, action, false),
        onRequestDelete: (inst) => modals.openDeleteDialog(inst),
        onReloadList: loadInstances,
        onClosed: schedulePoll,
        onSelectionChanged: renderTable,
    });
    const modals = createInstanceModals({
        getDefaults: () => ({ tokenQuota: defaultTokenQuota, diskQuotaBytes: defaultDiskQuotaBytes }),
        isPiAvailable: () => Boolean(data?.piAvailable),
        isSuperAgentAvailable: () => Boolean(data?.superAgentAvailable),
        onMutated: () => loadInstances({ silent: true }),
        onTenantDeleted: (tenantId) => {
            drawer.invalidateDiskCache(tenantId);
            drawer.closeIfShowing(tenantId);
        },
        onDialogClosed: schedulePoll,
    });
    function bindEvents() {
        // Filter tabs (scoped strictly to #view-instances)
        document.querySelectorAll('#view-instances [data-inst-filter]').forEach((btn) => {
            btn.addEventListener('click', () => {
                activeFilter = (btn.dataset.instFilter ?? 'all');
                document.querySelectorAll('#view-instances [data-inst-filter]').forEach((p) => {
                    const active = p === btn;
                    p.classList.toggle('is-active', active);
                    p.setAttribute('aria-selected', String(active));
                });
                renderTable();
            });
        });
        searchInput.addEventListener('input', () => {
            searchQuery = searchInput.value;
            renderTable();
        });
        byId('btn-new-tenant').addEventListener('click', () => modals.openCreateDialog());
        byId('btn-reload-instances').addEventListener('click', () => {
            void loadInstances();
        });
        pollBtn.addEventListener('click', () => {
            if (authExpired)
                return;
            pollPaused = !pollPaused;
            updatePollButtonUI();
            if (!pollPaused) {
                void loadInstances({ silent: true }).finally(() => schedulePoll());
            }
            else {
                clearPollTimer();
            }
        });
        // Table delegation
        tbodyEl.addEventListener('click', (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const btn = ev.target.closest('button[data-inst-action]');
            if (btn) {
                ev.stopPropagation();
                const tenantId = btn.dataset.tenant ?? '';
                const agent = normalizeAgentType(btn.dataset.agent);
                const action = btn.dataset.instAction ?? '';
                if (!tenantId)
                    return;
                if (action === 'detail') {
                    void drawer.open(tenantId, agent);
                }
                else if (action === 'start' || action === 'stop' || action === 'restart') {
                    void runLifecycleAction(tenantId, agent, action, false);
                }
                return;
            }
            const row = ev.target.closest('tr[data-row-tenant]');
            const tenantId = row?.dataset.rowTenant;
            if (tenantId) {
                const agent = normalizeAgentType(row?.dataset.rowAgent);
                void drawer.open(tenantId, agent);
            }
        });
        // Visibility-aware smart polling
        document.addEventListener('visibilitychange', () => {
            if (document.visibilityState === 'visible' && shouldPoll()) {
                void loadInstances({ silent: true }).finally(() => schedulePoll());
            }
            else {
                clearPollTimer();
            }
        });
        onAuthExpired(() => {
            authExpired = true;
            reloadRequested = false;
            clearPollTimer();
            updatePollButtonUI();
        });
    }
    bindEvents();
    updatePollButtonUI();
    return {
        loadInstances,
        onViewChange(active) {
            if (active) {
                void loadInstances({ silent: true }).finally(() => schedulePoll());
            }
            else {
                clearPollTimer();
            }
        },
        syncDefaults(tokenQuota, diskBytes) {
            defaultTokenQuota = tokenQuota;
            defaultDiskQuotaBytes = diskBytes;
        },
    };
}
