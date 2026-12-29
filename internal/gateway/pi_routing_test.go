package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type piGatewayDriver struct {
	dataDir string
	mu      sync.Mutex
	servers map[string]*httptest.Server
}

func (d *piGatewayDriver) Name() string { return "podman" }

func (d *piGatewayDriver) SupportsAgent(agentType string) bool {
	return agentType == "dsh" || agentType == "pi"
}

func (d *piGatewayDriver) EnsureVolume(ctx context.Context, tenantID string, quota int64) (string, error) {
	return d.EnsureAgentVolume(ctx, tenantID, "dsh", quota)
}

func (d *piGatewayDriver) EnsureAgentVolume(_ context.Context, tenantID, agentType string, _ int64) (string, error) {
	sub := "home"
	if agentType == "pi" {
		sub = "pi-home"
	}
	p := filepath.Join(d.dataDir, "tenants", tenantID, sub)
	if err := os.MkdirAll(p, 0o700); err != nil {
		return "", err
	}
	return p, nil
}

func (d *piGatewayDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(orchestrator.GatewaySecretHeader) != spec.GatewaySecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == orchestrator.GuestStatusPath {
			_ = json.NewEncoder(w).Encode(orchestrator.GuestStatus{Ready: true})
			return
		}
		if r.URL.Path == orchestrator.PiRoamSSOPath {
			w.Header().Set("Location", "/_pi-roam/sign-in/owner/#token=roam-owner-xyz")
			w.WriteHeader(http.StatusFound)
			return
		}
		if r.URL.Path == "/" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><html><body><h1>UI=" + r.Header.Get(PiUIHeader) + "</h1></body></html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"path":   r.URL.Path,
			"ui":     r.Header.Get(PiUIHeader),
			"auth":   r.Header.Get("Authorization"),
			"cookie": r.Header.Get("Cookie"),
			"proto":  r.Header.Get("X-Forwarded-Proto"),
		})
	}))
	key := spec.TenantID + ":" + spec.AgentType
	d.mu.Lock()
	if d.servers == nil {
		d.servers = make(map[string]*httptest.Server)
	}
	d.servers[key] = srv
	d.mu.Unlock()
	addr := srv.Listener.Addr().String()
	return &runtime.InstanceHandle{
		RuntimeID: "cid-" + spec.TenantID + "-" + spec.AgentType,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}, nil
}

func (d *piGatewayDriver) Stop(ctx context.Context, tenantID, runtimeID string, grace time.Duration) error {
	return d.StopForAgent(ctx, tenantID, "dsh", runtimeID, grace)
}

func (d *piGatewayDriver) StopForAgent(_ context.Context, tenantID, agentType, _ string, _ time.Duration) error {
	key := tenantID + ":" + agentType
	d.mu.Lock()
	if srv := d.servers[key]; srv != nil {
		srv.Close()
		delete(d.servers, key)
	}
	d.mu.Unlock()
	return nil
}

func (d *piGatewayDriver) ReadLogsForAgent(_ context.Context, _, _, _ string, _ int) (string, error) {
	return "", nil
}

