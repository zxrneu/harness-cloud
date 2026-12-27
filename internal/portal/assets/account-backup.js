// $DSH_HOME archive export & drag-drop import workflow for /account.
// Wired by account.js via globalThis.DshAccountBackup.initBackupSection(ctx).
(function () {
  'use strict';

  function initBackupSection(ctx) {
    const Common = globalThis.DshCloudCommon;
    const {
      username,
      byId,
      showMsg,
      askConfirm,
      getMaxImportArchiveBytes,
      loadStatus,
      loadDiskUsage,
    } = ctx;

    let selectedFile = null;

    async function exportDshHome(force) {
      const btn = byId('btn-export-home');
      btn.disabled = true;
      btn.textContent = '正在打包导出…';
      byId('backup-msg').hidden = true;
      try {
        const url = '/cloud-api/v1/me/dsh-home/export' + (force ? '?force=1' : '');
        const res = await fetch(url, { credentials: 'same-origin' });
        if (res.status === 409 && !force) {
          const msg = (await res.text()).trim();
          if (msg.includes('维护操作')) {
            showMsg(byId('backup-msg'), 'warn', msg);
            return;
          }
          const ok = await askConfirm(
            '导出备份需先停止活跃任务',
            '导出 $DSH_HOME 时需要静默停止运行中的工作区以确保数据库一致性。当前检测到活跃任务，是否强制停止并继续导出？',
            '强制停止并导出',
            true
          );
          if (ok) return exportDshHome(true);
          return;
        }
        if (!res.ok) {
          showMsg(byId('backup-msg'), 'err', (await res.text()).trim() || '导出失败');
          return;
        }
        const blob = await res.blob();
        Common.downloadBlob(`dsh-home-${username}.tar.gz`, blob, 1500);
        showMsg(byId('backup-msg'), 'ok', `备份归档已生成并开始下载（${Common.formatBytes(blob.size)}）。`);
        loadStatus();
      } catch (e) {
        showMsg(byId('backup-msg'), 'err', '导出请求异常：' + (e && e.message ? e.message : String(e)));
      } finally {
        btn.disabled = false;
        btn.textContent = '一键导出备份 (.tar.gz)';
      }
    }

    function setSelectedFile(file, keepSuccess) {
      byId('backup-msg').hidden = true;
      if (!keepSuccess) byId('import-success-panel').hidden = true;
      if (!file) {
        selectedFile = null;
        byId('selected-file-chip').hidden = true;
        byId('import-file-input').value = '';
        return;
      }
      const lower = (file.name || '').toLowerCase();
      if (!lower.endsWith('.tar.gz') && !lower.endsWith('.tgz')) {
        showMsg(byId('backup-msg'), 'err', '仅支持 .tar.gz 或 .tgz 格式的 $DSH_HOME 备份归档。');
        return;
      }
      const limit = getMaxImportArchiveBytes();
      if (file.size > limit) {
        showMsg(byId('backup-msg'), 'err', `文件体积（${Common.formatBytes(file.size)}）超过系统允许上限（${Common.formatBytes(limit)}）。`);
        return;
      }
      selectedFile = file;
      byId('selected-file-name').textContent = `${file.name} (${Common.formatBytes(file.size)})`;
      byId('selected-file-chip').hidden = false;
    }

    function uploadImportArchive(file, force) {
      return new Promise((resolve) => {
        const wrap = byId('upload-progress-wrap');
        const bar = byId('upload-progress-bar');
        const pct = byId('upload-progress-pct');
        const lbl = byId('upload-progress-label');
        wrap.hidden = false;
        bar.style.width = '0%';
        bar.className = 'progress-bar';
        pct.textContent = '0%';
        lbl.textContent = '正在上传归档…';

        const xhr = new XMLHttpRequest();
        xhr.open('POST', '/cloud-api/v1/me/dsh-home/import' + (force ? '?force=1' : ''));
        xhr.withCredentials = true;
        xhr.setRequestHeader('Content-Type', 'application/gzip');

        xhr.upload.addEventListener('progress', (ev) => {
          if (!ev.lengthComputable) return;
          const p = Math.min(100, Math.round((ev.loaded / ev.total) * 100));
          bar.style.width = p + '%';
          pct.textContent = p + '%';
          if (p >= 100) lbl.textContent = '上传完成，正在服务端校验并原子替换…';
        });
        xhr.addEventListener('load', () => resolve({ status: xhr.status, text: xhr.responseText }));
        xhr.addEventListener('error', () => resolve({ status: 0, text: '网络连接中断' }));
        xhr.send(file);
      });
    }

    async function handleImportFlow(force) {
      if (!selectedFile) return;
      if (!force) {
        const confirmed = await askConfirm(
          '确认覆盖当前云端 $DSH_HOME 数据？',
          `即将导入「${selectedFile.name}」（${Common.formatBytes(selectedFile.size)}）。该操作会先停止工作区并原子替换当前 .dsh 目录中的配置与对话历史。强烈建议先点击上方「一键导出备份」保留副本。`,
          '我已备份，开始导入',
          true
        );
        if (!confirmed) return;
      }

      byId('btn-start-import').disabled = true;
      byId('btn-clear-file').disabled = true;
      byId('backup-msg').hidden = true;
      byId('import-success-panel').hidden = true;

      try {
        const res = await uploadImportArchive(selectedFile, force);
        if (res.status === 409 && !force) {
          const txt = (res.text || '').trim();
          if (txt.includes('维护操作')) {
            byId('upload-progress-label').textContent = '等待其他维护操作完成';
            byId('upload-progress-bar').className = 'progress-bar is-warn';
            showMsg(byId('backup-msg'), 'warn', txt);
            return;
          }
          const forceOk = await askConfirm(
            '工作区存在活跃任务，是否强制导入？',
            '当前工作区仍有运行中的任务。确认强制停止它们并继续完成备份导入吗？',
            '强制停止并导入',
            true
          );
          if (forceOk) return handleImportFlow(true);
          byId('upload-progress-wrap').hidden = true;
          return;
        }
        if (res.status >= 200 && res.status < 300) {
          byId('upload-progress-label').textContent = '校验与替换完成';
          byId('upload-progress-pct').textContent = '100%';
          byId('upload-progress-bar').style.width = '100%';
          setSelectedFile(null, true);
          byId('import-success-panel').hidden = false;
          loadStatus();
          loadDiskUsage();
        } else {
          byId('upload-progress-label').textContent = '导入失败';
          byId('upload-progress-bar').className = 'progress-bar is-danger';
          showMsg(byId('backup-msg'), 'err', (res.text || '').trim() || `导入失败 (HTTP ${res.status})`);
        }
      } finally {
        byId('btn-start-import').disabled = false;
        byId('btn-clear-file').disabled = false;
      }
    }

    byId('btn-export-home').addEventListener('click', () => exportDshHome(false));
    const dropzone = byId('import-dropzone');
    const fileInput = byId('import-file-input');
    dropzone.addEventListener('click', () => fileInput.click());
    dropzone.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault();
        fileInput.click();
      }
    });
    dropzone.addEventListener('dragover', (e) => {
      e.preventDefault();
      dropzone.classList.add('is-dragover');
    });
    dropzone.addEventListener('dragleave', () => dropzone.classList.remove('is-dragover'));
    dropzone.addEventListener('drop', (e) => {
      e.preventDefault();
      dropzone.classList.remove('is-dragover');
      if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0]) {
        setSelectedFile(e.dataTransfer.files[0]);
      }
    });
    fileInput.addEventListener('change', () => {
      if (fileInput.files && fileInput.files[0]) setSelectedFile(fileInput.files[0]);
    });
    byId('btn-clear-file').addEventListener('click', () => setSelectedFile(null));
    byId('btn-start-import').addEventListener('click', () => handleImportFlow(false));
    byId('btn-post-import-launch').addEventListener('click', async () => {
      const btn = byId('btn-post-import-launch');
      btn.disabled = true;
      btn.textContent = '正在启动工作区…';
      try {
        const r = await fetch('/cloud-api/v1/me/start', { method: 'POST', credentials: 'same-origin' });
        if (r.ok) {
          window.location.href = '/u/' + encodeURIComponent(username) + '/';
          return;
        }
        showMsg(byId('backup-msg'), 'err', (await r.text()).trim() || '启动失败');
      } catch (e) {
        showMsg(byId('backup-msg'), 'err', '启动请求失败：' + (e && e.message ? e.message : String(e)));
      } finally {
        btn.disabled = false;
        btn.textContent = '立即启动并进入工作区';
      }
    });
  }

  globalThis.DshAccountBackup = { initBackupSection: initBackupSection };
})();
