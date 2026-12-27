import { askConfirm, byId, fetchJSON, showToast } from './dom.js';
import { errorMessage, esc, formatAbsoluteTime } from './format.js';
export function filterUsers(users, filter, query) {
    const q = query.trim().toLowerCase();
    return users.filter((u) => {
        if (filter !== 'all' && u.status !== filter)
            return false;
        if (!q)
            return true;
        return (u.username.toLowerCase().includes(q) ||
            (u.displayName || '').toLowerCase().includes(q) ||
            (u.email || '').toLowerCase().includes(q));
    });
}
function genRandomPassword() {
    const alphabet = 'abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789!@#$%';
    const arr = new Uint8Array(14);
    crypto.getRandomValues(arr);
    let out = '';
    for (let i = 0; i < arr.length; i++) {
        out += alphabet[arr[i] % alphabet.length];
    }
    return out;
}
function renderUserRow(u) {
    const isActive = u.status === 'active';
    const statusChip = isActive
        ? '<span class="chip chip-immediate">启用</span>'
        : '<span class="chip chip-danger">已停用</span>';
    const pwdChip = u.mustChangePassword ? ' <span class="chip chip-nextboot">待改密</span>' : '';
    const profileSub = [u.displayName, u.email].filter(Boolean).join(' · ') || '—';
    const tenantChip = u.hasTenant
        ? `<span class="chip ${u.tenantState === 'running' ? 'chip-immediate' : 'chip-muted'}">${esc(u.tenantState)}</span>`
        : '<span class="chip chip-muted">未初始化</span>';
    const tokStr = u.llmTokenQuota > 0
        ? `${u.llmTokensUsed.toLocaleString()} / ${u.llmTokenQuota.toLocaleString()}`
        : `${u.llmTokensUsed.toLocaleString()} / 无限`;
    return (`<tr>` +
        `<td data-label="用户名 / 资料"><div class="tenant-cell"><strong><code>${esc(u.username)}</code></strong><div class="muted-text">${esc(profileSub)}</div></div></td>` +
        `<td data-label="账号状态">${statusChip}${pwdChip}</td>` +
        `<td data-label="关联租户 / Token">${tenantChip}<div class="muted-text" style="margin-top:0.2rem;">${esc(tokStr)}</div></td>` +
        `<td data-label="活跃会话"><strong>${u.activeSessionCount}</strong> 个活跃会话</td>` +
        `<td data-label="最近登录 / 创建时间"><div>${esc(formatAbsoluteTime(u.lastLoginAt, '从未登录'))}</div><div class="muted-text">创建于 ${esc(formatAbsoluteTime(u.createdAt, '—'))}</div></td>` +
        `<td data-label="操作" class="col-actions"><div class="row-actions">` +
        `<button type="button" class="btn btn-ghost btn-xs" data-user-action="edit" data-username="${esc(u.username)}">编辑</button>` +
        `<button type="button" class="btn btn-ghost btn-xs" data-user-action="reset-pwd" data-username="${esc(u.username)}">重置密码</button>` +
        `<button type="button" class="btn btn-ghost btn-xs" data-user-action="kick" data-username="${esc(u.username)}" ${u.activeSessionCount === 0 ? 'disabled' : ''}>踢下线</button>` +
        `<button type="button" class="btn btn-ghost btn-xs" data-user-action="toggle-status" data-username="${esc(u.username)}" data-status="${esc(u.status)}">${isActive ? '停用' : '启用'}</button>` +
        `<button type="button" class="btn btn-danger btn-xs" data-user-action="delete" data-username="${esc(u.username)}">删除</button>` +
        `</div></td>` +
        `</tr>`);
}
export function initUsersModule(deps = {}) {
    const { onUsersMutated } = deps;
    let data = null;
    let activeFilter = 'all';
    let searchQuery = '';
    let editTargetUsername = '';
    let resetTargetUsername = '';
    let deleteTargetUsername = '';
    const createDialog = byId('create-user-dialog');
    const editDialog = byId('edit-user-dialog');
    const resetDialog = byId('reset-password-dialog');
    const deleteDialog = byId('delete-user-dialog');
    function render() {
        const tbody = byId('users-tbody');
        const emptyEl = byId('users-empty');
        const unboundBanner = byId('unbound-tenants-banner');
        if (!data) {
            tbody.innerHTML = '<tr><td colspan="6" class="muted-text" style="padding:1.5rem;text-align:center;">加载中…</td></tr>';
            return;
        }
        byId('nav-user-count').textContent = String(data.total);
        byId('u-kpi-total').textContent = String(data.total);
        byId('u-kpi-active').textContent = String(data.active);
        byId('u-kpi-disabled').textContent = String(data.disabled);
        byId('u-kpi-sessions').textContent = String(data.totalSessions);
        byId('u-tab-all').textContent = String(data.total);
        byId('u-tab-active').textContent = String(data.active);
        byId('u-tab-disabled').textContent = String(data.disabled);
        if (data.unboundTenants.length > 0) {
            const list = byId('unbound-tenants-list');
            list.innerHTML = data.unboundTenants
                .map((ut) => `<button type="button" class="btn btn-secondary btn-xs" data-adopt-tenant="${esc(ut.tenantId)}">` +
                `为 <code>${esc(ut.tenantId)}</code> 补建账号` +
                `</button>`)
                .join(' ');
            unboundBanner.hidden = false;
        }
        else {
            unboundBanner.hidden = true;
        }
        const filtered = filterUsers(data.users, activeFilter, searchQuery);
        byId('users-footer-meta').textContent = `显示 ${filtered.length} / 共 ${data.total} 个用户`;
        if (filtered.length === 0) {
            tbody.innerHTML = '';
            emptyEl.hidden = false;
            return;
        }
        emptyEl.hidden = true;
        tbody.innerHTML = filtered.map(renderUserRow).join('');
    }
    async function loadUsers(opts) {
        try {
            data = await fetchJSON('/cloud-api/v1/admin/users', { cache: 'no-store' });
            render();
        }
        catch (err) {
            if (!opts?.silent) {
                showToast(`加载用户列表失败：${errorMessage(err)}`, false);
            }
        }
    }
    function openCreateDialog(prefillUsername = '') {
        const form = byId('create-user-form');
        form.reset();
        const pwdInput = byId('cu-password');
        pwdInput.type = 'password';
        byId('cu-error').hidden = true;
        const unameInput = byId('cu-username');
        unameInput.value = prefillUsername;
        byId('cu-must-change').checked = true;
        createDialog.showModal();
        if (prefillUsername) {
            pwdInput.focus();
        }
        else {
            unameInput.focus();
        }
    }
    function openEditDialog(username) {
        const target = data?.users.find((u) => u.username === username);
        if (!target)
            return;
        editTargetUsername = username;
        byId('edit-user-form').reset();
        byId('eu-error').hidden = true;
        byId('eu-username').textContent = username;
        const displayInput = byId('eu-display-name');
        displayInput.value = target.displayName || '';
        byId('eu-email').value = target.email || '';
        editDialog.showModal();
        displayInput.focus();
    }
    function openResetDialog(username) {
        resetTargetUsername = username;
        byId('reset-password-form').reset();
        const pwdInput = byId('rp-password');
        pwdInput.type = 'password';
        byId('rp-error').hidden = true;
        byId('rp-username').textContent = username;
        byId('rp-must-change').checked = true;
        resetDialog.showModal();
        pwdInput.focus();
    }
    function syncDeleteSubmitState() {
        const duVolumeCheck = byId('du-delete-volume');
        const duConfirmInput = byId('du-confirm-input');
        const submitBtn = byId('du-submit-btn');
        if (duVolumeCheck.checked) {
            submitBtn.disabled = duConfirmInput.value.trim() !== deleteTargetUsername;
        }
        else {
            submitBtn.disabled = false;
        }
    }
    function openDeleteDialog(username) {
        deleteTargetUsername = username;
        byId('delete-user-form').reset();
        byId('du-error').hidden = true;
        byId('du-username').textContent = username;
        byId('du-confirm-target').textContent = username;
        byId('du-confirm-wrap').hidden = true;
        syncDeleteSubmitState();
        deleteDialog.showModal();
    }
    function bindToolbarAndTableEvents() {
        byId('btn-new-user').addEventListener('click', () => openCreateDialog());
        byId('btn-reload-users').addEventListener('click', () => void loadUsers());
        document.querySelectorAll('[data-user-filter]').forEach((btn) => {
            btn.addEventListener('click', () => {
                const f = btn.dataset.userFilter;
                activeFilter = f || 'all';
                document.querySelectorAll('[data-user-filter]').forEach((b) => {
                    const active = b.dataset.userFilter === activeFilter;
                    b.classList.toggle('is-active', active);
                    b.setAttribute('aria-selected', String(active));
                });
                render();
            });
        });
        byId('user-search').addEventListener('input', (ev) => {
            searchQuery = ev.target.value;
            render();
        });
        byId('unbound-tenants-list').addEventListener('click', (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const btn = ev.target.closest('button[data-adopt-tenant]');
            if (!btn)
                return;
            openCreateDialog(btn.dataset.adoptTenant || '');
        });
        byId('users-tbody').addEventListener('click', async (ev) => {
            if (!(ev.target instanceof Element))
                return;
            const btn = ev.target.closest('button[data-user-action]');
            if (!btn)
                return;
            const action = btn.dataset.userAction;
            const username = btn.dataset.username || '';
            if (!username)
                return;
            if (action === 'edit') {
                openEditDialog(username);
                return;
            }
            if (action === 'reset-pwd') {
                openResetDialog(username);
                return;
            }
            if (action === 'delete') {
                openDeleteDialog(username);
                return;
            }
            if (action === 'kick') {
                const res = await askConfirm({
                    title: `强制下线用户 ${username}？`,
                    message: '将立即吊销该用户在所有设备上的登录会话。',
                    confirmText: '确认踢下线',
                    danger: true,
                });
                if (!res.confirmed)
                    return;
                try {
                    const out = await fetchJSON(`/cloud-api/v1/admin/users/${encodeURIComponent(username)}/revoke-sessions`, { method: 'POST' });
                    showToast(`已注销 ${username} 的 ${out.revoked} 个会话`, true);
                    await loadUsers();
                }
                catch (err) {
                    showToast(`操作失败：${errorMessage(err)}`, false);
                }
                return;
            }
            if (action === 'toggle-status') {
                const currentlyActive = btn.dataset.status === 'active';
                const nextStatus = currentlyActive ? 'disabled' : 'active';
                const res = await askConfirm({
                    title: currentlyActive ? `停用用户 ${username}？` : `重新启用用户 ${username}？`,
                    message: currentlyActive
                        ? '停用后该用户所有活跃会话将立即失效且无法重新登录。'
                        : '启用后该用户可恢复正常登录并访问其工作区。',
                    confirmText: currentlyActive ? '确认停用' : '确认启用',
                    danger: currentlyActive,
                    extraCheckboxLabel: currentlyActive ? '同时停止该用户正在运行的容器实例' : undefined,
                    extraChecked: currentlyActive,
                });
                if (!res.confirmed)
                    return;
                try {
                    const out = await fetchJSON(`/cloud-api/v1/admin/users/${encodeURIComponent(username)}`, {
                        method: 'PATCH',
                        headers: { 'Content-Type': 'application/json' },
                        body: JSON.stringify({ status: nextStatus, stopInstance: res.extraChecked }),
                    });
                    if (currentlyActive && out.stopInstanceError) {
                        showToast(`已停用用户 ${username}，但停止容器未完成（${out.stopInstanceError}），请到实例管理强制停止`, false);
                    }
                    else {
                        showToast(currentlyActive ? `已停用用户 ${username}` : `已启用用户 ${username}`, true);
                    }
                    await loadUsers();
                    onUsersMutated?.();
                }
                catch (err) {
                    showToast(`更新状态失败：${errorMessage(err)}`, false);
                }
            }
        });
    }
    function bindCreateDialog() {
        byId('cu-gen-pwd').addEventListener('click', () => {
            const inp = byId('cu-password');
            inp.value = genRandomPassword();
            inp.type = 'text';
        });
        byId('cu-cancel-btn').addEventListener('click', () => createDialog.close());
        byId('create-user-form').addEventListener('submit', async (ev) => {
            ev.preventDefault();
            const errEl = byId('cu-error');
            errEl.hidden = true;
            const submitBtn = byId('cu-submit-btn');
            submitBtn.disabled = true;
            try {
                await fetchJSON('/cloud-api/v1/admin/users', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        username: byId('cu-username').value.trim(),
                        displayName: byId('cu-display-name').value.trim(),
                        email: byId('cu-email').value.trim(),
                        password: byId('cu-password').value,
                        mustChangePassword: byId('cu-must-change').checked,
                    }),
                });
                createDialog.close();
                showToast('用户账号已创建', true);
                await loadUsers();
                onUsersMutated?.();
            }
            catch (err) {
                errEl.textContent = errorMessage(err);
                errEl.hidden = false;
            }
            finally {
                submitBtn.disabled = false;
            }
        });
    }
    function bindResetDialog() {
        byId('rp-gen-pwd').addEventListener('click', () => {
            const inp = byId('rp-password');
            inp.value = genRandomPassword();
            inp.type = 'text';
        });
        byId('rp-cancel-btn').addEventListener('click', () => resetDialog.close());
        byId('reset-password-form').addEventListener('submit', async (ev) => {
            ev.preventDefault();
            const errEl = byId('rp-error');
            errEl.hidden = true;
            const submitBtn = byId('rp-submit-btn');
            submitBtn.disabled = true;
            try {
                await fetchJSON(`/cloud-api/v1/admin/users/${encodeURIComponent(resetTargetUsername)}/reset-password`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        newPassword: byId('rp-password').value,
                        mustChangePassword: byId('rp-must-change').checked,
                    }),
                });
                resetDialog.close();
                showToast(`已重置 ${resetTargetUsername} 的密码并下线全部旧会话`, true);
                await loadUsers();
            }
            catch (err) {
                errEl.textContent = errorMessage(err);
                errEl.hidden = false;
            }
            finally {
                submitBtn.disabled = false;
            }
        });
    }
    function bindEditDialog() {
        byId('eu-cancel-btn').addEventListener('click', () => editDialog.close());
        byId('edit-user-form').addEventListener('submit', async (ev) => {
            ev.preventDefault();
            const errEl = byId('eu-error');
            errEl.hidden = true;
            const submitBtn = byId('eu-submit-btn');
            submitBtn.disabled = true;
            try {
                await fetchJSON(`/cloud-api/v1/admin/users/${encodeURIComponent(editTargetUsername)}`, {
                    method: 'PATCH',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        displayName: byId('eu-display-name').value.trim(),
                        email: byId('eu-email').value.trim(),
                    }),
                });
                editDialog.close();
                showToast(`已更新用户 ${editTargetUsername} 的资料`, true);
                await loadUsers();
            }
            catch (err) {
                errEl.textContent = errorMessage(err);
                errEl.hidden = false;
            }
            finally {
                submitBtn.disabled = false;
            }
        });
    }
    function bindDeleteDialog() {
        const duTenantCheck = byId('du-delete-tenant');
        const duVolumeCheck = byId('du-delete-volume');
        const duConfirmWrap = byId('du-confirm-wrap');
        const duConfirmInput = byId('du-confirm-input');
        duVolumeCheck.addEventListener('change', () => {
            if (duVolumeCheck.checked)
                duTenantCheck.checked = true;
            duConfirmWrap.hidden = !duVolumeCheck.checked;
            syncDeleteSubmitState();
            if (duVolumeCheck.checked)
                duConfirmInput.focus();
        });
        duTenantCheck.addEventListener('change', () => {
            if (!duTenantCheck.checked) {
                duVolumeCheck.checked = false;
                duConfirmWrap.hidden = true;
            }
            syncDeleteSubmitState();
        });
        duConfirmInput.addEventListener('input', syncDeleteSubmitState);
        byId('du-cancel-btn').addEventListener('click', () => deleteDialog.close());
        byId('delete-user-form').addEventListener('submit', async (ev) => {
            ev.preventDefault();
            const errEl = byId('du-error');
            errEl.hidden = true;
            const submitBtn = byId('du-submit-btn');
            submitBtn.disabled = true;
            try {
                await fetchJSON(`/cloud-api/v1/admin/users/${encodeURIComponent(deleteTargetUsername)}`, {
                    method: 'DELETE',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        deleteTenant: duTenantCheck.checked,
                        deleteVolume: duVolumeCheck.checked,
                        force: byId('du-force').checked,
                        confirmUsername: duConfirmInput.value.trim(),
                    }),
                });
                deleteDialog.close();
                showToast(`已删除用户 ${deleteTargetUsername}`, true);
                await loadUsers();
                onUsersMutated?.();
            }
            catch (err) {
                errEl.textContent = errorMessage(err);
                errEl.hidden = false;
            }
            finally {
                syncDeleteSubmitState();
            }
        });
    }
    bindToolbarAndTableEvents();
    bindCreateDialog();
    bindEditDialog();
    bindResetDialog();
    bindDeleteDialog();
    return {
        loadUsers,
        onViewChange: (active) => {
            if (active)
                void loadUsers();
        },
        openCreateDialog,
    };
}
