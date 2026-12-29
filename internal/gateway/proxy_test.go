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

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type proxyTestDriver struct {
	dataDir       string
	upstreamHost  string
	servers       map[string]*httptest.Server
	customHandler http.HandlerFunc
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
		if d.customHandler != nil {
			d.customHandler(w, r)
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
			"origin":         r.Header.Get("Origin"),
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
		RuntimeID:    "rt-" + spec.TenantID,
		Endpoint:     srv.URL,
		UpstreamHost: d.upstreamHost,
		Transport:    srv.Client().Transport,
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

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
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
	if recWake.Code != http.StatusOK || !strings.Contains(recWake.Body.String(), "正在唤醒你的 DeepSeek Harness 工作区") {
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

	// 6. Direct browser access to internal /_dsh_cloud/status probe is blocked (404).
	reqProbe := httptest.NewRequest(http.MethodGet, "/u/alice/_dsh_cloud/status", nil)
	reqProbe.Header.Set("Authorization", "Bearer "+aliceTok)
	recProbe := httptest.NewRecorder()
	mux.ServeHTTP(recProbe, reqProbe)
	if recProbe.Code != http.StatusNotFound {
		t.Fatalf("expected 404 blocking /u/alice/_dsh_cloud/status, got %d", recProbe.Code)
	}

	// 7. Cross-origin WebSocket upgrade (CSWSH) is rejected with 403.
	reqWSCSWSH := httptest.NewRequest(http.MethodGet, "/u/alice/api/remote.mux", nil)
	reqWSCSWSH.Host = "cloud.example.com"
	reqWSCSWSH.Header.Set("Connection", "Upgrade")
	reqWSCSWSH.Header.Set("Upgrade", "websocket")
	reqWSCSWSH.Header.Set("Origin", "https://evil.example.com")
	reqWSCSWSH.Header.Set("Authorization", "Bearer "+aliceTok)
	recWSCSWSH := httptest.NewRecorder()
	mux.ServeHTTP(recWSCSWSH, reqWSCSWSH)
	if recWSCSWSH.Code != http.StatusForbidden {
		t.Fatalf("expected 403 rejecting cross-origin WebSocket upgrade, got %d", recWSCSWSH.Code)
	}

	// 8. rewriteSetCookies drops platform cookies and strips Domain attributes.
	hdr := make(http.Header)
	hdr.Add("Set-Cookie", auth.SessionCookieName+"=evil; Path=/")
	hdr.Add("Set-Cookie", auth.AdminCookieName+"=evil; Path=/")
	hdr.Add("Set-Cookie", "app_tok=ok; Domain=.example.com; Path=/; HttpOnly")
	rewriteSetCookies(hdr, "/u/alice/", true)
	gotCookies := hdr.Values("Set-Cookie")
	if len(gotCookies) != 1 {
		t.Fatalf("expected only 1 safe cookie preserved, got %v", gotCookies)
	}
	if strings.Contains(strings.ToLower(gotCookies[0]), "domain=") || !strings.Contains(gotCookies[0], "Path=/u/alice/") || !strings.Contains(gotCookies[0], "Secure") {
		t.Fatalf("unexpected rewritten cookie: %q", gotCookies[0])
	}

	// 9. When the tenant's upstream server dies unexpectedly, gateway triggers eviction so the next request recovers cleanly.
	drv.servers["alice"].Close()
	reqDead := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	reqDead.Host = "cloud.example.com"
	reqDead.Header.Set("Authorization", "Bearer "+aliceTok)
	recDead := httptest.NewRecorder()
	mux.ServeHTTP(recDead, reqDead)
	if recDead.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 against crashed upstream, got %d", recDead.Code)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, running := mgr.GetRunning("alice"); !running {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, running := mgr.GetRunning("alice"); running {
		t.Fatal("expected crashed tenant instance to be auto-evicted from manager")
	}
	reqRecover := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	reqRecover.Host = "cloud.example.com"
	reqRecover.Header.Set("Authorization", "Bearer "+aliceTok)
	recRecover := httptest.NewRecorder()
	mux.ServeHTTP(recRecover, reqRecover)
	if recRecover.Code != http.StatusOK {
		t.Fatalf("expected 200 after automatic recovery of crashed tenant, got %d: %s", recRecover.Code, recRecover.Body.String())
	}
}

func TestWSFrameActivityTrackerIgnoresPingPongAndTracksData(t *testing.T) {
	// Server -> client: 101 upgrade header followed by Ping (0x89), Close (0x88), and Text (0x81).
	srv := newWSFrameActivityTracker(true)
	upgrade := []byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	if srv.feed(upgrade) {
		t.Fatal("101 upgrade response header must not count as WS data activity")
	}
	// Empty Ping frame (0x89 0x00) and Ping with 4-byte payload (0x89 0x04 "ping")
	if srv.feed([]byte{0x89, 0x00}) {
		t.Fatal("empty server Ping control frame must not count as activity")
	}
	if srv.feed([]byte{0x89, 0x04, 'p', 'i', 'n', 'g'}) {
		t.Fatal("server Ping with payload must not count as activity")
	}
	// Close control frame (0x88 0x02 0x03 0xe8)
	if srv.feed([]byte{0x88, 0x02, 0x03, 0xe8}) {
		t.Fatal("Close control frame must not count as activity")
	}
	// Text data frame (0x81 0x02 "hi") split byte-by-byte across chunks
	if !srv.feed([]byte{0x81}) {
		t.Fatal("Text data frame header must count as activity")
	}
	if srv.feed([]byte{0x02}) {
		t.Fatal("length byte alone before payload has no extra activity")
	}
	if !srv.feed([]byte{'h', 'i'}) {
		t.Fatal("Text data frame payload must count as activity")
	}
	// Subsequent Ping after data frame must again NOT count as activity.
	if srv.feed([]byte{0x89, 0x00}) {
		t.Fatal("Ping following a data frame must not count as activity")
	}

	// Client -> server: masked Pong (0x8A 0x80 + 4-byte mask) and masked Pong with payload
	cli := newWSFrameActivityTracker(false)
	if cli.feed([]byte{0x8a, 0x80, 0x11, 0x22, 0x33, 0x44}) {
		t.Fatal("empty masked client Pong must not count as activity")
	}
	if cli.feed([]byte{0x8a, 0x84, 0x11, 0x22, 0x33, 0x44, 0xaa, 0xbb, 0xcc, 0xdd}) {
		t.Fatal("masked client Pong with payload must not count as activity")
	}
	// Masked 16-bit extended-length Binary data frame (126 bytes payload)
	frame := make([]byte, 2+2+4+126)
	frame[0] = 0x82 // FIN + Binary
	frame[1] = 0x80 | 126
	frame[2] = 0x00
	frame[3] = 126
	if !cli.feed(frame) {
		t.Fatal("masked extended-length Binary data frame must count as activity")
	}
	// Pong immediately after extended-length data frame must NOT count as activity.
	if cli.feed([]byte{0x8a, 0x80, 0xde, 0xad, 0xbe, 0xef}) {
		t.Fatal("Pong after extended-length data frame must not count as activity")
	}
}

func TestWebSocketUpgradeDoesNotWakeStoppedInstance(t *testing.T) {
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

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	aliceTok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)

	reqWS := httptest.NewRequest(http.MethodGet, "/u/alice/api/remote.mux", nil)
	reqWS.Host = "cloud.example.com"
	reqWS.Header.Set("Connection", "Upgrade")
	reqWS.Header.Set("Upgrade", "websocket")
	reqWS.Header.Set("Authorization", "Bearer "+aliceTok)
	recWS := httptest.NewRecorder()
	mux.ServeHTTP(recWS, reqWS)

	if recWS.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for WebSocket upgrade to stopped instance, got %d", recWS.Code)
	}
	if _, running := mgr.GetRunning("alice"); running {
		t.Fatal("WebSocket upgrade to stopped instance must not wake the tenant")
	}
}

