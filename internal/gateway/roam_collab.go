package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// RoamTargetCookieName identifies the active Pi Roam tenant instance on a single-domain gateway,
	// allowing external anonymous guests and logged-in collaborators to join another tenant's Pi Roam
	// without logging out of harness-cloud or using subdomains.
	RoamTargetCookieName = "dsh_cloud_roam_target"

	guestWakeWindow = 5 * time.Minute
	guestWakeLimit  = 5
)

type guestWakeLimiter struct {
	mu     sync.Mutex
	window time.Duration
	limit  int
	hits   map[string][]time.Time
}

func newGuestWakeLimiter(window time.Duration, limit int) *guestWakeLimiter {
	return &guestWakeLimiter{
		window: window,
		limit:  limit,
		hits:   make(map[string][]time.Time),
	}
}

func (l *guestWakeLimiter) Allow(ip string) bool {
	if l == nil || l.limit <= 0 {
		return true
	}
	key := strings.TrimSpace(ip)
	if key == "" {
		key = "unknown"
	}
	now := time.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.hits) > 1024 {
		for k, times := range l.hits {
			kept := times[:0]
			for _, ts := range times {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			if len(kept) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = kept
			}
		}
	}

	existing := l.hits[key]
	kept := existing[:0]
	for _, ts := range existing {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= l.limit {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}

func (p *Proxy) setRoamTargetCookie(w http.ResponseWriter, tenantID string) {
	http.SetCookie(w, &http.Cookie{
		Name:     RoamTargetCookieName,
		Value:    tenantID,
		Path:     "/",
		MaxAge:   30 * 24 * 3600,
		HttpOnly: true,
		Secure:   p.isPublicHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
}

func (p *Proxy) clearRoamTargetCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     RoamTargetCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   p.isPublicHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
}

func (p *Proxy) readRoamTargetCookie(r *http.Request) string {
	c, err := r.Cookie(RoamTargetCookieName)
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(c.Value)
	if v == "" {
		return ""
	}
	if err := auth.ValidateTenantID(v); err != nil {
		return ""
	}
	return v
}

func isRoamInvitePath(cleanPath string) bool {
	return cleanPath == "/_pi-roam/invite" ||
		strings.HasPrefix(cleanPath, "/_pi-roam/invite/") ||
		cleanPath == "/_p4/invite" ||
		strings.HasPrefix(cleanPath, "/_p4/invite/")
}

func isForbiddenRoamCollabPath(cleanPath string) bool {
	if cleanPath == "/w" || cleanPath == "/w/dsh" || cleanPath == "/w/pi-web" || cleanPath == "/w/pi-roam" {
		return true
	}
	for _, prefix := range []string{
		"/_dsh_cloud",
		"/_pi-roam/sign-in/owner",
		"/_p4/sign-in/owner",
		"/api",
		"/_next",
		"/sw.js",
		"/auth",
		"/admin",
		"/account",
		"/cloud-api",
		"/cloud-assets",
		"/u",
		"/r",
	} {
		if cleanPath == prefix || strings.HasPrefix(cleanPath, prefix+"/") {
			return true
		}
	}
	return false
}

// ServeRoamGuestStatus serves GET /r/{tenant}/_status for the guest waking page, exposing only
// the coarse lifecycle state without leaking internal driver, node, quota, or error details.
func (p *Proxy) ServeRoamGuestStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tenant := strings.TrimSpace(r.PathValue("tenant"))
	if err := auth.ValidateTenantID(tenant); err != nil {
		http.NotFound(w, r)
		return
	}
	allowed, err := p.manager.PiRoamSharingAllowed(r.Context(), tenant)
	if err != nil || !allowed {
		http.NotFound(w, r)
		return
	}
	if !p.manager.HasInitializedPiRoam(r.Context(), tenant) {
		http.NotFound(w, r)
		return
	}
	state := p.manager.GuestInstanceState(tenant)
	body, _ := json.Marshal(map[string]string{"state": string(state)})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// ServeRoamCollaborateEntry handles GET/HEAD/POST /r/{tenant} and /r/{tenant}/{rest...}, binding a
// single-domain browser session to tenant's Pi Roam container via dsh_cloud_roam_target.
// Switching dsh_cloud_roam_target to another tenant requires an explicit same-origin POST confirmation
// (preventing drive-by cross-tenant context switching via GET links); repeat visits to the already-active
// target tenant proceed immediately without friction.
func (p *Proxy) ServeRoamCollaborateEntry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Method == http.MethodPost && p.auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	if !p.manager.PiAvailable() {
		http.Error(w, "pi agent is unavailable on this node", http.StatusServiceUnavailable)
		return
	}

	tenant, rawRest, ok := parseRoamEntryPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if strings.ContainsAny(rawRest, "\\\r\n\x00") || strings.ContainsAny(r.URL.RawQuery, "\r\n\x00") {
		http.NotFound(w, r)
		return
	}
	cleanRest := path.Clean("/" + rawRest)
	if isForbiddenRoamCollabPath(cleanRest) {
		http.NotFound(w, r)
		return
	}
	destPath := cleanRest
	if destPath != "/" && strings.HasSuffix(rawRest, "/") {
		destPath += "/"
	}
	if !isSafeRelativeRedirect(destPath) {
		http.NotFound(w, r)
		return
	}
	destURL := destPath
	if r.URL.RawQuery != "" {
		destURL += "?" + r.URL.RawQuery
	}
	entryReturnURL := "/r/" + tenant + destURL

	principal, authErr := p.auth.AuthenticateRequestAndRenewAllowingForeignBearer(w, r)
	isAuthed := authErr == nil

	// Authenticated owner clicking a non-invite share link to their own Pi Roam stays in owner mode.
	if isAuthed && principal.TenantID == tenant && !isRoamInvitePath(cleanRest) {
		if principal.MustChangePassword {
			http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
			return
		}
		prevTarget := p.readRoamTargetCookie(r)
		p.clearRoamTargetCookie(w)
		p.setWorkspaceCookie(w, store.WorkspacePiRoam)
		if destPath == "/" && r.URL.RawQuery == "" {
			if prevTarget != "" && prevTarget != principal.TenantID {
				// Restore owner cookie cleared above and let /w/pi-roam run owner SSO after stashing prevTarget token.
				p.setRoamTargetCookie(w, prevTarget)
			}
			http.Redirect(w, r, "/w/pi-roam", http.StatusFound)
			return
		}
		if _, running := p.manager.GetRunningForAgent(tenant, store.AgentPi); !running {
			if r.Method == http.MethodHead {
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			p.manager.StartWakeAsyncForAgent(tenant, store.AgentPi)
			serveWakingPageForWorkspace(w, tenant, store.WorkspacePiRoam, entryReturnURL)
			return
		}
		if prevTarget != "" && prevTarget != principal.TenantID {
			serveRoamTargetHandoff(w, tenant, destURL, false)
			return
		}
		http.Redirect(w, r, destURL, http.StatusFound)
		return
	}

	allowed, err := p.manager.PiRoamSharingAllowed(r.Context(), tenant)
	if err != nil {
		http.Error(w, "failed to verify pi roam collaboration access", http.StatusInternalServerError)
		return
	}
	if !allowed {
		p.clearRoamTargetCookie(w)
		http.Error(w, "pi roam collaboration is disabled for this workspace", http.StatusForbidden)
		return
	}

	// Single-domain safety: require an explicit same-origin POST confirmation before switching
	// dsh_cloud_roam_target to another tenant. Already-confirmed sessions targeting this tenant
	// pass through immediately.
	currentTarget := p.readRoamTargetCookie(r)
	if r.Method == http.MethodGet && currentTarget != tenant {
		if _, running := p.manager.GetRunningForAgent(tenant, store.AgentPi); !running {
			if !p.manager.HasInitializedPiRoam(r.Context(), tenant) {
				http.NotFound(w, r)
				return
			}
		}
		serveRoamCollabConfirmPage(w, tenant, entryReturnURL, isAuthed)
		return
	}

	_, running := p.manager.GetRunningForAgent(tenant, store.AgentPi)
	if !running {
		if r.Method == http.MethodHead {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !p.manager.HasInitializedPiRoam(r.Context(), tenant) {
			http.NotFound(w, r)
			return
		}
		if !p.allowCrossTenantWake(r, isAuthed, principal.TenantID, tenant) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many wake requests; please retry shortly", http.StatusTooManyRequests)
			return
		}
		p.setRoamTargetCookie(w, tenant)
		p.setWorkspaceCookie(w, store.WorkspacePiRoam)
		p.manager.StartWakeAsyncForAgent(tenant, store.AgentPi)
		serveGuestWakingPage(w, tenant, entryReturnURL)
		return
	}

	p.setRoamTargetCookie(w, tenant)
	p.setWorkspaceCookie(w, store.WorkspacePiRoam)
	if r.Method == http.MethodHead {
		w.Header().Set("Location", destURL)
		w.WriteHeader(http.StatusFound)
		return
	}
	serveRoamTargetHandoff(w, tenant, destURL, false)
}

func (p *Proxy) allowCrossTenantWake(r *http.Request, isAuthed bool, callerTenant, targetTenant string) bool {
	if isAuthed && callerTenant == targetTenant {
		return true
	}
	ipKey := "ip:" + p.auth.ClientIP(r)
	if !p.guestWakeLimiter.Allow(ipKey) {
		return false
	}
	if isAuthed && callerTenant != "" {
		if !p.guestWakeLimiter.Allow("user:" + callerTenant) {
			return false
		}
	}
	return true
}

func isSafeRelativeRedirect(p string) bool {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return false
	}
	if strings.ContainsAny(p, "\r\n\x00") {
		return false
	}
	pathOnly, _, _ := strings.Cut(p, "?")
	return !strings.Contains(pathOnly, "\\")
}

func serveRoamCollabConfirmPage(w http.ResponseWriter, targetTenant, postActionURL string, isAuthed bool) {
	if !isSafeRelativeRedirect(postActionURL) {
		postActionURL = "/r/" + targetTenant + "/"
	}
	targetJSON, _ := json.Marshal(targetTenant)
	authHint := "确认后当前浏览器将临时接入对方的 Pi Roam 协作实例。"
	if isAuthed {
		authHint = "你当前已登录 Harness Cloud。单域名部署下接入对方协作实例将与当前站点同源运行，仅在信任对方工作区时确认继续。"
	}
	page := `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <meta name="color-scheme" content="light dark" />
  <title>确认加入 Pi Roam 协作</title>
  <link rel="stylesheet" href="/auth/assets/auth.css" />
</head>
<body class="auth-body">
  <main class="auth-shell">
    <section class="auth-card" aria-labelledby="collab-confirm-heading">
      <div class="auth-brand">
        <div>
          <h1 id="collab-confirm-heading">加入协作工作区</h1>
          <p class="muted-text">即将切换到租户 <strong>` + html.EscapeString(targetTenant) + `</strong> 的 Pi Roam 协作会话。</p>
        </div>
      </div>
      <div class="alert alert-warn" role="note">` + html.EscapeString(authHint) + `</div>
      <form id="collab-confirm-form" method="POST" action="` + html.EscapeString(postActionURL) + `" style="display:flex;gap:0.75rem;">
        <a href="/account" class="btn btn-secondary" style="flex:1;">取消</a>
        <button type="submit" class="btn btn-primary" style="flex:1;">确认进入协作</button>
      </form>
    </section>
  </main>
  <script>
    (function () {
      var form = document.getElementById('collab-confirm-form');
      if (!form) return;
      var targetTenant = ` + string(targetJSON) + `;
      var syncActionHash = function () {
        var h = window.location.hash || '';
        if (!h || h.charAt(0) !== '#') return '';
        var act = form.getAttribute('action') || '';
        if (act && act.indexOf('#') === -1) {
          form.setAttribute('action', act + h);
        }
        return h;
      };
      syncActionHash();
      form.addEventListener('submit', function () {
        var h = syncActionHash();
        try {
          if (h) {
            sessionStorage.setItem('dsh_cloud_roam_pending_hash', JSON.stringify({ tenant: targetTenant, hash: h }));
          } else {
            sessionStorage.removeItem('dsh_cloud_roam_pending_hash');
          }
        } catch (_) {}
      });
    })();
  </script>
</body>
</html>`
	auth.SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, page)
}

