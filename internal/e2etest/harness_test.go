package e2etest

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/admin"
	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/gateway"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/portal"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

const (
	defaultAdminUser      = "admin"
	defaultAdminPass      = "AdminPass!12345"
	defaultAdminToken     = "e2e-admin-bearer-token-secret"
	defaultSigningSecret  = "e2e-signing-secret-32-bytes-minimum-key"
	defaultUserPassword   = "UserPass!12345"
	defaultMasterDeepSeek = "sk-master-baseline-1234567890"
)

// sharedPasswordHash caches one real Argon2id hash of defaultUserPassword for
// non-auth setup paths so the full -race suite finishes in a few seconds while
// auth-specific tests still exercise full HTTP registration/login/password flows.
var (
	sharedPasswordHashOnce sync.Once
	sharedPasswordHashVal  string
)

func getSharedPasswordHash(t *testing.T) string {
	t.Helper()
	sharedPasswordHashOnce.Do(func() {
		h, err := auth.HashPassword(defaultUserPassword)
		if err != nil {
			panic("failed to hash default test password: " + err.Error())
		}
		sharedPasswordHashVal = h
	})
	return sharedPasswordHashVal
}

// testStack assembles the real dsh-cloud control plane on an in-process
// combined http.ServeMux backed by real SQLite, RuntimeStore, llmproxy,
// orchestrator, auth, gateway, portal, and admin handlers.
type testStack struct {
	t           *testing.T
	dataDir     string
	baseCfg     config.Config
	runtimeCfg  *config.RuntimeStore
	store       *store.Store
	driver      *stubDriver
	upstreamLLM *fakeUpstreamLLM
	llmProxy    *llmproxy.Proxy
	llmSrv      *httptest.Server
	manager     *orchestrator.Manager
	auth        *auth.Authenticator
	gateway     *gateway.Proxy
	portal      *portal.Handler
	admin       *admin.Handler
	mux         *http.ServeMux
	publicSrv   *httptest.Server
	client      *http.Client
}

