package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type bridgeTestDriver struct {
	dataDir    string
	startCount atomic.Int32
	servers    map[string]*httptest.Server
}

func (d *bridgeTestDriver) Name() string { return "bridge-test" }

func (d *bridgeTestDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	dir := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	_ = os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700)
	return dir, nil
}

func (d *bridgeTestDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	d.startCount.Add(1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == orchestrator.GuestStatusPath {
			if r.Header.Get(orchestrator.GatewaySecretHeader) != spec.GatewaySecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(orchestrator.GuestStatus{Ready: true})
			return
		}
		if r.URL.Path == BrowserBridgeWSPath && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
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
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Protocol: dsh-browser-bridge.v1\r\n\r\n")
			_ = rw.Flush()
			line, _ := rw.ReadString('\n')
			_, _ = rw.WriteString("bridge-ws:" +
				"secret=" + r.Header.Get(orchestrator.GatewaySecretHeader) +
				":cookie=" + r.Header.Get("Cookie") +
				":auth=" + r.Header.Get("Authorization") +
				":origin=" + r.Header.Get("Origin") +
				":subproto=" + r.Header.Get("Sec-WebSocket-Protocol") +
				":" + line)
			_ = rw.Flush()
			return
		}
		if strings.HasPrefix(r.URL.Path, BrowserBridgeTransferPrefix) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"method":        r.Method,
				"path":          r.URL.Path,
				"gatewaySecret": r.Header.Get(orchestrator.GatewaySecretHeader),
				"spoofed":       r.Header.Get("X-DSH-Cloud-Spoof"),
				"cookie":        r.Header.Get("Cookie"),
				"authorization": r.Header.Get("Authorization"),
				"bridgeToken":   r.Header.Get(browserBridgeTokenHeader),
				"bridgeTicket":  r.Header.Get(browserBridgeTicketHeader),
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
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

func (d *bridgeTestDriver) Stop(_ context.Context, tenantID, _ string, _ time.Duration) error {
	if srv := d.servers[tenantID]; srv != nil {
		srv.Close()
		delete(d.servers, tenantID)
	}
	return nil
}

func (d *bridgeTestDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func (d *bridgeTestDriver) Logs(_ context.Context, _, _ string, _ int) (string, error) {
	return "", nil
}

func setupBrowserBridgeProxy(t *testing.T) (*Proxy, *orchestrator.Manager, *bridgeTestDriver) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "cloud.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.IdleTimeout = 5 * time.Minute
	cfg.AuthSigningSecret = "test-signing-secret-0123456789abcdef"

	a := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
	})
	drv := &bridgeTestDriver{dataDir: dir}
	lp, err := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	if err != nil {
		t.Fatalf("new llmproxy: %v", err)
	}
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		mgr.Shutdown(ctx)
	})
	p := NewProxy(a, mgr, true, 5*time.Second)
	return p, mgr, drv
}

