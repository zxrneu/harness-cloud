const MIB = 1024 * 1024;
const GIB = 1024 * 1024 * 1024;
const POLL_INTERVAL_MS = 5000;
const TENANT_ID_RE = /^[a-z0-9][a-z0-9_-]{0,62}$/;
const rtf = typeof Intl !== 'undefined' && typeof Intl.RelativeTimeFormat === 'function'
    ? new Intl.RelativeTimeFormat('zh-CN', { numeric: 'auto' })
    : null;
async function fetchJSONWithStatus(url, init) {
    const resp = await fetch(url, init);
    if (!resp.ok) {
        const text = (await resp.text()).trim();
        const err = new Error(text || `HTTP ${resp.status}`);
        err.status = resp.status;
        throw err;
    }
    return (await resp.json());
}
function formatBytesCompact(bytes) {
    if (!Number.isFinite(bytes) || bytes <= 0)
        return '0 B';
    if (bytes >= GIB)
        return `${(bytes / GIB).toFixed(bytes % GIB === 0 ? 0 : 2)} GiB`;
    if (bytes >= MIB)
        return `${(bytes / MIB).toFixed(bytes % MIB === 0 ? 0 : 1)} MiB`;
    if (bytes >= 1024)
        return `${(bytes / 1024).toFixed(1)} KiB`;
    return `${Math.round(bytes)} B`;
}
function formatTokensCompact(n) {
    if (!Number.isFinite(n) || n <= 0)
        return '0';
    if (n >= 1000000000)
        return `${(n / 1000000000).toFixed(2)}B`;
    if (n >= 1000000)
        return `${(n / 1000000).toFixed(2)}M`;
    if (n >= 10000)
        return `${(n / 1000).toFixed(1)}K`;
    return Math.round(n).toLocaleString('en-US');
}
function splitBytesForInput(bytes) {
    if (!bytes || bytes <= 0)
        return { num: 0, unit: 'GiB' };
    if (bytes >= GIB && bytes % GIB === 0)
        return { num: bytes / GIB, unit: 'GiB' };
    if (bytes >= MIB && bytes % MIB === 0)
        return { num: bytes / MIB, unit: 'MiB' };
    if (bytes >= GIB)
        return { num: Number((bytes / GIB).toFixed(2)), unit: 'GiB' };
    return { num: Number((bytes / MIB).toFixed(1)), unit: 'MiB' };
}
function formatAbsoluteTime(iso) {
    if (!iso)
        return '—';
    const dt = new Date(iso);
    if (Number.isNaN(dt.getTime()) || dt.getUTCFullYear() <= 1970)
        return '—';
    return dt.toLocaleString('zh-CN', { hour12: false });
}
function formatRelativeTime(iso) {
    if (!iso)
        return '—';
    const dt = new Date(iso);
    if (Number.isNaN(dt.getTime()) || dt.getUTCFullYear() <= 1970)
        return '—';
    const diffSec = Math.round((dt.getTime() - Date.now()) / 1000);
    const abs = Math.abs(diffSec);
    if (abs < 15)
        return diffSec <= 0 ? '刚刚' : '即将';
    if (rtf) {
        if (abs < 60)
            return rtf.format(diffSec, 'second');
        if (abs < 3600)
            return rtf.format(Math.round(diffSec / 60), 'minute');
        if (abs < 86400)
            return rtf.format(Math.round(diffSec / 3600), 'hour');
        return rtf.format(Math.round(diffSec / 86400), 'day');
    }
    return formatAbsoluteTime(iso);
}
function formatUptime(startedAt) {
    if (!startedAt)
        return '';
    const dt = new Date(startedAt);
    if (Number.isNaN(dt.getTime()))
        return '';
    const sec = Math.max(0, Math.floor((Date.now() - dt.getTime()) / 1000));
    if (sec < 60)
        return `${sec}s`;
    const mins = Math.floor(sec / 60);
    if (mins < 60)
        return `${mins}m`;
    const hours = Math.floor(mins / 60);
    if (hours < 24)
        return `${hours}h ${mins % 60}m`;
    const days = Math.floor(hours / 24);
    return `${days}d ${hours % 24}h`;
}
function stateLabel(st) {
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
function stateBadgeClass(st) {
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
export function initInstancesModule(deps) {
    const { byId, esc, showToast, askConfirm, isViewActive, onCountsUpdated } = deps;
    let data = null;
    let activeFilter = 'all';
    let searchQuery = '';
    let pollPaused = false;
    let pollTimer = null;
    let loadingList = false;
    const busyTenants = new Set();
    let selectedTenantId = null;
    let drawerTab = 'overview';
    let quotaDirty = false;
    let drawerFeedbackTimer = null;
    const diskCache = new Map();
    let deleteTarget = null;
    let defaultTokenQuota = 0;
    let defaultDiskQuotaBytes = 0;
    // DOM references
    const tbodyEl = byId('instances-tbody');
    const emptyEl = byId('instances-empty');
    const emptyTitleEl = byId('instances-empty-title');
    const emptyDescEl = byId('instances-empty-desc');
    const searchInput = byId('inst-search');
    const pollBtn = byId('btn-toggle-poll');
    const pollDot = byId('poll-dot');
    const pollLabel = byId('poll-label');
    const drawerDialog = byId('instance-drawer');
    const drawerFeedbackEl = byId('drawer-feedback');
    const drawerOverviewPanel = byId('drawer-panel-overview');
    const drawerLogsPanel = byId('drawer-panel-logs');
    const drawerQuotaForm = byId('drawer-quota-form');
    const dqTokenInput = byId('dq-token-quota');
    const dqDiskNumInput = byId('dq-disk-num');
    const dqDiskUnitSelect = byId('dq-disk-unit');
    const logsTailSelect = byId('logs-tail-select');
    const logsViewerEl = byId('logs-viewer');
    const logsNoticeEl = byId('logs-notice');
    const logsNoticeTextEl = byId('logs-notice-text');
    const createDialog = byId('create-tenant-dialog');
    const createForm = byId('create-tenant-form');
    const ctIdInput = byId('ct-id');
    const ctTokenInput = byId('ct-token-quota');
    const ctDiskNumInput = byId('ct-disk-num');
    const ctDiskUnitSelect = byId('ct-disk-unit');
    const ctStartNowCheck = byId('ct-start-now');
    const ctErrorEl = byId('ct-error');
    const ctSubmitBtn = byId('ct-submit-btn');
    const deleteDialog = byId('delete-tenant-dialog');
    const deleteForm = byId('delete-tenant-form');
    const delErrorEl = byId('del-error');
    const delForceWrap = byId('del-force-wrap');
    const delForceCheck = byId('del-force-check');
    const delVolumeCheck = byId('del-volume-check');
    const delConfirmWrap = byId('del-confirm-wrap');
    const delConfirmInput = byId('del-confirm-input');
    const delSubmitBtn = byId('del-submit-btn');
    function notify(msg, ok) {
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
    function getSelectedInstance() {
        if (!selectedTenantId || !data)
            return null;
        return data.instances.find((it) => it.tenantId === selectedTenantId) ?? null;
    }
    function clearPollTimer() {
        if (pollTimer !== null) {
            window.clearTimeout(pollTimer);
            pollTimer = null;
        }
    }
    function shouldPoll() {
        if (pollPaused)
            return false;
        if (!isViewActive())
            return false;
        if (document.visibilityState !== 'visible')
            return false;
        if (createDialog.open || deleteDialog.open)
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
        pollBtn.setAttribute('aria-pressed', String(!pollPaused));
        pollDot.classList.toggle('is-paused', pollPaused);
        pollLabel.textContent = pollPaused ? '轮询已暂停' : '自动刷新 5s';
    }
    function matchesFilter(inst) {
        if (activeFilter === 'running' && inst.state !== 'running')
            return false;
        if (activeFilter === 'stopped' && inst.state !== 'stopped')
            return false;
        if (activeFilter === 'transitioning' && inst.state !== 'starting' && inst.state !== 'stopping')
            return false;
        const q = searchQuery.trim().toLowerCase();
        if (!q)
            return true;
        return (inst.tenantId.toLowerCase().includes(q) ||
            (inst.runtimeId ?? '').toLowerCase().includes(q) ||
            inst.nodeId.toLowerCase().includes(q) ||
            inst.driver.toLowerCase().includes(q));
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
        const filtered = data.instances.filter(matchesFilter);
        byId('inst-footer-meta').textContent =
            `显示 ${filtered.length} / ${data.total} 个租户 · 节点 ${data.nodeId || '—'} · 驱动 ${data.driver || '—'}`;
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
        tbodyEl.innerHTML = filtered
            .map((inst) => {
            const busy = busyTenants.has(inst.tenantId) || Boolean(inst.quiesced);
            const selected = drawerDialog.open && selectedTenantId === inst.tenantId;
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
            const quotaHTML = renderTokenQuotaCell(inst);
            const actions = [];
            if (inst.state === 'stopped') {
                actions.push(`<button type="button" class="btn btn-primary btn-xs" data-inst-action="start" data-tenant="${esc(inst.tenantId)}"${busy ? ' disabled' : ''}>启动</button>`);
            }
            else if (inst.state === 'running') {
                actions.push(`<button type="button" class="btn btn-secondary btn-xs" data-inst-action="restart" data-tenant="${esc(inst.tenantId)}"${busy ? ' disabled' : ''}>重启</button>`);
                actions.push(`<button type="button" class="btn btn-danger btn-xs" data-inst-action="stop" data-tenant="${esc(inst.tenantId)}"${busy ? ' disabled' : ''}>停止</button>`);
            }
            else {
                actions.push(`<span class="muted-text">${esc(stateLabel(inst.state))}…</span>`);
            }
            actions.push(`<button type="button" class="btn btn-ghost btn-xs" data-inst-action="detail" data-tenant="${esc(inst.tenantId)}">详情</button>`);
            const errLine = inst.lastError
                ? `<span class="tenant-err-line" title="${esc(inst.lastError)}">错误：${esc(inst.lastError)}</span>`
                : '';
            return (`<tr class="inst-row${selected ? ' is-selected' : ''}" data-row-tenant="${esc(inst.tenantId)}">` +
                `<th scope="row">` +
                `<div class="tenant-cell">` +
                `<div class="tenant-name-line">` +
                `<button type="button" class="tenant-id-btn" data-inst-action="detail" data-tenant="${esc(inst.tenantId)}">${esc(inst.tenantId)}</button>` +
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
    function renderTokenQuotaCell(inst) {
        const used = inst.llmTokensUsed || 0;
        const quota = inst.llmTokenQuota || 0;
        const usedText = formatTokensCompact(used);
        const limitText = quota > 0 ? `/ ${formatTokensCompact(quota)}` : '/ 不限';
        const title = `已用 ${used.toLocaleString('en-US')} / 配额 ${quota > 0 ? quota.toLocaleString('en-US') : '不限制'}`;
        if (quota <= 0) {
            return (`<div class="quota-cell" title="${esc(title)}">` +
                `<div class="quota-numbers"><span class="quota-used">${esc(usedText)}</span><span class="quota-limit">${esc(limitText)}</span></div>` +
                `</div>`);
        }
        const pct = Math.min(100, Math.round((used / quota) * 100));
        const fillCls = pct >= 100 ? 'quota-bar-fill is-danger' : pct >= 80 ? 'quota-bar-fill is-warn' : 'quota-bar-fill';
        return (`<div class="quota-cell" title="${esc(title)}">` +
            `<div class="quota-numbers"><span class="quota-used">${esc(usedText)}</span><span class="quota-limit">${esc(limitText)}</span></div>` +
            `<div class="quota-bar"><div class="${fillCls}" style="width:${pct}%"></div></div>` +
            `</div>`);
    }
    function renderDrawer(inst, hydrateQuotaInputs) {
        byId('drawer-tenant-id').textContent = inst.tenantId;
        const badge = byId('drawer-state-badge');
        badge.className = stateBadgeClass(inst.state);
        badge.textContent = stateLabel(inst.state);
        const activeBadge = byId('drawer-active-badge');
        activeBadge.hidden = !inst.activeTasks;
        byId('drawer-subtitle').textContent = `${inst.driver} · 节点 ${inst.nodeId}`;
        const busy = busyTenants.has(inst.tenantId) || Boolean(inst.quiesced);
        const btnStart = byId('drawer-btn-start');
        const btnStop = byId('drawer-btn-stop');
        const btnRestart = byId('drawer-btn-restart');
        btnStart.hidden = inst.state !== 'stopped';
        btnStop.hidden = inst.state !== 'running';
        btnRestart.hidden = inst.state !== 'running';
        btnStart.disabled = busy;
        btnStop.disabled = busy;
        btnRestart.disabled = busy;
        const errCallout = byId('drawer-error-callout');
        if (inst.lastError) {
            errCallout.hidden = false;
            byId('drawer-error-text').textContent = inst.lastError;
        }
        else {
            errCallout.hidden = true;
        }
        const actSection = byId('drawer-activity-section');
        if (inst.state === 'running') {
            actSection.hidden = false;
            const probeChip = byId('drawer-probe-status');
            if (inst.probeOk === false) {
                probeChip.className = 'chip chip-override';
                probeChip.textContent = '探针未响应';
            }
            else {
                probeChip.className = 'chip chip-immediate';
                probeChip.textContent = '探针正常';
            }
            const a = inst.activity ?? { runningAgents: 0, queuedAgents: 0, activeJobs: 0, runningTerminals: 0 };
            const tile = (label, val) => `<div class="activity-tile">` +
                `<span class="activity-tile-val${val > 0 ? ' is-active' : ''}">${val}</span>` +
                `<span class="activity-tile-lbl">${label}</span>` +
                `</div>`;
            byId('drawer-activity-grid').innerHTML =
                tile('运行中 Agent', a.runningAgents) +
                    tile('排队 Agent', a.queuedAgents) +
                    tile('活跃 Job', a.activeJobs) +
                    tile('运行中终端', a.runningTerminals);
        }
        else {
            actSection.hidden = true;
        }
        const kvRow = (k, v) => `<div class="kv-row"><span class="kv-key">${esc(k)}</span><span class="kv-val">${esc(v)}</span></div>`;
        const publicUrl = data?.publicBaseUrl ? `${data.publicBaseUrl.replace(/\/$/, '')}/u/${inst.tenantId}/` : `/u/${inst.tenantId}/`;
        byId('drawer-meta-kv').innerHTML =
            kvRow('访问入口', publicUrl) +
                kvRow('Runtime ID', inst.runtimeId || '—') +
                kvRow('内部 Endpoint', inst.endpoint || '—') +
                kvRow('数据卷路径', inst.volumePath || '—') +
                kvRow('启动时间', inst.startedAt ? `${formatAbsoluteTime(inst.startedAt)} (${formatUptime(inst.startedAt)})` : '—') +
                kvRow('最近流量', formatAbsoluteTime(inst.lastTrafficAt)) +
                kvRow('最短保活截止', inst.minAwakeUntil ? formatAbsoluteTime(inst.minAwakeUntil) : '—') +
                kvRow('下次定时唤醒', inst.nextScheduledAt ? formatAbsoluteTime(inst.nextScheduledAt) : '—') +
                kvRow('创建时间', formatAbsoluteTime(inst.createdAt));
        renderDiskUsageSection(inst);
        byId('dq-used-hint').textContent =
            `已消耗 ${(inst.llmTokensUsed || 0).toLocaleString('en-US')} tokens`;
        byId('drawer-btn-reset-tokens').disabled = (inst.llmTokensUsed || 0) === 0;
        if (hydrateQuotaInputs && !quotaDirty) {
            dqTokenInput.value = String(inst.llmTokenQuota || 0);
            const split = splitBytesForInput(inst.diskQuotaBytes || 0);
            dqDiskNumInput.value = String(split.num);
            dqDiskUnitSelect.value = split.unit;
        }
    }
    function renderDiskUsageSection(inst) {
        const body = byId('drawer-disk-body');
        const cached = diskCache.get(inst.tenantId);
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
        let barHTML = '';
        if (inst.diskQuotaBytes > 0) {
            const pct = Math.min(100, Math.round((cached.usedBytes / inst.diskQuotaBytes) * 100));
            const fillCls = pct >= 100 ? 'quota-bar-fill is-danger' : pct >= 85 ? 'quota-bar-fill is-warn' : 'quota-bar-fill';
            barHTML = `<div class="quota-bar"><div class="${fillCls}" style="width:${pct}%"></div></div>`;
        }
        body.innerHTML =
            `<div class="disk-stat-row">` +
                `<span>已使用 <strong>${esc(usedText)}</strong>（${cached.fileCount.toLocaleString('en-US')} 个文件）</span>` +
                `<span class="muted-text">配额 ${esc(quotaLabel)}</span>` +
                `</div>` +
                barHTML +
                `<span class="muted-text">统计时间：${esc(formatAbsoluteTime(cached.computedAt))}</span>`;
    }
    function switchDrawerTab(tab) {
        drawerTab = tab;
        drawerDialog.querySelectorAll('[data-drawer-tab]').forEach((btn) => {
            const active = btn.dataset.drawerTab === tab;
            btn.classList.toggle('is-active', active);
            btn.setAttribute('aria-selected', String(active));
        });
        drawerOverviewPanel.hidden = tab !== 'overview';
        drawerLogsPanel.hidden = tab !== 'logs';
        if (tab === 'logs' && selectedTenantId) {
            void loadLogs(selectedTenantId);
        }
    }
    async function openDrawer(tenantId) {
        selectedTenantId = tenantId;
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
        renderTable();
        await refreshSingleDetail(tenantId, true);
    }
    async function refreshSingleDetail(tenantId, hydrateQuotaInputs) {
        try {
            const res = await fetchJSONWithStatus(`/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}`);
            if (data) {
                const idx = data.instances.findIndex((it) => it.tenantId === tenantId);
                if (idx >= 0)
                    data.instances[idx] = res.instance;
            }
            if (selectedTenantId === tenantId && drawerDialog.open) {
                renderDrawer(res.instance, hydrateQuotaInputs);
            }
            renderTable();
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            notify(`加载实例详情失败：${msg}`, false);
        }
    }
    async function loadLogs(tenantId) {
        const tail = Number(logsTailSelect.value) || 200;
        logsNoticeEl.hidden = true;
        logsViewerEl.textContent = '正在加载日志…';
        try {
            const res = await fetchJSONWithStatus(`/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/logs?tail=${tail}`);
            if (selectedTenantId !== tenantId)
                return;
            if (!res.supported || res.message) {
                logsNoticeEl.hidden = false;
                logsNoticeTextEl.textContent = res.message || '当前驱动暂不支持在线日志查看。';
            }
            else {
                logsNoticeEl.hidden = true;
            }
            logsViewerEl.textContent = res.logs || (res.supported ? '（暂无日志输出）' : '（当前驱动不支持在线日志）');
            logsViewerEl.scrollTop = logsViewerEl.scrollHeight;
        }
        catch (err) {
            if (selectedTenantId !== tenantId)
                return;
            const msg = err instanceof Error ? err.message : String(err);
            logsNoticeEl.hidden = false;
            logsNoticeTextEl.textContent = `日志加载失败：${msg}`;
            logsViewerEl.textContent = '';
        }
    }
    async function loadDiskUsage(tenantId) {
        const btn = byId('drawer-btn-disk');
        btn.disabled = true;
        btn.textContent = '统计中…';
        try {
            const usage = await fetchJSONWithStatus(`/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/disk-usage`);
            diskCache.set(tenantId, usage);
            const inst = getSelectedInstance();
            if (inst && inst.tenantId === tenantId) {
                renderDiskUsageSection(inst);
            }
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            notify(`统计磁盘占用失败：${msg}`, false);
        }
        finally {
            btn.disabled = false;
            btn.textContent = '计算当前占用';
        }
    }
    async function loadInstances(opts) {
        if (loadingList)
            return;
        loadingList = true;
        try {
            const resp = await fetchJSONWithStatus('/cloud-api/v1/admin/instances');
            data = resp;
            defaultTokenQuota = resp.defaultLlmTokenQuota;
            defaultDiskQuotaBytes = resp.defaultDiskQuotaBytes;
            renderSummary();
            renderTable();
            byId('inst-last-sync').textContent =
                `同步于 ${new Date().toLocaleTimeString('zh-CN', { hour12: false })}`;
            if (drawerDialog.open && selectedTenantId) {
                const inst = getSelectedInstance();
                if (inst) {
                    renderDrawer(inst, !quotaDirty);
                }
                else {
                    drawerDialog.close();
                    selectedTenantId = null;
                }
            }
        }
        catch (err) {
            if (!opts?.silent) {
                const msg = err instanceof Error ? err.message : String(err);
                showToast(`加载实例列表失败：${msg}`, false);
            }
        }
        finally {
            loadingList = false;
        }
    }
    async function runLifecycleAction(tenantId, action, force = false) {
        if (busyTenants.has(tenantId))
            return;
        busyTenants.add(tenantId);
        renderTable();
        const sel = getSelectedInstance();
        if (sel && sel.tenantId === tenantId && drawerDialog.open) {
            renderDrawer(sel, false);
        }
        const label = action === 'start' ? '启动' : action === 'stop' ? '停止' : '重启';
        try {
            const qs = force ? '?force=1' : '';
            await fetchJSONWithStatus(`/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/${action}${qs}`, { method: 'POST' });
            notify(`已${label}实例 ${tenantId}`, true);
            await loadInstances({ silent: true });
        }
        catch (err) {
            const httpErr = err;
            if (httpErr.status === 409 && (action === 'stop' || action === 'restart') && !force) {
                busyTenants.delete(tenantId);
                renderTable();
                const confirm = await askConfirm({
                    title: `实例 ${tenantId} 存在活跃任务`,
                    message: `该实例当前有正在运行的 Agent、定时任务或终端会话，优雅${label}已被拦截。是否强制中断活跃任务并${label}？`,
                    confirmText: `强制${label}`,
                    danger: true,
                });
                if (confirm.confirmed) {
                    await runLifecycleAction(tenantId, action, true);
                }
                return;
            }
            const msg = err instanceof Error ? err.message : String(err);
            notify(`${label}实例 ${tenantId} 失败：${msg}`, false);
            await loadInstances({ silent: true });
        }
        finally {
            busyTenants.delete(tenantId);
            renderTable();
            const cur = getSelectedInstance();
            if (cur && cur.tenantId === tenantId && drawerDialog.open) {
                renderDrawer(cur, false);
            }
        }
    }
    function openCreateDialog() {
        createForm.reset();
        ctErrorEl.hidden = true;
        ctTokenInput.placeholder =
            defaultTokenQuota > 0 ? `默认：${defaultTokenQuota.toLocaleString('en-US')}` : '默认：0（不限）';
        ctDiskNumInput.placeholder =
            defaultDiskQuotaBytes > 0 ? `默认：${formatBytesCompact(defaultDiskQuotaBytes)}` : '默认：0（不限）';
        ctSubmitBtn.disabled = false;
        ctSubmitBtn.textContent = '创建租户';
        createDialog.showModal();
        ctIdInput.focus();
    }
    function openDeleteDialog(inst) {
        deleteTarget = inst;
        delErrorEl.hidden = true;
        byId('del-title').textContent = `删除租户 ${inst.tenantId}`;
        byId('del-desc').textContent =
            '将停止该租户实例并移除数据库记录与临时密钥。默认保留宿主机数据卷以便误删恢复。';
        const isActive = inst.state !== 'stopped';
        delForceWrap.hidden = !isActive;
        delForceCheck.checked = false;
        delVolumeCheck.checked = false;
        delConfirmWrap.hidden = true;
        delConfirmInput.value = '';
        byId('del-confirm-target').textContent = inst.tenantId;
        byId('del-volume-path').textContent = inst.volumePath;
        syncDeleteSubmitEnabled();
        deleteDialog.showModal();
    }
    function syncDeleteSubmitEnabled() {
        if (!deleteTarget) {
            delSubmitBtn.disabled = true;
            return;
        }
        if (delVolumeCheck.checked) {
            delConfirmWrap.hidden = false;
            delSubmitBtn.disabled = delConfirmInput.value.trim() !== deleteTarget.tenantId;
            delSubmitBtn.textContent = '永久删除租户与数据卷';
        }
        else {
            delConfirmWrap.hidden = true;
            delSubmitBtn.disabled = false;
            delSubmitBtn.textContent = '确认删除租户';
        }
    }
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
        byId('btn-new-tenant').addEventListener('click', openCreateDialog);
        byId('btn-reload-instances').addEventListener('click', () => {
            void loadInstances();
        });
        pollBtn.addEventListener('click', () => {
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
                const action = btn.dataset.instAction ?? '';
                if (!tenantId)
                    return;
                if (action === 'detail') {
                    void openDrawer(tenantId);
                }
                else if (action === 'start' || action === 'stop' || action === 'restart') {
                    void runLifecycleAction(tenantId, action, false);
                }
                return;
            }
            const row = ev.target.closest('tr[data-row-tenant]');
            const tenantId = row?.dataset.rowTenant;
            if (tenantId) {
                void openDrawer(tenantId);
            }
        });
        // Drawer events & standards-compliant light-dismiss fallback for browsers without closedby="any"
        if (!('closedBy' in HTMLDialogElement.prototype)) {
            drawerDialog.addEventListener('click', (ev) => {
                if (ev.target !== drawerDialog)
                    return;
                const rect = drawerDialog.getBoundingClientRect();
                const inside = rect.top <= ev.clientY &&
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
            quotaDirty = false;
            renderTable();
            schedulePoll();
        });
        byId('drawer-btn-close').addEventListener('click', () => drawerDialog.close());
        drawerDialog.querySelectorAll('[data-drawer-tab]').forEach((btn) => {
            btn.addEventListener('click', () => {
                const next = (btn.dataset.drawerTab ?? 'overview');
                switchDrawerTab(next);
            });
        });
        byId('drawer-btn-refresh').addEventListener('click', () => {
            if (!selectedTenantId)
                return;
            if (drawerTab === 'logs') {
                void loadLogs(selectedTenantId);
            }
            else {
                quotaDirty = false;
                void refreshSingleDetail(selectedTenantId, true);
            }
        });
        byId('drawer-btn-start').addEventListener('click', () => {
            if (selectedTenantId)
                void runLifecycleAction(selectedTenantId, 'start', false);
        });
        byId('drawer-btn-stop').addEventListener('click', () => {
            if (selectedTenantId)
                void runLifecycleAction(selectedTenantId, 'stop', false);
        });
        byId('drawer-btn-restart').addEventListener('click', () => {
            if (selectedTenantId)
                void runLifecycleAction(selectedTenantId, 'restart', false);
        });
        byId('drawer-btn-disk').addEventListener('click', () => {
            if (selectedTenantId)
                void loadDiskUsage(selectedTenantId);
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
        drawerQuotaForm.addEventListener('submit', async (ev) => {
            ev.preventDefault();
            if (!selectedTenantId)
                return;
            const tokenVal = Number(dqTokenInput.value);
            const diskNum = Number(dqDiskNumInput.value);
            if (!Number.isFinite(tokenVal) || tokenVal < 0 || !Number.isInteger(tokenVal)) {
                notify('LLM Token 配额必须为非负整数', false);
                return;
            }
            if (!Number.isFinite(diskNum) || diskNum < 0) {
                notify('磁盘配额必须为非负数值', false);
                return;
            }
            const mult = dqDiskUnitSelect.value === 'GiB' ? GIB : MIB;
            const diskBytes = Math.round(diskNum * mult);
            const saveBtn = byId('drawer-btn-save-quotas');
            saveBtn.disabled = true;
            try {
                const res = await fetchJSONWithStatus(`/cloud-api/v1/admin/instances/${encodeURIComponent(selectedTenantId)}/quotas`, {
                    method: 'PATCH',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        llmTokenQuota: tokenVal,
                        diskQuotaBytes: diskBytes,
                    }),
                });
                quotaDirty = false;
                notify(`已更新租户 ${selectedTenantId} 配额`, true);
                if (data) {
                    const idx = data.instances.findIndex((it) => it.tenantId === selectedTenantId);
                    if (idx >= 0)
                        data.instances[idx] = res.instance;
                }
                renderDrawer(res.instance, true);
                renderTable();
            }
            catch (err) {
                const msg = err instanceof Error ? err.message : String(err);
                notify(`保存配额失败：${msg}`, false);
            }
            finally {
                saveBtn.disabled = false;
            }
        });
        byId('drawer-btn-reset-tokens').addEventListener('click', async () => {
            if (!selectedTenantId)
                return;
            const tenantId = selectedTenantId;
            const res = await askConfirm({
                title: `重置租户 ${tenantId} 的已用 Token？`,
                message: '将累计已消耗的 LLM Token 计数归零，对运行中实例立即生效。',
                confirmText: '确认归零',
            });
            if (!res.confirmed)
                return;
            try {
                const updated = await fetchJSONWithStatus(`/cloud-api/v1/admin/instances/${encodeURIComponent(tenantId)}/quotas`, {
                    method: 'PATCH',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ resetUsedTokens: true }),
                });
                notify(`已将租户 ${tenantId} 的 Token 计数归零`, true);
                if (data) {
                    const idx = data.instances.findIndex((it) => it.tenantId === tenantId);
                    if (idx >= 0)
                        data.instances[idx] = updated.instance;
                }
                renderDrawer(updated.instance, !quotaDirty);
                await loadInstances({ silent: true });
            }
            catch (err) {
                const msg = err instanceof Error ? err.message : String(err);
                notify(`重置 Token 失败：${msg}`, false);
            }
        });
        byId('drawer-btn-delete').addEventListener('click', () => {
            const inst = getSelectedInstance();
            if (inst)
                openDeleteDialog(inst);
        });
        // Logs controls
        logsTailSelect.addEventListener('change', () => {
            if (selectedTenantId && drawerTab === 'logs') {
                void loadLogs(selectedTenantId);
            }
        });
        byId('logs-btn-refresh').addEventListener('click', () => {
            if (selectedTenantId)
                void loadLogs(selectedTenantId);
        });
        byId('logs-btn-copy').addEventListener('click', async () => {
            const txt = logsViewerEl.textContent ?? '';
            if (!txt)
                return;
            try {
                await navigator.clipboard.writeText(txt);
                notify('已复制日志内容', true);
            }
            catch {
                notify('复制失败，请手动选中复制', false);
            }
        });
        byId('logs-btn-bottom').addEventListener('click', () => {
            logsViewerEl.scrollTop = logsViewerEl.scrollHeight;
        });
        // Create Tenant Modal
        byId('ct-cancel-btn').addEventListener('click', () => createDialog.close());
        createDialog.addEventListener('close', () => schedulePoll());
        createForm.addEventListener('submit', async (ev) => {
            ev.preventDefault();
            ctErrorEl.hidden = true;
            const tenantId = ctIdInput.value.trim();
            if (!TENANT_ID_RE.test(tenantId)) {
                ctErrorEl.textContent = '租户 ID 必须以小写字母或数字开头，仅包含小写字母、数字、- 和 _（最多 63 字符）';
                ctErrorEl.hidden = false;
                ctIdInput.focus();
                return;
            }
            const payload = {
                tenantId,
                startNow: ctStartNowCheck.checked,
            };
            if (ctTokenInput.value.trim() !== '') {
                const v = Number(ctTokenInput.value);
                if (!Number.isFinite(v) || v < 0 || !Number.isInteger(v)) {
                    ctErrorEl.textContent = 'LLM Token 配额必须为非负整数';
                    ctErrorEl.hidden = false;
                    return;
                }
                payload.llmTokenQuota = v;
            }
            if (ctDiskNumInput.value.trim() !== '') {
                const v = Number(ctDiskNumInput.value);
                if (!Number.isFinite(v) || v < 0) {
                    ctErrorEl.textContent = '磁盘配额必须为非负数值';
                    ctErrorEl.hidden = false;
                    return;
                }
                const mult = ctDiskUnitSelect.value === 'GiB' ? GIB : MIB;
                payload.diskQuotaBytes = Math.round(v * mult);
            }
            ctSubmitBtn.disabled = true;
            ctSubmitBtn.textContent = payload.startNow ? '创建并启动中…' : '创建中…';
            try {
                await fetchJSONWithStatus('/cloud-api/v1/admin/instances', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify(payload),
                });
                createDialog.close();
                showToast(payload.startNow ? `已创建并启动租户 ${tenantId}` : `已创建租户 ${tenantId}`, true);
                await loadInstances({ silent: true });
            }
            catch (err) {
                const httpErr = err;
                const msg = err instanceof Error ? err.message : String(err);
                if (payload.startNow && httpErr.status === 503) {
                    createDialog.close();
                    showToast(`租户 ${tenantId} 已创建，但启动失败：${msg}`, false);
                    await loadInstances({ silent: true });
                    return;
                }
                ctErrorEl.textContent = msg;
                ctErrorEl.hidden = false;
                await loadInstances({ silent: true });
            }
            finally {
                ctSubmitBtn.disabled = false;
                ctSubmitBtn.textContent = '创建租户';
            }
        });
        // Delete Tenant Modal
        byId('del-cancel-btn').addEventListener('click', () => deleteDialog.close());
        deleteDialog.addEventListener('close', () => {
            deleteTarget = null;
            schedulePoll();
        });
        delVolumeCheck.addEventListener('change', () => {
            syncDeleteSubmitEnabled();
            if (delVolumeCheck.checked)
                delConfirmInput.focus();
        });
        delConfirmInput.addEventListener('input', syncDeleteSubmitEnabled);
        deleteForm.addEventListener('submit', async (ev) => {
            ev.preventDefault();
            if (!deleteTarget)
                return;
            const targetId = deleteTarget.tenantId;
            const deleteVolume = delVolumeCheck.checked;
            const force = delForceCheck.checked;
            if (deleteVolume && delConfirmInput.value.trim() !== targetId) {
                syncDeleteSubmitEnabled();
                return;
            }
            delErrorEl.hidden = true;
            delSubmitBtn.disabled = true;
            delSubmitBtn.textContent = '删除中…';
            try {
                await fetchJSONWithStatus(`/cloud-api/v1/admin/instances/${encodeURIComponent(targetId)}`, {
                    method: 'DELETE',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        force,
                        deleteVolume,
                        confirmTenantId: deleteVolume ? delConfirmInput.value.trim() : '',
                    }),
                });
                diskCache.delete(targetId);
                deleteDialog.close();
                if (selectedTenantId === targetId && drawerDialog.open) {
                    drawerDialog.close();
                }
                showToast(deleteVolume ? `已删除租户 ${targetId} 并清理宿主机数据卷` : `已删除租户 ${targetId}（宿主机数据卷已保留）`, true);
                await loadInstances({ silent: true });
            }
            catch (err) {
                const httpErr = err;
                const msg = err instanceof Error ? err.message : String(err);
                if (httpErr.status === 409 && !force) {
                    delForceWrap.hidden = false;
                    delForceCheck.checked = true;
                    delErrorEl.textContent = `实例 ${targetId} 存在活跃任务，已自动勾选“强制中断”，请再次确认删除。`;
                    delErrorEl.hidden = false;
                }
                else {
                    delErrorEl.textContent = `删除租户失败：${msg}`;
                    delErrorEl.hidden = false;
                }
                syncDeleteSubmitEnabled();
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
