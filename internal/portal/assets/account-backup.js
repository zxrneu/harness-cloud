// $DSH_HOME / Pi Home archive export & drag-drop import workflow for /account.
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
      getAgent,
      loadStatus,
      loadDiskUsage,
    } = ctx;

    let selectedFile = null;

    function activeAgent() {
      const a = typeof getAgent === 'function' ? getAgent() : 'dsh';
      if (a === 'pi' || a === 'superagent') return a;
      return 'dsh';
    }

    function metaForAgent(agent) {
      if (agent === 'pi') {
        return {
          title: 'Pi Home (~/.pi)',
          dir: '.pi',
          exportUrl: '/cloud-api/v1/me/pi-home/export',
          importUrl: '/cloud-api/v1/me/pi-home/import',
          filename: `pi-home-${username}.tar.gz`,
          launchUrl: '/w/pi-web',
        };
      }
      if (agent === 'superagent') {
        return {
          title: 'SuperAgent Home (~/.dsh + stateDir)',
          dir: '.dsh',
          exportUrl: '/cloud-api/v1/me/superagent-home/export',
          importUrl: '/cloud-api/v1/me/superagent-home/import',
          filename: `superagent-home-${username}.tar.gz`,
          launchUrl: '/s/' + encodeURIComponent(username) + '/',
        };
      }
      return {
        title: '$DSH_HOME (~/.dsh)',
        dir: '.dsh',
        exportUrl: '/cloud-api/v1/me/dsh-home/export',
        importUrl: '/cloud-api/v1/me/dsh-home/import',
        filename: `dsh-home-${username}.tar.gz`,
        launchUrl: '/u/' + encodeURIComponent(username) + '/',
      };
    }

    function setUploadProgress(pctNum) {
      const clamped = Math.max(0, Math.min(100, Math.round(pctNum)));
      const bar = byId('upload-progress-bar');
      const pct = byId('upload-progress-pct');
      const track = byId('upload-progress-track');
      if (bar) bar.style.width = clamped + '%';
      if (pct) pct.textContent = clamped + '%';
      if (track) track.setAttribute('aria-valuenow', String(clamped));
    }

    async function exportAgentHome(force) {
      const agent = activeAgent();
      const meta = metaForAgent(agent);
      const btn = byId('btn-export-home');
      btn.disabled = true;
      btn.textContent = '正在打包导出…';
      byId('backup-msg').hidden = true;
      try {
        const url = meta.exportUrl + (force ? '?force=1' : '');
        const res = await fetch(url, { credentials: 'same-origin' });
        if (res.status === 401) {
          window.location.href = '/auth/login?next=/account';
          return;
        }
        if (res.status === 409 && !force) {
          const err = await Common.parseApiError(res, '导出冲突');
          if (err.code === 'MAINTENANCE_IN_PROGRESS') {
            showMsg(byId('backup-msg'), 'warn', err.error);
            return;
          }
          const ok = await askConfirm(
            '导出备份需先停止活跃任务',
            `导出 ${meta.title} 时需要静默停止运行中的工作区以确保数据一致性。当前检测到活跃任务，是否强制停止并继续导出？`,
            '强制停止并导出',
            true
          );
          if (ok) return exportAgentHome(true);
          return;
        }
        if (!res.ok) {
          const err = await Common.parseApiError(res, '导出失败');
          showMsg(byId('backup-msg'), 'err', err.error || '导出失败');
          return;
        }
        const blob = await res.blob();
        Common.downloadBlob(meta.filename, blob, 1500);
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
        showMsg(byId('backup-msg'), 'err', '仅支持 .tar.gz 或 .tgz 格式的工作区备份归档。');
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

    function uploadImportArchive(file, agent, force) {
      const meta = metaForAgent(agent);
      return new Promise((resolve) => {
        const wrap = byId('upload-progress-wrap');
        const bar = byId('upload-progress-bar');
        const lbl = byId('upload-progress-label');
        wrap.hidden = false;
        bar.className = 'progress-bar';
        setUploadProgress(0);
        lbl.textContent = '正在上传归档…';

        let settled = false;
        const finish = (result) => {
          if (settled) return;
          settled = true;
          resolve(result);
        };

        const xhr = new XMLHttpRequest();
        xhr.open('POST', meta.importUrl + (force ? '?force=1' : ''));
        xhr.withCredentials = true;
        xhr.timeout = 10 * 60 * 1000;
        xhr.setRequestHeader('Content-Type', 'application/gzip');

        xhr.upload.addEventListener('progress', (ev) => {
          if (!ev.lengthComputable) return;
          const p = Math.min(100, Math.round((ev.loaded / ev.total) * 100));
          setUploadProgress(p);
          if (p >= 100) lbl.textContent = '上传完成，正在服务端校验并原子替换…';
        });
        xhr.addEventListener('load', () => finish({ status: xhr.status, text: xhr.responseText }));
        xhr.addEventListener('error', () => finish({ status: 0, text: '网络连接中断' }));
        xhr.addEventListener('abort', () => finish({ status: 0, text: '上传已取消' }));
        xhr.addEventListener('timeout', () => finish({ status: 0, text: '上传超时，请检查网络或减小归档体积后重试' }));
        xhr.send(file);
      });
    }

    async function handleImportFlow(force) {
      if (!selectedFile) return;
      const agent = activeAgent();
      const meta = metaForAgent(agent);
      if (!force) {
        const confirmed = await askConfirm(
          `确认覆盖当前云端 ${meta.title} 数据？`,
          `即将导入「${selectedFile.name}」（${Common.formatBytes(selectedFile.size)}）。该操作会先停止工作区并原子替换当前 ${meta.dir} 目录中的配置与对话历史。强烈建议先点击上方「一键导出备份」保留副本。`,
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
        const res = await uploadImportArchive(selectedFile, agent, force);
        if (res.status === 401) {
          window.location.href = '/auth/login?next=/account';
          return;
        }
        if (res.status === 409 && !force) {
          const err = Common.parseApiErrorText(res.text, '导入冲突');
          if (err.code === 'MAINTENANCE_IN_PROGRESS') {
            byId('upload-progress-label').textContent = '等待其他维护操作完成';
            byId('upload-progress-bar').className = 'progress-bar is-warn';
            showMsg(byId('backup-msg'), 'warn', err.error);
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
          setUploadProgress(100);
          setSelectedFile(null, true);
          byId('import-success-panel').hidden = false;
          loadStatus();
          loadDiskUsage();
        } else {
          const err = Common.parseApiErrorText(res.text, `导入失败 (HTTP ${res.status})`);
          byId('upload-progress-label').textContent = err.code === 'DISK_QUOTA_EXCEEDED' ? '超出磁盘配额上限' : '导入失败';
          byId('upload-progress-bar').className = 'progress-bar is-danger';
          showMsg(byId('backup-msg'), 'err', err.error || `导入失败 (HTTP ${res.status})`);
        }
      } finally {
        byId('btn-start-import').disabled = false;
        byId('btn-clear-file').disabled = false;
      }
    }

    byId('btn-export-home').addEventListener('click', () => exportAgentHome(false));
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
      const agent = activeAgent();
      const meta = metaForAgent(agent);
      const btn = byId('btn-post-import-launch');
      btn.disabled = true;
      btn.textContent = '正在启动工作区…';
      try {
        const r = await fetch('/cloud-api/v1/me/start?agent=' + encodeURIComponent(agent), { method: 'POST', credentials: 'same-origin' });
        if (r.status === 401) {
          window.location.href = '/auth/login?next=/account';
          return;
        }
        if (r.ok) {
          window.location.href = meta.launchUrl;
          return;
        }
        const err = await Common.parseApiError(r, '启动失败');
        showMsg(byId('backup-msg'), 'err', err.error || '启动失败');
      } catch (e) {
        showMsg(byId('backup-msg'), 'err', '启动请求失败：' + (e && e.message ? e.message : String(e)));
      } finally {
        btn.disabled = false;
        btn.textContent = '立即启动并进入工作区';
      }
    });
    return {
      resetSelection: () => setSelectedFile(null),
    };
  }

  globalThis.DshAccountBackup = { initBackupSection: initBackupSection };
})();
