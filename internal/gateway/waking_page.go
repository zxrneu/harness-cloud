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
	_, _ = fmt.Fprintf(w, wakingPageTemplate, safeTenant, safeTenant)
}

const wakingPageTemplate = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>Starting DeepSeek Harness…</title>
  <style>
    body { font-family: system-ui, -apple-system, sans-serif; display: grid; place-items: center; min-height: 100vh; margin: 0; background: #0f172a; color: #e2e8f0; }
    .card { background: #1e293b; padding: 2rem 2.25rem; border-radius: 14px; width: min(440px, 90vw); text-align: center; box-shadow: 0 20px 40px rgba(0,0,0,.35); }
    .spinner { width: 32px; height: 32px; border: 3px solid #334155; border-top-color: #38bdf8; border-radius: 50%%; margin: 0 auto 1.25rem; animation: spin .9s linear infinite; }
    @keyframes spin { to { transform: rotate(360deg); } }
    h1 { margin: 0 0 .5rem; font-size: 1.15rem; font-weight: 600; }
    p { margin: 0; color: #94a3b8; font-size: .9rem; line-height: 1.5; }
    .status { margin-top: 1rem; font-size: .8rem; color: #38bdf8; font-family: ui-monospace, monospace; }
    .error { margin-top: 1rem; padding: .75rem; border-radius: 8px; background: rgba(239,68,68,.12); color: #fca5a5; font-size: .82rem; word-break: break-word; display: none; }
    button { margin-top: 1rem; padding: .55rem 1.25rem; border: 0; border-radius: 8px; background: #3b82f6; color: #fff; font-weight: 600; cursor: pointer; display: none; }
  </style>
</head>
<body>
  <div class="card">
    <div class="spinner" id="spinner" aria-hidden="true"></div>
    <h1 id="title">Waking your DeepSeek Harness workspace</h1>
    <p>Mounting isolated <code>/home/dsh</code> for <strong>%s</strong> and starting standard DSH…</p>
    <div class="status" id="status">state: starting</div>
    <div class="error" id="error"></div>
    <button id="retry" type="button">Retry</button>
  </div>
  <script>
    (function () {
      var statusEl = document.getElementById('status');
      var errorEl = document.getElementById('error');
      var spinnerEl = document.getElementById('spinner');
      var retryBtn = document.getElementById('retry');
      var target = '/u/%s/';

      function showError(msg) {
        spinnerEl.style.display = 'none';
        errorEl.textContent = msg;
        errorEl.style.display = 'block';
        retryBtn.style.display = 'inline-block';
      }

      retryBtn.addEventListener('click', function () {
        errorEl.style.display = 'none';
        retryBtn.style.display = 'none';
        spinnerEl.style.display = 'block';
        statusEl.textContent = 'state: starting';
        fetch('/cloud-api/v1/me/start', { method: 'POST' }).finally(poll);
      });

      function poll() {
        fetch('/cloud-api/v1/me/status', { cache: 'no-store' })
          .then(function (r) { return r.ok ? r.json() : null; })
          .then(function (data) {
            if (data && data.state) {
              statusEl.textContent = 'state: ' + data.state;
              if (data.state === 'running') {
                window.location.replace(target);
                return;
              }
              if (data.state === 'stopped' && data.lastError) {
                showError(data.lastError);
                return;
              }
            }
            setTimeout(poll, 750);
          })
          .catch(function () { setTimeout(poll, 1200); });
      }
      poll();
    })();
  </script>
</body>
</html>
`