func parseRoamEntryPath(rawPath string) (tenantID, rest string, ok bool) {
	if !strings.HasPrefix(rawPath, "/r/") {
		return "", "", false
	}
	after := strings.TrimPrefix(rawPath, "/r/")
	slash := strings.IndexByte(after, '/')
	if slash < 0 {
		tenantID = after
		rest = "/"
	} else {
		tenantID = after[:slash]
		rest = after[slash:]
	}
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return "", "", false
	}
	return tenantID, rest, true
}

// servePiGuestRequest proxies a Pi Roam HTTP or WebSocket request on behalf of an external
// anonymous guest or a logged-in collaborator targeting another tenant's Pi container.
// It strictly allows only WorkspacePiRoam traffic and never triggers Owner SSO.
func (p *Proxy) servePiGuestRequest(
	w http.ResponseWriter,
	r *http.Request,
	targetTenant string,
	principal auth.Principal,
	isAuthed bool,
	cleanPath string,
	forwardPath string,
) {
	if isForbiddenRoamCollabPath(cleanPath) {
		http.Error(w, "forbidden in collaboration mode", http.StatusForbidden)
		return
	}
	wsUpgrade := isWebSocketUpgrade(r)
	passivePoll := !wsUpgrade && isPiPassivePoll(r, cleanPath)

	if wsUpgrade {
		if r.Method != http.MethodGet {
			http.Error(w, "websocket upgrade requires GET", http.StatusMethodNotAllowed)
			return
		}
		if p.auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-origin websocket rejected", http.StatusForbidden)
			return
		}
	} else if isUnsafeBrowserCrossOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}

	inst, running := p.manager.GetRunningForAgent(targetTenant, store.AgentPi)
	if !running {
		if wsUpgrade || passivePoll || r.Method == http.MethodHead {
			w.Header().Set("Retry-After", "5")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "pi roam instance stopped; reload to wake", http.StatusServiceUnavailable)
			return
		}
		if !p.manager.HasInitializedPiRoam(r.Context(), targetTenant) {
			p.clearRoamTargetCookie(w)
			http.NotFound(w, r)
			return
		}
		if !p.allowCrossTenantWake(r, isAuthed, principal.TenantID, targetTenant) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many wake requests; please retry shortly", http.StatusTooManyRequests)
			return
		}
		if r.Method == http.MethodGet && wantsHTML(r) && (cleanPath == "/" || cleanPath == "/index.html" || strings.HasPrefix(cleanPath, "/_pi-roam/") || strings.HasPrefix(cleanPath, "/_p4/") || strings.HasPrefix(cleanPath, "/w/")) {
			p.manager.StartWakeAsyncForAgent(targetTenant, store.AgentPi)
			serveGuestWakingPage(w, targetTenant, r.URL.RequestURI())
			return
		}
		holdCtx, cancel := context.WithTimeout(r.Context(), p.wakeHoldTimeout())
		defer cancel()
		var bootErr error
		inst, bootErr = p.manager.EnsureRunningForAgent(holdCtx, targetTenant, store.AgentPi)
		if bootErr != nil {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "pi roam instance waking; retry shortly", http.StatusServiceUnavailable)
			return
		}
	}

	// Never forward a valid platform Bearer JWT to another tenant's container.
	preserveAuth := !isAuthed || principal.AuthViaCookie
	if wsUpgrade {
		p.proxyWebSocket(w, r, targetTenant, store.AgentPi, store.WorkspacePiRoam, forwardPath, inst, preserveAuth)
		return
	}
	shellTenant := ""
	collabTarget := ""
	if isAuthed {
		shellTenant = principal.TenantID
		collabTarget = targetTenant
	}
	p.proxyHTTPWithShell(w, r, targetTenant, store.AgentPi, store.WorkspacePiRoam, forwardPath, inst, !passivePoll, preserveAuth, shellTenant, collabTarget)
}

