package e2etest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/gateway"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func TestTier5_PiLifecycleAndAdminDisableStopsAllAgents(t *testing.T) {
	t.Parallel()
	s := newTestStack(t, func(cfg *config.Config) {
		cfg.PiEnabled = true
	})

	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	adminHdrs := s.adminHeaders()

	// 1. Cold-start both DSH and Pi instances for alice
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start?agent=dsh", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start?agent=pi", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	if _, ok := s.manager.GetRunningForAgent("alice", store.AgentDSH); !ok {
		t.Fatalf("expected alice DSH instance to be running")
	}
	if _, ok := s.manager.GetRunningForAgent("alice", store.AgentPi); !ok {
		t.Fatalf("expected alice Pi instance to be running")
	}

	// 2. Verify /w/pi-web sets workspace mode cookie and redirects to /
	resp, body = s.doReq(http.MethodGet, "/w/pi-web", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusFound)
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Fatalf("GET /w/pi-web Location=%q, want /", loc)
	}
	wsCookie := findCookie(resp, gateway.WorkspaceCookieName)
	if wsCookie == nil || wsCookie.Value != "pi-web" {
		t.Fatalf("GET /w/pi-web missing pi-web workspace cookie: %+v", wsCookie)
	}

	// Visiting / with pi-web workspace mode cookie proxies to alice's Pi instance
	resp, body = s.doReq(http.MethodGet, "/", nil, nil, aliceCookie, wsCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), "Pi Web for alice") {
		t.Fatalf("expected Pi Web HTML for alice, got: %s", string(body))
	}

	// 3. Verify /w/pi-roam sets workspace mode cookie and triggers Owner SSO redirect
	resp, body = s.doReq(http.MethodGet, "/w/pi-roam", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusFound)
	roamWsCookie := findCookie(resp, gateway.WorkspaceCookieName)
	if roamWsCookie == nil || roamWsCookie.Value != "pi-roam" {
		t.Fatalf("GET /w/pi-roam missing pi-roam workspace cookie: %+v", roamWsCookie)
	}
	ssoLoc := resp.Header.Get("Location")
	if ssoLoc != "/_pi-roam/invite/owner-sso-tok" {
		t.Fatalf("GET /w/pi-roam Location=%q, want /_pi-roam/invite/owner-sso-tok", ssoLoc)
	}
	resp, body = s.doReq(http.MethodGet, ssoLoc, nil, nil, aliceCookie, roamWsCookie)
	requireStatus(t, resp, body, http.StatusOK)
	ssoResp := decodeJSON[map[string]any](t, body)
	if ssoResp["agent"] != "pi" || ssoResp["tenant"] != "alice" || ssoResp["path"] != "/_pi-roam/invite/owner-sso-tok" {
		t.Fatalf("unexpected Pi Roam SSO response: %+v", ssoResp)
	}

	// 4. Verify Pi logs endpoint returns Pi agent logs
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs?agent=pi&tail=50", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), "agent=pi") {
		t.Fatalf("expected Pi agent logs, got: %s", string(body))
	}

	// 5. Admin disables alice with stopInstance=true -> BOTH DSH and Pi must be stopped,
	//    and response must contain the full adminUserView (including hasTenant, activeSessionCount, etc.).
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/users/alice", map[string]any{
		"status":       "disabled",
		"stopInstance": true,
	}, adminHdrs)
	requireStatus(t, resp, body, http.StatusOK)
	patchResp := decodeJSON[struct {
		User struct {
			Username           string `json:"username"`
			Status             string `json:"status"`
			HasTenant          bool   `json:"hasTenant"`
			ActiveSessionCount int    `json:"activeSessionCount"`
			TenantState        string `json:"tenantState"`
		} `json:"user"`
	}](t, body)
	if patchResp.User.Username != "alice" || patchResp.User.Status != "disabled" || !patchResp.User.HasTenant {
		t.Fatalf("unexpected PATCH /admin/users/alice view: %+v", patchResp.User)
	}
	if _, ok := s.manager.GetRunningForAgent("alice", store.AgentDSH); ok {
		t.Fatalf("expected alice DSH instance to be stopped after disabling user")
	}
	if _, ok := s.manager.GetRunningForAgent("alice", store.AgentPi); ok {
		t.Fatalf("expected alice Pi instance to be stopped after disabling user")
	}
}

