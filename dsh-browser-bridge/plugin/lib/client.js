/**
 * Browser-side DSH Web Client UI module (`@deepseek-ai/dsh-browser-bridge/client`).
 * Loaded by DSH's client-modules combo script loader (`plugins/??@deepseek-ai/dsh-browser-bridge/client.js`),
 * so it MUST be a classic script (no top-level ESM `export`/`import`) that registers itself via
 * `window.__ModuleLoader__.load({ id: '@deepseek-ai/dsh-browser-bridge', factory })`.
 *
 * Provides:
 * - Compact status badge & control panel inside the DSH Plugins page (`plugins.item` slot)
 * - One-click Chrome extension ZIP download & 3-step install guide
 * - Mode switcher (`native` vs `cdp-relay` / Playwright MCP)
 * - One-click pairing (writes a 60-second ephemeral `data-dsh-browser-bridge-pair` attribute for the extension popup)
 * - Copy pairing code, rotate token, revoke token, and detach tab controls
 */
(function () {
  var MODULE_ID = '@deepseek-ai/dsh-browser-bridge';

  function apiBaseUrl() {
    // Respect <base href="./"> (works both on standalone `/` and harness-cloud `/u/<tenant>/`).
    return new URL('./_browser_bridge/admin/', document.baseURI).toString();
  }

  async function callAdmin(subpath, method, body) {
    var res = await fetch(apiBaseUrl() + subpath, {
      method: method || 'GET',
      credentials: 'same-origin',
      headers: body ? { 'content-type': 'application/json' } : undefined,
      body: body ? JSON.stringify(body) : undefined,
    });
    var data = await res.json().catch(function () { return {}; });
    if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
    return data;
  }

  /**
   * Create a self-contained DOM element for the DSH Browser Bridge control & pairing panel.
   * Includes a one-click Chrome extension ZIP download and 3-step guide for non-developer users.
   */
  function createBrowserBridgePanelElement() {
    var root = document.createElement('section');
    root.className = 'dsh-browser-bridge-panel';
    root.style.cssText =
      'border:1px solid rgba(148,163,184,0.35);border-radius:12px;padding:14px 16px;font-family:system-ui,sans-serif;max-width:640px;';

    var pairExpireTimer = null;

    var header = document.createElement('div');
    header.style.cssText = 'display:flex;align-items:center;justify-content:space-between;gap:12px;margin-bottom:10px;';
    var title = document.createElement('h3');
    title.style.cssText = 'margin:0;font-size:15px;';
    title.textContent = 'Browser Bridge（本地真实浏览器桥接）';
    var badge = document.createElement('span');
    badge.style.cssText = 'font-size:12px;padding:2px 8px;border-radius:999px;background:#e2e8f0;color:#334155;';
    badge.textContent = '加载中…';
    header.append(title, badge);

    var msg = document.createElement('div');
    msg.style.cssText = 'font-size:12px;margin-bottom:10px;color:#0f766e;';
    msg.hidden = true;

    var pairAnchor = document.createElement('div');
    pairAnchor.hidden = true;

    // Non-developer one-click download & install box
    var installBox = document.createElement('details');
    installBox.style.cssText =
      'margin-bottom:12px;padding:10px 12px;border-radius:10px;background:rgba(37,99,235,0.06);border:1px solid rgba(37,99,235,0.2);font-size:12px;';
    var installSummary = document.createElement('summary');
    installSummary.style.cssText = 'cursor:pointer;font-weight:600;';
    installSummary.textContent = '首次使用？1 分钟安装 Chrome 扩展（免开发环境）';
    var installBody = document.createElement('div');
    installBody.style.cssText = 'margin-top:8px;display:flex;flex-direction:column;gap:8px;';

    var downloadLink = document.createElement('a');
    downloadLink.href = apiBaseUrl() + 'extension.zip';
    downloadLink.download = 'dsh-browser-bridge-extension.zip';
    downloadLink.textContent = '1. 点击下载 Chrome 扩展压缩包 (.zip)';
    downloadLink.style.cssText =
      'display:inline-block;width:fit-content;padding:6px 12px;border-radius:8px;background:#2563eb;color:#fff;text-decoration:none;font-weight:600;font-size:12px;';

    var stepsOl = document.createElement('ol');
    stepsOl.style.cssText = 'margin:0;padding-left:18px;line-height:1.6;';
    [
      '双击解压刚下载的 dsh-browser-bridge-extension.zip，得到 dsh-browser-bridge-extension 文件夹。',
      '在 Chrome 地址栏打开 chrome://extensions，打开右上角「开发者模式」。',
      '点击左上角「加载已解压的扩展程序」，选中刚解压出来的文件夹即可安装完成。',
      '回到本页面点击下方「开启一键配对 (60s)」，再点浏览器右上角蓝色扩展图标完成连接。',
    ].forEach(function (stepText) {
      var li = document.createElement('li');
      li.textContent = stepText;
      stepsOl.appendChild(li);
    });
    installBody.append(downloadLink, stepsOl);
    installBox.append(installSummary, installBody);

    var controls = document.createElement('div');
    controls.style.cssText = 'display:flex;flex-wrap:wrap;gap:8px;margin-bottom:12px;';

    function showMessage(text, isErr) {
      msg.hidden = !text;
      msg.style.color = isErr ? '#dc2626' : '#0f766e';
      msg.textContent = text || '';
    }

    function mkBtn(label, onClick) {
      var b = document.createElement('button');
      b.type = 'button';
      b.textContent = label;
      b.style.cssText =
        'padding:6px 10px;border-radius:8px;border:1px solid rgba(148,163,184,0.5);background:transparent;cursor:pointer;font-size:12px;';
      b.addEventListener('click', function () {
        onClick().catch(function (e) { showMessage(e.message, true); });
      });
      return b;
    }

    var btnOneClickPair = mkBtn('开启一键配对 (60s)', async function () {
      var bundle = await callAdmin('pairing', 'POST');
      var expires = Date.now() + 60000;
      pairAnchor.setAttribute('data-dsh-browser-bridge-pair', bundle.pairCode);
      pairAnchor.setAttribute('data-dsh-browser-bridge-expires', String(expires));
      if (pairExpireTimer) clearTimeout(pairExpireTimer);
      pairExpireTimer = setTimeout(function () {
        pairAnchor.removeAttribute('data-dsh-browser-bridge-pair');
        pairAnchor.removeAttribute('data-dsh-browser-bridge-expires');
      }, 60000);
      showMessage('已就绪（60 秒有效）：现在点击 Chrome 工具栏「DSH Browser Bridge」→「从当前 DSH 页面一键配对」。');
    });

    var btnCopyCode = mkBtn('复制配对码', async function () {
      var bundle = await callAdmin('pairing', 'POST');
      await navigator.clipboard.writeText(bundle.pairCode);
      showMessage('配对码已复制到剪贴板，请粘贴到 Chrome 扩展中。');
    });

    var modeSelect = document.createElement('select');
    modeSelect.style.cssText = 'padding:5px 8px;border-radius:8px;border:1px solid rgba(148,163,184,0.5);font-size:12px;';
    [
      ['native', 'Native 原生工具模式（默认）'],
      ['cdp-relay', 'CDP Relay / Playwright MCP 模式'],
    ].forEach(function (pair) {
      var opt = document.createElement('option');
      opt.value = pair[0];
      opt.textContent = pair[1];
      modeSelect.appendChild(opt);
    });
    modeSelect.addEventListener('change', async function () {
      try {
        await callAdmin('mode', 'POST', { mode: modeSelect.value });
        showMessage('已切换至 ' + modeSelect.value + ' 模式');
        await refresh();
      } catch (e) {
        showMessage(e.message, true);
      }
    });

    var btnRotate = mkBtn('轮换 Token', async function () {
      await callAdmin('token/rotate', 'POST');
      showMessage('Token 已轮换，旧连接已断开，请重新配对。');
      await refresh();
    });

    var btnRevoke = mkBtn('吊销 Token', async function () {
      await callAdmin('token/revoke', 'POST');
      showMessage('Token 已吊销，所有扩展连接已立即断开。');
      await refresh();
    });

    controls.append(btnOneClickPair, btnCopyCode, modeSelect, btnRotate, btnRevoke);

    var tabsBox = document.createElement('div');
    tabsBox.style.cssText = 'font-size:12px;';

    async function refresh() {
      var st = await callAdmin('status', 'GET');
      modeSelect.value = st.mode || 'native';
      installBox.hidden = st.extensionDownloadAvailable === false;
      installBox.open = !st.connected && st.extensionDownloadAvailable !== false;
      var count = Array.isArray(st.tabs) ? st.tabs.length : 0;
      if (st.connected) {
        var modeTag = st.mode === 'cdp-relay'
          ? (st.mcpMounted ? ' · Playwright MCP 已挂载' : (st.mcpError ? ' · MCP 挂载失败' : ' · CDP Relay'))
          : '';
        badge.textContent = '已连接 · ' + count + ' 个托管标签页' + modeTag;
        badge.style.background = '#dcfce7';
        badge.style.color = '#166534';
      } else {
        badge.textContent = '未连接';
        badge.style.background = '#e2e8f0';
        badge.style.color = '#334155';
      }
      if (st.mode === 'cdp-relay' && st.mcpError) {
        showMessage('CDP Relay MCP 挂载失败：' + st.mcpError, true);
      }
      tabsBox.replaceChildren();
      if (count === 0) {
        tabsBox.textContent = st.connected
          ? '已连接本地 Chrome，但 DSH 标签组内暂无标签页。'
          : '尚未连接 Chrome 扩展，请先下载安装扩展并完成配对。';
        return;
      }
      var ul = document.createElement('ul');
      ul.style.cssText = 'list-style:none;padding:0;margin:0;display:flex;flex-direction:column;gap:6px;';
      st.tabs.forEach(function (tab) {
        var li = document.createElement('li');
        li.style.cssText =
          'display:flex;align-items:center;justify-content:space-between;gap:8px;padding:6px 8px;border-radius:8px;border:1px solid rgba(148,163,184,0.25);';
        var label = document.createElement('span');
        label.textContent = '[#' + tab.tabId + '] ' + (tab.title || '(无标题)') + ' — ' + tab.url;
        var detachBtn = mkBtn('移除', async function () {
          await callAdmin('tab/detach', 'POST', { tabId: tab.tabId });
          await refresh();
        });
        li.append(label, detachBtn);
        ul.appendChild(li);
      });
      tabsBox.appendChild(ul);
    }

    root.append(header, msg, pairAnchor, installBox, controls, tabsBox);
    refresh().catch(function (e) { showMessage(e.message, true); });
    var pollTimer = setInterval(function () { refresh().catch(function () {}); }, 8000);
    root.dispose = function () {
      clearInterval(pollTimer);
      if (pairExpireTimer) clearTimeout(pairExpireTimer);
    };
    return root;
  }

  function factory(require) {
    var module = { exports: {} };
    var exports = module.exports;
    Object.defineProperty(exports, Symbol.toStringTag, { value: 'Module' });

    var react = null;
    if (typeof require === 'function') {
      try {
        react = require('react');
      } catch (_err) {
        react = null;
      }
    }

    function BrowserBridgeCard(props) {
      if (props && props.view === 'summary') {
        return '将本地真实 Chrome 浏览器安全桥接到云端 DSH 工作区（支持 Native 工具与 CDP Relay / Playwright MCP 模式）。';
      }
      if (!react || typeof react.useRef !== 'function' || typeof react.useEffect !== 'function' || typeof react.createElement !== 'function') {
        return null;
      }
      var hostRef = react.useRef(null);
      react.useEffect(function () {
        var host = hostRef.current;
        if (!host) return;
        var panel = createBrowserBridgePanelElement();
        host.replaceChildren(panel);
        return function () {
          if (typeof panel.dispose === 'function') panel.dispose();
          host.replaceChildren();
        };
      }, []);
      return react.createElement('div', { ref: hostRef });
    }

    function apply(ctx) {
      var slots = ctx && typeof ctx.get === 'function' ? ctx.get('slots') : (ctx && ctx.slots);
      if (!slots || typeof slots.register !== 'function') return;

      var registerCard = function () {
        return slots.register(
          {
            name: 'plugins.item',
            id: 'browser-bridge',
            order: 60,
            label: function () { return 'Browser Bridge'; },
          },
          BrowserBridgeCard,
        );
      };

      var mount = function () {
        if (typeof slots.inject === 'function') {
          return slots.inject('plugins.item', registerCard);
        }
        return registerCard();
      };

      if (ctx && typeof ctx.effect === 'function') {
        ctx.effect(mount, 'dsh-browser-bridge: plugins.item');
        return;
      }
      return mount();
    }

    exports.name = 'client-ui-browser-bridge';
    exports.inject = ['slots'];
    exports.apply = apply;
    exports.createBrowserBridgePanelElement = createBrowserBridgePanelElement;
    return module.exports;
  }

  if (typeof window !== 'undefined' && window.__ModuleLoader__ && typeof window.__ModuleLoader__.load === 'function') {
    window.__ModuleLoader__.load({
      id: MODULE_ID,
      factory: factory,
    });
  }
})();
