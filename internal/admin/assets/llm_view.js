import { askConfirm, byId, fetchJSON, notifyAuthExpired, parseErrorResponseText, showRefreshBanner, showToast, } from './dom.js';
import { errorMessage, esc, parseDownloadFilename } from './format.js';
import { LEVELS, buildUpsertProviderPayload, defaultReasoningRows, filterDiscoveredModels, fromApiModel, getLLMPreset, mergeDiscoveredModels, newEmptyModel, nextUnusedReasoningLevel, normalizeImportErrorResponse, parseImportJSONText, } from './llm_model.js';
async function readImportErrorResponse(resp, fallbackLabel) {
    try {
        const errBody = await resp.json();
        return normalizeImportErrorResponse(errBody, resp.status, fallbackLabel);
    }
    catch {
        return [{ index: -1, message: `HTTP ${resp.status}` }];
    }
}
export function initLLMView() {
    const listEl = byId('provider-list');
    const editorEl = byId('models-editor');
    const defaultSelectEl = byId('f-default-model');
    const providerForm = byId('provider-form');
    let providers = [];
    let draftModels = [];
    let discovered = [];
    // 1. Rendering helpers
    function syncDefaultModelSelect(selectedId) {
        const current = selectedId !== undefined ? selectedId : defaultSelectEl.value;
        let opts = '<option value="">（自动取首个模型）</option>';
        draftModels.forEach((m) => {
            if (!m.id.trim())
                return;
            const label = m.name ? `${m.name} (${m.id})` : m.id;
            opts += `<option value="${esc(m.id)}"${m.id === current ? ' selected' : ''}>${esc(label)}</option>`;
        });
        defaultSelectEl.innerHTML = opts;
    }
    function renderModelsEditor() {
        if (!draftModels.length) {
            editorEl.innerHTML = '<div class="muted-text">请点击“+ 添加模型”或“从上游拉取模型”。</div>';
            syncDefaultModelSelect();
            return;
        }
        editorEl.innerHTML = draftModels
            .map((m, idx) => {
            const hasText = m.input.includes('text');
            const hasImage = m.input.includes('image');
            let reasoningHTML = '';
            if (m.reasoningEnabled) {
                const rowsHTML = m.reasoningRows
                    .map((r, rIdx) => {
                    const opts = LEVELS.map((l) => `<option value="${l}"${r.level === l ? ' selected' : ''}>${l}</option>`).join('');
                    const ph = r.level === 'off' ? '留空表示关闭指令' : r.level;
                    return (`<div class="reasoning-row" data-ridx="${rIdx}">` +
                        `<select data-rfield="level">${opts}</select>` +
                        `<input type="text" data-rfield="value" value="${esc(r.value)}" placeholder="API 发送值（默认 ${ph}）" />` +
                        `<button type="button" class="btn btn-danger btn-xs" data-raction="del">删</button>` +
                        `</div>`);
                })
                    .join('');
                reasoningHTML =
                    `<div class="reasoning-rows">${rowsHTML}` +
                        `<div><button type="button" class="btn btn-secondary btn-xs" data-maction="add-level">+ 添加思考档位</button></div></div>`;
            }
            return (`<div class="model-item" data-midx="${idx}">` +
                `<div class="model-item-head">` +
                `<span class="model-item-title">${esc(m.id || `模型 #${idx + 1}`)}</span>` +
                `<button type="button" class="btn btn-danger btn-xs" data-maction="remove">移除</button>` +
                `</div>` +
                `<div class="form-grid-2">` +
                `<div class="field"><label>模型 ID *</label><input type="text" data-mfield="id" value="${esc(m.id)}" placeholder="deepseek-chat" autocorrect="off" autocapitalize="none" spellcheck="false" required /></div>` +
                `<div class="field"><label>显示名称</label><input type="text" data-mfield="name" value="${esc(m.name)}" placeholder="DeepSeek Chat" /></div>` +
                `</div>` +
                `<div class="form-grid-2">` +
                `<div class="field"><label>上下文窗口 (tokens)</label><input type="number" min="1" data-mfield="contextWindow" value="${esc(m.contextWindow)}" placeholder="128000" /></div>` +
                `<div class="field"><label>最大输出 (tokens)</label><input type="number" min="1" data-mfield="maxTokens" value="${esc(m.maxTokens)}" placeholder="8192" /></div>` +
                `</div>` +
                `<div class="checks-row">` +
                `<span class="muted-text">输入模态：</span>` +
                `<label class="check-inline"><input type="checkbox" data-minput="text"${hasText ? ' checked' : ''} /> 文本 (Text)</label>` +
                `<label class="check-inline"><input type="checkbox" data-minput="image"${hasImage ? ' checked' : ''} /> 图像 (Image)</label>` +
                `</div>` +
                `<div class="reasoning-box">` +
                `<label class="check-inline"><input type="checkbox" data-mfield="reasoningEnabled"${m.reasoningEnabled ? ' checked' : ''} /> 启用思考强度（Reasoning Levels）</label>` +
                reasoningHTML +
                `</div>` +
                `</div>`);
        })
            .join('');
        syncDefaultModelSelect();
    }
    function fillProviderForm(p) {
        // Calling reset() clears browser :user-invalid state so empty required fields do not render red prematurely.
        providerForm.reset();
        const idInput = byId('f-id');
        idInput.value = p ? p.providerId : '';
        idInput.readOnly = Boolean(p);
        byId('f-name').value = p ? p.displayName : '';
        byId('f-protocol').value = p ? p.protocol : 'anthropic-messages';
        byId('f-url').value = p ? p.baseUrl : '';
        const keyInput = byId('f-key');
        keyInput.value = '';
        keyInput.type = 'password';
        const keyToggle = document.querySelector('button[data-toggle-secret="f-key"]');
        if (keyToggle) {
            keyToggle.setAttribute('aria-pressed', 'false');
            keyToggle.setAttribute('aria-label', '显示 API Key');
        }
        byId('f-enabled').checked = p ? Boolean(p.enabled) : true;
        byId('f-default').checked = p ? Boolean(p.isDefault) : false;
        byId('llm-form-title').textContent = p ? `编辑提供商：${p.providerId}` : '新增 LLM 提供商';
        draftModels = p && p.models && p.models.length ? p.models.map(fromApiModel) : [newEmptyModel()];
        renderModelsEditor();
        syncDefaultModelSelect(p ? p.defaultModelId ?? '' : '');
    }
    function renderProviderList() {
        byId('nav-provider-count').textContent = String(providers.length);
        if (!providers.length) {
            listEl.innerHTML = '<div class="muted-text">尚未配置统一 LLM 提供商，可使用右侧快捷模板快速添加。</div>';
            return;
        }
        listEl.innerHTML = providers
            .map((p) => {
            let badges = `<span class="chip chip-nextboot">${esc(p.protocol)}</span>`;
            if (p.isDefault)
                badges += '<span class="chip chip-immediate">默认</span>';
            if (!p.enabled)
                badges += '<span class="chip chip-danger">已禁用</span>';
            const mRows = (p.models ?? [])
                .map((m) => {
                let caps = '';
                const inputs = m.input && m.input.length ? m.input : ['text'];
                if (inputs.includes('text'))
                    caps += '<span class="chip chip-muted">文本</span>';
                if (inputs.includes('image'))
                    caps += '<span class="chip chip-newtenant">图像</span>';
                if (m.reasoningEfforts && Object.keys(m.reasoningEfforts).length) {
                    caps += `<span class="chip chip-override">思考: ${esc(Object.keys(m.reasoningEfforts).join('/'))}</span>`;
                }
                return (`<div class="model-summary">` +
                    `<div><code>${esc(m.id)}</code>${m.name ? ` <span class="muted-text">${esc(m.name)}</span>` : ''}</div>` +
                    `<div class="inline-actions">${caps}</div>` +
                    `</div>`);
            })
                .join('');
            return (`<div class="provider-card" data-id="${esc(p.providerId)}">` +
                `<div class="provider-title">${esc(p.displayName)} <code>(${esc(p.providerId)})</code> ${badges}</div>` +
                `<div class="provider-sub">Base URL: <code>${esc(p.baseUrl)}</code></div>` +
                `<div class="provider-sub">API Key: ${p.hasApiKey ? `<code>${esc(p.apiKeyPreview)}</code>` : '未设置'}${p.defaultModelId ? ` · 默认模型: <code>${esc(p.defaultModelId)}</code>` : ''}</div>` +
                `<div class="model-summary-list">${mRows}</div>` +
                `<div class="inline-actions">` +
                `<button type="button" class="btn btn-secondary btn-xs" data-action="edit">编辑</button>` +
                `<button type="button" class="btn btn-secondary btn-xs" data-action="test">测试连通性</button>` +
                `<button type="button" class="btn btn-ghost btn-xs" data-action="export">导出</button>` +
                `<button type="button" class="btn btn-danger btn-xs" data-action="delete">删除</button>` +
                `</div>` +
                `</div>`);
        })
            .join('');
    }
    function renderDiscoverList() {
        const query = byId('discover-filter').value;
        const el = byId('discover-list');
        const items = filterDiscoveredModels(discovered, query);
        if (!items.length) {
            el.innerHTML = '<div class="muted-text">无匹配候选模型</div>';
            return;
        }
        el.innerHTML = items
            .map((m) => `<label class="discover-row"><input type="checkbox" value="${esc(m.id)}" /> <code>${esc(m.id)}</code> ${m.name ? `<span class="muted-text">${esc(m.name)}</span>` : ''}</label>`)
            .join('');
    }
    // 2. Model editor & preset events
    function bindModelEditorAndPresetEvents() {
        editorEl.addEventListener('input', (ev) => {
            const target = ev.target;
            if (!(target instanceof HTMLInputElement || target instanceof HTMLSelectElement))
                return;
            const item = target.closest('.model-item');
            if (!item)
                return;
            const idx = Number(item.dataset.midx);
            const m = draftModels[idx];
            if (!m)
                return;
            const field = target.getAttribute('data-mfield');
            if (field === 'id' || field === 'name' || field === 'contextWindow' || field === 'maxTokens') {
                m[field] = target.value;
                if (field === 'id') {
                    const titleEl = item.querySelector('.model-item-title');
                    if (titleEl)
                        titleEl.textContent = m.id || `模型 #${idx + 1}`;
                    syncDefaultModelSelect();
                }
                return;
            }
            const rRow = target.closest('.reasoning-row');
            if (rRow) {
                const rIdx = Number(rRow.dataset.ridx);
                const rField = target.getAttribute('data-rfield');
                const row = m.reasoningRows[rIdx];
                if (row && rField === 'value') {
                    row.value = target.value;
                }
            }
        });
        editorEl.addEventListener('change', (ev) => {
            const target = ev.target;
            if (!(target instanceof HTMLInputElement || target instanceof HTMLSelectElement))
                return;
            const item = target.closest('.model-item');
            if (!item)
                return;
            const idx = Number(item.dataset.midx);
            const m = draftModels[idx];
            if (!m)
                return;
            const minput = target.getAttribute('data-minput');
            if (minput && target instanceof HTMLInputElement) {
                const set = new Set(m.input);
                if (target.checked)
                    set.add(minput);
                else
                    set.delete(minput);
                let forcedDefault = false;
                if (set.size === 0) {
                    set.add('text');
                    forcedDefault = true;
                }
                m.input = Array.from(set);
                if (forcedDefault)
                    renderModelsEditor();
                return;
            }
            if (target.getAttribute('data-mfield') === 'reasoningEnabled' && target instanceof HTMLInputElement) {
                m.reasoningEnabled = target.checked;
                if (m.reasoningEnabled && !m.reasoningRows.length) {
                    m.reasoningRows = defaultReasoningRows();
                }
                renderModelsEditor();
                return;
            }
            const rRow = target.closest('.reasoning-row');
            if (rRow && target.getAttribute('data-rfield') === 'level') {
                const rIdx = Number(rRow.dataset.ridx);
                const nextLvl = target.value;
                const row = m.reasoningRows[rIdx];
                if (row) {
                    row.level = nextLvl;
                    row.value = nextLvl === 'off' ? '' : nextLvl;
                    renderModelsEditor();
                }
            }
        });
        editorEl.addEventListener('click', (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const item = ev.target.closest('.model-item');
            if (!item)
                return;
            const idx = Number(item.dataset.midx);
            const m = draftModels[idx];
            if (!m)
                return;
            const mAct = ev.target.getAttribute('data-maction');
            if (mAct === 'remove') {
                draftModels.splice(idx, 1);
                renderModelsEditor();
                return;
            }
            if (mAct === 'add-level') {
                const next = nextUnusedReasoningLevel(m.reasoningRows);
                if (!next) {
                    showToast('全部 7 个思考强度档位已添加', false);
                    return;
                }
                m.reasoningRows.push({ level: next, value: next === 'off' ? '' : next });
                renderModelsEditor();
                return;
            }
            if (ev.target.getAttribute('data-raction') === 'del') {
                const rRow = ev.target.closest('.reasoning-row');
                if (rRow) {
                    m.reasoningRows.splice(Number(rRow.dataset.ridx), 1);
                    renderModelsEditor();
                }
            }
        });
        document.querySelector('.presets')?.addEventListener('click', (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const presetKey = ev.target.getAttribute('data-preset');
            if (!presetKey)
                return;
            const preset = getLLMPreset(presetKey);
            if (!preset)
                return;
            fillProviderForm(null);
            byId('f-id').value = preset.providerId;
            byId('f-name').value = preset.displayName;
            byId('f-protocol').value = preset.protocol;
            byId('f-url').value = preset.baseUrl;
            draftModels = preset.models;
            renderModelsEditor();
            syncDefaultModelSelect(draftModels[0]?.id ?? '');
        });
        byId('btn-add-model').addEventListener('click', () => {
            draftModels.push(newEmptyModel());
            renderModelsEditor();
        });
    }
    // 3. Upstream model discovery
    function bindDiscoveryEvents() {
        byId('discover-filter').addEventListener('input', renderDiscoverList);
        byId('btn-discover-close').addEventListener('click', () => {
            byId('discover-box').hidden = true;
        });
        const discoverBtn = byId('btn-discover');
        discoverBtn.addEventListener('click', async () => {
            if (discoverBtn.disabled)
                return;
            const payload = {
                providerId: byId('f-id').value.trim(),
                protocol: byId('f-protocol').value,
                baseUrl: byId('f-url').value.trim(),
                apiKey: byId('f-key').value.trim(),
            };
            if (!payload.baseUrl) {
                showToast('请先填写上游 Base URL', false);
                return;
            }
            discoverBtn.disabled = true;
            const prevLabel = discoverBtn.textContent ?? '从上游拉取';
            discoverBtn.textContent = '拉取中…';
            showToast('正在从上游拉取可用模型…', true);
            try {
                const data = await fetchJSON('/cloud-api/v1/admin/llm/discover-models', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify(payload),
                });
                discovered = data.models ?? [];
                byId('discover-box').hidden = false;
                renderDiscoverList();
                showToast(`拉取到 ${discovered.length} 个上游模型`, true);
            }
            catch (err) {
                showToast(`拉取模型失败：${errorMessage(err)}`, false);
            }
            finally {
                discoverBtn.disabled = false;
                discoverBtn.textContent = prevLabel;
            }
        });
        byId('btn-discover-apply').addEventListener('click', () => {
            const checked = Array.from(document.querySelectorAll('#discover-list input:checked')).map((el) => el.value);
            draftModels = mergeDiscoveredModels(draftModels, discovered, checked);
            byId('discover-box').hidden = true;
            renderModelsEditor();
        });
    }
    // 4. Provider CRUD & export download
    async function loadProviders() {
        try {
            const data = await fetchJSON('/cloud-api/v1/admin/llm/providers', {
                cache: 'no-store',
            });
            providers = data.providers ?? [];
            renderProviderList();
        }
        catch (err) {
            showToast(`加载提供商失败：${errorMessage(err)}`, false);
        }
    }
    async function exportLLMProviders(providerId) {
        if (!providerId && providers.length === 0) {
            showToast('当前没有可导出的 LLM 提供商', false);
            return;
        }
        try {
            const resp = await fetch('/cloud-api/v1/admin/llm/export', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(providerId ? { providerId } : {}),
            });
            if (!resp.ok) {
                if (resp.status === 401)
                    notifyAuthExpired();
                const parsed = parseErrorResponseText(await resp.text(), `HTTP ${resp.status}`);
                throw new Error(parsed.message);
            }
            const blob = await resp.blob();
            const fallbackName = providerId
                ? `dsh-cloud-llm-${providerId}.json`
                : 'dsh-cloud-llm-providers.json';
            const filename = parseDownloadFilename(resp.headers.get('Content-Disposition'), fallbackName);
            const url = URL.createObjectURL(blob);
            const link = document.createElement('a');
            link.href = url;
            link.download = filename;
            document.body.appendChild(link);
            link.click();
            link.remove();
            setTimeout(() => URL.revokeObjectURL(url), 1000);
            const label = providerId ? `提供商 ${providerId}` : `${providers.length} 个 LLM 提供商`;
            showToast(`已导出 ${label}（文件包含明文 API Key，请妥善保管）`, true);
        }
        catch (err) {
            showToast(`导出失败：${errorMessage(err)}`, false);
        }
    }
    function bindProviderCrudEvents() {
        listEl.addEventListener('click', async (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const btn = ev.target.closest('button[data-action]');
            if (!btn)
                return;
            const card = btn.closest('.provider-card');
            const id = card?.dataset.id;
            const action = btn.dataset.action;
            if (!id || !action)
                return;
            const target = providers.find((p) => p.providerId === id);
            if (!target)
                return;
            if (action === 'edit') {
                fillProviderForm(target);
            }
            else if (action === 'export') {
                void exportLLMProviders(id);
            }
            else if (action === 'test') {
                showToast(`正在测试 ${id} 连通性…`, true);
                try {
                    const res = await fetchJSON(`/cloud-api/v1/admin/llm/providers/${encodeURIComponent(id)}/test`, { method: 'POST' });
                    showToast(`[${id}] ${res.message}`, Boolean(res.ok));
                }
                catch (err) {
                    showToast(`测试失败：${errorMessage(err)}`, false);
                }
            }
            else if (action === 'delete') {
                const res = await askConfirm({
                    title: '删除 LLM 提供商？',
                    message: `确认删除提供商 “${id}”？删除后宿主机 LLM 代理将立即停止转发该提供商的请求。`,
                    confirmText: '确认删除',
                    danger: true,
                });
                if (!res.confirmed)
                    return;
                try {
                    await fetchJSON(`/cloud-api/v1/admin/llm/providers/${encodeURIComponent(id)}`, { method: 'DELETE' });
                    showToast(`已删除 ${id}`, true);
                    fillProviderForm(null);
                    await loadProviders();
                }
                catch (err) {
                    showToast(`删除失败：${errorMessage(err)}`, false);
                }
            }
        });
        const saveBtn = byId('btn-save-provider');
        providerForm.addEventListener('submit', async (ev) => {
            ev.preventDefault();
            if (saveBtn.disabled)
                return;
            const id = byId('f-id').value.trim();
            const payload = buildUpsertProviderPayload({
                displayName: byId('f-name').value,
                protocol: byId('f-protocol').value,
                baseUrl: byId('f-url').value,
                apiKey: byId('f-key').value,
                enabled: byId('f-enabled').checked,
                isDefault: byId('f-default').checked,
                defaultModelId: defaultSelectEl.value,
            }, draftModels);
            saveBtn.disabled = true;
            const prevLabel = saveBtn.textContent ?? '保存提供商';
            saveBtn.textContent = '保存中…';
            try {
                await fetchJSON(`/cloud-api/v1/admin/llm/providers/${encodeURIComponent(id)}`, {
                    method: 'PUT',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify(payload),
                });
                showToast(`已保存 ${id}（上游 Key/URL 已热生效；模型目录变更可点击“刷新运行中实例”）`, true);
                fillProviderForm(null);
                await loadProviders();
            }
            catch (err) {
                showToast(`保存失败：${errorMessage(err)}`, false);
            }
            finally {
                saveBtn.disabled = false;
                saveBtn.textContent = prevLabel;
            }
        });
        byId('btn-new-provider').addEventListener('click', () => fillProviderForm(null));
        byId('btn-reset-provider').addEventListener('click', () => fillProviderForm(null));
        byId('btn-export-llm').addEventListener('click', () => {
            void exportLLMProviders();
        });
    }
    // 5. Import dialog (dry-run preview + commit)
    function bindLLMImportDialog() {
        const dialog = byId('llm-import-dialog');
        const form = byId('llm-import-form');
        const fileInput = byId('llm-import-file');
        const pickFileBtn = byId('llm-import-pick-file');
        const previewBtn = byId('llm-import-preview-btn');
        const jsonArea = byId('llm-import-json');
        const previewBox = byId('llm-import-preview');
        const replaceWarn = byId('llm-import-replace-warn');
        const cancelBtn = byId('llm-import-cancel-btn');
        const submitBtn = byId('llm-import-submit-btn');
        const modeRadios = Array.from(dialog.querySelectorAll('input[name="llmImportMode"]'));
        let previewValidated = false;
        let lastPreviewKey = '';
        let submitting = false;
        let previewSeq = 0;
        let previewAbort = null;
        const getMode = () => {
            const checked = modeRadios.find((r) => r.checked);
            return checked?.value === 'replace' ? 'replace' : 'merge';
        };
        const syncModeUI = () => {
            const isReplace = getMode() === 'replace';
            replaceWarn.hidden = !isReplace;
            submitBtn.textContent = isReplace ? '确认全量替换' : '确认导入';
            submitBtn.className = `btn btn-sm ${isReplace ? 'btn-danger' : 'btn-primary'}`;
        };
        const invalidatePreview = () => {
            previewValidated = false;
            lastPreviewKey = '';
            submitBtn.disabled = true;
        };
        const cancelPendingPreview = () => {
            previewSeq++;
            if (previewAbort) {
                previewAbort.abort();
                previewAbort = null;
            }
            previewBtn.disabled = false;
            previewBtn.textContent = '校验并预览';
        };
        const renderPreviewErrors = (errors) => {
            previewBox.hidden = false;
            previewBox.className = 'import-preview is-error';
            const items = errors
                .map((e) => {
                const prefix = e.index >= 0 ? `第 ${e.index + 1} 项${e.providerId ? ` (${e.providerId})` : ''}：` : '';
                return `<li>${esc(prefix + e.message)}</li>`;
            })
                .join('');
            previewBox.innerHTML =
                `<div><strong>校验未通过（共 ${errors.length} 处错误）</strong></div>` +
                    `<ul class="import-preview-list is-err">${items}</ul>`;
        };
        const renderPreviewSummary = (summary) => {
            previewBox.hidden = false;
            previewBox.className = 'import-preview is-ok';
            const renderChips = (ids, chipClass) => ids.length
                ? ids.map((id) => `<span class="chip ${chipClass}"><code>${esc(id)}</code></span>`).join('')
                : '<span class="muted-text">无</span>';
            let html = `<div class="import-preview-row"><span class="import-preview-label">将新增 (${summary.created.length})</span><div class="import-preview-chips">${renderChips(summary.created, 'chip-immediate')}</div></div>` +
                `<div class="import-preview-row"><span class="import-preview-label">将更新 (${summary.updated.length})</span><div class="import-preview-chips">${renderChips(summary.updated, 'chip-nextboot')}</div></div>`;
            if (getMode() === 'replace' || summary.deleted.length > 0) {
                html += `<div class="import-preview-row"><span class="import-preview-label">将删除 (${summary.deleted.length})</span><div class="import-preview-chips">${renderChips(summary.deleted, 'chip-danger')}</div></div>`;
            }
            if (summary.warnings.length > 0) {
                const warnItems = summary.warnings.map((w) => `<li>${esc(w)}</li>`).join('');
                html += `<div><strong>注意事项</strong></div><ul class="import-preview-list is-warn">${warnItems}</ul>`;
            }
            previewBox.innerHTML = html;
        };
        const runPreview = async () => {
            cancelPendingPreview();
            const mySeq = previewSeq;
            invalidatePreview();
            const rawSnapshot = jsonArea.value;
            const parsed = parseImportJSONText(rawSnapshot);
            if (!parsed.ok) {
                renderPreviewErrors([{ index: -1, message: parsed.message }]);
                return false;
            }
            const mode = getMode();
            const controller = new AbortController();
            previewAbort = controller;
            previewBtn.disabled = true;
            previewBtn.textContent = '校验中…';
            try {
                const resp = await fetch('/cloud-api/v1/admin/llm/import', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    signal: controller.signal,
                    body: JSON.stringify({
                        mode,
                        dryRun: true,
                        schemaVersion: parsed.payload.schemaVersion ?? 0,
                        providers: parsed.payload.providers,
                    }),
                });
                if (mySeq !== previewSeq || !dialog.open)
                    return false;
                if (!resp.ok) {
                    if (resp.status === 401)
                        notifyAuthExpired();
                    const errs = await readImportErrorResponse(resp, '校验失败');
                    if (mySeq !== previewSeq || !dialog.open)
                        return false;
                    renderPreviewErrors(errs);
                    return false;
                }
                const data = (await resp.json());
                if (mySeq !== previewSeq || !dialog.open)
                    return false;
                renderPreviewSummary(data.summary);
                previewValidated = true;
                lastPreviewKey = `${mode}:${rawSnapshot.trim()}`;
                submitBtn.disabled = false;
                return true;
            }
            catch (err) {
                if (controller.signal.aborted || mySeq !== previewSeq || !dialog.open)
                    return false;
                renderPreviewErrors([{ index: -1, message: `预览请求失败：${errorMessage(err)}` }]);
                return false;
            }
            finally {
                if (mySeq === previewSeq) {
                    previewAbort = null;
                    previewBtn.disabled = false;
                    previewBtn.textContent = '校验并预览';
                }
            }
        };
        const resetDialogState = () => {
            cancelPendingPreview();
            modeRadios.forEach((r) => {
                r.checked = r.value === 'merge';
            });
            fileInput.value = '';
            jsonArea.value = '';
            previewBox.hidden = true;
            previewBox.innerHTML = '';
            invalidatePreview();
            syncModeUI();
        };
        byId('btn-import-llm').addEventListener('click', () => {
            resetDialogState();
            dialog.showModal();
        });
        cancelBtn.addEventListener('click', () => dialog.close('cancel'));
        dialog.addEventListener('close', () => {
            dialog.returnValue = '';
            resetDialogState();
        });
        pickFileBtn.addEventListener('click', () => {
            fileInput.value = '';
            fileInput.click();
        });
        fileInput.addEventListener('change', async () => {
            const file = fileInput.files?.[0];
            if (!file)
                return;
            try {
                jsonArea.value = await file.text();
                await runPreview();
            }
            catch (err) {
                invalidatePreview();
                renderPreviewErrors([{ index: -1, message: `读取文件失败：${errorMessage(err)}` }]);
            }
        });
        jsonArea.addEventListener('input', () => {
            cancelPendingPreview();
            if (lastPreviewKey !== `${getMode()}:${jsonArea.value.trim()}`) {
                invalidatePreview();
            }
        });
        modeRadios.forEach((radio) => {
            radio.addEventListener('change', () => {
                syncModeUI();
                if (jsonArea.value.trim()) {
                    void runPreview();
                }
                else {
                    cancelPendingPreview();
                    invalidatePreview();
                }
            });
        });
        previewBtn.addEventListener('click', () => {
            void runPreview();
        });
        form.addEventListener('submit', async (ev) => {
            ev.preventDefault();
            if (submitting)
                return;
            const currentKey = `${getMode()}:${jsonArea.value.trim()}`;
            if (!previewValidated || lastPreviewKey !== currentKey) {
                await runPreview();
                return;
            }
            const parsed = parseImportJSONText(jsonArea.value);
            if (!parsed.ok) {
                invalidatePreview();
                renderPreviewErrors([{ index: -1, message: parsed.message }]);
                return;
            }
            submitting = true;
            submitBtn.disabled = true;
            const mode = getMode();
            try {
                const resp = await fetch('/cloud-api/v1/admin/llm/import', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        mode,
                        dryRun: false,
                        schemaVersion: parsed.payload.schemaVersion ?? 0,
                        providers: parsed.payload.providers,
                    }),
                });
                if (!resp.ok) {
                    if (resp.status === 401)
                        notifyAuthExpired();
                    const errs = await readImportErrorResponse(resp, '导入失败');
                    invalidatePreview();
                    renderPreviewErrors(errs);
                    return;
                }
                const data = (await resp.json());
                const s = data.summary;
                if (Array.isArray(data.providers)) {
                    providers = data.providers;
                    renderProviderList();
                }
                else {
                    await loadProviders();
                }
                fillProviderForm(null);
                dialog.close('imported');
                const parts = [`新增 ${s.created.length}`, `更新 ${s.updated.length}`];
                if (s.deleted.length > 0)
                    parts.push(`删除 ${s.deleted.length}`);
                showToast(`导入成功：${parts.join('、')}（宿主机代理已热生效）`, true);
                if (s.runningInstances > 0) {
                    showRefreshBanner('统一 LLM 配置已导入', `配置已热加载至宿主机代理；当前有 ${s.runningInstances} 个运行中实例，可立即滚动刷新以更新容器内模型目录。`);
                }
            }
            catch (err) {
                invalidatePreview();
                renderPreviewErrors([{ index: -1, message: `导入请求失败：${errorMessage(err)}` }]);
            }
            finally {
                submitting = false;
                submitBtn.disabled = !previewValidated;
            }
        });
    }
    bindModelEditorAndPresetEvents();
    bindDiscoveryEvents();
    bindProviderCrudEvents();
    bindLLMImportDialog();
    fillProviderForm(null);
    return { loadProviders };
}
