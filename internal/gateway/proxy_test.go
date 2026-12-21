package gateway

import (
	"bufio"
	"context"
	"encoding/json"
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

type proxyTestDriver struct {
	dataDir string
	servers map[string]*httptest.Server
}

func (d *proxyTestDriver) Name() string { return "test" }

func (d *proxyTestDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	dir := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	_ = os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700)
	return dir, nil
}

func (d *proxyTestDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == orchestrator.GuestStatusPath {
			if r.Header.Get(orchestrator.GatewaySecretHeader) != spec.GatewaySecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(orchestrator.GuestStatus{Ready: true})
			return
		}
		if r.Header.Get(orchestrator.GatewaySecretHeader) != spec.GatewaySecret {
			http.Error(w, "bad gateway secret", http.StatusUnauthorized)
			return
		}
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
			line, _ := rw.ReadString('\n')
			_, _ = rw.WriteString("echo:" + r.URL.Path + ":auth=" + r.Header.Get("Authorization") + ":cookie=" + r.Header.Get("Cookie") + ":" + line)
			_ = rw.Flush()
			return
		}
		if r.URL.Path == "/redirect-rel" {
			w.Header().Set("Location", "/settings?tab=1")
			w.WriteHeader(http.StatusFound)
			return
		}
		if r.URL.Path == "/redirect-abs" {
			w.Header().Set("Location", "https://external.example.com/docs")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Add("Set-Cookie", "dsh_inner=1; Path=/; HttpOnly")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"path":           r.URL.Path,
			"host":           r.Host,
			"spoofedRemoved": r.Header.Get("x-dsh-cloud-spoof") == "",
			"authHeader":     r.Header.Get("Authorization"),
			"cookieHeader":   r.Header.Get("Cookie"),
		})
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

func (d *proxyTestDriver) Stop(_ context.Context, tenantID string, _ string, _ time.Duration) error {
	if srv := d.servers[tenantID]; srv != nil {
		srv.Close()
		delete(d.servers, tenantID)
	}
	return nil
}