func (d *piGatewayDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestGatewayPiWorkspaceSwitchSSORootRoutingAndAuthHeaderIsolation(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.PiEnabled = true
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "pi-gw.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &piGatewayDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
		SessionTTL:    time.Hour,
	})
	hash, _ := auth.HashPassword("password123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:         "alice",
		PasswordHash:     hash,
		Status:           store.UserActive,
		DefaultWorkspace: string(store.WorkspacePiRoam),
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sessTok, _, err := authenticator.CreateUserSession(context.Background(), "alice", "UA", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	sessCookie := &http.Cookie{Name: auth.SessionCookieName, Value: sessTok}
	bearerTok, _, _ := authenticator.IssueSessionToken("alice", "alice")

	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /w/{workspace}", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("/u/", proxy.ServeTenant)
	mux.HandleFunc("/", proxy.ServeRootOrPi)

	// 1. Unknown path when in DSH/no-cookie mode returns 404 WITHOUT waking Pi.
	rec404 := httptest.NewRecorder()
	req404 := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
	req404.AddCookie(sessCookie)
	mux.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown path without Pi cookie, got %d", rec404.Code)
	}
	if _, running := mgr.GetRunningForAgent("alice", store.AgentPi); running {
		t.Fatal("unknown path must not wake Pi instance")
	}

	// 2. GET / with user default_workspace=pi-roam and NO workspace cookie redirects to /w/pi-roam for SSO.
	recRootRoam := httptest.NewRecorder()
	reqRootRoam := httptest.NewRequest(http.MethodGet, "/", nil)
	reqRootRoam.Header.Set("Accept", "text/html")
	reqRootRoam.AddCookie(sessCookie)
	mux.ServeHTTP(recRootRoam, reqRootRoam)
	if recRootRoam.Code != http.StatusFound || recRootRoam.Header().Get("Location") != "/w/pi-roam" {
		t.Fatalf("GET / for pi-roam user without cookie: got %d loc=%q, want 302 /w/pi-roam", recRootRoam.Code, recRootRoam.Header().Get("Location"))
	}

	// 3. GET /w/pi-roam while stopped sets cookie + returns Pi waking page targeting /w/pi-roam.
	recWake := httptest.NewRecorder()
	reqWake := httptest.NewRequest(http.MethodGet, "/w/pi-roam", nil)
	reqWake.Header.Set("Accept", "text/html")
	reqWake.AddCookie(sessCookie)
	mux.ServeHTTP(recWake, reqWake)
	if recWake.Code != http.StatusOK || !strings.Contains(recWake.Body.String(), "Pi Agent (Pi Roam)") || !strings.Contains(recWake.Body.String(), "/home/harness/.pi") || !strings.Contains(recWake.Body.String(), "/workspace") {
		t.Fatalf("GET /w/pi-roam waking page unexpected: code=%d body=%s", recWake.Code, recWake.Body.String())
	}
	var wsCookie *http.Cookie
	for _, c := range recWake.Result().Cookies() {
		if c.Name == WorkspaceCookieName {
			wsCookie = c
		}
	}
	if wsCookie == nil || wsCookie.Value != "pi-roam" {
		t.Fatalf("expected dsh_cloud_workspace=pi-roam cookie, got %+v", wsCookie)
	}

	// 4. Ensure Pi is running, then GET /w/pi-roam redirects to /_pi-roam/sign-in/owner/#token=...
	if _, err := mgr.EnsureRunningForAgent(context.Background(), "alice", store.AgentPi); err != nil {
		t.Fatalf("EnsureRunningForAgent pi: %v", err)
	}
	recSSO := httptest.NewRecorder()
	reqSSO := httptest.NewRequest(http.MethodGet, "/w/pi-roam", nil)
	reqSSO.Host = "cloud.example.com"
	reqSSO.AddCookie(sessCookie)
	mux.ServeHTTP(recSSO, reqSSO)
	if recSSO.Code != http.StatusFound || recSSO.Header().Get("Location") != "/_pi-roam/sign-in/owner/#token=roam-owner-xyz" {
		t.Fatalf("GET /w/pi-roam SSO: got %d loc=%q", recSSO.Code, recSSO.Header().Get("Location"))
	}

	// 5. GET /w/pi-web sets cookie=pi-web and redirects to /; GET / injects shell with data-workspace="pi-web" data-agent="pi".
	recSwitchWeb := httptest.NewRecorder()
	reqSwitchWeb := httptest.NewRequest(http.MethodGet, "/w/pi-web", nil)
	reqSwitchWeb.AddCookie(sessCookie)
	mux.ServeHTTP(recSwitchWeb, reqSwitchWeb)
	if recSwitchWeb.Code != http.StatusFound || recSwitchWeb.Header().Get("Location") != "/" {
		t.Fatalf("GET /w/pi-web: got %d loc=%q, want 302 /", recSwitchWeb.Code, recSwitchWeb.Header().Get("Location"))
	}
	recRootWeb := httptest.NewRecorder()
	reqRootWeb := httptest.NewRequest(http.MethodGet, "/", nil)
	reqRootWeb.Header.Set("Accept", "text/html")
	reqRootWeb.AddCookie(sessCookie)
	reqRootWeb.AddCookie(&http.Cookie{Name: WorkspaceCookieName, Value: "pi-web"})
	mux.ServeHTTP(recRootWeb, reqRootWeb)
	if recRootWeb.Code != http.StatusOK || !strings.Contains(recRootWeb.Body.String(), `data-workspace="pi-web" data-agent="pi"`) {
		t.Fatalf("GET / pi-web missing shell attributes: code=%d body=%s", recRootWeb.Code, recRootWeb.Body.String())
	}

	// 6. Deterministic subpath routing & Authorization preservation rules:
	//    - /v1/ping with session Cookie + Pi Roam Bearer token -> routed to pi-roam AND preserves Authorization!
	//    - /_next/static/app.js with session Cookie + Authorization -> routed to pi-web AND strips Authorization + strips dsh_cloud_workspace cookie!
	//    - /v1/ping authenticated via platform Bearer JWT (no Cookie) -> strips Authorization before forwarding!
	var echo map[string]string

	recRoamAPI := httptest.NewRecorder()
	reqRoamAPI := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
	reqRoamAPI.AddCookie(sessCookie)
	reqRoamAPI.AddCookie(&http.Cookie{Name: WorkspaceCookieName, Value: "pi-roam"})
	reqRoamAPI.AddCookie(&http.Cookie{Name: "app_pref", Value: "1"})
	reqRoamAPI.Header.Set("Authorization", "Bearer roam-owner-xyz")
	mux.ServeHTTP(recRoamAPI, reqRoamAPI)
	if recRoamAPI.Code != http.StatusOK {
		t.Fatalf("GET /v1/ping with cookie + roam bearer: got %d body=%s", recRoamAPI.Code, recRoamAPI.Body.String())
	}
	_ = json.Unmarshal(recRoamAPI.Body.Bytes(), &echo)
	if echo["ui"] != "pi-roam" || echo["auth"] != "Bearer roam-owner-xyz" || echo["proto"] != "https" {
		t.Fatalf("unexpected pi-roam upstream echo: %+v", echo)
	}
	if strings.Contains(echo["cookie"], WorkspaceCookieName) || strings.Contains(echo["cookie"], auth.SessionCookieName) || !strings.Contains(echo["cookie"], "app_pref=1") {
		t.Fatalf("platform cookies must be stripped from upstream Cookie header, got %q", echo["cookie"])
	}

	// /_chord/web/ static scripts deterministically route to pi-roam even when workspace cookie is pi-web.
	echo = nil
	recChord := httptest.NewRecorder()
	reqChord := httptest.NewRequest(http.MethodGet, "/_chord/web/app.js", nil)
	reqChord.AddCookie(sessCookie)
	reqChord.AddCookie(&http.Cookie{Name: WorkspaceCookieName, Value: "pi-web"})
	mux.ServeHTTP(recChord, reqChord)
	if recChord.Code != http.StatusOK {
		t.Fatalf("GET /_chord/web/app.js: got %d body=%s", recChord.Code, recChord.Body.String())
	}
	_ = json.Unmarshal(recChord.Body.Bytes(), &echo)
	if echo["ui"] != "pi-roam" {
		t.Fatalf("/_chord/web/app.js must route to pi-roam, got %+v", echo)
	}

	echo = nil
	recWebAsset := httptest.NewRecorder()
	reqWebAsset := httptest.NewRequest(http.MethodGet, "/_next/static/app.js", nil)
	reqWebAsset.Header.Set("Authorization", "Bearer "+bearerTok)
	mux.ServeHTTP(recWebAsset, reqWebAsset)
	if recWebAsset.Code != http.StatusOK {
		t.Fatalf("GET /_next/static/app.js with valid platform Bearer: got %d body=%s", recWebAsset.Code, recWebAsset.Body.String())
	}
	_ = json.Unmarshal(recWebAsset.Body.Bytes(), &echo)
	if echo["ui"] != "pi-web" || echo["auth"] != "" {
		t.Fatalf("pi-web must strip Authorization and set ui=pi-web, got %+v", echo)
	}

	// Foreign/invalid Bearer alongside a valid session Cookie must fail closed (401) on pi-web and DSH routes.
	recWebBadBearer := httptest.NewRecorder()
	reqWebBadBearer := httptest.NewRequest(http.MethodGet, "/_next/static/app.js", nil)
	reqWebBadBearer.AddCookie(sessCookie)
	reqWebBadBearer.Header.Set("Authorization", "Bearer invalid-foreign-token")
	mux.ServeHTTP(recWebBadBearer, reqWebBadBearer)
	if recWebBadBearer.Code != http.StatusUnauthorized {
		t.Fatalf("GET /_next/static/app.js with invalid Bearer + Cookie must return 401, got %d", recWebBadBearer.Code)
	}

	recDSHBadBearer := httptest.NewRecorder()
	reqDSHBadBearer := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	reqDSHBadBearer.AddCookie(sessCookie)
	reqDSHBadBearer.Header.Set("Authorization", "Bearer invalid-foreign-token")
	mux.ServeHTTP(recDSHBadBearer, reqDSHBadBearer)
	if recDSHBadBearer.Code != http.StatusUnauthorized {
		t.Fatalf("GET /u/alice/api/ping with invalid Bearer + Cookie must return 401, got %d", recDSHBadBearer.Code)
	}

	echo = nil
	recBearerRoam := httptest.NewRecorder()
	reqBearerRoam := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
	reqBearerRoam.Header.Set("Authorization", "Bearer "+bearerTok)
	mux.ServeHTTP(recBearerRoam, reqBearerRoam)
	if recBearerRoam.Code != http.StatusOK {
		t.Fatalf("GET /v1/ping with platform Bearer JWT: got %d body=%s", recBearerRoam.Code, recBearerRoam.Body.String())
	}
	_ = json.Unmarshal(recBearerRoam.Body.Bytes(), &echo)
	if echo["auth"] != "" {
		t.Fatalf("platform Bearer JWT must NEVER be forwarded upstream even to pi-roam, got auth=%q", echo["auth"])
	}
}

