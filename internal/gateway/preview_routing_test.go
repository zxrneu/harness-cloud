package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type previewTestDriver struct {
	endpoint string
	wsAddr   string
	started  int
}

func (d *previewTestDriver) Name() string { return "local" }
func (d *previewTestDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	return "/tmp/" + tenantID, nil
}
func (d *previewTestDriver) Start(_ context.Context, _ runtime.StartSpec) (*runtime.InstanceHandle, error) {
	d.started++
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	return &runtime.InstanceHandle{
		RuntimeID: "rt-preview-1",
		Endpoint:  d.endpoint,
		Transport: http.DefaultTransport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", d.wsAddr)
		},
	}, nil
}
func (d *previewTestDriver) Stop(_ context.Context, _, _ string, _ time.Duration) error { return nil }
func (d *previewTestDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func setupPreviewGatewayEnv(t *testing.T, guestHandler http.HandlerFunc) (*Proxy, *orchestrator.Manager, *auth.Authenticator, *store.Store, *previewTestDriver) {
	t.Helper()
	guestSrv := httptest.NewServer(guestHandler)
	t.Cleanup(guestSrv.Close)

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Driver = "local"
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.PreviewBaseDomain = "preview.example.com"
	cfg.PreviewSharingEnabled = true
	cfg.PreviewPathFallbackEnabled = false
	cfg.AuthSigningSecret = "0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	lp, err := llmproxy.New("https://api.deepseek.com", "", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}

	u, _ := url.Parse(guestSrv.URL)
	drv := &previewTestDriver{endpoint: guestSrv.URL, wsAddr: u.Host}
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	a := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
		SecureCookie:  true,
	})
	p := NewProxy(a, mgr, true, 5*time.Second)
	return p, mgr, a, st, drv
}