func TestGatewayAuthNextRedirectAndForcePasswordChange(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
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

	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
		SessionTTL:    time.Hour,
	})
	proxy := NewProxy(authenticator, mgr, false, 5*time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)
	mux.HandleFunc("/", proxy.ServeRoot)

	// 1. Unauthenticated HTML request preserves safe next query param.
	unauthReq := httptest.NewRequest(http.MethodGet, "/u/alice/chat?id=42", nil)
	unauthReq.Header.Set("Accept", "text/html")
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusFound || unauthRec.Header().Get("Location") != "/auth/login?next=%2Fu%2Falice%2Fchat%3Fid%3D42" {
		t.Fatalf("expected 302 with next param, got %d loc=%q", unauthRec.Code, unauthRec.Header().Get("Location"))
	}

	// 2. User with must_change_password=true is forced to /account on HTML and 403 on API.
	hash, _ := auth.HashPassword("temp-password-123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:           "alice",
		PasswordHash:       hash,
		Status:             store.UserActive,
		MustChangePassword: true,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rawTok, _, err := authenticator.CreateUserSession(context.Background(), "alice", "TestAgent", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}

	htmlReq := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	htmlReq.Header.Set("Accept", "text/html")
	htmlReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: rawTok})
	htmlRec := httptest.NewRecorder()
	mux.ServeHTTP(htmlRec, htmlReq)
	if htmlRec.Code != http.StatusFound || htmlRec.Header().Get("Location") != "/account?forcePasswordChange=1" {
		t.Fatalf("expected 302 to /account?forcePasswordChange=1, got %d loc=%q", htmlRec.Code, htmlRec.Header().Get("Location"))
	}

	apiReq := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	apiReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: rawTok})
	apiRec := httptest.NewRecorder()
	mux.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mustChangePassword API request, got %d", apiRec.Code)
	}
}

