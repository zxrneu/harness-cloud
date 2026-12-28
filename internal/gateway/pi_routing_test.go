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
}


