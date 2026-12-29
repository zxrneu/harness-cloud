/*
 * Shared workspace file manager widget for Harness Cloud.
 * Works identically inside both the standalone /files page and the Shadow DOM workspace shell drawer.
 * Dual-mode UMD/CJS + global export matching cloud-common.js (zero external dependencies, CSP-safe).
 */
(function (root, factory) {
  if (typeof module === 'object' && module.exports) {
    module.exports = factory();
  } else {
    root.HarnessWorkspaceFilesUI = factory();
  }
})(typeof globalThis !== 'undefined' ? globalThis : this, function () {
  'use strict';

  function formatBytes(n) {
    if (!Number.isFinite(n) || n < 0) return '—';
    if (n < 1024) return n + ' B';
    const units = ['KiB', 'MiB', 'GiB', 'TiB'];
    let v = n / 1024;
    let i = 0;
    while (v >= 1024 && i < units.length - 1) {
      v /= 1024;
      i++;
    }
    return (v >= 100 ? v.toFixed(0) : v >= 10 ? v.toFixed(1) : v.toFixed(2)) + ' ' + units[i];
  }

  function formatTime(iso) {
    if (!iso) return '—';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return '—';
    return d.toLocaleString(undefined, {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
    });
  }

  function isArchiveName(name) {
    const lower = String(name || '').toLowerCase();
    return lower.endsWith('.zip') || lower.endsWith('.tar.gz') || lower.endsWith('.tgz');
  }

  function escapeHtml(s) {
    return String(s ?? '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function joinPath(dir, name) {
    const cleanDir = (!dir || dir === '/') ? '' : dir.replace(/\/+$/, '');
    const cleanName = String(name || '').replace(/^\/+/, '');
    return cleanDir + '/' + cleanName;
  }

  async function apiRequest(url, options) {
    const res = await fetch(url, Object.assign({ credentials: 'same-origin' }, options || {}));
    const ct = (res.headers.get('content-type') || '').toLowerCase();
    let data = null;
    if (ct.includes('application/json')) {
      try { data = await res.json(); } catch (_) { data = null; }
    } else {
      try { data = { error: await res.text() }; } catch (_) { data = null; }
    }
    if (!res.ok) {
      const err = new Error((data && data.error) || ('HTTP ' + res.status));
      err.status = res.status;
      err.code = (data && data.code) || '';
      throw err;
    }
    return data;
  }

  async function collectDroppedFiles(dataTransfer) {
    const out = [];
    const items = dataTransfer && dataTransfer.items ? Array.from(dataTransfer.items) : [];
    const hasEntries = items.some((it) => typeof it.webkitGetAsEntry === 'function');
    if (!hasEntries) {
      const files = dataTransfer && dataTransfer.files ? Array.from(dataTransfer.files) : [];
      for (const f of files) {
        out.push({ file: f, relativePath: f.webkitRelativePath || f.name });
      }
      return out;
    }

    async function readEntry(entry, prefix) {
      if (!entry) return;
      if (entry.isFile) {
        await new Promise((resolve) => {
          entry.file(
            (file) => {
              const rel = prefix ? prefix + '/' + file.name : file.name;
              out.push({ file, relativePath: rel });
              resolve();
            },
            () => resolve(),
          );
        });
      } else if (entry.isDirectory) {
        const reader = entry.createReader();
        const nextPrefix = prefix ? prefix + '/' + entry.name : entry.name;
        const readBatch = () =>
          new Promise((resolve) => {
            reader.readEntries(
              async (batch) => {
                if (!batch || batch.length === 0) {
                  resolve();
                  return;
                }
                for (const child of batch) {
                  await readEntry(child, nextPrefix);
                }
                await readBatch();
                resolve();
              },
              () => resolve(),
            );
          });
        await readBatch();
      }
    }

    for (const item of items) {
      const entry = typeof item.webkitGetAsEntry === 'function' ? item.webkitGetAsEntry() : null;
      if (entry) {
        await readEntry(entry, '');
      }
    }
    return out;
  }

  function mount(container, opts) {
    const options = opts || {};
    const compact = Boolean(options.compact);
    const onToast = typeof options.onToast === 'function' ? options.onToast : () => {};

    let currentPath = options.initialPath || '/default';
    let showHidden = false;
    let entries = [];
    let selectedPaths = new Set();
    let maxUploadBytes = 256 * 1024 * 1024;
    let diskUsed = 0;
    let diskQuota = 0;
    let loading = false;
    let uploading = false;

    container.innerHTML = [
      '<div class="wf-root' + (compact ? ' wf-compact' : '') + '">',
      '  <div class="wf-toolbar">',
      '    <nav class="wf-crumbs" aria-label="目录路径"></nav>',
      '    <div class="wf-toolbar-actions">',
      '      <label class="wf-toggle"><input type="checkbox" class="wf-hidden-toggle"> <span>隐藏文件</span></label>',
      '      <button type="button" class="btn btn-sm wf-btn-mkdir">新建文件夹</button>',
      '      <button type="button" class="btn btn-sm btn-primary wf-btn-upload-files">上传文件</button>',
      '      <button type="button" class="btn btn-sm wf-btn-upload-folder">上传文件夹</button>',
      '      <button type="button" class="btn btn-sm wf-btn-refresh">刷新</button>',
      compact ? '      <a class="btn btn-sm wf-btn-popout" href="/files" target="_blank" rel="noopener">宽屏打开 ↗</a>' : '',
      '    </div>',
      '  </div>',
      '  <input type="file" class="wf-input-files" multiple hidden>',
      '  <input type="file" class="wf-input-folder" webkitdirectory directory multiple hidden>',
      '  <div class="wf-dropzone" tabindex="0">',
      '    <span class="wf-drop-text">拖拽文件或文件夹到此处上传，或点击上方上传按钮（休眠时也可直接读写 /workspace）</span>',
      '    <span class="wf-quota-text"></span>',
      '  </div>',
      '  <div class="wf-progress" hidden>',
      '    <div class="wf-progress-head"><span class="wf-progress-label">正在上传…</span><span class="wf-progress-pct">0%</span></div>',
      '    <div class="wf-progress-track"><div class="wf-progress-bar"></div></div>',
      '  </div>',
      '  <div class="wf-inline-panel" hidden></div>',
      '  <div class="wf-bulk-bar" hidden>',
      '    <span class="wf-bulk-count">已选 0 项</span>',
      '    <div class="wf-bulk-actions">',
      '      <button type="button" class="btn btn-sm wf-btn-bulk-zip">打包下载 (.zip)</button>',
      '      <button type="button" class="btn btn-sm btn-danger wf-btn-bulk-del">删除所选</button>',
      '      <button type="button" class="btn btn-sm wf-btn-bulk-clear">取消选择</button>',
      '    </div>',
      '  </div>',
      '  <div class="wf-status" hidden></div>',
      '  <div class="wf-list-wrap">',
      '    <table class="wf-table">',
      '      <thead><tr>',
      '        <th class="wf-col-check"><input type="checkbox" class="wf-select-all" aria-label="全选"></th>',
      '        <th>名称</th>',
      '        <th class="wf-col-size">大小</th>',
      compact ? '' : '        <th class="wf-col-time">修改时间</th>',
      '        <th class="wf-col-ops">操作</th>',
      '      </tr></thead>',
      '      <tbody class="wf-tbody"></tbody>',
      '    </table>',
      '  </div>',
      '</div>',
    ].join('\n');

    const rootEl = container.querySelector('.wf-root');
    const crumbsEl = container.querySelector('.wf-crumbs');
    const hiddenToggle = container.querySelector('.wf-hidden-toggle');
    const btnMkdir = container.querySelector('.wf-btn-mkdir');
    const btnUploadFiles = container.querySelector('.wf-btn-upload-files');
    const btnUploadFolder = container.querySelector('.wf-btn-upload-folder');
    const btnRefresh = container.querySelector('.wf-btn-refresh');
    const inputFiles = container.querySelector('.wf-input-files');
    const inputFolder = container.querySelector('.wf-input-folder');
    const dropzone = container.querySelector('.wf-dropzone');
    const quotaText = container.querySelector('.wf-quota-text');
    const progressWrap = container.querySelector('.wf-progress');
    const progressLabel = container.querySelector('.wf-progress-label');
    const progressPct = container.querySelector('.wf-progress-pct');
    const progressBar = container.querySelector('.wf-progress-bar');
    const inlinePanel = container.querySelector('.wf-inline-panel');
    const bulkBar = container.querySelector('.wf-bulk-bar');
    const bulkCount = container.querySelector('.wf-bulk-count');
    const btnBulkZip = container.querySelector('.wf-btn-bulk-zip');
    const btnBulkDel = container.querySelector('.wf-btn-bulk-del');
    const btnBulkClear = container.querySelector('.wf-btn-bulk-clear');
    const statusEl = container.querySelector('.wf-status');
    const selectAllEl = container.querySelector('.wf-select-all');
    const tbody = container.querySelector('.wf-tbody');

    function showStatus(msg, isError) {
      if (!msg) {
        statusEl.hidden = true;
        statusEl.textContent = '';
        statusEl.className = 'wf-status';
        return;
      }
      statusEl.hidden = false;
      statusEl.textContent = msg;
      statusEl.className = 'wf-status' + (isError ? ' wf-status-error' : '');
    }

    function closeInlinePanel() {
      inlinePanel.hidden = true;
      inlinePanel.innerHTML = '';
    }

    function promptInlineInput(title, placeholder, initialVal, confirmLabel) {
      return new Promise((resolve) => {
        inlinePanel.hidden = false;
        inlinePanel.innerHTML = [
          '<div class="wf-dialog-box">',
          '  <div class="wf-dialog-title">' + escapeHtml(title) + '</div>',
          '  <div class="wf-dialog-row">',
          '    <input type="text" class="wf-dialog-input" value="' + escapeHtml(initialVal || '') + '" placeholder="' + escapeHtml(placeholder || '') + '">',
          '    <button type="button" class="btn btn-sm btn-primary wf-dialog-ok">' + escapeHtml(confirmLabel || '确认') + '</button>',
          '    <button type="button" class="btn btn-sm wf-dialog-cancel">取消</button>',
          '  </div>',
          '</div>',
        ].join('');
        const inp = inlinePanel.querySelector('.wf-dialog-input');
        const okBtn = inlinePanel.querySelector('.wf-dialog-ok');
        const cancelBtn = inlinePanel.querySelector('.wf-dialog-cancel');
        const done = (val) => {
          closeInlinePanel();
          resolve(val);
        };
        okBtn.addEventListener('click', () => done(inp.value.trim()));
        cancelBtn.addEventListener('click', () => done(null));
        inp.addEventListener('keydown', (e) => {
          if (e.key === 'Enter') {
            e.preventDefault();
            done(inp.value.trim());
          } else if (e.key === 'Escape') {
            e.preventDefault();
            done(null);
          }
        });
        inp.focus();
        inp.select();
      });
    }

    function promptInlineConfirm(title, message, confirmLabel, danger) {
      return new Promise((resolve) => {
        inlinePanel.hidden = false;
        inlinePanel.innerHTML = [
          '<div class="wf-dialog-box">',
          '  <div class="wf-dialog-title">' + escapeHtml(title) + '</div>',
          '  <div class="wf-dialog-msg">' + escapeHtml(message) + '</div>',
          '  <div class="wf-dialog-row">',
          '    <button type="button" class="btn btn-sm ' + (danger ? 'btn-danger' : 'btn-primary') + ' wf-dialog-ok">' + escapeHtml(confirmLabel || '确认') + '</button>',
          '    <button type="button" class="btn btn-sm wf-dialog-cancel">取消</button>',
          '  </div>',
          '</div>',
        ].join('');
        const okBtn = inlinePanel.querySelector('.wf-dialog-ok');
        const cancelBtn = inlinePanel.querySelector('.wf-dialog-cancel');
        const done = (ok) => {
          closeInlinePanel();
          resolve(ok);
        };
        okBtn.addEventListener('click', () => done(true));
        cancelBtn.addEventListener('click', () => done(false));
        okBtn.focus();
      });
    }

    function promptConflictChoice(relPath) {
      return new Promise((resolve) => {
        inlinePanel.hidden = false;
        inlinePanel.innerHTML = [
          '<div class="wf-dialog-box">',
          '  <div class="wf-dialog-title">发现同名文件冲突</div>',
          '  <div class="wf-dialog-msg">目标路径已存在：<code>' + escapeHtml(relPath) + '</code>，请选择处理方式：</div>',
          '  <div class="wf-dialog-row">',
          '    <button type="button" class="btn btn-sm btn-primary" data-choice="overwrite">覆盖原文件</button>',
          '    <button type="button" class="btn btn-sm" data-choice="rename">自动重命名</button>',
          '    <button type="button" class="btn btn-sm" data-choice="skip">跳过</button>',
          '    <label class="wf-toggle"><input type="checkbox" class="wf-apply-all"> <span>应用到本次剩余冲突</span></label>',
          '  </div>',
          '</div>',
        ].join('');
        const applyAllEl = inlinePanel.querySelector('.wf-apply-all');
        inlinePanel.querySelectorAll('[data-choice]').forEach((btn) => {
          btn.addEventListener('click', () => {
            const choice = btn.getAttribute('data-choice');
            const applyAll = Boolean(applyAllEl && applyAllEl.checked);
            closeInlinePanel();
            resolve({ choice, applyAll });
          });
        });
      });
    }

    function renderBreadcrumbs() {
      const segs = currentPath === '/' ? [] : currentPath.replace(/^\/+/, '').split('/');
      const parts = ['<button type="button" class="wf-crumb" data-path="/">/workspace</button>'];
      let acc = '';
      for (let i = 0; i < segs.length; i++) {
        acc += '/' + segs[i];
        parts.push('<span class="wf-crumb-sep">/</span>');
        parts.push('<button type="button" class="wf-crumb' + (i === segs.length - 1 ? ' active' : '') + '" data-path="' + escapeHtml(acc) + '">' + escapeHtml(segs[i]) + '</button>');
      }
      crumbsEl.innerHTML = parts.join('');
    }

    function updateBulkBar() {
      const count = selectedPaths.size;
      bulkBar.hidden = count === 0;
      bulkCount.textContent = '已选 ' + count + ' 项';
      const selectableCount = entries.filter((e) => !e.isSymlink).length;
      selectAllEl.checked = selectableCount > 0 && count === selectableCount;
    }

    function renderRows() {
      if (loading && entries.length === 0) {
        tbody.innerHTML = '<tr><td colspan="' + (compact ? 4 : 5) + '" class="wf-empty">加载目录中…</td></tr>';
        return;
      }
      if (!entries.length) {
        tbody.innerHTML = '<tr><td colspan="' + (compact ? 4 : 5) + '" class="wf-empty">当前目录为空，可拖拽文件或文件夹到上方区域上传</td></tr>';
        updateBulkBar();
        return;
      }

      const rows = [];
      for (const entry of entries) {
        const isProtected = entry.path === '/' || entry.path === '/default';
        const checked = selectedPaths.has(entry.path) ? ' checked' : '';
        const icon = entry.isSymlink ? '🔗' : entry.isDir ? '📁' : isArchiveName(entry.name) ? '📦' : '📄';
        const nameCell = entry.isDir
          ? '<button type="button" class="wf-name-btn wf-enter-dir" data-path="' + escapeHtml(entry.path) + '">' + icon + ' ' + escapeHtml(entry.name) + '</button>'
          : '<span class="wf-name-text">' + icon + ' ' + escapeHtml(entry.name) + (entry.isSymlink ? ' <em class="wf-tag">符号链接</em>' : '') + '</span>';
        const ops = [];
        if (entry.isDir) {
          ops.push('<button type="button" class="wf-op" data-op="zip" data-path="' + escapeHtml(entry.path) + '">打包</button>');
        } else if (!entry.isSymlink) {
          ops.push('<button type="button" class="wf-op" data-op="download" data-path="' + escapeHtml(entry.path) + '">下载</button>');
          if (isArchiveName(entry.name)) {
            ops.push('<button type="button" class="wf-op" data-op="extract" data-path="' + escapeHtml(entry.path) + '">解压</button>');
          }
        }
        if (!isProtected && !entry.isSymlink) {
          ops.push('<button type="button" class="wf-op" data-op="rename" data-path="' + escapeHtml(entry.path) + '" data-name="' + escapeHtml(entry.name) + '">重命名</button>');
          ops.push('<button type="button" class="wf-op wf-op-danger" data-op="delete" data-path="' + escapeHtml(entry.path) + '" data-dir="' + (entry.isDir ? '1' : '0') + '">删除</button>');
        }

        rows.push(
          '<tr>' +
            '<td class="wf-col-check">' +
              (entry.isSymlink ? '' : '<input type="checkbox" class="wf-row-check" data-path="' + escapeHtml(entry.path) + '"' + checked + '>') +
            '</td>' +
            '<td class="wf-col-name">' + nameCell + '</td>' +
            '<td class="wf-col-size">' + (entry.isDir ? '—' : formatBytes(entry.size)) + '</td>' +
            (compact ? '' : '<td class="wf-col-time">' + formatTime(entry.modTime) + '</td>') +
            '<td class="wf-col-ops">' + ops.join(' ') + '</td>' +
          '</tr>',
        );
      }
      tbody.innerHTML = rows.join('');
      updateBulkBar();
    }

    async function loadDir(targetPath) {
      loading = true;
      showStatus('', false);
      const nextPath = targetPath || currentPath || '/default';
      try {
        const url = '/cloud-api/v1/me/files?path=' + encodeURIComponent(nextPath) + '&showHidden=' + (showHidden ? '1' : '0');
        const data = await apiRequest(url);
        currentPath = data.path || nextPath;
        entries = Array.isArray(data.entries) ? data.entries : [];
        diskUsed = data.diskUsedBytes || 0;
        diskQuota = data.diskQuotaBytes || 0;
        maxUploadBytes = data.maxUploadFileBytes || maxUploadBytes;
        selectedPaths.clear();
        renderBreadcrumbs();
        quotaText.textContent = diskQuota > 0
          ? '已用 ' + formatBytes(diskUsed) + ' / ' + formatBytes(diskQuota) + ' · 单文件上限 ' + formatBytes(maxUploadBytes)
          : '已用 ' + formatBytes(diskUsed) + ' · 单文件上限 ' + formatBytes(maxUploadBytes);
        renderRows();
      } catch (err) {
        showStatus('读取目录失败：' + err.message, true);
        if (entries.length === 0) {
          tbody.innerHTML = '<tr><td colspan="' + (compact ? 4 : 5) + '" class="wf-empty">' + escapeHtml(err.message) + '</td></tr>';
        }
      } finally {
        loading = false;
      }
    }

    function uploadSingleFile(fileObj, relPath, conflictPolicy, onProgress) {
      return new Promise((resolve, reject) => {
        const form = new FormData();
        if (relPath) {
          form.append('relativePath', relPath);
        }
        form.append('file', fileObj, fileObj.name);
        const xhr = new XMLHttpRequest();
        xhr.open('POST', '/cloud-api/v1/me/files/upload?path=' + encodeURIComponent(currentPath) + '&conflict=' + encodeURIComponent(conflictPolicy));
        xhr.withCredentials = true;
        xhr.upload.onprogress = (ev) => {
          if (ev.lengthComputable && typeof onProgress === 'function') {
            onProgress(ev.loaded, ev.total);
          }
        };
        xhr.onload = () => {
          let body = null;
          try { body = JSON.parse(xhr.responseText); } catch (_) { body = null; }
          if (xhr.status >= 200 && xhr.status < 300) {
            resolve(body);
          } else {
            const err = new Error((body && body.error) || ('上传失败 (HTTP ' + xhr.status + ')'));
            err.status = xhr.status;
            err.code = (body && body.code) || '';
            reject(err);
          }
        };
        xhr.onerror = () => reject(new Error('网络错误，上传中断'));
        xhr.send(form);
      });
    }

    async function handleUploadQueue(items) {
      if (uploading || !items || items.length === 0) return;
      uploading = true;
      showStatus('', false);
      progressWrap.hidden = false;
      let batchPolicy = null; // null => ask on conflict
      let okCount = 0;
      let skipCount = 0;
      try {
        for (let i = 0; i < items.length; i++) {
          const item = items[i];
          const rel = item.relativePath || item.file.name;
          if (item.file.size > maxUploadBytes) {
            throw new Error(rel + ' 超过单文件上限 ' + formatBytes(maxUploadBytes));
          }
          progressLabel.textContent = '上传 (' + (i + 1) + '/' + items.length + ')：' + rel;
          progressPct.textContent = '0%';
          progressBar.style.width = '0%';

          let policy = batchPolicy || 'fail';
          while (true) {
            const serverPolicy = policy === 'skip' ? 'fail' : policy;
            try {
              await uploadSingleFile(item.file, rel, serverPolicy, (loaded, total) => {
                const pct = total > 0 ? Math.min(100, Math.round((loaded * 100) / total)) : 0;
                progressPct.textContent = pct + '%';
                progressBar.style.width = pct + '%';
              });
              okCount++;
              break;
            } catch (err) {
              if (err.status === 409 && policy === 'fail') {
                const { choice, applyAll } = await promptConflictChoice(joinPath(currentPath, rel));
                if (applyAll && (choice === 'overwrite' || choice === 'rename' || choice === 'skip')) {
                  batchPolicy = choice;
                }
                if (choice === 'skip') {
                  skipCount++;
                  break;
                }
                policy = choice;
                continue;
              }
              if (err.status === 409 && policy === 'skip') {
                skipCount++;
                break;
              }
              throw err;
            }
          }
        }
        const msg = '上传完成：成功 ' + okCount + ' 个' + (skipCount > 0 ? '，跳过 ' + skipCount + ' 个' : '');
        onToast(msg, 'ok');
        showStatus(msg, false);
        await loadDir(currentPath);
      } catch (err) {
        showStatus('上传失败：' + err.message, true);
        onToast('上传失败：' + err.message, 'error');
        await loadDir(currentPath);
      } finally {
        uploading = false;
        progressWrap.hidden = true;
      }
    }

    function triggerAnchorDownload(href, filename) {
      const a = document.createElement('a');
      a.href = href;
      if (filename) a.download = filename;
      a.rel = 'noopener';
      a.style.display = 'none';
      document.body.appendChild(a);
      a.click();
      a.remove();
    }

    async function downloadSingleFile(filePath) {
      const href = '/cloud-api/v1/me/files/download?path=' + encodeURIComponent(filePath);
      try {
        const probe = await fetch(href, { method: 'HEAD', credentials: 'same-origin' });
        if (!probe.ok) {
          throw new Error('下载失败 (HTTP ' + probe.status + ')');
        }
        triggerAnchorDownload(href, '');
      } catch (err) {
        showStatus('下载失败：' + err.message, true);
      }
    }

    async function downloadZipPaths(paths) {
      if (!paths || paths.length === 0) return;
      if (paths.length === 1) {
        triggerAnchorDownload('/cloud-api/v1/me/files/download-zip?path=' + encodeURIComponent(paths[0]), '');
        return;
      }
      try {
        const res = await fetch('/cloud-api/v1/me/files/download-zip', {
          method: 'POST',
          credentials: 'same-origin',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ paths }),
        });
        if (!res.ok) {
          let errMsg = 'HTTP ' + res.status;
          try { const j = await res.json(); if (j.error) errMsg = j.error; } catch (_) {}
          throw new Error(errMsg);
        }
        const blob = await res.blob();
        const blobUrl = URL.createObjectURL(blob);
        triggerAnchorDownload(blobUrl, 'workspace-files.zip');
        setTimeout(() => URL.revokeObjectURL(blobUrl), 3000);
      } catch (err) {
        showStatus('打包下载失败：' + err.message, true);
      }
    }

    crumbsEl.addEventListener('click', (e) => {
      const btn = e.target.closest('.wf-crumb');
      if (btn) loadDir(btn.getAttribute('data-path') || '/');
    });

    hiddenToggle.addEventListener('change', () => {
      showHidden = hiddenToggle.checked;
      loadDir(currentPath);
    });

    btnRefresh.addEventListener('click', () => loadDir(currentPath));

    btnMkdir.addEventListener('click', async () => {
      const name = await promptInlineInput('新建文件夹', '输入文件夹名称（如 my-app）', '', '创建');
      if (!name) return;
      try {
        await apiRequest('/cloud-api/v1/me/files/mkdir', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ path: joinPath(currentPath, name) }),
        });
        onToast('已创建文件夹 ' + name, 'ok');
        await loadDir(currentPath);
      } catch (err) {
        showStatus('创建失败：' + err.message, true);
      }
    });

    btnUploadFiles.addEventListener('click', () => { inputFiles.value = ''; inputFiles.click(); });
    btnUploadFolder.addEventListener('click', () => { inputFolder.value = ''; inputFolder.click(); });

    inputFiles.addEventListener('change', () => {
      const list = Array.from(inputFiles.files || []).map((f) => ({ file: f, relativePath: f.name }));
      void handleUploadQueue(list);
    });
    inputFolder.addEventListener('change', () => {
      const list = Array.from(inputFolder.files || []).map((f) => ({ file: f, relativePath: f.webkitRelativePath || f.name }));
      void handleUploadQueue(list);
    });

    dropzone.addEventListener('dragover', (e) => {
      e.preventDefault();
      dropzone.classList.add('wf-drag-over');
    });
    dropzone.addEventListener('dragleave', () => dropzone.classList.remove('wf-drag-over'));
    dropzone.addEventListener('drop', async (e) => {
      e.preventDefault();
      dropzone.classList.remove('wf-drag-over');
      const items = await collectDroppedFiles(e.dataTransfer);
      void handleUploadQueue(items);
    });

    selectAllEl.addEventListener('change', () => {
      selectedPaths.clear();
      if (selectAllEl.checked) {
        for (const entry of entries) {
          if (!entry.isSymlink) selectedPaths.add(entry.path);
        }
      }
      renderRows();
    });

    btnBulkClear.addEventListener('click', () => {
      selectedPaths.clear();
      renderRows();
    });
    btnBulkZip.addEventListener('click', () => void downloadZipPaths(Array.from(selectedPaths)));
    btnBulkDel.addEventListener('click', async () => {
      const paths = Array.from(selectedPaths).filter((p) => p !== '/' && p !== '/default');
      if (paths.length === 0) {
        showStatus('不能删除受保护的 /default 根目录', true);
        return;
      }
      const ok = await promptInlineConfirm('确认永久删除', '将永久删除选中的 ' + paths.length + ' 个项目（含子目录内全部内容），此操作不可恢复。', '确认删除', true);
      if (!ok) return;
      try {
        await apiRequest('/cloud-api/v1/me/files/delete', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ paths }),
        });
        onToast('已删除 ' + paths.length + ' 个项目', 'ok');
        await loadDir(currentPath);
      } catch (err) {
        showStatus('删除失败：' + err.message, true);
      }
    });

    tbody.addEventListener('change', (e) => {
      const cb = e.target.closest('.wf-row-check');
      if (!cb) return;
      const p = cb.getAttribute('data-path');
      if (cb.checked) selectedPaths.add(p);
      else selectedPaths.delete(p);
      updateBulkBar();
    });

    tbody.addEventListener('click', async (e) => {
      const enterBtn = e.target.closest('.wf-enter-dir');
      if (enterBtn) {
        await loadDir(enterBtn.getAttribute('data-path'));
        return;
      }
      const opBtn = e.target.closest('.wf-op');
      if (!opBtn) return;
      const op = opBtn.getAttribute('data-op');
      const p = opBtn.getAttribute('data-path');

      if (op === 'download') {
        void downloadSingleFile(p);
      } else if (op === 'zip') {
        void downloadZipPaths([p]);
      } else if (op === 'extract') {
        const ok = await promptInlineConfirm('解压压缩包', '将把 ' + p + ' 安全解压到当前目录（遇到同名文件自动重命名），是否继续？', '立即解压', false);
        if (!ok) return;
        try {
          showStatus('正在解压 ' + p + '…', false);
          const res = await apiRequest('/cloud-api/v1/me/files/extract', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ path: p, targetDir: currentPath, conflict: 'rename' }),
          });
          const msg = '解压完成：提取 ' + res.filesExtracted + ' 个文件（' + formatBytes(res.bytesExtracted) + '）';
          onToast(msg, 'ok');
          showStatus(msg, false);
          await loadDir(currentPath);
        } catch (err) {
          showStatus('解压失败：' + err.message, true);
        }
      } else if (op === 'rename') {
        const oldName = opBtn.getAttribute('data-name') || '';
        const newName = await promptInlineInput('重命名', '输入新名称', oldName, '保存');
        if (!newName || newName === oldName) return;
        try {
          await apiRequest('/cloud-api/v1/me/files/rename', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ from: p, to: joinPath(currentPath, newName) }),
          });
          onToast('已重命名为 ' + newName, 'ok');
          await loadDir(currentPath);
        } catch (err) {
          showStatus('重命名失败：' + err.message, true);
        }
      } else if (op === 'delete') {
        const isDir = opBtn.getAttribute('data-dir') === '1';
        const msg = isDir
          ? '将永久删除文件夹 ' + p + ' 及其内部全部文件，不可恢复。'
          : '将永久删除文件 ' + p + '，不可恢复。';
        const ok = await promptInlineConfirm('确认永久删除', msg, '确认删除', true);
        if (!ok) return;
        try {
          await apiRequest('/cloud-api/v1/me/files/delete', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ paths: [p] }),
          });
          onToast('已删除 ' + p, 'ok');
          await loadDir(currentPath);
        } catch (err) {
          showStatus('删除失败：' + err.message, true);
        }
      }
    });

    renderBreadcrumbs();
    return {
      refresh: () => loadDir(currentPath),
      load: (p) => loadDir(p || currentPath),
      getCurrentPath: () => currentPath,
      root: rootEl,
    };
  }

  return {
    mount,
    formatBytes,
    isArchiveName,
  };
});