func TestGatewayWebSocketUpgradeDoesNotSlideSessionExpiry(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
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

	authenticator := auth.New(auth.Options{
		SigningSecret:      cfg.AuthSigningSecret,
		Store:              st,
		SessionTTL:         10 * time.Minute,
		RememberSessionTTL: time.Hour,
	})
	hash, _ := auth.HashPassword("password123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:     "alice",
		PasswordHash: hash,
		Status:       store.UserActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rawTok, sess, err := authenticator.CreateUserSession(context.Background(), "alice", "UA", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	nearExpiry := time.Now().UTC().Add(3 * time.Minute)
	if err := st.TouchSession(context.Background(), sess.SessionID, time.Now().UTC().Add(-7*time.Minute), &nearExpiry); err != nil {
		t.Fatalf("TouchSession seed: %v", err)
	}

	proxy := NewProxy(authenticator, mgr, false, 5*time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)

	// WebSocket upgrade must not slide DB expires_at (since hijacked WS responses drop w.Header Set-Cookie).
	wsReq := httptest.NewRequest(http.MethodGet, "/u/alice/api/remote.mux", nil)
	wsReq.Host = "127.0.0.1:8090"
	wsReq.Header.Set("Connection", "Upgrade")
	wsReq.Header.Set("Upgrade", "websocket")
	wsReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: rawTok})
	wsRec := httptest.NewRecorder()
	mux.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for stopped WS upgrade, got %d", wsRec.Code)
	}
	afterWS, err := st.LookupSessionByTokenHash(context.Background(), auth.HashSessionToken(rawTok))
	if err != nil {
		t.Fatalf("LookupSessionByTokenHash: %v", err)
	}
	if afterWS.Session.ExpiresAt.Sub(nearExpiry).Abs() > time.Second {
		t.Fatalf("WebSocket upgrade must not slide DB expires_at: got %v want ~%v", afterWS.Session.ExpiresAt, nearExpiry)
	}

	// Normal HTTP request slides DB expires_at and returns refreshed Set-Cookie.
	httpReq := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	httpReq.Header.Set("Accept", "text/html")
	httpReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: rawTok})
	httpRec := httptest.NewRecorder()
	mux.ServeHTTP(httpRec, httpReq)
	if httpRec.Code != http.StatusOK {
		t.Fatalf("expected 200 waking HTML, got %d", httpRec.Code)
	}
	afterHTTP, err := st.LookupSessionByTokenHash(context.Background(), auth.HashSessionToken(rawTok))
	if err != nil {
		t.Fatalf("LookupSessionByTokenHash after HTTP: %v", err)
	}
	if time.Until(afterHTTP.Session.ExpiresAt) < 8*time.Minute {
		t.Fatalf("expected HTTP request to slide DB expires_at, got %v", time.Until(afterHTTP.Session.ExpiresAt))
	}
	if len(httpRec.Result().Cookies()) == 0 {
		t.Fatal("expected HTTP response to emit refreshed Set-Cookie")
	}
}