func newTestStack(t *testing.T, mutators ...func(*config.Config)) *testStack {
	t.Helper()

	dataDir := t.TempDir()
	upstreamLLM := newFakeUpstreamLLM()

	publicMux := http.NewServeMux()
	publicSrv := httptest.NewUnstartedServer(publicMux)

	cfg := config.Default()
	cfg.DataDir = dataDir
	cfg.Driver = "local"
	cfg.PublicBaseURL = "http://" + publicSrv.Listener.Addr().String()
	cfg.AdminUsername = defaultAdminUser
	cfg.AdminPassword = defaultAdminPass
	cfg.AdminToken = defaultAdminToken
	cfg.AuthSigningSecret = defaultSigningSecret
	cfg.UpstreamLLMBaseURL = upstreamLLM.srv.URL
	cfg.MasterDeepSeekAPIKey = defaultMasterDeepSeek
	cfg.FirecrackerKernelPath = "/var/lib/dsh-cloud/vmlinux"
	cfg.FirecrackerRootfsPath = "/var/lib/dsh-cloud/rootfs.ext4"
	cfg.FirecrackerJailerPath = "/usr/bin/jailer"
	cfg.FirecrackerEnableSnap = true
	cfg.WakeHoldTimeout = 5 * time.Second
	cfg.BootTimeout = 10 * time.Second
	cfg.StopGracePeriod = 2 * time.Second
	cfg.SessionTTL = 10 * time.Minute
	cfg.RememberSessionTTL = 1 * time.Hour

	for _, fn := range mutators {
		if fn != nil {
			fn(&cfg)
		}
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "dsh-cloud.sqlite"))
	if err != nil {
		upstreamLLM.srv.Close()
		publicSrv.Close()
		t.Fatalf("store.Open: %v", err)
	}

	llmProxy, err := llmproxy.New(cfg.UpstreamLLMBaseURL, cfg.MasterDeepSeekAPIKey, st)
	if err != nil {
		_ = st.Close()
		upstreamLLM.srv.Close()
		publicSrv.Close()
		t.Fatalf("llmproxy.New: %v", err)
	}
	if err := llmProxy.ReloadProviders(context.Background()); err != nil {
		_ = st.Close()
		upstreamLLM.srv.Close()
		publicSrv.Close()
		t.Fatalf("llmProxy.ReloadProviders: %v", err)
	}
	llmSrv := httptest.NewServer(llmProxy)
	cfg.LLMProxyListenAddr = llmSrv.Listener.Addr().String()

	if err := cfg.Validate(); err != nil {
		llmSrv.Close()
		_ = st.Close()
		upstreamLLM.srv.Close()
		publicSrv.Close()
		t.Fatalf("cfg.Validate: %v", err)
	}

	runtimeCfg, err := config.NewRuntimeStore(cfg)
	if err != nil {
		llmSrv.Close()
		_ = st.Close()
		upstreamLLM.srv.Close()
		publicSrv.Close()
		t.Fatalf("config.NewRuntimeStore: %v", err)
	}
	effective := runtimeCfg.Current()

	driver := newStubDriver(effective.DataDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager := orchestrator.NewManager(effective, st, driver, llmProxy, logger)
	if err := manager.ReconcileOnStartup(context.Background()); err != nil {
		llmSrv.Close()
		_ = st.Close()
		upstreamLLM.srv.Close()
		publicSrv.Close()
		t.Fatalf("manager.ReconcileOnStartup: %v", err)
	}

	authenticator := auth.New(auth.Options{
		SigningSecret: effective.AuthSigningSecret,
		Store:         st,
		BuildTenantRecord: func(ctx context.Context, username string) (store.TenantRecord, error) {
			return manager.PrepareTenantRecord(ctx, username, nil, nil)
		},
		AdminUsername:         effective.AdminUsername,
		AdminPassword:         effective.AdminPassword,
		AdminToken:            effective.AdminToken,
		OIDCIssuer:            effective.OIDCIssuer,
		OIDCJWKSURL:           effective.OIDCJWKSURL,
		SecureCookie:          effective.IsPublicHTTPS(),
		AllowSelfRegistration: effective.AllowSelfRegistration,
		SessionTTL:            effective.SessionTTL,
		RememberSessionTTL:    effective.RememberSessionTTL,
	})

	gw := gateway.NewProxy(authenticator, manager, effective.IsPublicHTTPS(), effective.WakeHoldTimeout)
	gw.SetWorkspaceShellEnabled(effective.WorkspaceShellEnabled)

	portalHandler := portal.NewHandler(authenticator, manager, effective.MaxImportArchiveBytes)
	portalHandler.SetAllowUserLogs(effective.AllowUserLogs)

	adminHandler := admin.NewHandler(authenticator, st, llmProxy, manager)
	adminHandler.SetRuntimeConfig(runtimeCfg)

	// Wire the full production RuntimeStore.Subscribe fanout (matching cmd/dsh-cloud/main.go).
	runtimeCfg.Subscribe(func(oldCfg, newCfg config.Config) {
		manager.UpdateConfig(newCfg)
		gw.SetWakeHoldTimeout(newCfg.WakeHoldTimeout)
		gw.SetWorkspaceShellEnabled(newCfg.WorkspaceShellEnabled)
		portalHandler.SetMaxImportBytes(newCfg.MaxImportArchiveBytes)
		portalHandler.SetAllowUserLogs(newCfg.AllowUserLogs)
		authenticator.UpdateDynamicAuth(
			newCfg.AllowSelfRegistration,
			newCfg.SessionTTL,
			newCfg.RememberSessionTTL,
			newCfg.OIDCIssuer,
			newCfg.OIDCJWKSURL,
		)
		if oldCfg.UpstreamLLMBaseURL != newCfg.UpstreamLLMBaseURL || oldCfg.MasterDeepSeekAPIKey != newCfg.MasterDeepSeekAPIKey {
			_ = llmProxy.UpdateLegacyUpstream(newCfg.UpstreamLLMBaseURL, newCfg.MasterDeepSeekAPIKey)
		}
	})

	// Mount every public surface onto one combined http.ServeMux using exact root "/{$}".
	publicMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	authenticator.Register(publicMux)
	adminHandler.Register(publicMux)
	portalHandler.Register(publicMux)
	gw.RegisterAssets(publicMux)
	publicMux.HandleFunc("/u/", gw.ServeTenant)
	publicMux.HandleFunc("/{$}", gw.ServeRoot)

	publicSrv.Start()

	stack := &testStack{
		t:           t,
		dataDir:     effective.DataDir,
		baseCfg:     cfg,
		runtimeCfg:  runtimeCfg,
		store:       st,
		driver:      driver,
		upstreamLLM: upstreamLLM,
		llmProxy:    llmProxy,
		llmSrv:      llmSrv,
		manager:     manager,
		auth:        authenticator,
		gateway:     gw,
		portal:      portalHandler,
		admin:       adminHandler,
		mux:         publicMux,
		publicSrv:   publicSrv,
		client:      newNoRedirectClient(),
	}

	// Clean up in production shutdown order: public HTTP -> orchestrator -> llmProxy -> store.
	t.Cleanup(func() {
		publicSrv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		manager.Shutdown(ctx)
		driver.CloseAll()
		llmSrv.Close()
		upstreamLLM.srv.Close()
		_ = st.Close()
	})

	return stack
}

func newNoRedirectClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ---------------------------------------------------------------------------
// Fake Upstream LLM Server
// ---------------------------------------------------------------------------

type recordedLLMCall struct {
	Method        string
	Path          string
	Authorization string
	XAPIKey       string
	XGoogAPIKey   string
}

type fakeUpstreamLLM struct {
	srv   *httptest.Server
	mu    sync.Mutex
	calls []recordedLLMCall
}

func newFakeUpstreamLLM() *fakeUpstreamLLM {
	u := &fakeUpstreamLLM{}
	u.srv = httptest.NewServer(http.HandlerFunc(u.handle))
	return u
}

func (u *fakeUpstreamLLM) Calls() []recordedLLMCall {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]recordedLLMCall, len(u.calls))
	copy(out, u.calls)
	return out
}

func (u *fakeUpstreamLLM) LastCall() (recordedLLMCall, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.calls) == 0 {
		return recordedLLMCall{}, false
	}
	return u.calls[len(u.calls)-1], true
}

func (u *fakeUpstreamLLM) handle(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.calls = append(u.calls, recordedLLMCall{
		Method:        r.Method,
		Path:          r.URL.Path,
		Authorization: r.Header.Get("Authorization"),
		XAPIKey:       r.Header.Get("x-api-key"),
		XGoogAPIKey:   r.Header.Get("x-goog-api-key"),
	})
	u.mu.Unlock()

	if strings.Contains(r.Header.Get("Authorization"), "bad-key") || r.Header.Get("x-api-key") == "bad-key" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
		return
	}

	switch {
	case strings.HasSuffix(r.URL.Path, "/models"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat","name":"DeepSeek Chat"},{"id":"deepseek-reasoner","name":"DeepSeek Reasoner"}]}`))
	case strings.HasSuffix(r.URL.Path, "/messages"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":15,"output_tokens":25}}`))
	case r.URL.Query().Get("stream") == "1":
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl_1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl_1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20,\"total_tokens\":30}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl_1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":12,"completion_tokens":18,"total_tokens":30}}`))
	}
}

// ---------------------------------------------------------------------------
// Thread-Safe Stub RuntimeDriver + Fake Guest Server
// ---------------------------------------------------------------------------

// stubDriver intentionally implements ONLY runtime.RuntimeDriver,
// runtime.LogReader, and ClearLogs(string). It deliberately omits
// runtime.DiskUsageReader, runtime.VolumeDeleter, and runtime.HomeArchiver so
// the control plane exercises its real host-filesystem disk walker, contained
// volume deletion, and safe tar.gz archive export/import validation.
type stubDriver struct {
	dataDir string
	seq     atomic.Int64

	mu          sync.Mutex
	servers     map[string]*httptest.Server
	runtimeIDs  map[string]string
	lastSpecs   map[string]runtime.StartSpec
	startCounts map[string]int
	activeTasks map[string]bool
	logs        map[string]string
	csps        map[string]string
}

var (
	_ runtime.RuntimeDriver = (*stubDriver)(nil)
	_ runtime.LogReader     = (*stubDriver)(nil)
)

func newStubDriver(dataDir string) *stubDriver {
	return &stubDriver{
		dataDir:     dataDir,
		servers:     make(map[string]*httptest.Server),
		runtimeIDs:  make(map[string]string),
		lastSpecs:   make(map[string]runtime.StartSpec),
		startCounts: make(map[string]int),
		activeTasks: make(map[string]bool),
		logs:        make(map[string]string),
		csps:        make(map[string]string),
	}
}

func (d *stubDriver) Name() string { return "stub" }

func (d *stubDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	volDir := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	if err := os.MkdirAll(filepath.Join(volDir, ".dsh"), 0o700); err != nil {
		return "", err
	}
	return volDir, nil
}

func (d *stubDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	if err := os.MkdirAll(filepath.Join(spec.VolumePath, ".dsh"), 0o700); err != nil {
		return nil, err
	}

	seq := d.seq.Add(1)
	runtimeID := fmt.Sprintf("stub-%s-%d", spec.TenantID, seq)

	guestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(orchestrator.GatewaySecretHeader) != spec.GatewaySecret {
			http.Error(w, "invalid gateway secret", http.StatusUnauthorized)
			return
		}

		// WebSocket raw hijack echo endpoint
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			line, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(conn, "echo:%s:%s:%s", spec.TenantID, r.URL.Path, line)
			return
		}

		switch r.URL.Path {
		case orchestrator.GuestStatusPath:
			active := d.isActive(spec.TenantID)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(orchestrator.GuestStatus{
				Ready:       true,
				ActiveTasks: active,
				Activity: orchestrator.GuestActivity{
					RunningAgents: boolToInt(active),
				},
			})
		case "/", "/index.html":
			csp := d.getCSP(spec.TenantID)
			if r.URL.Query().Get("csp") == "none" {
				csp = "default-src 'self'; script-src 'none'"
			}
			if csp != "" {
				w.Header().Set("Content-Security-Policy", csp)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("ETag", `"guest-html-etag"`)
			_, _ = fmt.Fprintf(w, "<!doctype html><html><head><title>DSH %s</title></head><body><h1>DSH Workspace for %s</h1></body></html>", spec.TenantID, spec.TenantID)
		case "/gzip-page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = fmt.Fprintf(gz, "<!doctype html><html><body><h1>Gzipped Workspace %s</h1></body></html>", spec.TenantID)
			_ = gz.Close()
		case "/download.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="report.html"`)
			_, _ = w.Write([]byte("<!doctype html><html><body>downloadable report</body></html>"))
		case "/redirect-rel":
			w.Header().Set("Location", "/settings?tab=1")
			w.WriteHeader(http.StatusFound)
		case "/redirect-ext":
			w.Header().Set("Location", "https://example.com/ext")
			w.WriteHeader(http.StatusFound)
		default:
			w.Header().Add("Set-Cookie", "dsh_inner=ok; Domain=internal.local; Path=/; HttpOnly")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":          spec.TenantID,
				"path":            r.URL.Path,
				"host":            r.Host,
				"cookieHeader":    r.Header.Get("Cookie"),
				"authHeader":      r.Header.Get("Authorization"),
				"spoofedHeader":   r.Header.Get("x-dsh-cloud-spoof"),
				"gatewaySecretOK": true,
			})
		}
	}))

	var prevSrv *httptest.Server
	d.mu.Lock()
	prevSrv = d.servers[spec.TenantID]
	d.servers[spec.TenantID] = guestSrv
	d.runtimeIDs[spec.TenantID] = runtimeID
	d.lastSpecs[spec.TenantID] = spec
	d.startCounts[spec.TenantID]++
	if d.logs[spec.TenantID] == "" {
		d.logs[spec.TenantID] = fmt.Sprintf("booted %s runtime=%s\nready\n", spec.TenantID, runtimeID)
	}
	d.mu.Unlock()

	if prevSrv != nil {
		prevSrv.Close()
	}

	addr := guestSrv.Listener.Addr().String()
	return &runtime.InstanceHandle{
		RuntimeID: runtimeID,
		Endpoint:  guestSrv.URL,
		Transport: guestSrv.Client().Transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}, nil
}