func TestGatewayCSRFPassiveProbesAndRoamP4SSORedirect(t *testing.T) {
	// 1. Validate isSafePiRoamSSOLocation contract.
	for _, good := range []string{
		"/_pi-roam/sign-in/owner/#tok123",
		"/_p4/sign-in/owner/#tok456",
	} {
		if !isSafePiRoamSSOLocation(good) {
			t.Fatalf("expected %q to be accepted by isSafePiRoamSSOLocation", good)
		}
	}
	for _, bad := range []string{
		"",
		"https://evil.example/_pi-roam/sign-in/owner/#x",
		"//evil.example/_pi-roam/sign-in/owner/#x",
		"/_pi-roam/../admin",
		"/_p4/sign-in/owner/#tok\r\nSet-Cookie: a=b",
		"/_pi-roam\\evil",
	} {
		if isSafePiRoamSSOLocation(bad) {
			t.Fatalf("expected %q to be rejected by isSafePiRoamSSOLocation", bad)
		}
	}

	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.PiEnabled = true
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "pi-csrf.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &piGatewayDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
		SessionTTL:    time.Hour,
	})
	hash, _ := auth.HashPassword("password123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:         "bob",
		PasswordHash:     hash,
		Status:           store.UserActive,
		DefaultWorkspace: string(store.WorkspacePiWeb),
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sessTok, _, err := authenticator.CreateUserSession(context.Background(), "bob", "UA", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	sessCookie := &http.Cookie{Name: auth.SessionCookieName, Value: sessTok}
	wsCookie := &http.Cookie{Name: WorkspaceCookieName, Value: "pi-web"}
	bearerTok, _, _ := authenticator.IssueSessionToken("bob", "bob")

	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /w/{workspace}", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("/u/", proxy.ServeTenant)
	mux.HandleFunc("/", proxy.ServeRootOrPi)

	// 2. Passive browser probes (/favicon.ico, /robots.txt, /apple-touch-icon.png) must NOT wake a stopped Pi instance.
	for _, probePath := range []string{"/favicon.ico", "/robots.txt", "/apple-touch-icon.png", "/apple-touch-icon-180x180.png"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, probePath, nil)
		req.AddCookie(sessCookie)
		req.AddCookie(wsCookie)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("passive probe %s on stopped Pi: got %d, want 503", probePath, rec.Code)
		}
		if _, running := mgr.GetRunningForAgent("bob", store.AgentPi); running {
			t.Fatalf("passive probe %s must not wake stopped Pi instance", probePath)
		}
	}

	// 3. Cross-origin / same-site-subdomain Cookie-authenticated POST requests must be rejected with 403
	//    BEFORE waking Pi or DSH containers.
	csrfCases := []struct {
		name         string
		path         string
		origin       string
		secFetchSite string
	}{
		{name: "pi-web-sibling-subdomain", path: "/api/chat", origin: "https://other.example.com", secFetchSite: "same-site"},
		{name: "pi-web-same-site-no-origin", path: "/api/chat", secFetchSite: "same-site"},
		{name: "pi-roam-cross-site", path: "/v1/run", origin: "https://evil.test", secFetchSite: "cross-site"},
		{name: "dsh-sibling-subdomain", path: "/u/bob/api/chat", origin: "https://other.example.com", secFetchSite: "same-site"},
	}
	for _, tc := range csrfCases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{}`))
		req.Host = "cloud.example.com"
		req.AddCookie(sessCookie)
		req.AddCookie(wsCookie)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.secFetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
		}
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("CSRF case %s (%s): got %d, want 403 (body=%s)", tc.name, tc.path, rec.Code, rec.Body.String())
		}
	}
	if _, running := mgr.GetRunningForAgent("bob", store.AgentPi); running {
		t.Fatal("rejected CSRF request must not wake Pi instance")
	}

	// 4. Same-origin Cookie-authenticated POST and Bearer-authenticated POST succeed.
	recSameOrigin := httptest.NewRecorder()
	reqSameOrigin := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{}`))
	reqSameOrigin.Host = "cloud.example.com"
	reqSameOrigin.Header.Set("Origin", "https://cloud.example.com")
	reqSameOrigin.Header.Set("Sec-Fetch-Site", "same-origin")
	reqSameOrigin.AddCookie(sessCookie)
	reqSameOrigin.AddCookie(wsCookie)
	mux.ServeHTTP(recSameOrigin, reqSameOrigin)
	if recSameOrigin.Code != http.StatusOK {
		t.Fatalf("same-origin POST /api/chat: got %d, want 200 (body=%s)", recSameOrigin.Code, recSameOrigin.Body.String())
	}

	recBearerPost := httptest.NewRecorder()
	reqBearerPost := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{}`))
	reqBearerPost.Host = "cloud.example.com"
	reqBearerPost.Header.Set("Authorization", "Bearer "+bearerTok)
	mux.ServeHTTP(recBearerPost, reqBearerPost)
	if recBearerPost.Code != http.StatusOK {
		t.Fatalf("Bearer POST /api/chat: got %d, want 200 (body=%s)", recBearerPost.Code, recBearerPost.Body.String())
	}
}

func TestHTTPCryptoPolyfillInjectionForPiRoam(t *testing.T) {
	// 1. Asset endpoint serves JS polyfill with ETag and randomUUID implementation.
	mux := http.NewServeMux()
	(&Proxy{}).RegisterAssets(mux)
	assetRec := httptest.NewRecorder()
	assetReq := httptest.NewRequest(http.MethodGet, cryptoPolyfillAssetPath+"?v="+cryptoPolyfillVersion, nil)
	mux.ServeHTTP(assetRec, assetReq)
	if assetRec.Code != http.StatusOK {
		t.Fatalf("GET %s: got %d, want 200", cryptoPolyfillAssetPath, assetRec.Code)
	}
	if !strings.Contains(assetRec.Body.String(), "randomUUID") || !strings.Contains(assetRec.Body.String(), "getRandomValues") {
		t.Fatalf("unexpected polyfill asset body: %s", assetRec.Body.String())
	}

	// 2. Non-HTTPS Pi Roam HTML gets synchronous polyfill right after <head> and relaxes CSP.
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":            []string{"text/html; charset=utf-8"},
			"Content-Security-Policy": []string{"default-src 'none'; script-src http://192.168.110.40:8090/_chord/web/ 'nonce-abc' 'wasm-unsafe-eval'"},
		},
		Body: io.NopCloser(strings.NewReader(`<!doctype html><html><head><title>Pi Roam</title><script type="module" src="/_chord/web/base.js"></script></head><body><div id="root"></div></body></html>`)),
	}
	if err := maybeInjectWorkspaceHTML(resp, "alice", store.WorkspacePiRoam, true, true); err != nil {
		t.Fatalf("maybeInjectWorkspaceHTML: %v", err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	body := string(bodyBytes)
	polyIdx := strings.Index(body, cryptoPolyfillScriptID)
	baseIdx := strings.Index(body, "/_chord/web/base.js")
	shellIdx := strings.Index(body, workspaceShellScriptID)
	if polyIdx < 0 || baseIdx < 0 || shellIdx < 0 || !(polyIdx < baseIdx && baseIdx < shellIdx) {
		t.Fatalf("expected polyfill < base.js < shell order, got body=%s", body)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "'self'") {
		t.Fatalf("expected relaxed CSP to allow 'self', got %q", resp.Header.Get("Content-Security-Policy"))
	}

	// 3. /manifest.webmanifest follows active workspace cookie instead of waking pi-web for Pi Roam users.
	if ws, ok := resolvePiUIForSubpath("/manifest.webmanifest", store.WorkspacePiRoam); !ok || ws != store.WorkspacePiRoam {
		t.Fatalf("resolvePiUIForSubpath(/manifest.webmanifest, pi-roam) = (%q, %v), want (pi-roam, true)", ws, ok)
	}
	if ws, ok := resolvePiUIForSubpath("/manifest.webmanifest", store.WorkspacePiWeb); !ok || ws != store.WorkspacePiWeb {
		t.Fatalf("resolvePiUIForSubpath(/manifest.webmanifest, pi-web) = (%q, %v), want (pi-web, true)", ws, ok)
	}

	// 4. Ephemeral Pi Roam sign-in and invite HTML pages get crypto polyfill over HTTP,
	//    while still skipping floating workspace-shell injection.
	for _, p := range []string{"/_pi-roam/sign-in/owner/", "/_pi-roam/invite/tok123", "/_pi-roam/invite", "/_p4/sign-in/owner/"} {
		req := httptest.NewRequest(http.MethodGet, "http://192.168.110.40:8090"+p, nil)
		req.Header.Set("Accept", "text/html")
		if shouldAttemptShellInjection(req, p) {
			t.Fatalf("shouldAttemptShellInjection(%q) = true, want false", p)
		}
		if !shouldAttemptCryptoPolyfill(req, p) {
			t.Fatalf("shouldAttemptCryptoPolyfill(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"/_chord/web/app.js", "/api/sessions", "/_dsh_cloud/status", "/assets/app.js"} {
		req := httptest.NewRequest(http.MethodGet, "http://192.168.110.40:8090"+p, nil)
		req.Header.Set("Accept", "text/html")
		if shouldAttemptCryptoPolyfill(req, p) {
			t.Fatalf("shouldAttemptCryptoPolyfill(%q) = true, want false", p)
		}
	}
}

func TestPiRoamSingleDomainMultiplayerAndAnonymousGuests(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.PiEnabled = true
	cfg.PiRoamSharingEnabled = true
	cfg.MasterDeepSeekAPIKey = "sk-master"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "collab.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	hash, err := auth.HashPassword("password123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	for _, u := range []store.UserRecord{
		{Username: "alice", DisplayName: "Alice Chen", PasswordHash: hash, Status: store.UserActive, DefaultWorkspace: "pi-roam", PiRoamSharingEnabled: true},
		{Username: "bob", DisplayName: "Bob Li", PasswordHash: hash, Status: store.UserActive, DefaultWorkspace: "pi-roam", PiRoamSharingEnabled: true},
	} {
		if _, err := st.CreateUserWithTenant(ctx, u, store.TenantRecord{TenantID: u.Username, NodeID: cfg.NodeID, Driver: "podman"}, true); err != nil {
			t.Fatalf("CreateUserWithTenant %s: %v", u.Username, err)
		}
	}

	drv := &piGatewayDriver{dataDir: dir}
	llm, err := llmproxy.New(cfg.UpstreamLLMBaseURL, cfg.MasterDeepSeekAPIKey, st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(ctx)

	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
		PiEnabled:     true,
		SessionTTL:    time.Hour,
	})
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /r/{tenant}/_status", proxy.ServeRoamGuestStatus)
	mux.HandleFunc("/r/", proxy.ServeRoamCollaborateEntry)
	mux.HandleFunc("GET /w/dsh", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("GET /w/pi-web", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("GET /w/pi-roam", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("/", proxy.ServeRootOrPi)

	// 1. Stopped & uninitialized alice cannot be cold-started by an external anonymous guest (404).
	rec404 := httptest.NewRecorder()
	req404 := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/r/alice/_pi-roam/invite/tok123", nil)
	req404.Header.Set("Accept", "text/html")
	mux.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for uninitialized alice guest wake, got %d body=%s", rec404.Code, rec404.Body.String())
	}

	// 1b. Backslash Open Redirect /r/alice/%5cevil.com must be rejected with 404.
	recOpenRedir := httptest.NewRecorder()
	reqOpenRedir := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/r/alice/%5cevil.com", nil)
	mux.ServeHTTP(recOpenRedir, reqOpenRedir)
	if recOpenRedir.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for backslash open redirect, got %d", recOpenRedir.Code)
	}

	// Start alice's Pi container (simulating alice has already opened Pi Roam).
	if _, err := mgr.EnsureRunningForAgent(ctx, "alice", store.AgentPi); err != nil {
		t.Fatalf("EnsureRunning alice pi: %v", err)
	}

	// 2a. First-time GET /r/alice/_pi-roam/invite/tok123 serves a POST confirmation interstitial
	//     without setting dsh_cloud_roam_target (preventing drive-by single-origin switching).
	recConfirm := httptest.NewRecorder()
	reqConfirm := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/r/alice/_pi-roam/invite/tok123", nil)
	reqConfirm.Header.Set("Accept", "text/html")
	mux.ServeHTTP(recConfirm, reqConfirm)
	if recConfirm.Code != http.StatusOK || !strings.Contains(recConfirm.Body.String(), `method="POST"`) || !strings.Contains(recConfirm.Body.String(), `/r/alice/_pi-roam/invite/tok123`) || !strings.Contains(recConfirm.Body.String(), `dsh_cloud_roam_pending_hash`) {
		t.Fatalf("expected POST confirmation page with hash preservation on first GET /r/alice/..., got %d body=%s", recConfirm.Code, recConfirm.Body.String())
	}
	for _, c := range recConfirm.Result().Cookies() {
		if c.Name == RoamTargetCookieName {
			t.Fatalf("first GET /r/alice/... must not set %s before POST confirmation", RoamTargetCookieName)
		}
	}

	// 2b. Confirming via POST sets dsh_cloud_roam_target=alice + dsh_cloud_workspace=pi-roam and renders handoff HTML.
	recEntry := httptest.NewRecorder()
	reqEntry := httptest.NewRequest(http.MethodPost, "https://cloud.example.com/r/alice/_pi-roam/invite/tok123", nil)
	reqEntry.Header.Set("Accept", "text/html")
	mux.ServeHTTP(recEntry, reqEntry)
	if recEntry.Code != http.StatusOK {
		t.Fatalf("POST /r/alice/_pi-roam/invite/tok123: got %d body=%s", recEntry.Code, recEntry.Body.String())
	}
	if !strings.Contains(recEntry.Body.String(), `"/_pi-roam/invite/tok123"`) || !strings.Contains(recEntry.Body.String(), `dsh_cloud_roam_active_target`) {
		t.Fatalf("expected handoff HTML targeting /_pi-roam/invite/tok123, got:\n%s", recEntry.Body.String())
	}
	guestCookies := recEntry.Result().Cookies()
	var hasTarget, hasWS bool
	for _, c := range guestCookies {
		if c.Name == RoamTargetCookieName && c.Value == "alice" {
			hasTarget = true
		}
		if c.Name == WorkspaceCookieName && c.Value == "pi-roam" {
			hasWS = true
		}
	}
	if !hasTarget || !hasWS {
		t.Fatalf("expected dsh_cloud_roam_target=alice and dsh_cloud_workspace=pi-roam cookies, got %+v", guestCookies)
	}

	// 3. Anonymous guest fetches / with guest cookies -> proxied to alice's Pi Roam with PURE UI (no workspace-shell!).
	recGuestRoot := httptest.NewRecorder()
	reqGuestRoot := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/", nil)
	reqGuestRoot.Header.Set("Accept", "text/html")
	for _, c := range guestCookies {
		reqGuestRoot.AddCookie(c)
	}
	mux.ServeHTTP(recGuestRoot, reqGuestRoot)
	if recGuestRoot.Code != http.StatusOK {
		t.Fatalf("anonymous guest GET /: got %d body=%s", recGuestRoot.Code, recGuestRoot.Body.String())
	}
	if !strings.Contains(recGuestRoot.Body.String(), "UI=pi-roam") {
		t.Fatalf("expected pi-roam response, got: %s", recGuestRoot.Body.String())
	}
	if strings.Contains(recGuestRoot.Body.String(), workspaceShellScriptID) {
		t.Fatalf("anonymous external guest must NOT receive workspace-shell injection: %s", recGuestRoot.Body.String())
	}

	// 4. Anonymous guest sends Pi Roam API call with Bearer token -> forwarded, cloud cookies stripped.
	recGuestAPI := httptest.NewRecorder()
	reqGuestAPI := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/v1/me", nil)
	reqGuestAPI.Header.Set("Authorization", "Bearer guest-roam-tok")
	for _, c := range guestCookies {
		reqGuestAPI.AddCookie(c)
	}
	mux.ServeHTTP(recGuestAPI, reqGuestAPI)
	if recGuestAPI.Code != http.StatusOK {
		t.Fatalf("anonymous guest GET /v1/me: got %d body=%s", recGuestAPI.Code, recGuestAPI.Body.String())
	}
	var payload map[string]string
	if err := json.Unmarshal(recGuestAPI.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode guest /v1/me: %v", err)
	}
	if payload["ui"] != "pi-roam" || payload["auth"] != "Bearer guest-roam-tok" || strings.Contains(payload["cookie"], RoamTargetCookieName) {
		t.Fatalf("unexpected guest /v1/me forwarded payload: %+v", payload)
	}

	// 4a. Security boundary: valid platform Bearer JWT must NOT be leaked to another tenant's Pi container!
	bobJWT, _, err := authenticator.IssueSessionToken("bob", "bob")
	if err != nil {
		t.Fatalf("IssueSessionToken bob: %v", err)
	}
	recLeakCheck := httptest.NewRecorder()
	reqLeakCheck := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/v1/me", nil)
	reqLeakCheck.Header.Set("Authorization", "Bearer "+bobJWT)
	for _, c := range guestCookies {
		reqLeakCheck.AddCookie(c)
	}
	mux.ServeHTTP(recLeakCheck, reqLeakCheck)
	if recLeakCheck.Code != http.StatusOK {
		t.Fatalf("bob platform JWT collab GET /v1/me: got %d body=%s", recLeakCheck.Code, recLeakCheck.Body.String())
	}
	var leakPayload map[string]string
	if err := json.Unmarshal(recLeakCheck.Body.Bytes(), &leakPayload); err != nil {
		t.Fatalf("decode leakPayload: %v", err)
	}
	if leakPayload["auth"] != "" {
		t.Fatalf("platform Bearer JWT was leaked to foreign tenant container: auth=%q", leakPayload["auth"])
	}

	// 4b. Post-invite redirect to Pi Roam workspace URL (/w/<uuid> and /w/<uuid>/t/<thing>) AND already-confirmed deep link /r/alice/w/<uuid> must NOT 404!
	for _, roamWSPath := range []string{"/w/01a2bb9d-064d-7425-9d24-d668610efe13", "/w/01a2bb9d/t/01a2bc15"} {
		recWS := httptest.NewRecorder()
		reqWS := httptest.NewRequest(http.MethodGet, "https://cloud.example.com"+roamWSPath, nil)
		reqWS.Header.Set("Accept", "text/html")
		for _, c := range guestCookies {
			reqWS.AddCookie(c)
		}
		mux.ServeHTTP(recWS, reqWS)
		if recWS.Code != http.StatusOK {
			t.Fatalf("anonymous guest GET %s must route to Pi Roam (200), got %d body=%s", roamWSPath, recWS.Code, recWS.Body.String())
		}
	}
	recDeepLink := httptest.NewRecorder()
	reqDeepLink := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/r/alice/w/01a2bb9d/t/01a2bc15", nil)
	reqDeepLink.Header.Set("Accept", "text/html")
	for _, c := range guestCookies {
		reqDeepLink.AddCookie(c)
	}
	mux.ServeHTTP(recDeepLink, reqDeepLink)
	if recDeepLink.Code != http.StatusOK || !strings.Contains(recDeepLink.Body.String(), `"/w/01a2bb9d/t/01a2bc15"`) {
		t.Fatalf("GET /r/alice/w/01a2bb9d/t/01a2bc15 expected handoff to /w/..., got %d body=%s", recDeepLink.Code, recDeepLink.Body.String())
	}

	// 5. Security boundary: anonymous guest CANNOT access pi-web (/api/sessions) or owner sign-in on alice's container!
	recPiWeb := httptest.NewRecorder()
	reqPiWeb := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/api/sessions", nil)
	for _, c := range guestCookies {
		reqPiWeb.AddCookie(c)
	}
	mux.ServeHTTP(recPiWeb, reqPiWeb)
	if recPiWeb.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous guest MUST be rejected on pi-web /api/sessions, got %d body=%s", recPiWeb.Code, recPiWeb.Body.String())
	}
	recOwnerSignIn := httptest.NewRecorder()
	reqOwnerSignIn := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/_pi-roam/sign-in/owner/", nil)
	for _, c := range guestCookies {
		reqOwnerSignIn.AddCookie(c)
	}
	mux.ServeHTTP(recOwnerSignIn, reqOwnerSignIn)
	if recOwnerSignIn.Code != http.StatusForbidden {
		t.Fatalf("anonymous guest MUST be forbidden from /_pi-roam/sign-in/owner/, got %d body=%s", recOwnerSignIn.Code, recOwnerSignIn.Body.String())
	}

	// Clearing session cookie on logout must also expire dsh_cloud_roam_target and dsh_cloud_workspace.
	recLogout := httptest.NewRecorder()
	authenticator.ClearSessionCookie(recLogout)
	clearedTargetOnLogout := false
	clearedWSOnLogout := false
	for _, c := range recLogout.Result().Cookies() {
		if c.Name == RoamTargetCookieName && c.MaxAge < 0 {
			clearedTargetOnLogout = true
		}
		if c.Name == WorkspaceCookieName && c.MaxAge < 0 {
			clearedWSOnLogout = true
		}
	}
	if !clearedTargetOnLogout || !clearedWSOnLogout {
		t.Fatalf("ClearSessionCookie must clear %s and %s", RoamTargetCookieName, WorkspaceCookieName)
	}

	// Guest waking page must JSON-escape special characters in targetURL safely inside <script>.
	recWakeXSS := httptest.NewRecorder()
	serveGuestWakingPage(recWakeXSS, "alice", `/r/alice/?q='</script>\x`)
	if strings.Contains(recWakeXSS.Body.String(), `'</script>`) || !strings.Contains(recWakeXSS.Body.String(), `\u003c/script\u003e`) {
		t.Fatalf("guest waking page did not safely JSON-encode targetURL: %s", recWakeXSS.Body.String())
	}

	// 6. Logged-in user bob joins alice via /r/alice/ -> receives collaboration workspace-shell pill
	//    with data-tenant="bob" and data-collab-target="alice".
	bobToken, _, err := authenticator.CreateUserSession(ctx, "bob", "test-ua", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession bob: %v", err)
	}
	bobCookie := &http.Cookie{Name: auth.SessionCookieName, Value: bobToken}

	recBobCollab := httptest.NewRecorder()
	reqBobCollab := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/", nil)
	reqBobCollab.Header.Set("Accept", "text/html")
	reqBobCollab.AddCookie(bobCookie)
	for _, c := range guestCookies {
		reqBobCollab.AddCookie(c)
	}
	mux.ServeHTTP(recBobCollab, reqBobCollab)
	if recBobCollab.Code != http.StatusOK {
		t.Fatalf("bob collab GET /: got %d body=%s", recBobCollab.Code, recBobCollab.Body.String())
	}
	if !strings.Contains(recBobCollab.Body.String(), `data-tenant="bob"`) ||
		!strings.Contains(recBobCollab.Body.String(), `data-collab-target="alice"`) {
		t.Fatalf("expected collab shell attributes for bob->alice, got: %s", recBobCollab.Body.String())
	}

	// 7. Bob clicks /w/pi-roam to return to own Pi Roam -> clears dsh_cloud_roam_target and serves
	//    token-stashing handoff HTML to Bob's Owner SSO URL (preserving alice's guest token in localStorage!).
	if _, err := mgr.EnsureRunningForAgent(ctx, "bob", store.AgentPi); err != nil {
		t.Fatalf("EnsureRunning bob pi: %v", err)
	}
	recBobReturn := httptest.NewRecorder()
	reqBobReturn := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/w/pi-roam", nil)
	reqBobReturn.Header.Set("Accept", "text/html")
	reqBobReturn.AddCookie(bobCookie)
	for _, c := range guestCookies {
		reqBobReturn.AddCookie(c)
	}
	mux.ServeHTTP(recBobReturn, reqBobReturn)
	if recBobReturn.Code != http.StatusOK {
		t.Fatalf("bob return /w/pi-roam from collab: got %d body=%s", recBobReturn.Code, recBobReturn.Body.String())
	}
	if !strings.Contains(recBobReturn.Body.String(), `"/_pi-roam/sign-in/owner/#token=roam-owner-xyz"`) {
		t.Fatalf("expected handoff HTML to bob owner SSO, got: %s", recBobReturn.Body.String())
	}
	clearedTarget := false
	for _, c := range recBobReturn.Result().Cookies() {
		if c.Name == RoamTargetCookieName && c.MaxAge < 0 {
			clearedTarget = true
		}
	}
	if !clearedTarget {
		t.Fatalf("expected /w/pi-roam to clear dsh_cloud_roam_target cookie")
	}

	// 8. Guest status endpoint /r/alice/_status returns minimal {"state":"running"} only.
	recStatus := httptest.NewRecorder()
	reqStatus := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/r/alice/_status", nil)
	mux.ServeHTTP(recStatus, reqStatus)
	if recStatus.Code != http.StatusOK || strings.TrimSpace(recStatus.Body.String()) != `{"state":"running"}` {
		t.Fatalf("GET /r/alice/_status: got %d body=%s", recStatus.Code, recStatus.Body.String())
	}

	// 9. Alice disables collaboration -> guest immediately blocked with 403 and /_status returns 404.
	if _, err := st.UpdateUserPiRoamSharing(ctx, "alice", false); err != nil {
		t.Fatalf("disable alice sharing: %v", err)
	}
	recBlocked := httptest.NewRecorder()
	reqBlocked := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/v1/me", nil)
	for _, c := range guestCookies {
		reqBlocked.AddCookie(c)
	}
	mux.ServeHTTP(recBlocked, reqBlocked)
	if recBlocked.Code != http.StatusForbidden {
		t.Fatalf("expected 403 after alice disables sharing, got %d body=%s", recBlocked.Code, recBlocked.Body.String())
	}
	recStOff := httptest.NewRecorder()
	mux.ServeHTTP(recStOff, httptest.NewRequest(http.MethodGet, "https://cloud.example.com/r/alice/_status", nil))
	if recStOff.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on /r/alice/_status when disabled, got %d", recStOff.Code)
	}

	// 10. Re-enable sharing, seed store.sqlite, stop alice, and verify anonymous guest wake + IP rate limit (429).
	if _, err := st.UpdateUserPiRoamSharing(ctx, "alice", true); err != nil {
		t.Fatalf("re-enable alice sharing: %v", err)
	}
	storeFile := filepath.Join(dir, "tenants", "alice", "pi-home", ".local", "share", "pi", "pis", "default", "server", "store.sqlite")
	if err := os.MkdirAll(filepath.Dir(storeFile), 0o700); err != nil {
		t.Fatalf("mkdir store dir: %v", err)
	}
	if err := os.WriteFile(storeFile, []byte("sqlite"), 0o600); err != nil {
		t.Fatalf("write store.sqlite: %v", err)
	}
	if err := mgr.StopInstanceForAgent(ctx, "alice", store.AgentPi, true); err != nil {
		t.Fatalf("stop alice pi: %v", err)
	}

	proxy.guestWakeLimiter = newGuestWakeLimiter(time.Minute, 1)
	recWake1 := httptest.NewRecorder()
	reqWake1 := httptest.NewRequest(http.MethodPost, "https://cloud.example.com/r/alice/_pi-roam/invite/tok123", nil)
	reqWake1.RemoteAddr = "203.0.113.9:12345"
	reqWake1.Header.Set("Accept", "text/html")
	mux.ServeHTTP(recWake1, reqWake1)
	if recWake1.Code != http.StatusOK || !strings.Contains(recWake1.Body.String(), "/r/alice/_status") {
		t.Fatalf("expected guest waking page on first wake, got %d body=%s", recWake1.Code, recWake1.Body.String())
	}
	if err := mgr.StopInstanceForAgent(ctx, "alice", store.AgentPi, true); err != nil {
		t.Fatalf("stop alice pi again: %v", err)
	}
	recWake2 := httptest.NewRecorder()
	reqWake2 := httptest.NewRequest(http.MethodPost, "https://cloud.example.com/r/alice/_pi-roam/invite/tok123", nil)
	reqWake2.RemoteAddr = "203.0.113.9:12346"
	reqWake2.Header.Set("Accept", "text/html")
	mux.ServeHTTP(recWake2, reqWake2)
	if recWake2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on second anonymous wake from same IP, got %d body=%s", recWake2.Code, recWake2.Body.String())
	}
	// Authenticated cross-tenant wake by bob from the same IP must ALSO be rate-limited (no bypass).
	recWake3 := httptest.NewRecorder()
	reqWake3 := httptest.NewRequest(http.MethodPost, "https://cloud.example.com/r/alice/_pi-roam/invite/tok123", nil)
	reqWake3.RemoteAddr = "203.0.113.9:12347"
	reqWake3.AddCookie(bobCookie)
	mux.ServeHTTP(recWake3, reqWake3)
	if recWake3.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on authenticated cross-tenant wake from rate-limited IP, got %d body=%s", recWake3.Code, recWake3.Body.String())
	}
}