func TestGatewayUpstreamHostRewritesHostOriginAndBlocksCrossSite(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &proxyTestDriver{
		dataDir:      dir,
		upstreamHost: "3080-sb123.cube.app",
	}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, err := authenticator.IssueSessionToken("alice", "alice")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}

	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)
	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)

	// Same-origin browser request rewrites Host and Origin to match UpstreamHost.
	reqOK := httptest.NewRequest(http.MethodPost, "/u/alice/api/ping", nil)
	reqOK.Host = "cloud.example.com"
	reqOK.Header.Set("Authorization", "Bearer "+tok)
	reqOK.Header.Set("Origin", "https://cloud.example.com")
	recOK := httptest.NewRecorder()
	mux.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for same-origin UpstreamHost request, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var payload struct {
		Host   string `json:"host"`
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Host != "3080-sb123.cube.app" || payload.Origin != "http://3080-sb123.cube.app" {
		t.Fatalf("expected rewritten Host/Origin, got host=%q origin=%q", payload.Host, payload.Origin)
	}

	// Cross-origin request MUST be rejected at the outer gateway edge before rewriting Origin.
	reqCross := httptest.NewRequest(http.MethodPost, "/u/alice/api/ping", nil)
	reqCross.Host = "cloud.example.com"
	reqCross.Header.Set("Authorization", "Bearer "+tok)
	reqCross.Header.Set("Origin", "https://evil.example.com")
	recCross := httptest.NewRecorder()
	mux.ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin request with UpstreamHost, got %d", recCross.Code)
	}
}

func TestPassiveBackgroundPollsDoNotWakeOrTouchTraffic(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.BootTimeout = 5 * time.Second
	cfg.IdleTimeout = 40 * time.Millisecond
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

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	aliceTok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)

	passiveCases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/u/alice/api/experimental-inspector/bootstrap"},
		{http.MethodHead, "/u/alice/api/experimental-inspector/bootstrap"},
		{http.MethodPost, "/u/alice/api/account/getNotifications"},
		{http.MethodPost, "/u/alice/api/remoteConnection/pairingRequests"},
		{http.MethodPost, "/u/alice/api/remoteConnection/status"},
	}

	// 1. Stopped instance: passive background polls return 503 and must NOT wake the instance.
	for _, tc := range passiveCases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = "cloud.example.com"
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s on stopped instance: expected 503, got %d", tc.method, tc.path, rec.Code)
		}
		if _, running := mgr.GetRunning("alice"); running {
			t.Fatalf("%s %s must not wake a stopped instance", tc.method, tc.path)
		}
	}

	// 2. Wake instance via a real interactive API call.
	reqWake := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	reqWake.Host = "cloud.example.com"
	reqWake.Header.Set("Authorization", "Bearer "+aliceTok)
	recWake := httptest.NewRecorder()
	mux.ServeHTTP(recWake, reqWake)
	if recWake.Code != http.StatusOK {
		t.Fatalf("expected 200 waking instance via /api/ping, got %d", recWake.Code)
	}
	inst, running := mgr.GetRunning("alice")
	if !running {
		t.Fatal("expected alice instance to be running after interactive call")
	}
	initialTraffic := inst.LastTrafficAt

	// 3. Running instance: passive background polls still proxy normally (200 OK)
	// but must NOT refresh LastTrafficAt, allowing idle reaping to proceed on schedule.
	time.Sleep(60 * time.Millisecond)
	for _, tc := range passiveCases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = "cloud.example.com"
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s on running instance: expected 200, got %d", tc.method, tc.path, rec.Code)
		}
	}
	if !inst.LastTrafficAt.Equal(initialTraffic) {
		t.Fatalf("passive background polls must not advance LastTrafficAt: before=%v after=%v", initialTraffic, inst.LastTrafficAt)
	}

	mgr.ReapIdleOnce(context.Background())
	if _, stillRunning := mgr.GetRunning("alice"); stillRunning {
		t.Fatal("expected idle instance to be reaped despite passive background polls")
	}
}

func TestGatewayBlocksEncodedDotSegmentInternalRoutes(t *testing.T) {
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

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	aliceTok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)

	blocked := []string{
		"/u/alice/_dsh_cloud/status",
		"/u/alice/%2e/_dsh_cloud/status",
		"/u/alice/foo/%2e%2e/_dsh_cloud/status",
		"/u/alice/%2e/_dsh_cloud/internal",
		"/u/alice/_dsh_cloud/status/",
	}
	for _, rawPath := range blocked {
		req := httptest.NewRequest(http.MethodGet, rawPath, nil)
		req.Host = "cloud.example.com"
		req.Header.Set("Authorization", "Bearer "+aliceTok)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: expected 404, got %d body=%q", rawPath, rec.Code, rec.Body.String())
		}
	}
}

