package admin

import (
	"fmt"
	"html"
	"net/http"
)

func serveAdminPage(w http.ResponseWriter, adminUser string) {
	safeUser := html.EscapeString(adminUser)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, adminPageHTML, safeUser)
}

func serveAdminLoginPage(w http.ResponseWriter, status int, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	errBlock := ""
	if errMsg != "" {
		errBlock = `<div class="err">` + html.EscapeString(errMsg) + `</div>`
	}
	_, _ = fmt.Fprintf(w, adminLoginHTML, errBlock)
}

const adminLoginHTML = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>dsh-cloud — 管理员登录</title>
  <style>
    body { margin:0; font-family: system-ui, -apple-system, sans-serif; display:grid; place-items:center; min-height:100vh; background:#0b1120; color:#e2e8f0; }
    form { background:#111a2e; border:1px solid #273654; padding:2rem; border-radius:14px; width:min(380px, 92vw); box-shadow:0 20px 40px rgba(0,0,0,.4); }
    h1 { margin:0 0 .35rem; font-size:1.2rem; }
    p { margin:0 0 1.2rem; color:#94a3b8; font-size:.86rem; }
    label { display:block; font-size:.8rem; color:#94a3b8; margin:.75rem 0 .25rem; }
    input { width:100%%; box-sizing:border-box; padding:.6rem .75rem; border-radius:8px; border:1px solid #273654; background:#0f172a; color:#f8fafc; font-size:.9rem; }
    button { width:100%%; margin-top:1.25rem; padding:.65rem; border:0; border-radius:8px; background:#3b82f6; color:#fff; font-weight:600; font-size:.9rem; cursor:pointer; }
    .err { margin-bottom:.9rem; padding:.6rem .75rem; border-radius:8px; background:rgba(239,68,68,.14); border:1px solid rgba(239,68,68,.4); color:#fca5a5; font-size:.84rem; }
  </style>
</head>
<body>
  <form method="POST" action="/admin/login">
    <h1>dsh-cloud 管理台登录</h1>
    <p>请输入管理员账号与密码以管理统一 LLM 配置。</p>
    %s
    <label for="username">管理员账号</label>
    <input id="username" name="username" autocomplete="username" placeholder="admin" required autofocus />
    <label for="password">密码</label>
    <input id="password" name="password" type="password" autocomplete="current-password" required />
    <button type="submit">登录管理台</button>
  </form>
</body>
</html>
`

const adminPageHTML = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>dsh-cloud — 统一 LLM 配置管理台</title>
  <style>
    :root { --bg:#0b1120; --panel:#111a2e; --card:#18233d; --subcard:#0f172a; --border:#273654; --text:#e2e8f0; --muted:#94a3b8; --accent:#3b82f6; --danger:#ef4444; --ok:#22c55e; --warn:#f59e0b; }
    * { box-sizing: border-box; }
    body { margin:0; font-family: system-ui, -apple-system, BlinkMacSystemFont, sans-serif; background:var(--bg); color:var(--text); min-height:100vh; }
    header { display:flex; align-items:center; justify-content:space-between; padding:.95rem 1.75rem; border-bottom:1px solid var(--border); background:var(--panel); gap:1rem; flex-wrap:wrap; }
    header h1 { margin:0; font-size:1.1rem; font-weight:600; }
    .meta { color:var(--muted); font-size:.82rem; }
    .actions { display:flex; gap:.6rem; align-items:center; flex-wrap:wrap; }
    main { max-width:1240px; margin:1.25rem auto; padding:0 1.25rem 3rem; display:grid; grid-template-columns: .95fr 1.25fr; gap:1.25rem; align-items:start; }
    @media (max-width: 980px) { main { grid-template-columns: 1fr; } }
    .panel { background:var(--panel); border:1px solid var(--border); border-radius:12px; padding:1.2rem; }
    .panel h2 { margin:0 0 .9rem; font-size:1rem; display:flex; justify-content:space-between; align-items:center; gap:.5rem; }
    .provider-card { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:.9rem; margin-bottom:.75rem; }
    .provider-title { font-weight:600; font-size:.94rem; display:flex; align-items:center; flex-wrap:wrap; gap:.35rem; }
    .badge { display:inline-block; padding:.14rem .45rem; border-radius:6px; font-size:.72rem; background:#233354; color:#93c5fd; font-weight:500; }
    .badge.default { background:rgba(34,197,94,.18); color:#86efac; }
    .badge.disabled { background:rgba(239,68,68,.18); color:#fca5a5; }
    .badge.img { background:rgba(168,85,247,.2); color:#d8b4fe; }
    .badge.think { background:rgba(245,158,11,.18); color:#fcd34d; }
    .sub { color:var(--muted); font-size:.78rem; word-break:break-all; margin:.22rem 0; }
    .model-summary-list { display:flex; flex-direction:column; gap:.35rem; margin:.6rem 0; }
    .model-summary { display:flex; align-items:center; justify-content:space-between; gap:.5rem; padding:.38rem .55rem; border-radius:7px; background:var(--subcard); border:1px solid var(--border); font-size:.78rem; flex-wrap:wrap; }
    .model-summary code { color:#f8fafc; font-family:ui-monospace, monospace; }
    .row-actions { display:flex; gap:.45rem; margin-top:.65rem; flex-wrap:wrap; }
    .presets { display:flex; gap:.4rem; flex-wrap:wrap; margin-bottom:.8rem; }
    .presets button { font-size:.76rem; padding:.32rem .65rem; background:#152038; }
    label { display:block; font-size:.78rem; color:var(--muted); margin:.68rem 0 .25rem; }
    input, select { width:100%%; padding:.5rem .65rem; border-radius:8px; border:1px solid var(--border); background:var(--subcard); color:var(--text); font-size:.85rem; font-family:inherit; }
    .grid2 { display:grid; grid-template-columns:1fr 1fr; gap:.7rem; }
    .checks { display:flex; gap:1.1rem; align-items:center; flex-wrap:wrap; }
    .checks label { display:inline-flex; align-items:center; gap:.38rem; margin:0; color:var(--text); cursor:pointer; font-size:.82rem; }
    .checks input[type="checkbox"] { width:auto; margin:0; accent-color:var(--accent); }
    button, a.btn { padding:.44rem .85rem; border-radius:8px; border:1px solid var(--border); background:#1e293b; color:var(--text); font-size:.82rem; font-weight:500; cursor:pointer; text-decoration:none; display:inline-flex; align-items:center; gap:.35rem; }
    button.primary { background:var(--accent); border-color:var(--accent); color:#fff; }
    button.danger { background:rgba(239,68,68,.14); border-color:rgba(239,68,68,.4); color:#fca5a5; }
    button.sm { padding:.28rem .6rem; font-size:.76rem; }
    button:disabled { opacity:.5; cursor:not-allowed; }
    .toast { margin:1rem auto 0; max-width:1240px; padding:0 1.25rem; }
    .toast-inner { padding:.68rem 1rem; border-radius:8px; background:#1e293b; border:1px solid var(--border); font-size:.84rem; display:none; }
    .toast-inner.ok { border-color:rgba(34,197,94,.45); color:#86efac; }
    .toast-inner.err { border-color:rgba(239,68,68,.45); color:#fca5a5; }
    .hint { font-size:.74rem; color:var(--muted); margin-top:.22rem; }
    .models-header { display:flex; justify-content:space-between; align-items:center; margin:1rem 0 .5rem; gap:.5rem; flex-wrap:wrap; }
    .models-header strong { font-size:.88rem; }
    .model-item { background:var(--card); border:1px solid var(--border); border-radius:10px; padding:.75rem .85rem; margin-bottom:.65rem; }
    .model-item-head { display:flex; justify-content:space-between; align-items:center; gap:.5rem; margin-bottom:.5rem; }
    .model-item-title { font-size:.84rem; font-weight:600; color:#f8fafc; font-family:ui-monospace, monospace; }
    .reasoning-box { margin-top:.65rem; padding:.6rem .7rem; border-radius:8px; background:var(--subcard); border:1px solid var(--border); }
    .reasoning-rows { display:flex; flex-direction:column; gap:.4rem; margin-top:.5rem; }
    .reasoning-row { display:grid; grid-template-columns: 120px 1fr auto; gap:.45rem; align-items:center; }
    .discover-box { margin-top:.65rem; padding:.75rem; border-radius:9px; background:var(--subcard); border:1px solid var(--accent); display:none; }
    .discover-list { max-height:190px; overflow:auto; display:flex; flex-direction:column; gap:.3rem; margin:.5rem 0; }
    .discover-row { display:flex; align-items:center; gap:.45rem; font-size:.8rem; cursor:pointer; }
    .discover-row input { width:auto; }
  </style>
</head>
<body>
  <header>
    <div>
      <h1>dsh-cloud 统一 LLM 管理台</h1>
      <div class="meta">当前管理员：<strong>%s</strong> · 所有真实 API Key 仅存宿主机，租户容器通过虚拟 Token 代理访问</div>
    </div>
    <div class="actions">
      <button id="btn-refresh-instances" class="primary" type="button">应用到运行中实例</button>
      <a class="btn" href="/admin/logout">退出管理台</a>
    </div>
  </header>

  <div class="toast"><div id="toast" class="toast-inner"></div></div>

  <main>
    <section class="panel">
      <h2>
        <span>已配置的统一 LLM 提供商</span>
        <button id="btn-new" type="button">+ 新增提供商</button>
      </h2>
      <div id="provider-list"><div class="meta">加载中…</div></div>
    </section>

    <section class="panel">
      <h2 id="form-title">新增 LLM 提供商</h2>
      <div class="presets">
        <span class="meta" style="align-self:center;">快捷模板：</span>
        <button type="button" data-preset="deepseek">DeepSeek Messages</button>
        <button type="button" data-preset="openai">OpenAI 兼容网关</button>
        <button type="button" data-preset="anthropic">Anthropic</button>
        <button type="button" data-preset="gemini">Gemini</button>
      </div>

      <form id="provider-form">
        <div class="grid2">
          <div>
            <label for="f-id">Provider ID（英文/数字/短横线）</label>
            <input id="f-id" placeholder="deepseek-corp" pattern="[a-z0-9][a-z0-9_\-]{0,62}" required />
          </div>
          <div>
            <label for="f-name">显示名称</label>
            <input id="f-name" placeholder="DeepSeek 统一网关" required />
          </div>
        </div>

        <div class="grid2">
          <div>
            <label for="f-protocol">API 协议</label>
            <select id="f-protocol">
              <option value="anthropic-messages">Anthropic / DeepSeek Messages</option>
              <option value="openai-completions">OpenAI Chat Completions</option>
              <option value="openai-responses">OpenAI Responses</option>
              <option value="google-generative-ai">Gemini API</option>
            </select>
          </div>
          <div>
            <label for="f-default-model">默认模型</label>
            <select id="f-default-model"><option value="">（自动取首个模型）</option></select>
          </div>
        </div>

        <label for="f-url">上游 Base URL</label>
        <input id="f-url" type="url" placeholder="https://api.deepseek.com/anthropic" required />

        <label for="f-key">上游真实 API Key（仅存宿主机）</label>
        <input id="f-key" type="password" autocomplete="new-password" placeholder="sk-...（编辑已有项时留空则保留原密钥）" />

        <div class="models-header">
          <strong>模型列表（模态 / 思考强度 / 容量）</strong>
          <div style="display:flex;gap:.4rem;">
            <button type="button" class="sm" id="btn-discover">从上游拉取模型</button>
            <button type="button" class="sm primary" id="btn-add-model">+ 添加模型</button>
          </div>
        </div>

        <div id="discover-box" class="discover-box">
          <div style="display:flex;justify-content:space-between;align-items:center;gap:.5rem;">
            <strong style="font-size:.82rem;">选择要加入的模型</strong>
            <input id="discover-filter" placeholder="搜索模型 ID…" style="max-width:210px;padding:.3rem .5rem;font-size:.78rem;" />
          </div>
          <div id="discover-list" class="discover-list"></div>
          <div class="row-actions" style="margin-top:.4rem;">
            <button type="button" class="sm primary" id="btn-discover-apply">加入选中模型</button>
            <button type="button" class="sm" id="btn-discover-close">关闭</button>
          </div>
        </div>

        <div id="models-editor"></div>

        <div class="checks" style="margin-top:.9rem;">
          <label><input id="f-enabled" type="checkbox" checked /> 启用该提供商</label>
          <label><input id="f-default" type="checkbox" /> 设为全局默认提供商</label>
        </div>

        <div class="row-actions" style="margin-top:1rem;">
          <button class="primary" type="submit" id="btn-save">保存配置</button>
          <button type="button" id="btn-reset">重置表单</button>
        </div>
      </form>
    </section>
  </main>

  <script>
    (function () {
      var LEVELS = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
      var providers = [];
      var draftModels = [];
      var discovered = [];
      var listEl = document.getElementById('provider-list');
      var editorEl = document.getElementById('models-editor');
      var defaultSelectEl = document.getElementById('f-default-model');
      var toastEl = document.getElementById('toast');
      var form = document.getElementById('provider-form');

      function showToast(msg, ok) {
        toastEl.textContent = msg;
        toastEl.className = 'toast-inner ' + (ok ? 'ok' : 'err');
        toastEl.style.display = 'block';
      }

      function esc(s) {
        return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
          return ({ '&':'&amp;', '<':'&lt;', '>':'&gt;', '"':'&quot;', "'":'&#39;' })[c];
        });
      }

      function newEmptyModel() {
        return { id: '', name: '', contextWindow: 128000, maxTokens: 8192, input: ['text'], reasoningEnabled: false, reasoningRows: [] };
      }

      function fromApiModel(m) {
        var rows = [];
        if (m.reasoningEfforts) {
          LEVELS.forEach(function (lvl) {
            if (Object.prototype.hasOwnProperty.call(m.reasoningEfforts, lvl)) {
              rows.push({ level: lvl, value: m.reasoningEfforts[lvl] || '' });
            }
          });
        }
        return {
          id: m.id || '',
          name: m.name || '',
          contextWindow: m.contextWindow || '',
          maxTokens: m.maxTokens || '',
          input: (m.input && m.input.length) ? m.input.slice() : ['text'],
          reasoningEnabled: rows.length > 0,
          reasoningRows: rows
        };
      }

      function toApiModel(m) {
        var out = { id: m.id.trim(), input: m.input.length ? m.input : ['text'] };
        if (m.name && m.name.trim()) out.name = m.name.trim();
        if (Number(m.contextWindow) > 0) out.contextWindow = Number(m.contextWindow);
        if (Number(m.maxTokens) > 0) out.maxTokens = Number(m.maxTokens);
        if (m.reasoningEnabled && m.reasoningRows.length > 0) {
          var map = {};
          m.reasoningRows.forEach(function (r) {
            map[r.level] = r.level === 'off' ? (r.value || '').trim() : ((r.value || '').trim() || r.level);
          });
          out.reasoningEfforts = map;
        }
        return out;
      }

      function syncDefaultModelSelect(selectedId) {
        var current = selectedId !== undefined ? selectedId : defaultSelectEl.value;
        var opts = '<option value="">（自动取首个模型）</option>';
        draftModels.forEach(function (m) {
          if (!m.id.trim()) return;
          var label = m.name ? (m.name + ' (' + m.id + ')') : m.id;
          opts += '<option value="' + esc(m.id) + '"' + (m.id === current ? ' selected' : '') + '>' + esc(label) + '</option>';
        });
        defaultSelectEl.innerHTML = opts;
      }

      function renderModelsEditor() {
        if (!draftModels.length) {
          editorEl.innerHTML = '<div class="meta" style="margin:.4rem 0;">请点击“+ 添加模型”或“从上游拉取模型”。</div>';
          syncDefaultModelSelect();
          return;
        }
        editorEl.innerHTML = draftModels.map(function (m, idx) {
          var hasText = m.input.indexOf('text') >= 0;
          var hasImage = m.input.indexOf('image') >= 0;
          var reasoningHTML = '';
          if (m.reasoningEnabled) {
            var rowsHTML = m.reasoningRows.map(function (r, rIdx) {
              var opts = LEVELS.map(function (l) {
                return '<option value="' + l + '"' + (r.level === l ? ' selected' : '') + '>' + l + '</option>';
              }).join('');
              var ph = r.level === 'off' ? '留空表示关闭指令' : r.level;
              return '<div class="reasoning-row" data-ridx="' + rIdx + '">' +
                '<select data-rfield="level">' + opts + '</select>' +
                '<input data-rfield="value" value="' + esc(r.value) + '" placeholder="API 发送值（默认 ' + ph + '）" />' +
                '<button type="button" class="sm danger" data-raction="del">删</button>' +
              '</div>';
            }).join('');
            reasoningHTML = '<div class="reasoning-rows">' + rowsHTML +
              '<div><button type="button" class="sm" data-maction="add-level">+ 添加思考档位</button></div></div>';
          }

          return '<div class="model-item" data-midx="' + idx + '">' +
            '<div class="model-item-head">' +
              '<span class="model-item-title">' + esc(m.id || ('模型 #' + (idx + 1))) + '</span>' +
              '<button type="button" class="sm danger" data-maction="remove">移除</button>' +
            '</div>' +
            '<div class="grid2">' +
              '<div><label style="margin-top:0;">模型 ID *</label><input data-mfield="id" value="' + esc(m.id) + '" placeholder="deepseek-chat" required /></div>' +
              '<div><label style="margin-top:0;">显示名称</label><input data-mfield="name" value="' + esc(m.name) + '" placeholder="DeepSeek Chat" /></div>' +
            '</div>' +
            '<div class="grid2" style="margin-top:.45rem;">' +
              '<div><label style="margin-top:0;">上下文窗口 (tokens)</label><input type="number" min="1" data-mfield="contextWindow" value="' + esc(m.contextWindow) + '" placeholder="128000" /></div>' +
              '<div><label style="margin-top:0;">最大输出 (tokens)</label><input type="number" min="1" data-mfield="maxTokens" value="' + esc(m.maxTokens) + '" placeholder="8192" /></div>' +
            '</div>' +
            '<div style="margin-top:.6rem;" class="checks">' +
              '<span class="meta">输入模态：</span>' +
              '<label><input type="checkbox" data-minput="text"' + (hasText ? ' checked' : '') + ' /> 文本 (Text)</label>' +
              '<label><input type="checkbox" data-minput="image"' + (hasImage ? ' checked' : '') + ' /> 图像 (Image)</label>' +
            '</div>' +
            '<div class="reasoning-box">' +
              '<div class="checks">' +
                '<label><input type="checkbox" data-mfield="reasoningEnabled"' + (m.reasoningEnabled ? ' checked' : '') + ' /> 启用思考强度（Reasoning Levels）</label>' +
              '</div>' +
              reasoningHTML +
            '</div>' +
          '</div>';
        }).join('');
        syncDefaultModelSelect();
      }

      editorEl.addEventListener('input', function (ev) {
        var item = ev.target.closest('.model-item');
        if (!item) return;
        var idx = Number(item.getAttribute('data-midx'));
        var m = draftModels[idx];
        var field = ev.target.getAttribute('data-mfield');
        if (field && field !== 'reasoningEnabled') {
          m[field] = ev.target.value;
          if (field === 'id') {
            item.querySelector('.model-item-title').textContent = m.id || ('模型 #' + (idx + 1));
            syncDefaultModelSelect();
          }
          return;
        }
        var rRow = ev.target.closest('.reasoning-row');
        if (rRow) {
          var rIdx = Number(rRow.getAttribute('data-ridx'));
          var rField = ev.target.getAttribute('data-rfield');
          if (rField) m.reasoningRows[rIdx][rField] = ev.target.value;
        }
      });

      editorEl.addEventListener('change', function (ev) {
        var item = ev.target.closest('.model-item');
        if (!item) return;
        var idx = Number(item.getAttribute('data-midx'));
        var m = draftModels[idx];
        var minput = ev.target.getAttribute('data-minput');
        if (minput) {
          var set = new Set(m.input);
          if (ev.target.checked) set.add(minput); else set.delete(minput);
          var forcedDefault = false;
          if (set.size === 0) { set.add('text'); forcedDefault = true; }
          m.input = Array.from(set);
          if (forcedDefault) renderModelsEditor();
          return;
        }
        if (ev.target.getAttribute('data-mfield') === 'reasoningEnabled') {
          m.reasoningEnabled = ev.target.checked;
          if (m.reasoningEnabled && !m.reasoningRows.length) {
            m.reasoningRows = [
              { level: 'low', value: 'low' },
              { level: 'medium', value: 'medium' },
              { level: 'high', value: 'high' }
            ];
          }
          renderModelsEditor();
          return;
        }
        var rRow = ev.target.closest('.reasoning-row');
        if (rRow && ev.target.getAttribute('data-rfield') === 'level') {
          var rIdx = Number(rRow.getAttribute('data-ridx'));
          var nextLvl = ev.target.value;
          m.reasoningRows[rIdx].level = nextLvl;
          m.reasoningRows[rIdx].value = nextLvl === 'off' ? '' : nextLvl;
          renderModelsEditor();
        }
      });

      editorEl.addEventListener('click', function (ev) {
        var item = ev.target.closest('.model-item');
        if (!item) return;
        var idx = Number(item.getAttribute('data-midx'));
        var m = draftModels[idx];
        var mAct = ev.target.getAttribute('data-maction');
        if (mAct === 'remove') {
          draftModels.splice(idx, 1);
          renderModelsEditor();
          return;
        }
        if (mAct === 'add-level') {
          var used = new Set(m.reasoningRows.map(function (r) { return r.level; }));
          var next = LEVELS.find(function (l) { return !used.has(l); });
          if (!next) { showToast('全部 7 个思考强度档位已添加', false); return; }
          m.reasoningRows.push({ level: next, value: next === 'off' ? '' : next });
          renderModelsEditor();
          return;
        }
        if (ev.target.getAttribute('data-raction') === 'del') {
          var rRow = ev.target.closest('.reasoning-row');
          m.reasoningRows.splice(Number(rRow.getAttribute('data-ridx')), 1);
          renderModelsEditor();
        }
      });

      function fillForm(p) {
        document.getElementById('f-id').value = p ? p.providerId : '';
        document.getElementById('f-id').readOnly = Boolean(p);
        document.getElementById('f-name').value = p ? p.displayName : '';
        document.getElementById('f-protocol').value = p ? p.protocol : 'anthropic-messages';
        document.getElementById('f-url').value = p ? p.baseUrl : '';
        document.getElementById('f-key').value = '';
        document.getElementById('f-enabled').checked = p ? Boolean(p.enabled) : true;
        document.getElementById('f-default').checked = p ? Boolean(p.isDefault) : false;
        document.getElementById('form-title').textContent = p ? ('编辑提供商：' + p.providerId) : '新增 LLM 提供商';
        draftModels = p && p.models && p.models.length ? p.models.map(fromApiModel) : [newEmptyModel()];
        renderModelsEditor();
        syncDefaultModelSelect(p ? (p.defaultModelId || '') : '');
      }

      document.querySelector('.presets').addEventListener('click', function (ev) {
        var preset = ev.target.getAttribute('data-preset');
        if (!preset) return;
        document.getElementById('f-id').readOnly = false;
        if (preset === 'deepseek') {
          document.getElementById('f-id').value = 'deepseek-corp';
          document.getElementById('f-name').value = 'DeepSeek 统一平台';
          document.getElementById('f-protocol').value = 'anthropic-messages';
          document.getElementById('f-url').value = 'https://api.deepseek.com/anthropic';
          draftModels = [
            { id: 'deepseek-chat', name: 'DeepSeek Chat', contextWindow: 128000, maxTokens: 8192, input: ['text'], reasoningEnabled: false, reasoningRows: [] },
            { id: 'deepseek-reasoner', name: 'DeepSeek Reasoner', contextWindow: 128000, maxTokens: 32768, input: ['text'], reasoningEnabled: true, reasoningRows: [{ level:'low', value:'low' }, { level:'medium', value:'medium' }, { level:'high', value:'high' }] }
          ];
        } else if (preset === 'openai') {
          document.getElementById('f-id').value = 'openai-gateway';
          document.getElementById('f-name').value = 'OpenAI 兼容网关';
          document.getElementById('f-protocol').value = 'openai-completions';
          document.getElementById('f-url').value = 'https://api.openai.com/v1';
          draftModels = [
            { id: 'gpt-4o', name: 'GPT-4o', contextWindow: 128000, maxTokens: 16384, input: ['text', 'image'], reasoningEnabled: false, reasoningRows: [] }
          ];
        } else if (preset === 'anthropic') {
          document.getElementById('f-id').value = 'anthropic-corp';
          document.getElementById('f-name').value = 'Anthropic Claude';
          document.getElementById('f-protocol').value = 'anthropic-messages';
          document.getElementById('f-url').value = 'https://api.anthropic.com';
          draftModels = [
            { id: 'claude-sonnet-4-6', name: 'Claude Sonnet 4.6', contextWindow: 200000, maxTokens: 16384, input: ['text', 'image'], reasoningEnabled: true, reasoningRows: [{ level:'low', value:'low' }, { level:'medium', value:'medium' }, { level:'high', value:'high' }] }
          ];
        } else if (preset === 'gemini') {
          document.getElementById('f-id').value = 'gemini-corp';
          document.getElementById('f-name').value = 'Google Gemini';
          document.getElementById('f-protocol').value = 'google-generative-ai';
          document.getElementById('f-url').value = 'https://generativelanguage.googleapis.com/v1beta';
          draftModels = [
            { id: 'gemini-2.5-pro', name: 'Gemini 2.5 Pro', contextWindow: 1000000, maxTokens: 65536, input: ['text', 'image'], reasoningEnabled: true, reasoningRows: [{ level:'low', value:'low' }, { level:'medium', value:'medium' }, { level:'high', value:'high' }] }
          ];
        }
        renderModelsEditor();
        syncDefaultModelSelect(draftModels[0] ? draftModels[0].id : '');
      });

      function renderDiscoverList() {
        var q = document.getElementById('discover-filter').value.trim().toLowerCase();
        var el = document.getElementById('discover-list');
        var items = discovered.filter(function (m) {
          return !q || m.id.toLowerCase().indexOf(q) >= 0 || (m.name && m.name.toLowerCase().indexOf(q) >= 0);
        });
        if (!items.length) {
          el.innerHTML = '<div class="meta">无匹配候选模型</div>';
          return;
        }
        el.innerHTML = items.map(function (m) {
          return '<label class="discover-row"><input type="checkbox" value="' + esc(m.id) + '" /> <code>' + esc(m.id) + '</code> ' + (m.name ? '<span class="meta">' + esc(m.name) + '</span>' : '') + '</label>';
        }).join('');
      }

      document.getElementById('discover-filter').addEventListener('input', renderDiscoverList);
      document.getElementById('btn-discover-close').addEventListener('click', function () {
        document.getElementById('discover-box').style.display = 'none';
      });
      document.getElementById('btn-discover').addEventListener('click', function () {
        var payload = {
          providerId: document.getElementById('f-id').value.trim(),
          protocol: document.getElementById('f-protocol').value,
          baseUrl: document.getElementById('f-url').value.trim(),
          apiKey: document.getElementById('f-key').value.trim()
        };
        if (!payload.baseUrl) { showToast('请先填写上游 Base URL', false); return; }
        showToast('正在从上游拉取可用模型…', true);
        fetch('/cloud-api/v1/admin/llm/discover-models', {
          method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload)
        })
          .then(function (r) { if (!r.ok) return r.text().then(function (t) { throw new Error(t); }); return r.json(); })
          .then(function (data) {
            discovered = data.models || [];
            document.getElementById('discover-box').style.display = 'block';
            renderDiscoverList();
            showToast('拉取到 ' + discovered.length + ' 个上游模型', true);
          })
          .catch(function (err) { showToast('拉取模型失败：' + err.message, false); });
      });

      document.getElementById('btn-discover-apply').addEventListener('click', function () {
        var checked = Array.prototype.slice.call(document.querySelectorAll('#discover-list input:checked')).map(function (el) { return el.value; });
        var existing = new Set(draftModels.map(function (m) { return m.id.trim(); }));
        draftModels = draftModels.filter(function (m) { return m.id.trim() !== ''; });
        checked.forEach(function (id) {
          if (existing.has(id)) return;
          var found = discovered.find(function (d) { return d.id === id; });
          if (found) draftModels.push(fromApiModel(found));
        });
        document.getElementById('discover-box').style.display = 'none';
        renderModelsEditor();
      });

      function renderList() {
        if (!providers.length) {
          listEl.innerHTML = '<div class="meta">尚未配置统一 LLM 提供商，可使用右侧快捷模板快速添加。</div>';
          return;
        }
        listEl.innerHTML = providers.map(function (p) {
          var badges = '<span class="badge">' + esc(p.protocol) + '</span>';
          if (p.isDefault) badges += '<span class="badge default">默认</span>';
          if (!p.enabled) badges += '<span class="badge disabled">已禁用</span>';
          var mRows = (p.models || []).map(function (m) {
            var caps = '';
            var inputs = (m.input && m.input.length) ? m.input : ['text'];
            if (inputs.indexOf('text') >= 0) caps += '<span class="badge">文本</span>';
            if (inputs.indexOf('image') >= 0) caps += '<span class="badge img">图像</span>';
            if (m.reasoningEfforts && Object.keys(m.reasoningEfforts).length) {
              caps += '<span class="badge think">思考: ' + esc(Object.keys(m.reasoningEfforts).join('/')) + '</span>';
            }
            return '<div class="model-summary"><div><code>' + esc(m.id) + '</code>' + (m.name ? ' <span class="meta">' + esc(m.name) + '</span>' : '') + '</div><div>' + caps + '</div></div>';
          }).join('');
          return '<div class="provider-card" data-id="' + esc(p.providerId) + '">' +
            '<div class="provider-title">' + esc(p.displayName) + ' (' + esc(p.providerId) + ')' + badges + '</div>' +
            '<div class="sub">Base URL: ' + esc(p.baseUrl) + '</div>' +
            '<div class="sub">API Key: ' + (p.hasApiKey ? esc(p.apiKeyPreview) : '未设置') + (p.defaultModelId ? ' · 默认模型: ' + esc(p.defaultModelId) : '') + '</div>' +
            '<div class="model-summary-list">' + mRows + '</div>' +
            '<div class="row-actions">' +
              '<button type="button" class="sm" data-action="edit">编辑</button>' +
              '<button type="button" class="sm" data-action="test">测试连通性</button>' +
              '<button type="button" class="sm danger" data-action="delete">删除</button>' +
            '</div></div>';
        }).join('');
      }

      function loadProviders() {
        return fetch('/cloud-api/v1/admin/llm/providers', { cache: 'no-store' })
          .then(function (r) { if (!r.ok) throw new Error('HTTP ' + r.status); return r.json(); })
          .then(function (data) { providers = data.providers || []; renderList(); })
          .catch(function (err) { showToast('加载提供商失败：' + err.message, false); });
      }

      listEl.addEventListener('click', function (ev) {
        var btn = ev.target.closest('button[data-action]');
        if (!btn) return;
        var card = btn.closest('.provider-card');
        var id = card && card.getAttribute('data-id');
        var action = btn.getAttribute('data-action');
        var target = providers.find(function (p) { return p.providerId === id; });
        if (!target) return;
        if (action === 'edit') {
          fillForm(target);
        } else if (action === 'test') {
          showToast('正在测试 ' + id + ' 连通性…', true);
          fetch('/cloud-api/v1/admin/llm/providers/' + encodeURIComponent(id) + '/test', { method: 'POST' })
            .then(function (r) { if (!r.ok) return r.text().then(function (t) { throw new Error(t); }); return r.json(); })
            .then(function (res) { showToast('[' + id + '] ' + res.message, Boolean(res.ok)); })
            .catch(function (err) { showToast('测试失败：' + err.message, false); });
        } else if (action === 'delete') {
          if (!confirm('确认删除提供商 ' + id + '？')) return;
          fetch('/cloud-api/v1/admin/llm/providers/' + encodeURIComponent(id), { method: 'DELETE' })
            .then(function (r) { if (!r.ok) return r.text().then(function (t) { throw new Error(t); }); })
            .then(function () { showToast('已删除 ' + id, true); fillForm(null); return loadProviders(); })
            .catch(function (err) { showToast('删除失败：' + err.message, false); });
        }
      });

      form.addEventListener('submit', function (ev) {
        ev.preventDefault();
        var id = document.getElementById('f-id').value.trim();
        var payload = {
          displayName: document.getElementById('f-name').value.trim(),
          protocol: document.getElementById('f-protocol').value,
          baseUrl: document.getElementById('f-url').value.trim(),
          apiKey: document.getElementById('f-key').value.trim(),
          models: draftModels.filter(function (m) { return m.id.trim() !== ''; }).map(toApiModel),
          enabled: document.getElementById('f-enabled').checked,
          isDefault: document.getElementById('f-default').checked,
          defaultModelId: defaultSelectEl.value
        };
        fetch('/cloud-api/v1/admin/llm/providers/' + encodeURIComponent(id), {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload)
        })
          .then(function (r) { if (!r.ok) return r.text().then(function (t) { throw new Error(t); }); return r.json(); })
          .then(function () {
            showToast('已保存 ' + id + '（上游 Key/URL 已热生效；模型列表变更请点击右上角“应用到运行中实例”）', true);
            fillForm(null);
            return loadProviders();
          })
          .catch(function (err) { showToast('保存失败：' + err.message, false); });
      });

      document.getElementById('btn-add-model').addEventListener('click', function () {
        draftModels.push(newEmptyModel());
        renderModelsEditor();
      });
      document.getElementById('btn-new').addEventListener('click', function () { fillForm(null); });
      document.getElementById('btn-reset').addEventListener('click', function () { fillForm(null); });
      document.getElementById('btn-refresh-instances').addEventListener('click', function () {
        showToast('正在滚动刷新运行中的租户实例…', true);
        fetch('/cloud-api/v1/admin/llm/refresh-instances', { method: 'POST' })
          .then(function (r) { if (!r.ok) return r.text().then(function (t) { throw new Error(t); }); return r.json(); })
          .then(function (s) {
            showToast('刷新完成：重启 ' + (s.restarted || []).length + ' 个，跳过活跃任务 ' + (s.skippedActive || []).length + ' 个，失败 ' + (s.failed || []).length + ' 个', (s.failed || []).length === 0);
          })
          .catch(function (err) { showToast('刷新失败：' + err.message, false); });
      });

      fillForm(null);
      loadProviders();
    })();
  </script>
</body>
</html>
`