func TestBrowserBridgeGatewaySecurityAndNonWake(t *testing.T) {
	p, mgr, drv := setupBrowserBridgeProxy(t)
	validToken := "dshbb_v1_abcdefghijklmnopqrstuvwxyz0123456789AB"
	validTicket := "ticket_0123456789abcdef"

	// 1. Third-party web Origin must be rejected with 403 before touching container.
	reqBadOrigin := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/ws", nil)
	reqBadOrigin.Header.Set("Connection", "Upgrade")
	reqBadOrigin.Header.Set("Upgrade", "websocket")
	reqBadOrigin.Header.Set("Origin", "https://evil.example.com")
	reqBadOrigin.Header.Set("Sec-WebSocket-Protocol", "dsh-browser-bridge.v1, dsh-bridge-auth."+validToken)
	rec := httptest.NewRecorder()
	p.ServeTenant(rec, reqBadOrigin)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil origin WS: got %d, want 403", rec.Code)
	}

	// 2. Malformed/missing subprotocol token must be rejected with 401 at gateway edge.
	reqBadToken := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/ws", nil)
	reqBadToken.Header.Set("Connection", "Upgrade")
	reqBadToken.Header.Set("Upgrade", "websocket")
	reqBadToken.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	reqBadToken.Header.Set("Sec-WebSocket-Protocol", "dsh-browser-bridge.v1, dsh-bridge-auth.short")
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqBadToken)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed token WS: got %d, want 401", rec.Code)
	}

	// 3. Stopped/sleeping tenant must return 503 Retry-After: 5 and NEVER trigger container start.
	reqSleepingWS := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/ws", nil)
	reqSleepingWS.Header.Set("Connection", "Upgrade")
	reqSleepingWS.Header.Set("Upgrade", "websocket")
	reqSleepingWS.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	reqSleepingWS.Header.Set("Sec-WebSocket-Protocol", "dsh-browser-bridge.v1, dsh-bridge-auth."+validToken)
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqSleepingWS)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("sleeping tenant WS: got %d, want 503", rec.Code)
	}
	if drv.startCount.Load() != 0 {
		t.Fatalf("sleeping tenant WS must not wake container; startCount=%d", drv.startCount.Load())
	}

	reqSleepingTransfer := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/transfer/"+validTicket, nil)
	reqSleepingTransfer.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	reqSleepingTransfer.Header.Set(browserBridgeTokenHeader, validToken)
	reqSleepingTransfer.Header.Set(browserBridgeTicketHeader, validTicket)
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqSleepingTransfer)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("sleeping tenant transfer: got %d, want 503", rec.Code)
	}
	if drv.startCount.Load() != 0 {
		t.Fatalf("sleeping tenant transfer must not wake container; startCount=%d", drv.startCount.Load())
	}

	// 4. Start tenant instance and verify WS + Transfer proxy strip Cookie/Auth and NEVER inject GatewaySecret!
	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}

	gwSrv := httptest.NewServer(http.HandlerFunc(p.ServeTenant))
	defer gwSrv.Close()

	// 4a. Real TCP WebSocket upgrade test
	conn, err := net.DialTimeout("tcp", gwSrv.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer conn.Close()
	rawReq := "GET /u/alice/_browser_bridge/ws HTTP/1.1\r\n" +
		"Host: " + gwSrv.Listener.Addr().String() + "\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: websocket\r\n" +
		"Origin: chrome-extension://abcdefghijklmnop\r\n" +
		"Cookie: dsh_cloud_session=should-be-stripped\r\n" +
		"Authorization: Bearer should-be-stripped\r\n" +
		"X-DSH-Cloud-Gateway-Secret: spoofed-secret\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Protocol: dsh-browser-bridge.v1, dsh-bridge-auth." + validToken + "\r\n\r\n"
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write ws upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read ws upgrade resp: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("ws upgrade status: got %d, want 101", resp.StatusCode)
	}
	_, _ = conn.Write([]byte("ping\n"))
	echoLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read ws echo: %v", err)
	}
	if !strings.Contains(echoLine, "secret=:cookie=:auth=:origin=chrome-extension://abcdefghijklmnop:") {
		t.Fatalf("unexpected ws forwarded headers: %q", echoLine)
	}

	// 4b. Transfer GET test verifying zero GatewaySecret, stripped cookies/spoofed headers, preserved bridge headers
	reqTransfer, _ := http.NewRequest(http.MethodGet, gwSrv.URL+"/u/alice/_browser_bridge/transfer/"+validTicket, nil)
	reqTransfer.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	reqTransfer.Header.Set("Cookie", "dsh_cloud_session=strip-me")
	reqTransfer.Header.Set("Authorization", "Bearer strip-me")
	reqTransfer.Header.Set("X-DSH-Cloud-Spoof", "strip-me")
	reqTransfer.Header.Set(browserBridgeTokenHeader, validToken)
	reqTransfer.Header.Set(browserBridgeTicketHeader, validTicket)
	httpResp, err := http.DefaultClient.Do(reqTransfer)
	if err != nil {
		t.Fatalf("transfer GET: %v", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("transfer GET status: got %d, want 200", httpResp.StatusCode)
	}
	var payload map[string]any
	if err := json.NewDecoder(httpResp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode transfer resp: %v", err)
	}
	if payload["gatewaySecret"] != "" || payload["spoofed"] != "" || payload["cookie"] != "" || payload["authorization"] != "" {
		t.Fatalf("sensitive headers leaked to guest on transfer route: %+v", payload)
	}
	if payload["bridgeToken"] != validToken || payload["bridgeTicket"] != validTicket {
		t.Fatalf("bridge transfer headers not forwarded cleanly: %+v", payload)
	}
}