func TestGatewayHeadDoesNotWakeAndCapacityCapRecordsLastError(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.BootTimeout = 5 * time.Second
	cfg.MaxRunningInstances = 1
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

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	aliceTok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	bobTok, _, _ := authenticator.IssueSessionToken("bob", "bob")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)

	// 1. HEAD /u/alice/ while stopped must NOT wake alice and must write empty body.
	reqHead := httptest.NewRequest(http.MethodHead, "/u/alice/", nil)
	reqHead.Host = "cloud.example.com"
	reqHead.Header.Set("Accept", "text/html")
	reqHead.Header.Set("Authorization", "Bearer "+aliceTok)
	recHead := httptest.NewRecorder()
	mux.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusServiceUnavailable {
		t.Fatalf("HEAD /u/alice/ stopped: got %d, want 503", recHead.Code)
	}
	if recHead.Body.Len() != 0 {
		t.Fatalf("HEAD /u/alice/ must not write response body, got %d bytes", recHead.Body.Len())
	}
	if _, running := mgr.GetRunning("alice"); running {
		t.Fatal("HEAD /u/alice/ must not wake stopped instance")
	}

	// 2. Fill MaxRunningInstances=1 with alice, then GET /u/bob/ (HTML waking page).
	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}
	reqBob := httptest.NewRequest(http.MethodGet, "/u/bob/", nil)
	reqBob.Host = "cloud.example.com"
	reqBob.Header.Set("Accept", "text/html")
	reqBob.Header.Set("Authorization", "Bearer "+bobTok)
	recBob := httptest.NewRecorder()
	mux.ServeHTTP(recBob, reqBob)
	if recBob.Code != http.StatusOK {
		t.Fatalf("GET /u/bob/ waking page: got %d, want 200", recBob.Code)
	}
	// Status must synchronously expose the capacity error on the very first poll (no infinite spinner).
	status, err := mgr.Status(context.Background(), "bob")
	if err != nil {
		t.Fatalf("mgr.Status(bob): %v", err)
	}
	if !strings.Contains(status.LastError, "maximum running instances") {
		t.Fatalf("expected bob LastError to mention capacity limit, got %q", status.LastError)
	}
}

