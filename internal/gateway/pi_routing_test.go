package gateway

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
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
	if recWake.Code != http.StatusOK || !strings.Contains(recWake.Body.String(), "Pi Agent (Pi Roam)") || !strings.Contains(recWake.Body.String(), "/home/dsh/.pi") {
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

	echo = nil
	recWebAsset := httptest.NewRecorder()
	reqWebAsset := httptest.NewRequest(http.MethodGet, "/_next/static/app.js", nil)
	reqWebAsset.AddCookie(sessCookie)
	reqWebAsset.Header.Set("Authorization", "Bearer should-be-stripped")
	mux.ServeHTTP(recWebAsset, reqWebAsset)
	if recWebAsset.Code != http.StatusOK {
		t.Fatalf("GET /_next/static/app.js: got %d body=%s", recWebAsset.Code, recWebAsset.Body.String())
	}
	_ = json.Unmarshal(recWebAsset.Body.Bytes(), &echo)
	if echo["ui"] != "pi-web" || echo["auth"] != "" {
		t.Fatalf("pi-web must strip Authorization and set ui=pi-web, got %+v", echo)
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