func TestTier5_PiRoamSharingOptInPostConfirmAndRedirectGuards(t *testing.T) {
	t.Parallel()
	s := newTestStack(t, func(cfg *config.Config) {
		cfg.PiEnabled = true
	})

	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	bobCookie, _, _ := s.seedUserWithSession("bob", false)
	adminHdrs := s.adminHeaders()

	// Start alice's Pi instance
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start?agent=pi", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 1. Default global PiRoamSharingEnabled is false -> /r/alice/... must be 403
	resp, body = s.doReq(http.MethodGet, "/r/alice/_pi-roam/invite/token123", nil, nil, bobCookie)
	requireStatus(t, resp, body, http.StatusForbidden)

	// 2. Enable global piRoamSharingEnabled via admin hot-reload; alice's per-user default is STILL false -> 403
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"piRoamSharingEnabled": true,
		},
	}, adminHdrs)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doReq(http.MethodGet, "/r/alice/_pi-roam/invite/token123", nil, nil, bobCookie)
	requireStatus(t, resp, body, http.StatusForbidden)

	// 3. Partial PATCH /cloud-api/v1/me/profile enables piRoamSharingEnabled WITHOUT wiping displayName/email
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/me/profile", map[string]any{
		"piRoamSharingEnabled": true,
	}, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	profResp := decodeJSON[struct {
		Profile struct {
			DisplayName          string `json:"displayName"`
			Email                string `json:"email"`
			PiRoamSharingEnabled bool   `json:"piRoamSharingEnabled"`
		} `json:"profile"`
	}](t, body)
	if profResp.Profile.DisplayName != "Alice" || profResp.Profile.Email != "alice@example.com" || !profResp.Profile.PiRoamSharingEnabled {
		t.Fatalf("partial PATCH /me/profile corrupted profile fields: %+v", profResp.Profile)
	}

	// 4. First GET /r/alice/_pi-roam/invite/token123 as bob renders explicit POST confirmation page (no cookie switch yet!)
	resp, body = s.doReq(http.MethodGet, "/r/alice/_pi-roam/invite/token123", nil, nil, bobCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `method="POST"`) {
		t.Fatalf("expected POST confirmation page on first GET /r/alice/..., got: %s", string(body))
	}
	if findCookie(resp, gateway.RoamTargetCookieName) != nil {
		t.Fatalf("GET /r/alice/... must not set %s cookie before POST confirmation", gateway.RoamTargetCookieName)
	}

	// 5. Cross-origin POST /r/alice/... must be blocked (CSRF guard)
	resp, body = s.doReq(http.MethodPost, "/r/alice/_pi-roam/invite/token123", nil, map[string]string{
		"Origin": "https://evil.example",
	}, bobCookie)
	requireStatus(t, resp, body, http.StatusForbidden)

	// 6. Same-origin POST /r/alice/_pi-roam/invite/token123 confirms, sets dsh_cloud_roam_target=alice, and returns handoff page
	resp, body = s.doReq(http.MethodPost, "/r/alice/_pi-roam/invite/token123", nil, map[string]string{
		"Origin": s.publicSrv.URL,
	}, bobCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `var dest = "/_pi-roam/invite/token123"`) {
		t.Fatalf("POST /r/alice/... missing handoff destination: %s", string(body))
	}
	roamTargetCookie := findCookie(resp, gateway.RoamTargetCookieName)
	if roamTargetCookie == nil || roamTargetCookie.Value != "alice" {
		t.Fatalf("POST /r/alice/... missing %s=alice cookie: %+v", gateway.RoamTargetCookieName, roamTargetCookie)
	}

	// 7. Repeat GET /r/alice/_pi-roam/invite/token123 with matching cookie skips POST confirm and serves handoff page directly
	resp, body = s.doReq(http.MethodGet, "/r/alice/_pi-roam/invite/token123", nil, nil, bobCookie, roamTargetCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), `method="POST"`) {
		t.Fatalf("repeat GET /r/alice/... should not re-prompt POST confirmation: %s", string(body))
	}
	if !strings.Contains(string(body), `var dest = "/_pi-roam/invite/token123"`) {
		t.Fatalf("repeat GET /r/alice/... missing handoff destination: %s", string(body))
	}

	// 8. Cross-tenant forwarded request authenticated via platform Bearer JWT must NOT leak it to guest upstream
	bobJWT, _, err := s.auth.IssueSessionToken("bob", "bob")
	if err != nil {
		t.Fatalf("IssueSessionToken(bob): %v", err)
	}
	resp, body = s.doReq(http.MethodGet, "/_pi-roam/api/ping", nil, map[string]string{
		"Authorization": "Bearer " + bobJWT,
	}, roamTargetCookie)
	requireStatus(t, resp, body, http.StatusOK)
	echo := decodeJSON[map[string]any](t, body)
	if echo["tenant"] != "alice" || echo["agent"] != "pi" {
		t.Fatalf("expected request routed to alice Pi instance, got: %+v", echo)
	}
	if echo["authHeader"] != "" {
		t.Fatalf("platform Authorization Bearer JWT leaked to cross-tenant guest: %q", echo["authHeader"])
	}

	// 9. Open Redirect guard: backslash / double-slash target must never redirect off-origin
	resp, body = s.doReq(http.MethodGet, `/r/alice/\evil.example`, nil, nil, bobCookie, roamTargetCookie)
	if loc := resp.Header.Get("Location"); strings.Contains(loc, "evil.example") && (strings.HasPrefix(loc, "//") || strings.HasPrefix(loc, `/\`)) {
		t.Fatalf("open redirect via backslash escaped origin: Location=%q", loc)
	}
}

func TestTier5_WebSocket101SetCookieFiltering(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// Dial WebSocket with ?ws_cookie=1 so stub guest emits reserved dsh_cloud_* cookies + guest_ws cookie
	addr := s.publicSrv.Listener.Addr().String()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	rawReq := fmt.Sprintf(
		"GET /u/alice/ws?ws_cookie=1 HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nCookie: %s=%s\r\n\r\n",
		addr, aliceCookie.Name, aliceCookie.Value,
	)
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write ws upgrade: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read ws status: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("expected 101 Switching Protocols, got %q", statusLine)
	}

	var setCookies []string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read ws header: %v", err)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "set-cookie:") {
			setCookies = append(setCookies, strings.TrimSpace(trimmed[len("set-cookie:"):]))
		}
	}

	var sawGuestWS bool
	for _, sc := range setCookies {
		lower := strings.ToLower(sc)
		if strings.Contains(lower, "dsh_cloud_session") || strings.Contains(lower, "dsh_cloud_admin_session") {
			t.Fatalf("WebSocket 101 response leaked reserved platform Set-Cookie: %q", sc)
		}
		if strings.HasPrefix(sc, "guest_ws=ok") {
			sawGuestWS = true
			if strings.Contains(lower, "domain=internal.local") {
				t.Fatalf("WebSocket 101 guest Set-Cookie did not strip Domain attribute: %q", sc)
			}
			if !strings.Contains(lower, "path=/u/alice/") {
				t.Fatalf("WebSocket 101 guest Set-Cookie did not scope Path to /u/alice/: %q", sc)
			}
		}
	}
	if !sawGuestWS {
		t.Fatalf("expected rewritten guest_ws Set-Cookie in WS 101 headers, got: %v", setCookies)
	}

	// Verify bidirectional tunnel still works after header rewrite
	if _, err := conn.Write([]byte("ping-ws\n")); err != nil {
		t.Fatalf("write ws body: %v", err)
	}
	echoLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read ws echo: %v", err)
	}
	if !strings.Contains(echoLine, "echo:alice:/ws:ping-ws") {
		t.Fatalf("unexpected ws echo: %q", echoLine)
	}
}

func TestTier5_TrustedProxiesAndLoginRateLimit(t *testing.T) {
	t.Parallel()

	// Stack A: trusts loopback proxy 127.0.0.1/32 -> rate limits per X-Forwarded-For client IP
	stackTrusted := newTestStack(t, func(cfg *config.Config) {
		cfg.TrustedProxies = []string{"127.0.0.1/32"}
	})

	var hit429 bool
	for i := 0; i < 20; i++ {
		resp, _ := stackTrusted.doJSON(http.MethodPost, "/admin/login", map[string]any{
			"username": defaultAdminUser,
			"password": "WrongAdminPassword!",
		}, map[string]string{
			"X-Forwarded-For": "203.0.113.10",
		})
		if resp.StatusCode == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected 429 Too Many Requests after repeated failed logins from 203.0.113.10")
	}

	// Different client IP behind trusted proxy must NOT be blocked
	resp, body := stackTrusted.doJSON(http.MethodPost, "/admin/login", map[string]any{
		"username": defaultAdminUser,
		"password": defaultAdminPass,
	}, map[string]string{
		"X-Forwarded-For": "203.0.113.11",
	})
	requireStatus(t, resp, body, http.StatusOK)

	// Stack B: NO trusted proxies -> spoofing X-Forwarded-For must NOT bypass RemoteAddr rate limit
	stackUntrusted := newTestStack(t)

	hit429 = false
	for i := 0; i < 20; i++ {
		resp, _ := stackUntrusted.doJSON(http.MethodPost, "/admin/login", map[string]any{
			"username": defaultAdminUser,
			"password": "WrongAdminPassword!",
		}, map[string]string{
			"X-Forwarded-For": fmt.Sprintf("198.51.100.%d", i+1),
		})
		if resp.StatusCode == http.StatusTooManyRequests {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected untrusted X-Forwarded-For spoofing to still hit 429 on RemoteAddr")
	}
}

func TestTier5_LLMProxyAllowlistFailClosedAndSSEFallback(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	adminHdrs := s.adminHeaders()

	// Start alice so we can grab her virtual LLM token
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	spec, ok := s.driver.LastStartSpec("alice")
	if !ok || spec.LLMVirtualToken == "" {
		t.Fatalf("missing virtual LLM token in start spec")
	}

	callLLM := func(method, path string, reqBody string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, s.llmSrv.URL+path, strings.NewReader(reqBody))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+spec.LLMVirtualToken)
		req.Header.Set("Content-Type", "application/json")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("LLM proxy Do(%s): %v", path, err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		return r, b
	}

	// 1. Non-inference path (/internal/llm/v1/files) must be rejected with 403 by default
	resp, body = callLLM(http.MethodGet, "/internal/llm/v1/files", "")
	requireStatus(t, resp, body, http.StatusForbidden)

	// 2. Enabling llmProxyAllowAllPaths via hot-reload allows /internal/llm/v1/files
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"llmProxyAllowAllPaths": true,
		},
	}, adminHdrs)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = callLLM(http.MethodGet, "/internal/llm/v1/files", "")
	requireStatus(t, resp, body, http.StatusOK)

	// Restore strict allowlist
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"llmProxyAllowAllPaths": false,
		},
	}, adminHdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// 3. OpenAI SSE stream WITHOUT usage chunk must still charge estimated fallback tokens
	beforeRec, err := s.store.GetTenant(context.Background(), "alice")
	if err != nil {
		t.Fatalf("GetTenant(alice): %v", err)
	}
	resp, body = callLLM(http.MethodPost, "/internal/llm/v1/chat/completions?stream_no_usage=1", `{"model":"deepseek-chat","stream":true,"messages":[{"role":"user","content":"hello estimation test"}]}`)
	requireStatus(t, resp, body, http.StatusOK)
	afterRec, err := s.store.GetTenant(context.Background(), "alice")
	if err != nil {
		t.Fatalf("GetTenant(alice) after stream: %v", err)
	}
	if afterRec.LLMTokensUsed <= beforeRec.LLMTokensUsed {
		t.Fatalf("expected SSE fallback token estimation to increase usage: before=%d after=%d", beforeRec.LLMTokensUsed, afterRec.LLMTokensUsed)
	}

	// 4. Fail-closed when tenant row is deleted from store (even if virtual token was previously valid)
	callsBefore := len(s.upstreamLLM.Calls())
	if err := s.store.DeleteTenant(context.Background(), "alice"); err != nil {
		t.Fatalf("DeleteTenant(alice): %v", err)
	}
	resp, body = callLLM(http.MethodPost, "/internal/llm/v1/chat/completions", `{"model":"deepseek-chat","messages":[{"role":"user","content":"should fail closed"}]}`)
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected fail-closed 403/401 for deleted tenant, got status=%d body=%s", resp.StatusCode, string(body))
	}
	if len(s.upstreamLLM.Calls()) != callsBefore {
		t.Fatalf("fail-closed violation: request forwarded to upstream after tenant deletion")
	}
}

func TestTier5_UnifiedAPIErrorsAndDiskQuotaEnforcement(t *testing.T) {
	t.Parallel()
	s := newTestStack(t, func(cfg *config.Config) {
		cfg.PiEnabled = false
	})

	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	adminHdrs := s.adminHeaders()

	checkAPIError := func(resp *http.Response, body []byte, wantStatus int, wantCode string) {
		t.Helper()
		requireStatus(t, resp, body, wantStatus)
		var apiErr httputil.APIError
		if err := json.Unmarshal(body, &apiErr); err != nil {
			t.Fatalf("expected JSON APIError, got %q (err=%v)", string(body), err)
		}
		if apiErr.Code != wantCode {
			t.Fatalf("APIError.Code=%q, want %q (body=%s)", apiErr.Code, wantCode, string(body))
		}
		if strings.TrimSpace(apiErr.Error) == "" {
			t.Fatalf("APIError.Error is empty: %s", string(body))
		}
	}

	// 1. Unauthenticated /cloud-api/v1/me/profile -> 401 UNAUTHORIZED
	resp, body := s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil)
	checkAPIError(resp, body, http.StatusUnauthorized, httputil.ErrCodeUnauthorized)

	// 2. Unauthenticated /cloud-api/v1/admin/instances -> 401 UNAUTHORIZED
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/instances", nil, nil)
	checkAPIError(resp, body, http.StatusUnauthorized, httputil.ErrCodeUnauthorized)

	// 3. Pi unavailable on /cloud-api/v1/me/start?agent=pi -> 503 PI_UNAVAILABLE
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start?agent=pi", nil, nil, aliceCookie)
	checkAPIError(resp, body, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable)

	// 4. Malformed JSON on /cloud-api/v1/admin/instances -> 400 INVALID_JSON
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/admin/instances", strings.NewReader("{bad-json"), map[string]string{
		"Authorization": "Bearer " + defaultAdminToken,
		"Content-Type":  "application/json",
	})
	checkAPIError(resp, body, http.StatusBadRequest, httputil.ErrCodeInvalidJSON)

	// 5. Missing tenant on /cloud-api/v1/admin/instances/nonexistent -> 404 NOT_FOUND
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/instances/nonexistent", nil, adminHdrs)
	checkAPIError(resp, body, http.StatusNotFound, httputil.ErrCodeNotFound)

	// 6. Hard DiskQuotaBytes enforcement on /cloud-api/v1/me/dsh-home/import -> 413 DISK_QUOTA_EXCEEDED
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/instances/alice/quotas", map[string]any{
		"diskQuotaBytes": 512,
	}, adminHdrs)
	requireStatus(t, resp, body, http.StatusOK)

	largePayload := bytes.Repeat([]byte("A"), 2048)
	archive := buildTarGz(t, []tarEntry{
		{Name: "config.yml", Body: largePayload},
	})
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(archive), map[string]string{
		"Content-Type": "application/gzip",
	}, aliceCookie)
	checkAPIError(resp, body, http.StatusRequestEntityTooLarge, httputil.ErrCodeDiskQuotaExceeded)
}