func (d *stubDriver) Stop(_ context.Context, tenantID string, _ string, _ time.Duration) error {
	d.mu.Lock()
	srv := d.servers[tenantID]
	delete(d.servers, tenantID)
	delete(d.runtimeIDs, tenantID)
	d.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
	return nil
}

func (d *stubDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]runtime.ManagedInstance, 0, len(d.servers))
	for tenantID, srv := range d.servers {
		out = append(out, runtime.ManagedInstance{
			TenantID:  tenantID,
			RuntimeID: d.runtimeIDs[tenantID],
			Endpoint:  srv.URL,
		})
	}
	return out, nil
}

func (d *stubDriver) ReadLogs(_ context.Context, tenantID string, _ string, _ int) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.logs[tenantID], nil
}

func (d *stubDriver) ClearLogs(tenantID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.logs, tenantID)
}

func (d *stubDriver) CloseAll() {
	d.mu.Lock()
	srvs := make([]*httptest.Server, 0, len(d.servers))
	for id, srv := range d.servers {
		srvs = append(srvs, srv)
		delete(d.servers, id)
		delete(d.runtimeIDs, id)
	}
	d.mu.Unlock()
	for _, srv := range srvs {
		srv.Close()
	}
}

func (d *stubDriver) LastStartSpec(tenantID string) (runtime.StartSpec, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	spec, ok := d.lastSpecs[tenantID]
	return spec, ok
}