func TestProxyWebSocketDownstreamDataTouchesTrafficAndIgnoresPing(t *testing.T) {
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

	sendPing := make(chan struct{})
	sendText := make(chan struct{})
	doneServer := make(chan struct{})

	drv := &proxyTestDriver{
		dataDir: dir,
		customHandler: func(w http.ResponseWriter, r *http.Request) {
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
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSet-Cookie: ws_sid=1; Path=/\r\n\r\n")
			_ = rw.Flush()
			<-sendPing
			// Server -> client Ping control frame (0x89 0x00): must NOT count as activity.
			_, _ = rw.Write([]byte{0x89, 0x00})
			_ = rw.Flush()
			<-sendText
			// Server -> client Text data frame (0x81 0x05 "hello"): MUST refresh LastTrafficAt.
			_, _ = rw.Write([]byte{0x81, 0x05, 'h', 'e', 'l', 'l', 'o'})
			_ = rw.Flush()
			<-doneServer
		},
	}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	aliceTok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)
	gw := httptest.NewServer(mux)
	defer gw.Close()

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}

	conn, err := net.DialTimeout("tcp", gw.Listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer conn.Close()
	defer close(doneServer)

	reqRaw := "GET /u/alice/ws HTTP/1.1\r\nHost: cloud.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nAuthorization: Bearer " + aliceTok + "\r\n\r\n"
	if _, err := io.WriteString(conn, reqRaw); err != nil {
		t.Fatalf("write upgrade req: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read 101 response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", resp.StatusCode)
	}
	if gotCookie := resp.Header.Get("Set-Cookie"); !strings.Contains(gotCookie, "Path=/u/alice/") {
		t.Fatalf("expected rewritten Set-Cookie path, got %q", gotCookie)
	}

	// Capture traffic timestamp after 101 handshake, then wait slightly and send a server Ping.
	stAfterHandshake, err := mgr.Status(context.Background(), "alice")
	if err != nil {
		t.Fatalf("Status after handshake: %v", err)
	}
	time.Sleep(15 * time.Millisecond)

	close(sendPing)
	pingBuf := make([]byte, 2)
	if _, err := io.ReadFull(br, pingBuf); err != nil {
		t.Fatalf("read ping frame: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	stAfterPing, err := mgr.Status(context.Background(), "alice")
	if err != nil {
		t.Fatalf("Status after ping: %v", err)
	}
	if !stAfterPing.LastTrafficAt.Equal(stAfterHandshake.LastTrafficAt) {
		t.Fatalf("server WS Ping must not advance LastTrafficAt: before=%v after=%v", stAfterHandshake.LastTrafficAt, stAfterPing.LastTrafficAt)
	}

	// Now send a real server Text data frame; LastTrafficAt must advance.
	close(sendText)
	textBuf := make([]byte, 7)
	if _, err := io.ReadFull(br, textBuf); err != nil {
		t.Fatalf("read text frame: %v", err)
	}
	if string(textBuf[2:]) != "hello" {
		t.Fatalf("unexpected text frame payload %q", string(textBuf[2:]))
	}
	deadline := time.Now().Add(time.Second)
	for {
		stAfterText, err := mgr.Status(context.Background(), "alice")
		if err != nil {
			t.Fatalf("Status after text: %v", err)
		}
		if stAfterText.LastTrafficAt.After(stAfterHandshake.LastTrafficAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server WS Text frame did not advance LastTrafficAt: before=%v after=%v", stAfterHandshake.LastTrafficAt, stAfterText.LastTrafficAt)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProxyHTTPSSEIgnoresCommentKeepalivesAndTouchesOnData(t *testing.T) {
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

	headersSent := make(chan struct{})
	sendComment := make(chan struct{})
	sendEvent := make(chan struct{})
	doneStream := make(chan struct{})

	drv := &proxyTestDriver{
		dataDir: dir,
		customHandler: func(w http.ResponseWriter, r *http.Request) {
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "no flusher", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher.Flush()
			close(headersSent)

			<-sendComment
			_, _ = io.WriteString(w, ": keepalive\n\n")
			flusher.Flush()

			<-sendEvent
			_, _ = io.WriteString(w, "data: {\"delta\":\"hello\"}\n\n")
			flusher.Flush()

			<-doneStream
		},
	}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	aliceTok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("/u/", proxy.ServeTenant)
	gw := httptest.NewServer(mux)
	defer gw.Close()
	defer close(doneStream)

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}

	req, err := http.NewRequest(http.MethodGet, gw.URL+"/u/alice/events", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+aliceTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /u/alice/events: %v", err)
	}
	defer resp.Body.Close()
	<-headersSent

	br := bufio.NewReader(resp.Body)
	stAfterHeaders, err := mgr.Status(context.Background(), "alice")
	if err != nil {
		t.Fatalf("Status after headers: %v", err)
	}
	time.Sleep(15 * time.Millisecond)

	// Comment-only SSE heartbeat must NOT advance LastTrafficAt.
	close(sendComment)
	line1, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != ": keepalive" {
		t.Fatalf("read SSE comment: line=%q err=%v", line1, err)
	}
	_, _ = br.ReadString('\n')
	time.Sleep(15 * time.Millisecond)
	stAfterComment, err := mgr.Status(context.Background(), "alice")
	if err != nil {
		t.Fatalf("Status after comment: %v", err)
	}
	if !stAfterComment.LastTrafficAt.Equal(stAfterHeaders.LastTrafficAt) {
		t.Fatalf("SSE comment keepalive must not advance LastTrafficAt: before=%v after=%v", stAfterHeaders.LastTrafficAt, stAfterComment.LastTrafficAt)
	}

	// Real SSE data event MUST advance LastTrafficAt.
	close(sendEvent)
	line2, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(line2, "data:") {
		t.Fatalf("read SSE data line: line=%q err=%v", line2, err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		stAfterEvent, err := mgr.Status(context.Background(), "alice")
		if err != nil {
			t.Fatalf("Status after event: %v", err)
		}
		if stAfterEvent.LastTrafficAt.After(stAfterHeaders.LastTrafficAt) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SSE data event did not advance LastTrafficAt: before=%v after=%v", stAfterHeaders.LastTrafficAt, stAfterEvent.LastTrafficAt)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
