import { byId, fetchJSON, showToast } from './dom.js';
import { errorMessage, formatBytesCompact } from './format.js';
import { validateCreateTenantInput } from './instances_model.js';
export function createInstanceModals(deps) {
    let deleteTarget = null;
    const createDialog = byId('create-tenant-dialog');
    const createForm = byId('create-tenant-form');
    const ctIdInput = byId('ct-id');
    const ctAgentWrap = byId('ct-agent-wrap');
    const ctAgentSelect = byId('ct-agent-type');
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
    function openCreateDialog() {
        const { tokenQuota, diskQuotaBytes } = deps.getDefaults();
        createForm.reset();
        ctErrorEl.hidden = true;
        const piAvailable = deps.isPiAvailable();
        const saAvailable = deps.isSuperAgentAvailable();
        ctAgentWrap.hidden = !(piAvailable || saAvailable);
        const piOpt = ctAgentSelect.querySelector('option[value="pi"]');
        const saOpt = ctAgentSelect.querySelector('option[value="superagent"]');
        if (piOpt)
            piOpt.hidden = !piAvailable;
        if (saOpt)
            saOpt.hidden = !saAvailable;
        ctAgentSelect.value = 'dsh';
        ctTokenInput.placeholder =
            tokenQuota > 0 ? `默认：${tokenQuota.toLocaleString('en-US')}` : '默认：0（不限）';
        ctDiskNumInput.placeholder =
            diskQuotaBytes > 0 ? `默认：${formatBytesCompact(diskQuotaBytes)}` : '默认：0（不限）';
        ctSubmitBtn.disabled = false;
        ctSubmitBtn.textContent = '创建租户';
        createDialog.showModal();
        ctIdInput.focus();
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
    function bindCreateDialog() {
        byId('ct-cancel-btn').addEventListener('click', () => createDialog.close());
        createDialog.addEventListener('close', () => deps.onDialogClosed());
        createForm.addEventListener('submit', async (ev) => {
            ev.preventDefault();
            ctErrorEl.hidden = true;
            const checked = validateCreateTenantInput({
                tenantId: ctIdInput.value,
                agentType: deps.isPiAvailable() || deps.isSuperAgentAvailable() ? ctAgentSelect.value : undefined,
                tokenQuotaRaw: ctTokenInput.value,
                diskNumRaw: ctDiskNumInput.value,
                diskUnit: ctDiskUnitSelect.value,
                startNow: ctStartNowCheck.checked,
            });
            if (!checked.ok) {
                ctErrorEl.textContent = checked.error;
                ctErrorEl.hidden = false;
                if (checked.field === 'tenantId')
                    ctIdInput.focus();
                return;
            }
            const { payload } = checked;
            ctSubmitBtn.disabled = true;
            ctSubmitBtn.textContent = payload.startNow ? '创建并启动中…' : '创建中…';
            try {
                await fetchJSON('/cloud-api/v1/admin/instances', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify(payload),
                });
                createDialog.close();
                showToast(payload.startNow ? `已创建并启动租户 ${payload.tenantId}` : `已创建租户 ${payload.tenantId}`, true);
                await deps.onMutated();
            }
            catch (err) {
                const httpErr = err;
                const msg = errorMessage(err);
                if (payload.startNow && httpErr.status === 503) {
                    createDialog.close();
                    showToast(`租户 ${payload.tenantId} 已创建，但启动失败：${msg}`, false);
                    await deps.onMutated();
                    return;
                }
                ctErrorEl.textContent = msg;
                ctErrorEl.hidden = false;
                await deps.onMutated();
            }
            finally {
                ctSubmitBtn.disabled = false;
                ctSubmitBtn.textContent = '创建租户';
            }
        });
    }
    function bindDeleteDialog() {
        byId('del-cancel-btn').addEventListener('click', () => deleteDialog.close());
        deleteDialog.addEventListener('close', () => {
            deleteTarget = null;
            deps.onDialogClosed();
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
                await fetchJSON(`/cloud-api/v1/admin/instances/${encodeURIComponent(targetId)}`, {
                    method: 'DELETE',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                        force,
                        deleteVolume,
                        confirmTenantId: deleteVolume ? delConfirmInput.value.trim() : '',
                    }),
                });
                deps.onTenantDeleted(targetId);
                deleteDialog.close();
                showToast(deleteVolume ? `已删除租户 ${targetId} 并清理宿主机数据卷` : `已删除租户 ${targetId}（宿主机数据卷已保留）`, true);
                await deps.onMutated();
            }
            catch (err) {
                const httpErr = err;
                const msg = errorMessage(err);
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
    }
    bindCreateDialog();
    bindDeleteDialog();
    return {
        openCreateDialog,
        openDeleteDialog,
        isAnyOpen: () => createDialog.open || deleteDialog.open,
    };
}
