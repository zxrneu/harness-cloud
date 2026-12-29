(function () {
  'use strict';

  const Common = window.DshCloudCommon;
  const FilesUI = window.HarnessWorkspaceFilesUI;

  function applyTheme(mode) {
    if (Common && typeof Common.applyDocumentTheme === 'function') {
      Common.applyDocumentTheme(mode);
    } else if (mode === 'light' || mode === 'dark') {
      document.documentElement.setAttribute('data-theme', mode);
    } else {
      document.documentElement.removeAttribute('data-theme');
    }
    document.querySelectorAll('.theme-btn').forEach((btn) => {
      btn.classList.toggle('active', btn.getAttribute('data-theme') === mode);
    });
  }

  const savedTheme = (Common && typeof Common.readStoredTheme === 'function' ? Common.readStoredTheme() : 'system') || 'system';
  applyTheme(savedTheme);
  document.querySelectorAll('.theme-btn').forEach((btn) => {
    btn.addEventListener('click', () => {
      const mode = btn.getAttribute('data-theme') || 'system';
      if (Common && typeof Common.writeStoredTheme === 'function') {
        Common.writeStoredTheme(mode);
      }
      applyTheme(mode);
    });
  });

  const toastStack = document.getElementById('files-toast-stack');
  function pushToast(msg, kind) {
    if (!toastStack) return;
    const el = document.createElement('div');
    el.className = 'files-toast' + (kind === 'error' ? ' error' : '');
    el.textContent = msg;
    toastStack.appendChild(el);
    setTimeout(() => el.remove(), 3500);
  }

  const mountEl = document.getElementById('files-mount');
  if (mountEl && FilesUI && typeof FilesUI.mount === 'function') {
    const params = new URLSearchParams(window.location.search);
    const initialPath = params.get('path') || '/default';
    const widget = FilesUI.mount(mountEl, {
      compact: false,
      initialPath,
      onToast: pushToast,
    });
    void widget.refresh();
  }
})();