func (d *proxyTestDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestGatewayRoutingTenantIsolationCookieRewriteAndWebSocket(t *testing.T) {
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
	drv := &proxyTestDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret, AllowDevLogin: true})
	aliceTok, _, _ := authenticator.IssueSessionToken("alice", "alice")

	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)
	gwSrv := httptest.NewServer(mux)
	defer gwSrv.Close()

	// 1. Cross-tenant access must return 403 Forbidden.
	reqCross := httptest.NewRequest(http.MethodGet, "/u/bob/api/ping", nil)
	reqCross.Header.Set("Authorization", "Bearer "+aliceTok)
	recCross := httptest.NewRecorder()
	mux.ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for alice accessing /u/bob/, got %d", recCross.Code)
	}

	// 2. Bare /u/alice redirects 302 -> /u/alice/.
	reqBare := httptest.NewRequest(http.MethodGet, "/u/alice", nil)
	reqBare.Header.Set("Authorization", "Bearer "+aliceTok)
	recBare := httptest.NewRecorder()
	mux.ServeHTTP(recBare, reqBare)
	if recBare.Code != http.StatusFound || recBare.Header().Get("Location") != "/u/alice/" {
		t.Fatalf("expected 302 to /u/alice/, got %d loc=%q", recBare.Code, recBare.Header().Get("Location"))
	}

	// 3. Cold-start top-level HTML returns waking page immediately.
	reqWake := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	reqWake.Header.Set("Authorization", "Bearer "+aliceTok)
	reqWake.Header.Set("Accept", "text/html")
	recWake := httptest.NewRecorder()
	mux.ServeHTTP(recWake, reqWake)
	if recWake.Code != http.StatusOK || !strings.Contains(recWake.Body.String(), "Waking your DeepSeek Harness workspace") {
		t.Fatalf("expected waking HTML page, got %d body=%q", recWake.Code, recWake.Body.String())
	}

	// 4. API call blocks until ready, strips /u/alice, scrubs spoofed x-dsh-cloud-* headers,
	// strips Authorization and platform session/admin cookies, and rewrites Set-Cookie.
	reqAPI := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	reqAPI.Host = "cloud.example.com"
	reqAPI.Header.Set("Authorization", "Bearer "+aliceTok)
	reqAPI.Header.Set("Cookie", auth.SessionCookieName+"="+aliceTok+"; "+auth.AdminCookieName+"=admin-secret-jwt; dsh_inner=keepme")
	reqAPI.Header.Set("x-dsh-cloud-spoof", "evil")
	reqAPI.Header.Set(orchestrator.GatewaySecretHeader, "evil-secret")
	recAPI := httptest.NewRecorder()
	mux.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK {
		t.Fatalf("expected 200 for /u/alice/api/ping, got %d: %s", recAPI.Code, recAPI.Body.String())
	}
	var payload struct {
		Path           string `json:"path"`
		Host           string `json:"host"`
		SpoofedRemoved bool   `json:"spoofedRemoved"`
		AuthHeader     string `json:"authHeader"`
		CookieHeader   string `json:"cookieHeader"`
	}
	if err := json.Unmarshal(recAPI.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Path != "/api/ping" || payload.Host != "cloud.example.com" || !payload.SpoofedRemoved {
		t.Fatalf("unexpected proxied payload: %+v", payload)
	}
	if payload.AuthHeader != "" {
		t.Fatalf("expected Authorization header stripped before reaching tenant, got %q", payload.AuthHeader)
	}
	if payload.CookieHeader != "dsh_inner=keepme" {
		t.Fatalf("expected only upstream cookie preserved (platform cookies stripped), got %q", payload.CookieHeader)
	}
	sc := recAPI.Header().Get("Set-Cookie")
	if !strings.Contains(sc, "Path=/u/alice/") || !strings.Contains(sc, "Secure") {
		t.Fatalf("expected rewritten Set-Cookie with Path=/u/alice/ and Secure, got %q", sc)
	}

	// 4b. Upstream root-relative redirects are scoped inside /u/alice/; external redirects stay untouched.
	reqRedir := httptest.NewRequest(http.MethodGet, "/u/alice/redirect-rel", nil)
	reqRedir.Header.Set("Authorization", "Bearer "+aliceTok)
	recRedir := httptest.NewRecorder()
	mux.ServeHTTP(recRedir, reqRedir)
	if recRedir.Code != http.StatusFound || recRedir.Header().Get("Location") != "/u/alice/settings?tab=1" {
		t.Fatalf("expected rewritten Location /u/alice/settings?tab=1, got %d loc=%q", recRedir.Code, recRedir.Header().Get("Location"))
	}

	reqRedirAbs := httptest.NewRequest(http.MethodGet, "/u/alice/redirect-abs", nil)
	reqRedirAbs.Header.Set("Authorization", "Bearer "+aliceTok)
	recRedirAbs := httptest.NewRecorder()
	mux.ServeHTTP(recRedirAbs, reqRedirAbs)
	if recRedirAbs.Code != http.StatusFound || recRedirAbs.Header().Get("Location") != "https://external.example.com/docs" {
		t.Fatalf("expected external Location unchanged, got %d loc=%q", recRedirAbs.Code, recRedirAbs.Header().Get("Location"))
	}

	// 5. Raw WebSocket upgrade tunnels /u/alice/api/remote.mux -> /api/remote.mux and strips platform credentials.
	conn, err := net.DialTimeout("tcp", gwSrv.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET /u/alice/api/remote.mux HTTP/1.1\r\nHost: cloud.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nAuthorization: Bearer "+aliceTok+"\r\nCookie: "+auth.AdminCookieName+"=secret; dsh_inner=ws1\r\n\r\n")
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 upgrade, got %q err=%v", statusLine, err)
	}
	for {
		line, _ := br.ReadString('\n')
		if line == "\r\n" || line == "" {
			break
		}
	}
	_, _ = io.WriteString(conn, "hello\n")
	echo, err := br.ReadString('\n')
	if err != nil || echo != "echo:/api/remote.mux:auth=:cookie=dsh_inner=ws1:hello\n" {
		t.Fatalf("unexpected websocket tunnel echo: %q err=%v", echo, err)
	}
}
