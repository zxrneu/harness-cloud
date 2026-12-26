package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

type htmlStubDriver struct {
	dataDir string
	servers map[string]*httptest.Server
}

func (d *htmlStubDriver) Name() string { return "htmlstub" }

func (d *htmlStubDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	dir := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	_ = os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700)
	return dir, nil
}

func (d *htmlStubDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == orchestrator.GuestStatusPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false}`))
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'nonce-abc'")
			_, _ = w.Write([]byte("<!doctype html><html><body><div id='app'>DSH</div></body></html>"))
		case "/gzip-page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Encoding", "gzip")
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			_, _ = gz.Write([]byte("<html><body><h1>Gzipped DSH</h1></body></html>"))
			_ = gz.Close()
			_, _ = w.Write(buf.Bytes())
		case "/download.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="export.html"`)
			_, _ = w.Write([]byte("<html><body>Downloadable</body></html>"))
		case "/api/ping":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	if d.servers == nil {
		d.servers = make(map[string]*httptest.Server)
	}
	d.servers[spec.TenantID] = srv
	addr := srv.Listener.Addr().String()
	return &runtime.InstanceHandle{
		RuntimeID: "rt-" + spec.TenantID,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}, nil
}

func (d *htmlStubDriver) Stop(_ context.Context, tenantID string, _ string, _ time.Duration) error {
	if srv := d.servers[tenantID]; srv != nil {
		srv.Close()
		delete(d.servers, tenantID)
	}
	return nil
}

