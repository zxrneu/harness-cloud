package gateway

import (
	"fmt"
	"html"
	"net/http"
)

func serveWakingPage(w http.ResponseWriter, tenantID string) {
	safeTenant := html.EscapeString(tenantID)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, wakingPageTemplate, safeTenant, safeTenant, safeTenant)
}

const wakingPageTemplate = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <meta name="color-scheme" content="light dark" />
  <script>try{var _t=localStorage.getItem('dsh-cloud-color-scheme');if(_t==='light'||_t==='dark')document.querySelector('meta[name="color-scheme"]').content=_t;}catch(_){}</script>
  <title>正在唤醒工作区 — dsh-cloud</title>
  <link rel="stylesheet" href="/auth/assets/auth.css" />
  <style>
    .wake-shell { width: min(480px, 100%%); }
    .wake-head { display: flex; align-items: center; gap: 0.9rem; margin-bottom: 1.25rem; }
    .wake-spinner {
      width: 38px; height: 38px; border-radius: 50%%;
      border: 3px solid var(--border-strong); border-top-color: var(--accent);
      animation: wake-spin 0.85s linear infinite; flex-shrink: 0;
    }
    .wake-spinner.is-paused { animation: none; border-top-color: var(--danger); }
    @keyframes wake-spin { to { transform: rotate(360deg); } }
    @media (prefers-reduced-motion: reduce) { .wake-spinner { animation-duration: 2.5s; } }
    .wake-steps { list-style: none; margin: 1rem 0 0; padding: 0; display: flex; flex-direction: column; gap: 0.55rem; }
    .wake-step {
      display: flex; align-items: center; gap: 0.6rem;
      padding: 0.55rem 0.75rem; border-radius: var(--radius-sm);
      border: 1px solid var(--border); background: var(--surface-raised);
      font-size: 0.83rem; color: var(--text-secondary);
    }
    .wake-step.is-active { border-color: var(--accent); background: var(--accent-soft); color: var(--text); font-weight: 500; }
    .wake-step.is-done { border-color: var(--ok-border); background: var(--ok-bg); color: var(--ok); }
    .step-dot { width: 8px; height: 8px; border-radius: 50%%; background: var(--border-strong); flex-shrink: 0; }
    .wake-step.is-active .step-dot { background: var(--accent); }
    .wake-step.is-done .step-dot { background: var(--ok); }
    .wake-meta {
      margin-top: 1rem; display: flex; justify-content: space-between; align-items: center;
      font-size: 0.78rem; color: var(--text-muted); font-family: var(--font-mono);
    }
    .wake-actions { display: flex; flex-wrap: wrap; gap: 0.55rem; margin-top: 1rem; }
    .wake-footer {
      margin-top: 1.25rem; padding-top: 1rem; border-top: 1px solid var(--border);
      display: flex; justify-content: space-between; align-items: center; gap: 0.75rem; flex-wrap: wrap;
      font-size: 0.82rem; color: var(--text-secondary);
    }
    .wake-footer form { margin: 0; }
    .link-plain { background: none; border: 0; padding: 0; color: var(--text-secondary); font: inherit; cursor: pointer; }
    .link-plain:hover { color: var(--text); text-decoration: underline; }
  </style>