func (d *stubDriver) StartCount(tenantID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startCounts[tenantID]
}

func (d *stubDriver) SetActiveTasks(tenantID string, active bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.activeTasks[tenantID] = active
}

func (d *stubDriver) SetLogs(tenantID, content string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.logs[tenantID] = content
}

func (d *stubDriver) SetCSP(tenantID, csp string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.csps[tenantID] = csp
}

func (d *stubDriver) isActive(tenantID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.activeTasks[tenantID]
}

func (d *stubDriver) getCSP(tenantID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.csps[tenantID]; ok {
		return v
	}
	return "default-src 'self'; script-src 'unsafe-inline'"
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// HTTP, Auth, Session & Archive Helpers
// ---------------------------------------------------------------------------

func (s *testStack) url(path string) string {
	return s.publicSrv.URL + path
}

func (s *testStack) doReqErr(method, path string, body io.Reader, headers map[string]string, cookies ...*http.Cookie) (*http.Response, []byte, error) {
	req, err := http.NewRequest(method, s.url(path), body)
	if err != nil {
		return nil, nil, fmt.Errorf("http.NewRequest(%s %s): %w", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("client.Do(%s %s): %w", method, path, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("read body(%s %s): %w", method, path, err)
	}
	return resp, data, nil
}

func (s *testStack) doReq(method, path string, body io.Reader, headers map[string]string, cookies ...*http.Cookie) (*http.Response, []byte) {
	s.t.Helper()
	resp, data, err := s.doReqErr(method, path, body, headers, cookies...)
	if err != nil {
		s.t.Fatal(err)
	}
	return resp, data
}

func (s *testStack) doJSONErr(method, path string, payload any, headers map[string]string, cookies ...*http.Cookie) (*http.Response, []byte, error) {
	var body io.Reader
	hdrs := make(map[string]string, len(headers)+2)
	for k, v := range headers {
		hdrs[k] = v
	}
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("json.Marshal: %w", err)
		}
		body = bytes.NewReader(raw)
		hdrs["Content-Type"] = "application/json"
	}
	if _, ok := hdrs["Accept"]; !ok {
		hdrs["Accept"] = "application/json"
	}
	return s.doReqErr(method, path, body, hdrs, cookies...)
}

func (s *testStack) doJSON(method, path string, payload any, headers map[string]string, cookies ...*http.Cookie) (*http.Response, []byte) {
	s.t.Helper()
	resp, data, err := s.doJSONErr(method, path, payload, headers, cookies...)
	if err != nil {
		s.t.Fatal(err)
	}
	return resp, data
}

func (s *testStack) adminHeaders() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + defaultAdminToken,
	}
}

func (s *testStack) adminLoginCookie() *http.Cookie {
	s.t.Helper()
	resp, body := s.doJSON(http.MethodPost, "/admin/login", map[string]any{
		"username": defaultAdminUser,
		"password": defaultAdminPass,
	}, nil)
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("POST /admin/login status=%d body=%s", resp.StatusCode, string(body))
	}
	c := findCookie(resp, auth.AdminCookieName)
	if c == nil || c.Value == "" {
		s.t.Fatalf("POST /admin/login missing %s cookie", auth.AdminCookieName)
	}
	return c
}