func TestPreviewSubdomain_OwnerSSOTicketShareAndSleepPolicy(t *testing.T) {
	var lastCookieSeen, lastPathSeen string
	guestHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == orchestrator.GuestStatusPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false}`))
			return
		}
		if r.URL.Path == orchestrator.GuestPortWSPath {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", 500)
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Port: " +
				r.Header.Get(orchestrator.PreviewPortHeader) + "\r\nX-Path: " +
				r.Header.Get(orchestrator.PreviewPathHeader) + "\r\n\r\n"))
			return
		}
		if strings.HasPrefix(r.URL.Path, orchestrator.GuestPortProxyPrefix) {
			lastCookieSeen = r.Header.Get("Cookie")
			lastPathSeen = r.URL.RequestURI()
			if strings.HasSuffix(r.URL.Path, "/refused") {
				w.Header().Set(orchestrator.PreviewErrorHeader, "upstream_refused")
				http.Error(w, "refused", http.StatusBadGateway)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/redir") {
				w.Header().Set("Location", "/after-login")
				w.Header().Add("Set-Cookie", "app_sess=1; Path=/")
				w.WriteHeader(http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("app-ok:" + r.URL.RequestURI()))
			return
		}
		http.NotFound(w, r)
	})

	proxy, mgr, authenticator, st, drv := setupPreviewGatewayEnv(t, guestHandler)
	ctx := context.Background()

	// Create user with underscore in username to test DNS-safe preview_slug.
	tenantID := "alice_dev"
	passHash, _ := auth.HashPassword("StrongPass123!")
	_, err := st.CreateUserWithTenant(ctx, store.UserRecord{
		Username:     tenantID,
		PasswordHash: passHash,
		Status:       store.UserActive,
	}, store.TenantRecord{
		TenantID: tenantID,
		NodeID:   "node-1",
		Driver:   "local",
	}, false)
	if err != nil {
		t.Fatalf("CreateUserWithTenant: %v", err)
	}
	rawSess, sessRec, err := authenticator.CreateUserSession(ctx, tenantID, "test-agent", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}

	// Ensure running.
	if _, err := mgr.EnsureRunningForAgent(ctx, tenantID, store.AgentDSH); err != nil {
		t.Fatalf("EnsureRunningForAgent: %v", err)
	}

	// 1. Owner clicks /preview/open -> gets redirected to single-label subdomain with one-time ticket.
	openReq := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/preview/open?agent=dsh&port=5173&next=/dashboard", nil)
	openReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: rawSess})
	openRec := httptest.NewRecorder()
	proxy.ServePreviewOpen(openRec, openReq)
	if openRec.Code != http.StatusFound {
		t.Fatalf("/preview/open status = %d, want 302 (body=%s)", openRec.Code, openRec.Body.String())
	}
	locURL, err := url.Parse(openRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect Location: %v", err)
	}
	match, ok := proxy.MatchPreviewSubdomain(locURL.Host)
	if !ok || match.Port != 5173 || match.AgentType != store.AgentDSH {
		t.Fatalf("MatchPreviewSubdomain(%q) = (%+v, %v)", locURL.Host, match, ok)
	}
	if strings.Contains(locURL.Host, "_") {
		t.Fatalf("preview host %q must not contain underscore", locURL.Host)
	}

	// 2. Exchange one-time ticket on preview subdomain -> receives host-only dsh_preview_session cookie.
	cbReq := httptest.NewRequest(http.MethodGet, locURL.String(), nil)
	cbReq.Host = locURL.Host
	cbRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(cbRec, cbReq, match)
	if cbRec.Code != http.StatusFound || cbRec.Header().Get("Location") != "/dashboard" {
		t.Fatalf("callback = (%d, %q), want (302, /dashboard)", cbRec.Code, cbRec.Header().Get("Location"))
	}
	var ownerCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == PreviewOwnerCookieName {
			ownerCookie = c
		}
	}
	if ownerCookie == nil || !ownerCookie.HttpOnly || ownerCookie.Domain != "" {
		t.Fatalf("expected host-only HttpOnly %s cookie, got %+v", PreviewOwnerCookieName, ownerCookie)
	}

	// Replaying the exact same ticket must fail (401).
	replayRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(replayRec, cbReq, match)
	if replayRec.Code != http.StatusUnauthorized {
		t.Fatalf("ticket replay status = %d, want 401", replayRec.Code)
	}

	// 3. Authenticated preview request succeeds and strips preview cookie from upstream.
	appReq := httptest.NewRequest(http.MethodGet, "https://"+locURL.Host+"/hello?a=1", nil)
	appReq.Host = locURL.Host
	appReq.AddCookie(ownerCookie)
	appReq.AddCookie(&http.Cookie{Name: "user_app_cookie", Value: "keepme"})
	appRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(appRec, appReq, match)
	if appRec.Code != http.StatusOK || !strings.Contains(appRec.Body.String(), "app-ok:/_dsh_cloud/port/5173/hello?a=1") {
		t.Fatalf("preview app response = (%d, %q)", appRec.Code, appRec.Body.String())
	}
	if strings.Contains(lastCookieSeen, PreviewOwnerCookieName) || !strings.Contains(lastCookieSeen, "user_app_cookie=keepme") {
		t.Fatalf("upstream Cookie = %q, want preview cookie stripped and app cookie kept", lastCookieSeen)
	}
	if lastPathSeen != "/_dsh_cloud/port/5173/hello?a=1" {
		t.Fatalf("lastPathSeen = %q", lastPathSeen)
	}

	// 4. Upstream connection refused renders friendly HTML when browser requests HTML.
	refReq := httptest.NewRequest(http.MethodGet, "https://"+locURL.Host+"/refused", nil)
	refReq.Host = locURL.Host
	refReq.Header.Set("Accept", "text/html")
	refReq.AddCookie(ownerCookie)
	refRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(refRec, refReq, match)
	if refRec.Code != http.StatusBadGateway || !strings.Contains(refRec.Body.String(), "端口 5173 暂无服务监听") {
		t.Fatalf("refused response = (%d, %q)", refRec.Code, refRec.Body.String())
	}

	// 5. WebSocket upgrade tunnels through /_dsh_cloud/port-ws.
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.ServePreviewSubdomain(w, r, match)
	}))
	defer wsSrv.Close()
	wsU, _ := url.Parse(wsSrv.URL)
	conn, err := net.DialTimeout("tcp", wsU.Host, 3*time.Second)
	if err != nil {
		t.Fatalf("dial wsSrv: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte("GET /ws/hmr?v=1 HTTP/1.1\r\nHost: " + locURL.Host +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nCookie: " +
		ownerCookie.Name + "=" + ownerCookie.Value + "\r\n\r\n"))
	br := bufio.NewReader(conn)
	statusLine, _ := br.ReadString('\n')
	if !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("WS status line = %q, want 101", statusLine)
	}

	// 6. Revoking user's main session immediately invalidates preview owner cookie.
	_ = sessRec
	if _, err := st.DeleteUserSessions(ctx, tenantID, ""); err != nil {
		t.Fatalf("DeleteUserSessions: %v", err)
	}
	revokedReq := httptest.NewRequest(http.MethodGet, "https://"+locURL.Host+"/api/data", nil)
	revokedReq.Host = locURL.Host
	revokedReq.AddCookie(ownerCookie)
	revokedRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(revokedRec, revokedReq, match)
	if revokedRec.Code != http.StatusUnauthorized {
		t.Fatalf("after main session revoke status = %d, want 401", revokedRec.Code)
	}

	// 7. Temporary share link: guest enters via /_harness_preview_share?token=...
	shareRec, rawShareToken, err := mgr.CreatePreviewShare(ctx, tenantID, store.AgentDSH, 5173, time.Hour, "demo")
	if err != nil {
		t.Fatalf("CreatePreviewShare: %v", err)
	}
	shareEntryReq := httptest.NewRequest(http.MethodGet, "https://"+locURL.Host+previewShareCallbackPath+"?token="+url.QueryEscape(rawShareToken), nil)
	shareEntryReq.Host = locURL.Host
	shareEntryRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(shareEntryRec, shareEntryReq, match)
	if shareEntryRec.Code != http.StatusFound || shareEntryRec.Header().Get("Location") != "/" {
		t.Fatalf("share entry = (%d, %q), want (302, /)", shareEntryRec.Code, shareEntryRec.Header().Get("Location"))
	}
	var shareCookie *http.Cookie
	for _, c := range shareEntryRec.Result().Cookies() {
		if c.Name == PreviewShareCookieName {
			shareCookie = c
		}
	}
	if shareCookie == nil {
		t.Fatalf("missing %s cookie", PreviewShareCookieName)
	}

	guestReq := httptest.NewRequest(http.MethodGet, "https://"+locURL.Host+"/demo", nil)
	guestReq.Host = locURL.Host
	guestReq.AddCookie(shareCookie)
	guestRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(guestRec, guestReq, match)
	if guestRec.Code != http.StatusOK {
		t.Fatalf("guest access status = %d, want 200", guestRec.Code)
	}

	// 8. Stop instance: guest visit MUST NOT wake container (returns 503).
	if err := mgr.StopInstanceForAgent(ctx, tenantID, store.AgentDSH, true); err != nil {
		t.Fatalf("StopInstanceForAgent: %v", err)
	}
	startsBefore := drv.started
	sleepGuestReq := httptest.NewRequest(http.MethodGet, "https://"+locURL.Host+"/demo", nil)
	sleepGuestReq.Host = locURL.Host
	sleepGuestReq.Header.Set("Accept", "text/html")
	sleepGuestReq.AddCookie(shareCookie)
	sleepGuestRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(sleepGuestRec, sleepGuestReq, match)
	if sleepGuestRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("sleeping guest status = %d, want 503", sleepGuestRec.Code)
	}
	if drv.started != startsBefore {
		t.Fatalf("guest request unexpectedly woke stopped instance (starts=%d->%d)", startsBefore, drv.started)
	}

	// 9. Revoking share immediately invalidates guest cookie.
	if _, err := mgr.EnsureRunningForAgent(ctx, tenantID, store.AgentDSH); err != nil {
		t.Fatalf("re-start instance: %v", err)
	}
	if err := mgr.RevokePreviewShare(ctx, tenantID, shareRec.ShareID); err != nil {
		t.Fatalf("RevokePreviewShare: %v", err)
	}
	afterRevokeRec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(afterRevokeRec, guestReq, match)
	if afterRevokeRec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked share guest status = %d, want 401", afterRevokeRec.Code)
	}

	// 10. Path-prefix fallback: 403 when disabled; rewrites Location & Set-Cookie Path when enabled.
	rawSess2, _, err := authenticator.CreateUserSession(ctx, tenantID, "test-agent", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession2: %v", err)
	}
	fbDisabledReq := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/"+tenantID+"/p/5173/redir", nil)
	fbDisabledReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: rawSess2})
	fbDisabledRec := httptest.NewRecorder()
	proxy.ServeTenant(fbDisabledRec, fbDisabledReq)
	if fbDisabledRec.Code != http.StatusForbidden {
		t.Fatalf("path fallback disabled status = %d, want 403", fbDisabledRec.Code)
	}

	cfgNext := mgr.ConfigSnapshot()
	cfgNext.PreviewPathFallbackEnabled = true
	mgr.UpdateConfig(cfgNext)

	fbEnabledRec := httptest.NewRecorder()
	proxy.ServeTenant(fbEnabledRec, fbDisabledReq)
	if fbEnabledRec.Code != http.StatusFound {
		t.Fatalf("path fallback enabled status = %d, want 302", fbEnabledRec.Code)
	}
	if got := fbEnabledRec.Header().Get("Location"); got != "/u/"+tenantID+"/p/5173/after-login" {
		t.Fatalf("rewritten Location = %q, want /u/%s/p/5173/after-login", got, tenantID)
	}
	if sc := fbEnabledRec.Header().Get("Set-Cookie"); !strings.Contains(sc, "Path=/u/"+tenantID+"/p/5173/") {
		t.Fatalf("rewritten Set-Cookie = %q, want Path=/u/%s/p/5173/", sc, tenantID)
	}
}

func TestPreviewRoutingSecurityAndEncodingRegressions(t *testing.T) {
	t.Parallel()

	// 1. Default port normalization (:443 / :80)
	if got := normalizePreviewHost("p5173-dsh-alice.preview.example.com:443", true); got != "p5173-dsh-alice.preview.example.com" {
		t.Fatalf("normalizePreviewHost(:443) = %q", got)
	}
	if got := normalizePreviewHost("p5173-dsh-alice.preview.example.com:80", false); got != "p5173-dsh-alice.preview.example.com" {
		t.Fatalf("normalizePreviewHost(:80) = %q", got)
	}
	if got := normalizePreviewHost("p5173-dsh-alice.localhost:8090", false); got != "p5173-dsh-alice.localhost:8090" {
		t.Fatalf("normalizePreviewHost(:8090) = %q", got)
	}

	// 2. Subdomain Set-Cookie sanitization drops platform cookies and strips Domain= tossing attribute.
	subHeaders := http.Header{}
	subHeaders.Add("Set-Cookie", "dsh_preview_session=forged; Domain=.preview.example.com; Path=/")
	subHeaders.Add("Set-Cookie", "dsh_preview_share=forged; Path=/")
	subHeaders.Add("Set-Cookie", "app_tok=abc; Domain=.preview.example.com; Path=/app")
	rewriteSetCookies(subHeaders, "", true)
	gotCookies := subHeaders.Values("Set-Cookie")
	if len(gotCookies) != 1 {
		t.Fatalf("subdomain Set-Cookie count = %d (%v), want 1", len(gotCookies), gotCookies)
	}
	if strings.Contains(strings.ToLower(gotCookies[0]), "domain=") {
		t.Fatalf("subdomain Set-Cookie retained Domain attribute: %q", gotCookies[0])
	}
	if !strings.Contains(gotCookies[0], "Path=/app") || !strings.Contains(gotCookies[0], "Secure") {
		t.Fatalf("subdomain Set-Cookie unexpected: %q", gotCookies[0])
	}

	// 3. Path-fallback Location rewriting handles same-origin absolute redirects rewritten from loopback.
	fbHeaders := http.Header{}
	fbHeaders.Set("Location", "https://cloud.example.com/dashboard?ok=1")
	rewritePreviewFallbackHeaders(fbHeaders, "/u/alice/p/5173", "cloud.example.com", true)
	if got := fbHeaders.Get("Location"); got != "https://cloud.example.com/u/alice/p/5173/dashboard?ok=1" {
		t.Fatalf("rewritten same-host absolute Location = %q", got)
	}

	// 4. Percent-encoded path is forwarded without double-encoding, and subdomain Set-Cookie is sanitized.
	var receivedRawURI string
	guestHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == orchestrator.GuestStatusPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false}`))
			return
		}
		receivedRawURI = r.RequestURI
		w.Header().Add("Set-Cookie", "dsh_preview_session=evil; Domain=.preview.example.com; Path=/")
		w.Header().Add("Set-Cookie", "my_cookie=1; Domain=.preview.example.com; Path=/")
		w.WriteHeader(http.StatusOK)
	})
	proxy, mgr, authenticator, _, _ := setupPreviewGatewayEnv(t, guestHandler)

	ctx := context.Background()
	tenantRec, err := mgr.EnsureTenantRecordForAgent(ctx, "alice", store.AgentDSH)
	if err != nil {
		t.Fatalf("EnsureTenantRecordForAgent: %v", err)
	}
	if _, err := mgr.EnsureRunningForAgent(ctx, "alice", store.AgentDSH); err != nil {
		t.Fatalf("EnsureRunningForAgent: %v", err)
	}
	match, ok := proxy.MatchPreviewSubdomain("p5173-dsh-" + tenantRec.PreviewSlug + ".preview.example.com:443")
	if !ok {
		t.Fatalf("MatchPreviewSubdomain failed for :443 host")
	}
	exp := time.Now().UTC().Add(time.Hour)
	payloadBytes, _ := json.Marshal(previewOwnerCookiePayload{
		TenantID: "alice", AgentType: store.AgentDSH, Port: 5173,
		Host: "p5173-dsh-" + tenantRec.PreviewSlug + ".preview.example.com", Exp: exp.Unix(),
	})
	ownerCookie := &http.Cookie{Name: PreviewOwnerCookieName, Value: authenticator.SignScopedPayload(previewOwnerPurpose, payloadBytes)}

	req := httptest.NewRequest(http.MethodGet, "https://p5173-dsh-"+tenantRec.PreviewSlug+".preview.example.com:443/api/hello%20world/%E4%B8%AD%E6%96%87?q=1", nil)
	req.AddCookie(ownerCookie)
	rec := httptest.NewRecorder()
	proxy.ServePreviewSubdomain(rec, req, match)
	if rec.Code != http.StatusOK {
		t.Fatalf("encoded request status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	wantURI := "/_dsh_cloud/port/5173/api/hello%20world/%E4%B8%AD%E6%96%87?q=1"
	if receivedRawURI != wantURI {
		t.Fatalf("guest received RequestURI = %q, want %q (double-encoding bug)", receivedRawURI, wantURI)
	}
	for _, sc := range rec.Header().Values("Set-Cookie") {
		if strings.Contains(sc, "dsh_preview_session") || strings.Contains(strings.ToLower(sc), "domain=") {
			t.Fatalf("subdomain proxy leaked unsafe Set-Cookie: %q", sc)
		}
	}

	// 5. Out-of-the-box default: non-localhost without PreviewBaseDomain resolves to path_fallback automatically.
	defCfg := config.Default()
	if !defCfg.PreviewPathFallbackEnabled {
		t.Fatalf("expected default PreviewPathFallbackEnabled=true")
	}
	cfgIP := mgr.ConfigSnapshot()
	cfgIP.PublicBaseURL = "http://10.0.0.8:8090"
	cfgIP.PreviewBaseDomain = ""
	cfgIP.PreviewPathFallbackEnabled = defCfg.PreviewPathFallbackEnabled
	mgr.UpdateConfig(cfgIP)
	resIP := mgr.ResolvePreviewURL("alice", tenantRec.PreviewSlug, store.AgentDSH, 5173)
	if resIP.Mode != orchestrator.PreviewModePathFallback || resIP.OpenURL != "/u/alice/p/5173/" {
		t.Fatalf("pure-IP default resolution = %+v, want path_fallback /u/alice/p/5173/", resIP)
	}
}
