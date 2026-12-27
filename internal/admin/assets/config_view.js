import { CONFIG_FIELDS, CONFIG_GROUPS, EFFECT_META, FIELD_BY_KEY, buildConfigUpdatePayload, createConfigDraft, formatDefaultValue, formatSecretStatusText, getDirtyKeys, isConfigGroupVisible, isDriverIgnoredField, isFieldDirty, matchesConfigSearch, parseBytesInput, parseCpuVcpuToMilli, validateDirtyFields, validateFieldValue, } from './config_schema.js';
import { askConfirm, byId, copyText, fetchJSON, hideRefreshBanner, showRefreshBanner, showToast, } from './dom.js';
import { errorMessage, esc, formatDurationCanonical, formatNodeHeapReadout, splitBytesDisplay, splitDurationDisplay, } from './format.js';
const RESET_ICON_SVG = '<svg viewBox="0 0 24 24" width="13" height="13" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' +
    '<path d="M3 12a9 9 0 1 0 3-6.7L3 8"/><path d="M3 3v5h5"/>' +
    '</svg>';
export function initConfigView(deps) {
    let activeCategory = 'essential';
    let searchQuery = '';
    let configData = null;
    let draft = {
        draftValues: {},
        pendingResets: {},
        secretAction: 'keep',
        secretDraft: '',
    };
    let fieldErrors = {};
    let savingConfig = false;
    function hydrateConfigDraft(data) {
        configData = data;
        draft = createConfigDraft(data);
        fieldErrors = {};
    }
    function updateDirtyBar() {
        const dirtyKeys = getDirtyKeys(configData, draft);
        const bar = byId('dirty-bar');
        byId('dirty-count').textContent = String(dirtyKeys.length);
        byId('dirty-fields-preview').textContent = dirtyKeys.length
            ? dirtyKeys.slice(0, 4).join(', ') + (dirtyKeys.length > 4 ? ' …' : '')
            : '';
        bar.hidden = dirtyKeys.length === 0;
    }
    function renderConfigSummary() {
        const d = configData;
        if (!d)
            return;
        byId('cfg-running-count').textContent = String(d.runningInstances);
        const pathEl = byId('cfg-file-path');
        pathEl.textContent = d.filePath;
        pathEl.title = d.filePath;
        const statusChip = byId('cfg-file-status');
        statusChip.textContent = d.fileExists ? '0600 已持久化' : '基线默认';
        statusChip.className = `dot-tag ${d.fileExists ? 'dot-ok' : 'dot-muted'}`;
        const updatedEl = byId('cfg-updated-at');
        if (d.updatedAt) {
            const dt = new Date(d.updatedAt);
            updatedEl.textContent = `同步于 ${dt.toLocaleTimeString('zh-CN', { hour12: false })}`;
        }
        else {
            updatedEl.textContent = '沿用启动参数';
        }
        const overrideCount = CONFIG_FIELDS.filter((f) => Boolean(d.overriddenFields[f.key])).length;
        byId('cfg-override-count').textContent = String(overrideCount);
        byId('btn-reset-all').disabled = overrideCount === 0;
        const navBadge = byId('nav-override-count');
        navBadge.textContent = String(overrideCount);
        navBadge.hidden = overrideCount === 0;
        deps.onConfigSynced(d);
    }
    function renderConfigCardHTML(field) {
        const d = configData;
        if (!d)
            return '';
        const overridden = Boolean(d.overriddenFields[field.key]) && !draft.pendingResets[field.key];
        const dirty = isFieldDirty(field.key, configData, draft);
        const errText = fieldErrors[field.key] ?? '';
        const eff = EFFECT_META[field.effect];
        const val = field.key === 'masterDeepSeekApiKey' ? '' : draft.draftValues[field.key];
        const defText = formatDefaultValue(field, d.defaults);
        let controlHTML = '';
        let subInfoHTML = '';
        if (field.type === 'duration') {
            const parts = splitDurationDisplay(val);
            controlHTML =
                `<div class="joined-input">` +
                    `<input type="number" min="1" step="1" data-cfg-num="${field.key}" value="${esc(parts.num)}" aria-label="${esc(field.label)}数值" />` +
                    `<select data-cfg-unit="${field.key}" aria-label="${esc(field.label)}单位">` +
                    `<option value="s"${parts.unit === 's' ? ' selected' : ''}>秒</option>` +
                    `<option value="m"${parts.unit === 'm' ? ' selected' : ''}>分钟</option>` +
                    `<option value="h"${parts.unit === 'h' ? ' selected' : ''}>小时</option>` +
                    `</select>` +
                    `</div>`;
        }
        else if (field.type === 'cpu') {
            const vcpu = Number((Number(val) / 1000).toFixed(2));
            controlHTML =
                `<div class="joined-input">` +
                    `<input type="number" min="0.1" max="256" step="0.25" data-cfg-cpu="${field.key}" value="${esc(vcpu)}" aria-label="${esc(field.label)} (vCPU)" />` +
                    `<span class="joined-suffix">vCPU</span>` +
                    `</div>`;
        }
        else if (field.type === 'bytes') {
            const bParts = splitBytesDisplay(val, field.defaultUnit);
            controlHTML =
                `<div class="joined-input">` +
                    `<input type="number" min="${field.minBytes === 0 ? '0' : '1'}" step="any" data-cfg-bytes-num="${field.key}" value="${esc(bParts.num)}" aria-label="${esc(field.label)}数值" />` +
                    `<select data-cfg-bytes-unit="${field.key}" aria-label="${esc(field.label)}单位">` +
                    `<option value="MiB"${bParts.unit === 'MiB' ? ' selected' : ''}>MiB</option>` +
                    `<option value="GiB"${bParts.unit === 'GiB' ? ' selected' : ''}>GiB</option>` +
                    `</select>` +
                    `</div>`;
        }
        else if (field.type === 'percent') {
            const pct = Number(val);
            const memBytes = Number(draft.draftValues.defaultMemoryBytes ?? d.dynamic.defaultMemoryBytes);
            controlHTML =
                `<div class="joined-input joined-wide">` +
                    `<input type="number" min="0" max="90" step="5" data-cfg-percent="${field.key}" value="${esc(val)}" aria-label="${esc(field.label)} (%)" />` +
                    `<span class="joined-suffix">%</span>` +
                    `<button type="button" class="joined-btn" data-cfg-unlimited="${field.key}">自动</button>` +
                    `</div>`;
            subInfoHTML = `<span data-readout="${field.key}">${esc(formatNodeHeapReadout(memBytes, pct))}</span>`;
        }
        else if (field.type === 'tokens') {
            controlHTML =
                `<div class="joined-input joined-wide">` +
                    `<input type="number" min="0" step="1000" data-cfg-tokens="${field.key}" value="${esc(val)}" aria-label="${esc(field.label)}" />` +
                    `<button type="button" class="joined-btn" data-cfg-unlimited="${field.key}">不限制</button>` +
                    `</div>`;
        }
        else if (field.type === 'count') {
            controlHTML =
                `<div class="joined-input joined-wide">` +
                    `<input type="number" min="0" max="10000" step="1" data-cfg-count="${field.key}" value="${esc(val)}" aria-label="${esc(field.label)}" />` +
                    `<span class="joined-suffix">实例</span>` +
                    `<button type="button" class="joined-btn" data-cfg-unlimited="${field.key}">不限制</button>` +
                    `</div>`;
        }
        else if (field.type === 'bool') {
            const checked = Boolean(val);
            controlHTML =
                `<label class="switch-control" aria-label="${esc(field.label)}">` +
                    `<input type="checkbox" data-cfg-bool="${field.key}"${checked ? ' checked' : ''} />` +
                    `<span class="switch-track" aria-hidden="true"></span>` +
                    `</label>`;
        }
        else if (field.type === 'select') {
            const curVal = String(val ?? '');
            const opts = (field.options ?? [])
                .map((o) => `<option value="${esc(o.value)}"${o.value === curVal ? ' selected' : ''}>${esc(o.label)}</option>`)
                .join('');
            controlHTML = `<div class="text-control"><select data-cfg-select="${field.key}" aria-label="${esc(field.label)}">${opts}</select></div>`;
        }
        else if (field.type === 'secret') {
            const statusText = formatSecretStatusText(d.dynamic, draft.secretAction);
            controlHTML =
                `<div class="secret-control">` +
                    `<input type="password" id="cfg-secret-input" data-cfg-secret="masterDeepSeekApiKey" autocomplete="new-password" placeholder="${esc(statusText)}" value="${esc(draft.secretDraft)}" />` +
                    `<button type="button" class="icon-btn" data-toggle-secret="cfg-secret-input" aria-pressed="false" aria-label="显示密钥">` +
                    `<svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7-10-7-10-7Z"/><circle cx="12" cy="12" r="3"/></svg>` +
                    `</button>` +
                    `<button type="button" class="btn btn-ghost btn-xs" data-cfg-clear-secret="1">清空</button>` +
                    `</div>`;
            subInfoHTML = `<span data-readout="masterDeepSeekApiKey">${esc(statusText)}</span>`;
        }
        else {
            const inputType = field.type === 'url_optional' || field.type === 'url_required' ? 'url' : 'text';
            const required = field.type === 'text_required' || field.type === 'url_required' || field.type === 'hostname';
            controlHTML =
                `<div class="text-control"><input type="${inputType}" data-cfg-text="${field.key}" value="${esc(val ?? '')}" placeholder="${esc(field.placeholder ?? '')}" autocorrect="off" autocapitalize="none" spellcheck="false"${required ? ' required' : ''} /></div>`;
        }
        const extraNote = isDriverIgnoredField(field.key, d.static.driver)
            ? `<span class="chip chip-muted">${esc(d.static.driver)} 忽略</span>`
            : '';
        const canReset = overridden || dirty;
        if (overridden || dirty) {
            subInfoHTML = `${subInfoHTML ? `${subInfoHTML} · ` : ''}<span>默认 ${esc(defText)}</span>`;
        }
        const rowClasses = ['setting-row'];
        if (overridden)
            rowClasses.push('is-overridden');
        if (dirty)
            rowClasses.push('is-dirty');
        if (errText)
            rowClasses.push('is-invalid');
        return (`<div class="${rowClasses.join(' ')}" data-card-key="${field.key}">` +
            `<div class="setting-info">` +
            `<div class="setting-title-line">` +
            `<span class="e-dot ${eff.dot}" title="${eff.text}"></span>` +
            `<span class="setting-label">${esc(field.label)}</span>` +
            (overridden ? '<span class="chip chip-override">已覆盖</span>' : '') +
            extraNote +
            `<span class="setting-env">${esc(field.env)}</span>` +
            `</div>` +
            `<p class="setting-desc" title="${esc(field.desc)}">${esc(field.desc)}</p>` +
            `</div>` +
            `<div class="setting-control-col">` +
            `<div class="setting-control-main">` +
            controlHTML +
            `<button type="button" class="reset-icon-btn" data-cfg-reset="${field.key}" title="恢复启动默认：${esc(defText)}" aria-label="恢复 ${esc(field.label)} 为启动默认"${canReset ? '' : ' disabled'}>${RESET_ICON_SVG}</button>` +
            `</div>` +
            (subInfoHTML ? `<div class="setting-sub-row">${subInfoHTML}</div>` : '') +
            (errText ? `<div class="cfg-error" role="alert">${esc(errText)}</div>` : '') +
            `</div>` +
            `</div>`);
    }
    function renderConfigGrid() {
        if (!configData)
            return;
        renderConfigSummary();
        const q = searchQuery.trim();
        const essentialSec = document.querySelector('.setting-section[data-group="essential"]');
        const essentialGrid = byId('grid-essential');
        // When searching, always search across all 4 grouped sections so nothing is hidden.
        const showEssential = activeCategory === 'essential' && !q;
        if (essentialSec)
            essentialSec.hidden = !showEssential;
        if (showEssential) {
            essentialGrid.innerHTML = CONFIG_FIELDS.filter((f) => f.essential).map(renderConfigCardHTML).join('');
        }
        else {
            essentialGrid.innerHTML = '';
        }
        CONFIG_GROUPS.forEach((g) => {
            const groupEl = document.querySelector(`.setting-section[data-group="${g}"]`);
            const gridEl = byId(`grid-${g}`);
            const groupVisible = isConfigGroupVisible(g, activeCategory, q);
            const fields = groupVisible ? CONFIG_FIELDS.filter((f) => f.group === g && matchesConfigSearch(f, q)) : [];
            if (groupEl)
                groupEl.hidden = !groupVisible || fields.length === 0;
            gridEl.innerHTML = fields.map(renderConfigCardHTML).join('');
        });
        updateDirtyBar();
    }
    function refreshSingleCardState(key) {
        const row = document.querySelector(`.setting-row[data-card-key="${key}"]`);
        if (!row || !configData)
            return;
        const overridden = Boolean(configData.overriddenFields[key]) && !draft.pendingResets[key];
        const dirty = isFieldDirty(key, configData, draft);
        const errText = fieldErrors[key] ?? '';
        row.classList.toggle('is-overridden', overridden);
        row.classList.toggle('is-dirty', dirty);
        row.classList.toggle('is-invalid', Boolean(errText));
        const resetBtn = row.querySelector('[data-cfg-reset]');
        if (resetBtn)
            resetBtn.disabled = !(overridden || dirty);
        const existingErr = row.querySelector('.cfg-error');
        if (errText) {
            if (existingErr) {
                existingErr.textContent = errText;
            }
            else {
                const errDiv = document.createElement('div');
                errDiv.className = 'cfg-error';
                errDiv.setAttribute('role', 'alert');
                errDiv.textContent = errText;
                row.querySelector('.setting-control-col')?.appendChild(errDiv);
            }
        }
        else if (existingErr) {
            existingErr.remove();
        }
        updateDirtyBar();
    }
    function renderOverview() {
        const d = configData;
        const grid = byId('overview-grid');
        if (!d)
            return;
        const s = d.static;
        const row = (k, v) => `<div class="kv-row"><span class="kv-key">${esc(k)}</span><span class="kv-val">${v}</span></div>`;
        const boolBadge = (ok, yesText, noText) => `<span class="chip ${ok ? 'chip-immediate' : 'chip-muted'}">${esc(ok ? yesText : noText)}</span>`;
        grid.innerHTML =
            `<section class="panel">` +
                `<div class="panel-head"><div><h2>节点与网络入口</h2><p class="muted-text">控制面监听地址与对外访问基址（启动期只读）</p></div></div>` +
                `<div class="kv-list">` +
                row('Node ID', esc(s.nodeId)) +
                row('运行时驱动 (Driver)', `<span class="chip chip-nextboot">${esc(s.driver)}</span>`) +
                row('对外网关监听', esc(s.listenAddr)) +
                row('内部 LLM 代理监听', esc(s.llmProxyListenAddr)) +
                row('公网访问 URL', `${esc(s.publicBaseUrl)} ${boolBadge(s.isPublicHttps, 'HTTPS', 'HTTP')}`) +
                row('当前运行中租户实例', esc(String(d.runningInstances))) +
                `</div>` +
                `</section>` +
                `<section class="panel">` +
                `<div class="panel-head"><div><h2>存储路径与本地工具链</h2><p class="muted-text">持久化目录、动态覆盖文件与运行时二进制路径</p></div></div>` +
                `<div class="kv-list">` +
                row('数据根目录 (DataDir)', esc(s.dataDir)) +
                row('动态覆盖文件', esc(d.filePath)) +
                row('Podman / Docker 命令', esc(s.podmanBinary || '—')) +
                row('CloudRoot', esc(s.cloudRoot || '（当前工作目录）')) +
                row('DevRepoMount', esc(s.devRepoMount || '（自动探测子模块）')) +
                `</div>` +
                `</section>` +
                `<section class="panel">` +
                `<div class="panel-head"><div><h2>安全与管理员凭据状态</h2><p class="muted-text">所有敏感密钥仅驻留宿主机，此处仅显示配置状态</p></div></div>` +
                `<div class="kv-list">` +
                row('管理员账号', esc(s.adminUsername)) +
                row('管理员密码', boolBadge(s.hasAdminPassword, '已配置', '未设置')) +
                row('静态 Admin Bearer Token', boolBadge(s.hasAdminToken, '已启用', '未设置')) +
                row('会话 HS256 签名密钥', boolBadge(s.hasAuthSigningSecret, '已就绪', '未设置')) +
                row('开放自助注册（实时）', boolBadge(d.dynamic.allowSelfRegistration, '开启', '已关闭')) +
                row('工作区云控浮层（实时）', boolBadge(d.dynamic.workspaceShellEnabled, '开启', '已关闭')) +
                row('用户自助日志（实时）', boolBadge(d.dynamic.allowUserLogs, '开启', '已关闭')) +
                row('会话时长 / 记住我', esc(`${d.dynamic.sessionTtl} / ${d.dynamic.rememberSessionTtl}`)) +
                `</div>` +
                `</section>` +
                `<section class="panel">` +
                `<div class="panel-head"><div><h2>Firecracker MicroVM (Phase 2)</h2><p class="muted-text">Linux KVM 虚拟机内核与镜像配置</p></div></div>` +
                `<div class="kv-list">` +
                row('Kernel 镜像路径', esc(s.firecrackerKernelPath || '—')) +
                row('Rootfs 镜像路径', esc(s.firecrackerRootfsPath || '—')) +
                row('Jailer 路径', esc(s.firecrackerJailerPath || '—')) +
                row('快照状态支持', boolBadge(s.firecrackerEnableSnap, '已启用', '未启用')) +
                `</div>` +
                `</section>` +
                `<section class="panel">` +
                `<div class="panel-head"><div><h2>CubeSandbox MicroVM</h2><p class="muted-text">E2B 兼容远程 KVM 沙箱集群连接配置（启动期只读）</p></div></div>` +
                `<div class="kv-list">` +
                row('CubeAPI 地址', esc(s.cubeSandboxApiUrl || '—')) +
                row('CubeProxy 地址', esc(s.cubeSandboxProxyUrl || '—')) +
                row('路由域名后缀', esc(s.cubeSandboxDomain || 'cube.app')) +
                row('CubeAPI Key', boolBadge(s.hasCubeSandboxApiKey, '已配置', '未设置')) +
                row('自签 CA 证书路径', esc(s.cubeSandboxCaCertPath || '（系统信任池 / HTTP）')) +
                row('沙箱 TTL / 当前模板', esc(`${s.cubeSandboxTimeout || '30m'} / ${d.dynamic.cubeSandboxTemplateId || '—'}`)) +
                `</div>` +
                `</section>`;
    }
    function maybeShowRefreshBanner(data) {
        if (data && data.requiresInstanceRefresh) {
            const names = (data.affectedContainerFields ?? []).map((k) => FIELD_BY_KEY[k]?.label ?? k);
            showRefreshBanner('容器级参数已保存', `已更新容器级参数（${names.join('、')}）。当前有 ${data.runningInstances} 个运行中实例，可立即滚动刷新使其生效。`);
        }
    }
    async function saveDynamicConfig() {
        if (!configData || savingConfig)
            return;
        const dirtyKeys = getDirtyKeys(configData, draft);
        if (dirtyKeys.length === 0)
            return;
        const { errors, firstInvalidKey } = validateDirtyFields(dirtyKeys, draft);
        Object.assign(fieldErrors, errors);
        if (firstInvalidKey) {
            const currentlyVisible = Boolean(document.querySelector(`.setting-row[data-card-key="${firstInvalidKey}"]`));
            if (!currentlyVisible || searchQuery.trim() !== '') {
                activeCategory = 'all';
                searchQuery = '';
                byId('cfg-search').value = '';
                document.querySelectorAll('#view-config .pill-btn').forEach((p) => {
                    const isAll = p.dataset.cat === 'all';
                    p.classList.toggle('is-active', isAll);
                    p.setAttribute('aria-selected', String(isAll));
                });
            }
            renderConfigGrid();
            const badCard = document.querySelector(`.setting-row[data-card-key="${firstInvalidKey}"] input`);
            if (badCard) {
                badCard.scrollIntoView({ behavior: 'smooth', block: 'center' });
                badCard.focus();
            }
            showToast('部分配置值校验未通过，请检查标红项', false);
            return;
        }
        const payload = buildConfigUpdatePayload(dirtyKeys, draft);
        const saveBtn = byId('btn-save-config');
        savingConfig = true;
        saveBtn.disabled = true;
        try {
            const data = await fetchJSON('/cloud-api/v1/admin/config', {
                method: 'PUT',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(payload),
            });
            hydrateConfigDraft(data);
            renderConfigGrid();
            renderOverview();
            showToast('动态配置已保存至 runtime-config.json 并热生效', true);
            maybeShowRefreshBanner(data);
        }
        catch (err) {
            showToast(`保存配置失败：${errorMessage(err)}`, false);
        }
        finally {
            savingConfig = false;
            saveBtn.disabled = false;
        }
    }
    async function loadAdminConfig() {
        try {
            const data = await fetchJSON('/cloud-api/v1/admin/config', { cache: 'no-store' });
            hydrateConfigDraft(data);
            renderConfigGrid();
            renderOverview();
        }
        catch (err) {
            showToast(`加载动态配置失败：${errorMessage(err)}`, false);
        }
    }
    async function triggerRefreshInstances() {
        const res = await askConfirm({
            title: '应用配置到运行中实例？',
            message: '将对所有运行中的租户实例执行优雅滚动重启，以同步最新统一 LLM 目录与容器级配置。存在活跃任务的实例默认会被跳过。',
            confirmText: '开始滚动刷新',
            extraCheckboxLabel: '强制中断正在运行任务的实例（force=1）',
            extraChecked: false,
        });
        if (!res.confirmed)
            return;
        showToast('正在滚动刷新运行中的租户实例…', true);
        try {
            const url = `/cloud-api/v1/admin/llm/refresh-instances${res.extraChecked ? '?force=1' : ''}`;
            const summary = await fetchJSON(url, { method: 'POST' });
            hideRefreshBanner();
            showToast(`刷新完成：重启 ${(summary.restarted ?? []).length} 个，跳过活跃任务 ${(summary.skippedActive ?? []).length} 个，失败 ${(summary.failed ?? []).length} 个`, (summary.failed ?? []).length === 0);
            await Promise.all([loadAdminConfig(), deps.onInstancesRefreshed()]);
        }
        catch (err) {
            showToast(`刷新失败：${errorMessage(err)}`, false);
        }
    }
    function bindConfigFormEvents() {
        const form = byId('dynamic-config-form');
        form.addEventListener('input', (ev) => {
            const el = ev.target;
            if (!(el instanceof HTMLInputElement || el instanceof HTMLSelectElement))
                return;
            const durKey = (el.getAttribute('data-cfg-num') ?? el.getAttribute('data-cfg-unit'));
            if (durKey) {
                const numEl = form.querySelector(`[data-cfg-num="${durKey}"]`);
                const unitEl = form.querySelector(`[data-cfg-unit="${durKey}"]`);
                if (!numEl || !unitEl)
                    return;
                const formatted = formatDurationCanonical(numEl.value, unitEl.value);
                delete draft.pendingResets[durKey];
                draft.draftValues[durKey] = formatted || `${numEl.value}${unitEl.value}`;
                fieldErrors[durKey] = '';
                const ro = form.querySelector(`[data-readout="${durKey}"]`);
                if (ro)
                    ro.textContent = `Go 时长值：${formatted || '无效'}`;
                refreshSingleCardState(durKey);
                return;
            }
            const cpuKey = el.getAttribute('data-cfg-cpu');
            if (cpuKey) {
                const milli = parseCpuVcpuToMilli(el.value);
                delete draft.pendingResets[cpuKey];
                draft.draftValues[cpuKey] = milli;
                fieldErrors[cpuKey] = '';
                const roCpu = form.querySelector(`[data-readout="${cpuKey}"]`);
                if (roCpu)
                    roCpu.textContent = `= ${milli} mCPU`;
                refreshSingleCardState(cpuKey);
                return;
            }
            const bytesKey = (el.getAttribute('data-cfg-bytes-num') ??
                el.getAttribute('data-cfg-bytes-unit'));
            if (bytesKey) {
                const bNum = form.querySelector(`[data-cfg-bytes-num="${bytesKey}"]`);
                const bUnit = form.querySelector(`[data-cfg-bytes-unit="${bytesKey}"]`);
                if (!bNum || !bUnit)
                    return;
                const bytes = parseBytesInput(bNum.value, bUnit.value);
                delete draft.pendingResets[bytesKey];
                draft.draftValues[bytesKey] = bytes;
                fieldErrors[bytesKey] = '';
                const roB = form.querySelector(`[data-readout="${bytesKey}"]`);
                if (roB)
                    roB.textContent = `= ${bytes >= 0 ? bytes.toLocaleString('en-US') : '无效'} bytes`;
                if (bytesKey === 'defaultMemoryBytes') {
                    const roPct = form.querySelector('[data-readout="nodeMaxOldSpacePercent"]');
                    if (roPct) {
                        roPct.textContent = formatNodeHeapReadout(bytes, Number(draft.draftValues.nodeMaxOldSpacePercent ?? 0));
                    }
                }
                refreshSingleCardState(bytesKey);
                return;
            }
            const pctKey = el.getAttribute('data-cfg-percent');
            if (pctKey) {
                const pct = el.value === '' ? -1 : Number(el.value);
                delete draft.pendingResets[pctKey];
                draft.draftValues[pctKey] = pct;
                fieldErrors[pctKey] = '';
                const roP = form.querySelector(`[data-readout="${pctKey}"]`);
                if (roP && configData) {
                    const memBytes = Number(draft.draftValues.defaultMemoryBytes ?? configData.dynamic.defaultMemoryBytes);
                    roP.textContent = formatNodeHeapReadout(memBytes, pct);
                }
                refreshSingleCardState(pctKey);
                return;
            }
            const tokKey = el.getAttribute('data-cfg-tokens');
            if (tokKey) {
                const tok = el.value === '' ? -1 : Number(el.value);
                delete draft.pendingResets[tokKey];
                draft.draftValues[tokKey] = tok;
                fieldErrors[tokKey] = '';
                const roT = form.querySelector(`[data-readout="${tokKey}"]`);
                if (roT) {
                    roT.textContent =
                        tok === 0 ? '当前：不限制 Token 消耗' : tok > 0 ? `上限：${tok.toLocaleString('en-US')} tokens` : '无效数值';
                }
                refreshSingleCardState(tokKey);
                return;
            }
            const cntKey = el.getAttribute('data-cfg-count');
            if (cntKey) {
                const cnt = el.value === '' ? -1 : Number(el.value);
                delete draft.pendingResets[cntKey];
                draft.draftValues[cntKey] = cnt;
                fieldErrors[cntKey] = '';
                refreshSingleCardState(cntKey);
                return;
            }
            const textKey = el.getAttribute('data-cfg-text');
            if (textKey) {
                delete draft.pendingResets[textKey];
                draft.draftValues[textKey] = el.value;
                fieldErrors[textKey] = '';
                refreshSingleCardState(textKey);
                return;
            }
            if (el.getAttribute('data-cfg-secret')) {
                draft.secretDraft = el.value;
                draft.secretAction = el.value.trim() ? 'set' : 'keep';
                fieldErrors.masterDeepSeekApiKey = '';
                const roSec = form.querySelector('[data-readout="masterDeepSeekApiKey"]');
                if (roSec && configData) {
                    roSec.textContent =
                        draft.secretAction === 'set'
                            ? '待保存：将写入新的上游 API Key'
                            : configData.dynamic.hasMasterDeepSeekApiKey
                                ? `当前有效：${configData.dynamic.masterDeepSeekApiKeyPreview ?? ''}`
                                : '当前未配置回退密钥';
                }
                refreshSingleCardState('masterDeepSeekApiKey');
            }
        });
        form.addEventListener('change', (ev) => {
            const el = ev.target;
            if (!(el instanceof HTMLInputElement || el instanceof HTMLSelectElement))
                return;
            const boolKey = el.getAttribute('data-cfg-bool');
            const selectKey = el.getAttribute('data-cfg-select');
            if (boolKey && el instanceof HTMLInputElement) {
                delete draft.pendingResets[boolKey];
                draft.draftValues[boolKey] = el.checked;
                refreshSingleCardState(boolKey);
            }
            else if (selectKey && el instanceof HTMLSelectElement) {
                delete draft.pendingResets[selectKey];
                draft.draftValues[selectKey] = el.value;
                fieldErrors[selectKey] = '';
                refreshSingleCardState(selectKey);
            }
            else if (el.getAttribute('data-cfg-unit') || el.getAttribute('data-cfg-bytes-unit')) {
                el.dispatchEvent(new Event('input', { bubbles: true }));
            }
        });
        form.addEventListener('blur', (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const card = ev.target.closest('.setting-row');
            if (!card)
                return;
            const key = card.dataset.cardKey;
            if (!key)
                return;
            const field = FIELD_BY_KEY[key];
            if (!field || field.type === 'secret' || field.type === 'bool')
                return;
            fieldErrors[key] = validateFieldValue(field, draft.draftValues[key]);
            refreshSingleCardState(key);
        }, true);
        form.addEventListener('click', (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const btn = ev.target.closest('button');
            if (!btn)
                return;
            const unlimitedKey = btn.getAttribute('data-cfg-unlimited');
            if (unlimitedKey) {
                delete draft.pendingResets[unlimitedKey];
                draft.draftValues[unlimitedKey] = 0;
                fieldErrors[unlimitedKey] = '';
                renderConfigGrid();
                return;
            }
            if (btn.getAttribute('data-cfg-clear-secret')) {
                draft.secretDraft = '';
                draft.secretAction = 'clear';
                renderConfigGrid();
                return;
            }
            const resetKey = btn.getAttribute('data-cfg-reset');
            if (resetKey && configData) {
                if (resetKey === 'masterDeepSeekApiKey') {
                    draft.secretDraft = '';
                    draft.secretAction = configData.overriddenFields.masterDeepSeekApiKey ? 'reset' : 'keep';
                }
                else {
                    draft.draftValues[resetKey] = configData.defaults[resetKey];
                    if (configData.overriddenFields[resetKey]) {
                        draft.pendingResets[resetKey] = true;
                    }
                    else {
                        delete draft.pendingResets[resetKey];
                    }
                    fieldErrors[resetKey] = '';
                }
                renderConfigGrid();
            }
        });
        form.addEventListener('submit', (ev) => {
            ev.preventDefault();
            void saveDynamicConfig();
        });
        byId('btn-discard-config').addEventListener('click', () => {
            if (!configData)
                return;
            hydrateConfigDraft(configData);
            renderConfigGrid();
            showToast('已放弃未保存更改', true);
        });
    }
    function bindConfigToolbarEvents() {
        document.querySelectorAll('#view-config .pill-btn').forEach((btn) => {
            btn.addEventListener('click', () => {
                activeCategory = (btn.dataset.cat ?? 'all');
                document.querySelectorAll('#view-config .pill-btn').forEach((p) => {
                    const active = p === btn;
                    p.classList.toggle('is-active', active);
                    p.setAttribute('aria-selected', String(active));
                });
                renderConfigGrid();
            });
        });
        byId('cfg-search').addEventListener('input', (ev) => {
            if (ev.target instanceof HTMLInputElement) {
                searchQuery = ev.target.value;
                renderConfigGrid();
            }
        });
        byId('btn-copy-path').addEventListener('click', async () => {
            const text = byId('cfg-file-path').textContent ?? '';
            if (!text || text === '—')
                return;
            const ok = await copyText(text);
            showToast(ok ? '已复制配置文件路径' : '复制失败，请手动选中复制', ok);
        });
        byId('btn-reload-disk').addEventListener('click', async () => {
            showToast('正在从磁盘重新加载 runtime-config.json…', true);
            try {
                const data = await fetchJSON('/cloud-api/v1/admin/config/reload', { method: 'POST' });
                hydrateConfigDraft(data);
                renderConfigGrid();
                renderOverview();
                showToast('已从磁盘重载 runtime-config.json 并生效', true);
                maybeShowRefreshBanner(data);
            }
            catch (err) {
                showToast(`磁盘重载失败（已保留原运行配置）：${errorMessage(err)}`, false);
            }
        });
        byId('btn-reset-all').addEventListener('click', async () => {
            const res = await askConfirm({
                title: '全部恢复启动默认值？',
                message: '将清空 runtime-config.json 中的所有自定义覆盖项，恢复为进程启动时的 CLI 参数与环境变量基线并立即生效。',
                confirmText: '全部恢复默认',
                danger: true,
            });
            if (!res.confirmed)
                return;
            try {
                const data = await fetchJSON('/cloud-api/v1/admin/config/reset', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ all: true }),
                });
                hydrateConfigDraft(data);
                renderConfigGrid();
                renderOverview();
                showToast('已全部恢复为启动默认值', true);
                maybeShowRefreshBanner(data);
            }
            catch (err) {
                showToast(`恢复默认失败：${errorMessage(err)}`, false);
            }
        });
        byId('btn-refresh-instances').addEventListener('click', () => void triggerRefreshInstances());
        byId('btn-banner-refresh').addEventListener('click', () => void triggerRefreshInstances());
        byId('btn-banner-dismiss').addEventListener('click', () => hideRefreshBanner());
    }
    bindConfigFormEvents();
    bindConfigToolbarEvents();
    return {
        loadAdminConfig,
        hasUnsavedChanges: () => getDirtyKeys(configData, draft).length > 0,
        triggerRefreshInstances,
    };
}