func (d *htmlStubDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestGatewayWorkspaceShellInjectionAssetsAndWakingPage(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &htmlStubDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	proxy.RegisterAssets(mux)
	mux.HandleFunc("/u/", proxy.ServeTenant)

	// 1. Static asset serves workspace-shell.js with ETag / 304 support.
	reqAsset := httptest.NewRequest(http.MethodGet, workspaceShellAssetPath+"?v="+workspaceShellVersion, nil)
	recAsset := httptest.NewRecorder()
	mux.ServeHTTP(recAsset, reqAsset)
	if recAsset.Code != http.StatusOK || !strings.Contains(recAsset.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("expected 200 JS asset, got %d ct=%q", recAsset.Code, recAsset.Header().Get("Content-Type"))
	}
	if !strings.Contains(recAsset.Body.String(), "dsh-cloud-shell") {
		t.Fatal("expected workspace-shell.js body to define dsh-cloud-shell")
	}
	req304 := httptest.NewRequest(http.MethodGet, workspaceShellAssetPath, nil)
	req304.Header.Set("If-None-Match", recAsset.Header().Get("ETag"))
	rec304 := httptest.NewRecorder()
	mux.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304 for matching ETag, got %d", rec304.Code)
	}

	// 2. Stopped instance top-level HTML returns upgraded waking page with /account and /auth/logout.
	reqWake := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	reqWake.Header.Set("Accept", "text/html")
	reqWake.Header.Set("Authorization", "Bearer "+tok)
	recWake := httptest.NewRecorder()
	mux.ServeHTTP(recWake, reqWake)
	if recWake.Code != http.StatusOK {
		t.Fatalf("expected 200 waking page, got %d", recWake.Code)
	}
	wakeBody := recWake.Body.String()
	for _, want := range []string{"/account", "/auth/logout", "dsh-cloud-color-scheme", "正在唤醒"} {
		if !strings.Contains(wakeBody, want) {
			t.Fatalf("waking page missing %q", want)
		}
	}

	// Wait until async boot triggered by waking page completes.
	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}

	// 3. Running instance top-level HTML gets shell script injected and CSP script-src relaxed.
	reqHTML := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	reqHTML.Header.Set("Accept", "text/html")
	reqHTML.Header.Set("Authorization", "Bearer "+tok)
	recHTML := httptest.NewRecorder()
	mux.ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("expected 200 proxied HTML, got %d", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	if !strings.Contains(htmlBody, workspaceShellScriptID) || !strings.Contains(htmlBody, `data-tenant="alice"`) {
		t.Fatalf("expected shell script injected in HTML, got: %s", htmlBody)
	}
	if !strings.Contains(recHTML.Header().Get("Content-Security-Policy"), "'self'") {
		t.Fatalf("expected CSP script-src to include 'self', got: %q", recHTML.Header().Get("Content-Security-Policy"))
	}

	// 4. Gzipped HTML response is cleanly decompressed and injected.
	reqGz := httptest.NewRequest(http.MethodGet, "/u/alice/gzip-page", nil)
	reqGz.Header.Set("Accept", "text/html")
	reqGz.Header.Set("Authorization", "Bearer "+tok)
	recGz := httptest.NewRecorder()
	mux.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusOK || recGz.Header().Get("Content-Encoding") != "" {
		t.Fatalf("expected decompressed 200 gzip HTML, got %d enc=%q", recGz.Code, recGz.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(recGz.Body.String(), workspaceShellScriptID) || !strings.Contains(recGz.Body.String(), "Gzipped DSH") {
		t.Fatalf("expected shell injected into gzipped HTML, got: %s", recGz.Body.String())
	}

	// 5. Attachment download HTML and JSON API responses must NOT be injected.
	reqDl := httptest.NewRequest(http.MethodGet, "/u/alice/download.html", nil)
	reqDl.Header.Set("Accept", "text/html")
	reqDl.Header.Set("Authorization", "Bearer "+tok)
	recDl := httptest.NewRecorder()
	mux.ServeHTTP(recDl, reqDl)
	if strings.Contains(recDl.Body.String(), workspaceShellScriptID) {
		t.Fatal("attachment download HTML must not be injected")
	}

	reqAPI := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	reqAPI.Header.Set("Accept", "text/html,application/json")
	reqAPI.Header.Set("Authorization", "Bearer "+tok)
	recAPI := httptest.NewRecorder()
	mux.ServeHTTP(recAPI, reqAPI)
	if strings.Contains(recAPI.Body.String(), workspaceShellScriptID) {
		t.Fatal("API JSON response must not be injected")
	}

	// 6. Disabling workspaceShellEnabled stops injection immediately.
	proxy.SetWorkspaceShellEnabled(false)
	recOff := httptest.NewRecorder()
	mux.ServeHTTP(recOff, reqHTML)
	if strings.Contains(recOff.Body.String(), workspaceShellScriptID) {
		t.Fatal("expected no injection when workspaceShellEnabled=false")
	}
}

func TestShellAssetsEdgeCases(t *testing.T) {
	// 1. Weak and multi-ETag matching.
	if !matchesETag(`"other", W/`+workspaceShellETag, workspaceShellETag) {
		t.Fatal("expected weak ETag inside comma-separated If-None-Match to match")
	}
	if matchesETag(`"different"`, workspaceShellETag) {
		t.Fatal("expected non-matching ETag to return false")
	}

	// 2. Malformed gzip response passes through without losing consumed header bytes.
	rawCorrupt := []byte("NOT-REAL-GZIP-PAYLOAD-1234567890")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":     []string{"text/html; charset=utf-8"},
			"Content-Encoding": []string{"gzip"},
		},
		Body: io.NopCloser(bytes.NewReader(rawCorrupt)),
	}
	if err := maybeInjectWorkspaceShell(resp, "alice"); err != nil {
		t.Fatalf("maybeInjectWorkspaceShell unexpected error: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll restored body: %v", err)
	}
	if !bytes.Equal(got, rawCorrupt) {
		t.Fatalf("malformed gzip body was truncated: got %q want %q", string(got), string(rawCorrupt))
	}

	// 3. CSP relaxation removes 'none' from script-src and adds script-src when default-src blocks 'self'.
	h1 := http.Header{"Content-Security-Policy": []string{"script-src 'none'"}}
	relaxCSPForSameOriginScript(h1)
	if got := h1.Get("Content-Security-Policy"); strings.Contains(got, "'none'") || !strings.Contains(got, "'self'") {
		t.Fatalf("expected 'none' replaced with 'self', got %q", got)
	}

	h2 := http.Header{"Content-Security-Policy": []string{"default-src 'none'; img-src 'self'"}}
	relaxCSPForSameOriginScript(h2)
	if got := h2.Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'self'") {
		t.Fatalf("expected script-src 'self' appended when default-src blocks self, got %q", got)
	}
}