// serveRoamTargetHandoff emits a lightweight, no-store HTML page that stashes the previous
// target tenant's Pi Roam token (localStorage["pi.sign-in"]) under a per-tenant key, clears
// tab-scoped sessionStorage["pi-roam.page-sign-in"], restores nextTarget's stashed token (unless
// skipRestore is true for fresh Owner SSO), and immediately navigates to destURL + location.hash.
func serveRoamTargetHandoff(w http.ResponseWriter, nextTarget, destURL string, skipRestore bool) {
	nextJSON, _ := json.Marshal(nextTarget)
	destJSON, _ := json.Marshal(destURL)
	skipStr := "false"
	if skipRestore {
		skipStr = "true"
	}
	page := fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>正在切换 Pi Roam…</title>
</head>
<body>
  <script>
    (function () {
      var TOKEN_KEY = 'pi.sign-in';
      var PAGE_KEY = 'pi-roam.page-sign-in';
      var ACTIVE_KEY = 'dsh_cloud_roam_active_target';
      var STASH_PREFIX = 'dsh_cloud_roam_token:';
      var nextTarget = %s;
      var dest = %s;
      var skipRestore = %s;
      try {
        var prevTarget = (localStorage.getItem(ACTIVE_KEY) || '').trim();
        var curToken = localStorage.getItem(TOKEN_KEY);
        if (prevTarget && prevTarget !== nextTarget) {
          if (curToken) localStorage.setItem(STASH_PREFIX + prevTarget, curToken);
          else localStorage.removeItem(STASH_PREFIX + prevTarget);
        }
        try { sessionStorage.removeItem(PAGE_KEY); } catch (_) {}
        if (!skipRestore) {
          if (prevTarget !== nextTarget) {
            var restored = localStorage.getItem(STASH_PREFIX + nextTarget);
            if (restored) localStorage.setItem(TOKEN_KEY, restored);
            else localStorage.removeItem(TOKEN_KEY);
          }
        } else {
          localStorage.removeItem(TOKEN_KEY);
        }
        localStorage.setItem(ACTIVE_KEY, nextTarget);
      } catch (_) {}
      var hash = window.location.hash || '';
      try {
        var rawPending = sessionStorage.getItem('dsh_cloud_roam_pending_hash') || '';
        sessionStorage.removeItem('dsh_cloud_roam_pending_hash');
        if (!hash && rawPending) {
          var parsedPending = JSON.parse(rawPending);
          if (parsedPending && parsedPending.tenant === nextTarget && typeof parsedPending.hash === 'string' && parsedPending.hash.charAt(0) === '#') {
            hash = parsedPending.hash;
          }
        }
      } catch (_) {}
      if (dest.indexOf('#') === -1 && hash) {
        dest = dest + hash;
      }
      window.location.replace(dest);
    })();
  </script>
  <noscript><p>正在跳转到 <a href="%s">Pi Roam</a>…</p></noscript>
</body>
</html>
`, string(nextJSON), string(destJSON), skipStr, html.EscapeString(destURL))

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, page)
}