</head>
<body class="auth-body">
  <main class="wake-shell">
    <section class="auth-card" aria-live="polite">
      <div class="wake-head">
        <div class="wake-spinner" id="spinner" aria-hidden="true"></div>
        <div>
          <h1 id="title" style="margin:0 0 0.2rem;font-size:1.12rem;">正在唤醒你的 DeepSeek Harness 工作区</h1>
          <p class="muted-text">正在为 <code>%s</code> 挂载独立持久化卷 <code>/home/dsh</code> 并启动隔离实例…</p>
        </div>
      </div>

      <ol class="wake-steps" id="steps">
        <li class="wake-step is-done" id="step-1"><span class="step-dot"></span><span>校验身份并确认持久化数据卷</span></li>
        <li class="wake-step is-active" id="step-2"><span class="step-dot"></span><span>启动隔离运行环境并注入一次性安全凭证</span></li>
        <li class="wake-step" id="step-3"><span class="step-dot"></span><span>等待 DSH 服务就绪并自动进入工作区</span></li>
      </ol>

      <div class="wake-meta">
        <span id="status">状态：starting</span>
        <span id="elapsed">已等待 0 秒</span>
      </div>

      <div id="error" class="alert alert-danger" style="margin-top:1rem;margin-bottom:0;" hidden></div>

      <div class="wake-actions" id="error-actions" hidden>
        <button id="retry" type="button" class="btn btn-primary">重试唤醒</button>
        <button id="copy-diag" type="button" class="btn btn-secondary">复制诊断信息</button>
      </div>

      <div class="wake-footer">
        <a href="/account">前往个人工作台 (/account)</a>
        <form method="POST" action="/auth/logout">
          <button type="submit" class="link-plain">退出登录</button>
        </form>
      </div>
    </section>
  </main>

  <script>
    (function () {
      var tenant = '%s';
      var target = '/u/%s/';
      var statusEl = document.getElementById('status');
      var elapsedEl = document.getElementById('elapsed');
      var errorEl = document.getElementById('error');
      var errorActions = document.getElementById('error-actions');
      var spinnerEl = document.getElementById('spinner');
      var retryBtn = document.getElementById('retry');
      var copyBtn = document.getElementById('copy-diag');
      var step2 = document.getElementById('step-2');
      var step3 = document.getElementById('step-3');
      var startAt = Date.now();
      var lastStatus = null;
      var lastErrText = '';
      var stopped = false;
      var pollTimer = null;

      function schedulePoll(delay) {
        if (pollTimer) clearTimeout(pollTimer);
        if (stopped) return;
        pollTimer = setTimeout(poll, delay);
      }

      var timer = setInterval(function () {
        if (stopped) return;
        var sec = Math.max(0, Math.floor((Date.now() - startAt) / 1000));
        elapsedEl.textContent = '已等待 ' + sec + ' 秒';
        if (sec >= 3 && step2.classList.contains('is-active')) {
          step2.classList.remove('is-active');
          step2.classList.add('is-done');
          step3.classList.add('is-active');
        }
      }, 500);

      function formatFriendlyError(raw) {
        if (!raw) return '工作区启动超时或发生未知错误，请点击重试。';
        if (raw.indexOf('maximum running instances') !== -1) {
          return '当前节点并发运行的工作区数量已达管理员设置的上限，请等待片刻后点击「重试唤醒」，或联系管理员扩容。';
        }
        return '启动失败：' + raw;
      }

      function showError(rawMsg) {
        stopped = true;
        if (pollTimer) clearTimeout(pollTimer);
        lastErrText = rawMsg || '';
        spinnerEl.classList.add('is-paused');
        errorEl.textContent = formatFriendlyError(rawMsg);
        errorEl.hidden = false;
        errorActions.hidden = false;
        retryBtn.disabled = false;
      }

      retryBtn.addEventListener('click', function () {
        if (retryBtn.disabled) return;
        retryBtn.disabled = true;
        stopped = false;
        if (pollTimer) clearTimeout(pollTimer);
        startAt = Date.now();
        errorEl.hidden = true;
        errorActions.hidden = true;
        spinnerEl.classList.remove('is-paused');
        step2.className = 'wake-step is-active';
        step3.className = 'wake-step';
        statusEl.textContent = '状态：starting';
        fetch('/cloud-api/v1/me/start', { method: 'POST', credentials: 'same-origin' })
          .then(function (r) {
            if (!r.ok) return r.text().then(function (t) { showError((t || '').trim()); });
            retryBtn.disabled = false;
            poll();
          })
          .catch(function (e) { showError(e && e.message ? e.message : String(e)); });
      });

      function copyFallback(text) {
        var ta = document.createElement('textarea');
        ta.value = text;
        ta.setAttribute('readonly', '');
        ta.style.position = 'fixed';
        ta.style.top = '-9999px';
        document.body.appendChild(ta);
        ta.select();
        try { document.execCommand('copy'); } catch (_) {}
        ta.remove();
      }

      copyBtn.addEventListener('click', function () {
        var text = [
          '=== dsh-cloud 唤醒诊断信息 ===',
          '时间: ' + new Date().toISOString(),
          '租户: ' + tenant,
          '驱动 / 节点: ' + ((lastStatus && lastStatus.driver) || '—') + ' / ' + ((lastStatus && lastStatus.nodeId) || '—'),
          '状态: ' + ((lastStatus && lastStatus.state) || '—'),
          '错误: ' + (lastErrText || '无'),
          '浏览器: ' + navigator.userAgent
        ].join('\n');
        var done = function () {
          copyBtn.textContent = '已复制 ✓';
          setTimeout(function () { copyBtn.textContent = '复制诊断信息'; }, 2000);
        };
        if (navigator.clipboard && navigator.clipboard.writeText) {
          navigator.clipboard.writeText(text).then(done, function () { copyFallback(text); done(); });
        } else {
          copyFallback(text);
          done();
        }
      });

      function poll() {
        if (stopped) return;
        fetch('/cloud-api/v1/me/status', { cache: 'no-store', credentials: 'same-origin' })
          .then(function (r) {
            if (r.status === 401) {
              stopped = true;
              window.location.replace('/auth/login?next=' + encodeURIComponent(target));
              return null;
            }
            return r.ok ? r.json() : null;
          })
          .then(function (data) {
            if (stopped) return;
            if (!data) { schedulePoll(1000); return; }
            lastStatus = data;
            if (data.state) {
              statusEl.textContent = '状态：' + data.state + (data.driver ? ' · ' + data.driver : '');
              if (data.state === 'running') {
                stopped = true;
                clearInterval(timer);
                step2.className = 'wake-step is-done';
                step3.className = 'wake-step is-done';
                window.location.replace(target);
                return;
              }
              if (data.state === 'stopped' && data.lastError) {
                showError(data.lastError);
                return;
              }
            }
            schedulePoll(750);
          })
          .catch(function () { schedulePoll(1200); });
      }
      poll();
    })();
  </script>
</body>
</html>
`