func (s *testStack) registerUser(username, password string) *http.Cookie {
	s.t.Helper()
	resp, body := s.doJSON(http.MethodPost, "/auth/register", map[string]any{
		"username":        username,
		"displayName":     strings.ToUpper(username[:1]) + username[1:],
		"email":           username + "@example.com",
		"password":        password,
		"confirmPassword": password,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		s.t.Fatalf("POST /auth/register(%s) status=%d body=%s", username, resp.StatusCode, string(body))
	}
	c := findCookie(resp, auth.SessionCookieName)
	if c == nil || c.Value == "" {
		s.t.Fatalf("POST /auth/register(%s) missing %s cookie", username, auth.SessionCookieName)
	}
	return c
}

func (s *testStack) loginUser(username, password string, remember bool) (*http.Response, []byte, *http.Cookie) {
	s.t.Helper()
	resp, body := s.doJSON(http.MethodPost, "/auth/login", map[string]any{
		"username":   username,
		"password":   password,
		"rememberMe": remember,
	}, nil)
	return resp, body, findCookie(resp, auth.SessionCookieName)
}

// seedUserWithSession creates a real user + bound tenant + DB session using
// the cached Argon2id hash of defaultUserPassword to keep non-auth tests fast.
func (s *testStack) seedUserWithSession(username string, mustChange bool) (*http.Cookie, store.UserSessionRecord, string) {
	s.t.Helper()
	ctx := context.Background()
	tenantRec, err := s.manager.PrepareTenantRecord(ctx, username, nil, nil)
	if err != nil {
		s.t.Fatalf("PrepareTenantRecord(%s): %v", username, err)
	}
	_, err = s.store.CreateUserWithTenant(ctx, store.UserRecord{
		Username:           username,
		DisplayName:        strings.ToUpper(username[:1]) + username[1:],
		Email:              username + "@example.com",
		PasswordHash:       getSharedPasswordHash(s.t),
		Status:             store.UserActive,
		MustChangePassword: mustChange,
	}, tenantRec, false)
	if err != nil {
		s.t.Fatalf("CreateUserWithTenant(%s): %v", username, err)
	}
	rawTok, sess, err := s.auth.CreateUserSession(ctx, username, "e2e-agent", "127.0.0.1", false)
	if err != nil {
		s.t.Fatalf("CreateUserSession(%s): %v", username, err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: rawTok}, sess, rawTok
}

func (s *testStack) waitUntilRunning(tenantID string, timeout time.Duration) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, ok := s.manager.GetRunning(tenantID); ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.t.Fatalf("tenant %q did not reach running state within %s", tenantID, timeout)
}

func (s *testStack) tenantDshDir(tenantID string) string {
	return filepath.Join(s.dataDir, "tenants", tenantID, "home", ".dsh")
}

func (s *testStack) dialTenantWSErr(path string, cookie *http.Cookie, extraHeaders map[string]string) (net.Conn, *bufio.Reader, string, error) {
	addr := s.publicSrv.Listener.Addr().String()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return nil, nil, "", fmt.Errorf("dial ws %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", addr)
	reqBuf.WriteString("Connection: Upgrade\r\n")
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	reqBuf.WriteString("Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n")
	if cookie != nil {
		fmt.Fprintf(&reqBuf, "Cookie: %s=%s\r\n", cookie.Name, cookie.Value)
	}
	for k, v := range extraHeaders {
		fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
	}
	reqBuf.WriteString("\r\n")

	if _, err := conn.Write([]byte(reqBuf.String())); err != nil {
		_ = conn.Close()
		return nil, nil, "", fmt.Errorf("write ws upgrade: %w", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil, "", fmt.Errorf("read ws status line: %w", err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			return nil, nil, "", fmt.Errorf("read ws headers: %w", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	return conn, br, strings.TrimSpace(statusLine), nil
}

func (s *testStack) dialTenantWS(path string, cookie *http.Cookie, extraHeaders map[string]string) (net.Conn, *bufio.Reader, string) {
	s.t.Helper()
	conn, br, statusLine, err := s.dialTenantWSErr(path, cookie, extraHeaders)
	if err != nil {
		s.t.Fatal(err)
	}
	return conn, br, statusLine
}

func findCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func decodeJSON[T any](t *testing.T, body []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("json.Unmarshal failed: %v\nbody: %s", err, string(body))
	}
	return out
}

func requireStatus(t *testing.T, resp *http.Response, body []byte, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("HTTP %s %s: got status %d, want %d; body=%s",
			resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, want, string(body))
	}
}

type tarEntry struct {
	Name     string
	Typeflag byte
	Body     []byte
	Linkname string
	Mode     int64
}

func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		t.Fatalf("gzip.NewWriterLevel: %v", err)
	}
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		tf := e.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		mode := e.Mode
		if mode == 0 {
			if tf == tar.TypeDir {
				mode = 0o700
			} else {
				mode = 0o600
			}
		}
		hdr := &tar.Header{
			Name:     e.Name,
			Typeflag: tf,
			Mode:     mode,
			Size:     int64(len(e.Body)),
			Linkname: e.Linkname,
			ModTime:  time.Now().UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar WriteHeader(%s): %v", e.Name, err)
		}
		if tf == tar.TypeReg && len(e.Body) > 0 {
			if _, err := tw.Write(e.Body); err != nil {
				t.Fatalf("tar Write(%s): %v", e.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

func readTarGzEntries(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar Next: %v", err)
		}
		if hdr.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("tar ReadAll(%s): %v", hdr.Name, err)
			}
			out[hdr.Name] = content
		}
	}
	return out
}