func TestBrowserBridgeGatewayAdversarialVectors(t *testing.T) {
	p, mgr, _ := setupBrowserBridgeProxy(t)
	validToken := "dshbb_v1_abcdefghijklmnopqrstuvwxyz0123456789AB"
	validTicket := "ticket_0123456789abcdef"

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}

	// 1. Spoofed / downgraded / missing Origin on WS upgrade -> 403
	for _, badOrigin := range []string{
		"",
		"null",
		"https://attacker@cloud.example.com",
		"https://cloud.example.com.evil.com",
		"https://cloud.example.com/path",
		"http://cloud.example.com", // HTTP downgrade on HTTPS gateway
	} {
		req := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/ws", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		if badOrigin != "" {
			req.Header.Set("Origin", badOrigin)
		}
		req.Header.Set("Sec-WebSocket-Protocol", "dsh-browser-bridge.v1, dsh-bridge-auth."+validToken)
		rec := httptest.NewRecorder()
		p.ServeTenant(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("bad origin %q on WS: got %d, want 403", badOrigin, rec.Code)
		}
	}

	// 2. Duplicate auth subprotocols -> 401
	reqDup := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/ws", nil)
	reqDup.Header.Set("Connection", "Upgrade")
	reqDup.Header.Set("Upgrade", "websocket")
	reqDup.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	reqDup.Header.Set("Sec-WebSocket-Protocol", "dsh-browser-bridge.v1, dsh-bridge-auth."+validToken+", dsh-bridge-auth."+validToken)
	rec := httptest.NewRecorder()
	p.ServeTenant(rec, reqDup)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate auth subprotocol: got %d, want 401", rec.Code)
	}

	// 3. Unauthenticated request to /_browser_bridge/admin/extension.zip MUST NOT bypass cookie auth (401)
	reqAdmin := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/admin/extension.zip", nil)
	reqAdmin.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqAdmin)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated admin extension.zip: got %d, want 401", rec.Code)
	}

	// 4. Transfer GET without Origin (chrome.downloads.download fallback) succeeds with valid token+ticket
	reqDl := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/transfer/"+validTicket, nil)
	reqDl.Header.Set(browserBridgeTokenHeader, validToken)
	reqDl.Header.Set(browserBridgeTicketHeader, validTicket)
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqDl)
	if rec.Code != http.StatusOK {
		t.Fatalf("chrome.downloads origin-less transfer GET: got %d, want 200", rec.Code)
	}

	// 5. Transfer GET with Sec-Fetch-Site: cross-site MUST be rejected (403)
	reqCross := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/transfer/"+validTicket, nil)
	reqCross.Header.Set("Sec-Fetch-Site", "cross-site")
	reqCross.Header.Set(browserBridgeTokenHeader, validToken)
	reqCross.Header.Set(browserBridgeTicketHeader, validTicket)
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqCross)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site transfer GET: got %d, want 403", rec.Code)
	}

	// 6. Transfer DELETE -> 405 Method Not Allowed; traversal ID -> 400 or 401
	reqDel := httptest.NewRequest(http.MethodDelete, "https://cloud.example.com/u/alice/_browser_bridge/transfer/"+validTicket, nil)
	reqDel.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqDel)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE transfer: got %d, want 405", rec.Code)
	}

	reqTrav := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/transfer/..%2F..%2Fetc%2Fpasswd", nil)
	reqTrav.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
	reqTrav.Header.Set(browserBridgeTokenHeader, validToken)
	reqTrav.Header.Set(browserBridgeTicketHeader, validTicket)
	rec = httptest.NewRecorder()
	p.ServeTenant(rec, reqTrav)
	if rec.Code == http.StatusOK {
		t.Fatalf("path traversal transfer unexpectedly succeeded: %d", rec.Code)
	}

	// 7. Rate limiter trips 429 on excessive bursts
	p.bridgeLimiter = auth.NewRateLimiter(2, time.Minute, 64)
	for i := 0; i < 3; i++ {
		reqRL := httptest.NewRequest(http.MethodGet, "https://cloud.example.com/u/alice/_browser_bridge/transfer/"+validTicket, nil)
		reqRL.RemoteAddr = "198.51.100.77:5555"
		reqRL.Header.Set("Origin", "chrome-extension://abcdefghijklmnop")
		reqRL.Header.Set(browserBridgeTokenHeader, validToken)
		reqRL.Header.Set(browserBridgeTicketHeader, validTicket)
		rec = httptest.NewRecorder()
		p.ServeTenant(rec, reqRL)
		if i < 2 && rec.Code != http.StatusOK {
			t.Fatalf("burst req %d: got %d, want 200", i, rec.Code)
		}
		if i == 2 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("burst req %d: got %d, want 429", i, rec.Code)
		}
	}
}
