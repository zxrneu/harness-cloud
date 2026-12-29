/**
 * Popup UI controller (zero inline scripts, strictly async/await over chrome.runtime.sendMessage).
 */
const byId = (id) => document.getElementById(id);

const STATUS_LABELS = {
  connected: '已连接远端 DSH',
  connecting: '正在连接…',
  sleeping: '远端实例休眠或不可达（自动等待，不唤醒容器）',
  auth_error: 'Token 鉴权失败，请重新配对',
  disconnected: '未连接',
};

function showBanner(text) {
  const el = byId('banner');
  if (!text) {
    el.hidden = true;
    el.textContent = '';
    return;
  }
  el.hidden = false;
  el.textContent = text;
}

function renderTabs(tabs) {
  const list = byId('tab-list');
  list.replaceChildren();
  if (!Array.isArray(tabs) || tabs.length === 0) {
    const empty = document.createElement('li');
    empty.className = 'empty-state';
    empty.textContent = '暂无已授权标签页，点击「加入当前页」开始托管。';
    list.appendChild(empty);
    return;
  }
  for (const tab of tabs) {
    const li = document.createElement('li');
    li.className = 'tab-item';

    const meta = document.createElement('div');
    meta.className = 'tab-meta';
    const title = document.createElement('div');
    title.className = 'tab-title';
    title.textContent = tab.title || '(无标题)';
    const url = document.createElement('div');
    url.className = 'tab-url';
    url.textContent = tab.url;
    meta.append(title, url);

    const btn = document.createElement('button');
    btn.className = 'btn-danger-xs';
    btn.type = 'button';
    btn.textContent = '移除';
    btn.addEventListener('click', async () => {
      await chrome.runtime.sendMessage({ type: 'POPUP_UNAUTHORIZE_TAB', tabId: tab.tabId });
      await refresh();
    });

    li.append(meta, btn);
    list.appendChild(li);
  }
}

function renderTransfers(transfers) {
  const card = byId('transfers-card');
  const list = byId('transfer-list');
  list.replaceChildren();
  if (!Array.isArray(transfers) || transfers.length === 0) {
    card.hidden = true;
    return;
  }
  card.hidden = false;
  for (const item of transfers.slice(0, 5)) {
    const li = document.createElement('li');
    li.className = 'tab-item';
    const label = item.direction === 'capture-to-remote' ? '导出→云端' : '云端→网页';
    const sizeKb = typeof item.size === 'number' ? ` (${Math.max(1, Math.round(item.size / 1024))} KB)` : '';
    li.textContent = `[${label}] ${item.filename}${sizeKb}`;
    list.appendChild(li);
  }
}

async function refresh() {
  const res = await chrome.runtime.sendMessage({ type: 'POPUP_GET_STATE' });
  if (!res?.ok) {
    showBanner(res?.error || '无法读取扩展状态');
    return;
  }
  const { config, session, tabs } = res;
  const state = session.connectionState || 'disconnected';

  const dot = byId('status-dot');
  dot.className = `dot dot-${state}`;
  byId('mode-pill').textContent = session.remoteMode || 'native';
  byId('status-text').textContent =
    (STATUS_LABELS[state] || state) + (config.wsUrl ? ` · ${config.wsUrl}` : '');

  const isConnectedOrBusy = state === 'connected' || state === 'connecting' || state === 'sleeping';
  byId('btn-connect').hidden = isConnectedOrBusy;
  byId('btn-disconnect').hidden = !isConnectedOrBusy;

  if (session.lastError) showBanner(session.lastError);

  if (config.wsUrl && !byId('input-ws-url').value) {
    byId('input-ws-url').value = config.wsUrl;
  }

  const caps = config.capabilities || {};
  byId('cap-interaction').checked = Boolean(caps.allowInteraction);
  byId('cap-debug').checked = Boolean(caps.allowDebugRead);
  byId('cap-file').checked = Boolean(caps.allowFileTransfer);
  byId('cap-eval').checked = Boolean(caps.allowEval);
  byId('cap-cookies').checked = Boolean(caps.allowCookies);
  byId('input-blocked').value = Array.isArray(caps.blockedOriginPatterns)
    ? caps.blockedOriginPatterns.join(', ')
    : '';

  renderTabs(tabs);
  renderTransfers(session.recentTransfers);
}

async function saveCapabilities() {
  const blocked = byId('input-blocked')
    .value.split(',')
    .map((s) => s.trim())
    .filter(Boolean);
  const capabilities = {
    allowNavigation: byId('cap-interaction').checked,
    allowInteraction: byId('cap-interaction').checked,
    allowDebugRead: byId('cap-debug').checked,
    allowFileTransfer: byId('cap-file').checked,
    allowEval: byId('cap-eval').checked,
    allowCookies: byId('cap-cookies').checked,
    blockedOriginPatterns: blocked,
  };
  const res = await chrome.runtime.sendMessage({ type: 'POPUP_UPDATE_CAPABILITIES', capabilities });
  if (!res?.ok) showBanner(res?.error || '保存安全设置失败');
  else showBanner('');
}

byId('btn-connect').addEventListener('click', async () => {
  showBanner('');
  const res = await chrome.runtime.sendMessage({ type: 'POPUP_CONNECT' });
  if (!res?.ok) showBanner(res?.error || '连接失败');
  await refresh();
});

byId('btn-disconnect').addEventListener('click', async () => {
  showBanner('');
  await chrome.runtime.sendMessage({ type: 'POPUP_DISCONNECT' });
  await refresh();
});

byId('btn-pair-active').addEventListener('click', async () => {
  showBanner('');
  const res = await chrome.runtime.sendMessage({ type: 'POPUP_PAIR_FROM_ACTIVE_TAB' });
  if (!res?.ok) showBanner(res?.error || '一键配对失败');
  await refresh();
});

byId('btn-apply-pair').addEventListener('click', async () => {
  showBanner('');
  const pairCode = byId('input-pair-code').value.trim();
  if (!pairCode) {
    showBanner('请先粘贴配对码');
    return;
  }
  const res = await chrome.runtime.sendMessage({ type: 'POPUP_SAVE_PAIRING', pairCode });
  if (!res?.ok) showBanner(res?.error || '配对失败');
  else byId('input-pair-code').value = '';
  await refresh();
});

byId('btn-save-manual').addEventListener('click', async () => {
  showBanner('');
  const wsUrl = byId('input-ws-url').value.trim();
  const token = byId('input-token').value.trim();
  const res = await chrome.runtime.sendMessage({ type: 'POPUP_SAVE_PAIRING', wsUrl, token });
  if (!res?.ok) showBanner(res?.error || '保存并连接失败');
  else byId('input-token').value = '';
  await refresh();
});

byId('btn-authorize-tab').addEventListener('click', async () => {
  showBanner('');
  const res = await chrome.runtime.sendMessage({ type: 'POPUP_AUTHORIZE_ACTIVE_TAB' });
  if (!res?.ok) showBanner(res?.error || '无法加入当前标签页');
  await refresh();
});

for (const id of ['cap-interaction', 'cap-debug', 'cap-file', 'cap-eval', 'cap-cookies']) {
  byId(id).addEventListener('change', saveCapabilities);
}
byId('btn-save-caps').addEventListener('click', saveCapabilities);

refresh();
