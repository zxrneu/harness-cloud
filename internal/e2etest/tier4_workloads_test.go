package e2etest

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
)

func TestTier4_FullSaaSUserOnboardingLifecycle(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	// 1. Self-register -> logout -> login
	regCookie := s.registerUser("emma", defaultUserPassword)
	resp, body := s.doJSON(http.MethodPost, "/auth/logout", nil, nil, regCookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body, cookie := s.loginUser("emma", defaultUserPassword, true)
	requireStatus(t, resp, body, http.StatusOK)
	if cookie == nil || cookie.Value == "" {
		t.Fatalf("loginUser did not return session cookie")
	}

	// 2. Hit /u/emma/ while stopped -> waking page (200) triggers cold-start
	resp, body = s.doReq(http.MethodGet, "/u/emma/", nil, map[string]string{"Accept": "text/html"}, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), "正在唤醒你的 DeepSeek Harness 工作区") {
		t.Fatalf("expected waking page on cold-start")
	}
	s.waitUntilRunning("emma", 5*time.Second)

	// 3. Running workspace HTML injects shell script; fetch versioned asset + ETag 304
	resp, shellAsset := s.doReq(http.MethodGet, "/cloud-assets/workspace-shell.js", nil, nil)
	requireStatus(t, resp, shellAsset, http.StatusOK)
	etag := resp.Header.Get("ETag")
	ver := strings.Trim(etag, `"`)

	resp, body = s.doReq(http.MethodGet, "/u/emma/", nil, map[string]string{"Accept": "text/html"}, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `/cloud-assets/workspace-shell.js?v=`+ver) {
		t.Fatalf("running workspace HTML missing versioned shell script")
	}

	resp, body = s.doReq(http.MethodGet, "/cloud-assets/workspace-shell.js?v="+ver, nil, nil)
	requireStatus(t, resp, body, http.StatusOK)
	if resp.Header.Get("Cache-Control") != "public, max-age=86400" {
		t.Fatalf("versioned shell asset Cache-Control=%q", resp.Header.Get("Cache-Control"))
	}
	resp, body = s.doReq(http.MethodGet, "/cloud-assets/workspace-shell.js?v="+ver, nil, map[string]string{"If-None-Match": etag})
	requireStatus(t, resp, body, http.StatusNotModified)

	// 4. Inspect portal status, disk-usage, logs
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/status", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/disk-usage", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs?tail=30", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 5. Export backup, start, stop, restart, logout
	if err := os.WriteFile(filepath.Join(s.tenantDshDir("emma"), "prefs.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatalf("write prefs.json: %v", err)
	}
	resp, archive := s.doReq(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil, nil, cookie)
	requireStatus(t, resp, archive, http.StatusOK)
	entries := readTarGzEntries(t, archive)
	if string(entries["prefs.json"]) != `{"ok":true}` {
		t.Fatalf("backup archive missing prefs.json")
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/stop", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/restart", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doJSON(http.MethodPost, "/auth/logout", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/status", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusUnauthorized)
}

func TestTier4_FullAdminOperationsLifecycle(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	// 1. Admin cookie login & /admin HTML
	adminCookie := s.adminLoginCookie()
	resp, body := s.doReq(http.MethodGet, "/admin", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), defaultAdminUser) || !strings.Contains(string(body), "app.js") {
		t.Fatalf("GET /admin HTML missing admin username or app.js")
	}

	// 2. Overview config incl. Firecracker StaticConfigView fields
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/config", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)
	cfgResp := decodeJSON[struct {
		Static map[string]any `json:"static"`
	}](t, body)
	if cfgResp.Static["firecrackerKernelPath"] != "/var/lib/dsh-cloud/vmlinux" ||
		cfgResp.Static["firecrackerEnableSnap"] != true {
		t.Fatalf("GET /admin/config missing Firecracker static view: %+v", cfgResp.Static)
	}

	// 3. Dynamic config update
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"idleTimeout":     "14m",
			"defaultCpuMilli": 2500,
		},
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 4. LLM providers create -> update -> export -> import
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/llm/providers/primary", map[string]any{
		"displayName":    "Primary",
		"protocol":       "openai-completions",
		"baseUrl":        s.upstreamLLM.srv.URL,
		"apiKey":         "sk-primary-key-123456",
		"enabled":        true,
		"isDefault":      true,
		"defaultModelId": "deepseek-chat",
		"models":         []map[string]any{{"id": "deepseek-chat", "name": "DeepSeek Chat"}},
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, exported := s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/export", nil, nil, adminCookie)
	requireStatus(t, resp, exported, http.StatusOK)
	expDoc := decodeJSON[map[string]any](t, exported)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/import", map[string]any{
		"mode":          "merge",
		"dryRun":        false,
		"schemaVersion": expDoc["schemaVersion"],
		"providers":     expDoc["providers"],
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 5. Pre-create & start tenant1, update quotas via PATCH & PUT
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/instances", map[string]any{
		"tenantId": "tenant1",
		"startNow": true,
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusCreated)
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/instances/tenant1/quotas", map[string]any{
		"llmTokenQuota": int64(250000),
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/instances/tenant1/quotas", map[string]any{
		"diskQuotaBytes": int64(10 * 1024 * 1024 * 1024),
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 6. Create, inspect, disable, re-enable user1
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/users", map[string]any{
		"username":    "user1",
		"password":    defaultUserPassword,
		"displayName": "User One",
		"email":       "user1@example.com",
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusCreated)
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/users", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/users/user1", map[string]any{
		"status": "disabled",
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/users/user1", map[string]any{
		"status": "active",
	}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 7. Rolling refresh of running instances
	startsBefore := s.driver.StartCount("tenant1")
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/refresh-instances", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if s.driver.StartCount("tenant1") <= startsBefore {
		t.Fatalf("refresh-instances did not restart running tenant1 (starts=%d)", s.driver.StartCount("tenant1"))
	}

	// 8. Reset all dynamic config
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reset", map[string]any{"all": true}, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 9. GET /admin/logout renders POST confirmation without clearing session; POST /admin/logout clears cookie, revokes DB session, and 302 -> /admin/login
	resp, body = s.doReq(http.MethodGet, "/admin/logout", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `method="POST"`) || !strings.Contains(string(body), `action="/admin/logout"`) {
		t.Fatalf("GET /admin/logout missing POST confirmation form: %s", string(body))
	}
	// Session must still be active after GET /admin/logout.
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/config", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// POST /admin/logout clears cookie, revokes DB session, and redirects to /admin/login.
	resp, body = s.doReq(http.MethodPost, "/admin/logout", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusFound)
	if resp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("POST /admin/logout Location=%q, want /admin/login", resp.Header.Get("Location"))
	}
	cleared := findCookie(resp, auth.AdminCookieName)
	if cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("POST /admin/logout did not clear %s cookie", auth.AdminCookieName)
	}
	// Replaying the revoked adminCookie must fail with 401.
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/config", nil, nil, adminCookie)
	requireStatus(t, resp, body, http.StatusUnauthorized)
}

func TestTier4_MultiTenantConcurrentIsolation(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	bobCookie, bobSess, _ := s.seedUserWithSession("bob", false)

	// Start both tenants
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, bobCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// Seed distinct private files in each tenant's .dsh directory
	if err := os.WriteFile(filepath.Join(s.tenantDshDir("alice"), "secret.txt"), []byte("alice-only-secret"), 0o600); err != nil {
		t.Fatalf("write alice secret: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.tenantDshDir("bob"), "secret.txt"), []byte("bob-only-secret"), 0o600); err != nil {
		t.Fatalf("write bob secret: %v", err)
	}

	// Concurrent same-tenant & cross-tenant access under -race
	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	runTenant := func(self, other string, cookie *http.Cookie) {
		defer wg.Done()
		for i := 0; i < 4; i++ {
			r, b, err := s.doReqErr(http.MethodGet, "/u/"+self+"/api/ping", nil, nil, cookie)
			if err != nil {
				errCh <- fmt.Errorf("%s own api/ping err: %w", self, err)
				return
			}
			if r.StatusCode != http.StatusOK || !strings.Contains(string(b), `"tenant":"`+self+`"`) {
				errCh <- fmt.Errorf("%s own api/ping failed: status=%d body=%s", self, r.StatusCode, string(b))
				return
			}
			r, b, err = s.doReqErr(http.MethodGet, "/u/"+other+"/api/ping", nil, nil, cookie)
			if err != nil {
				errCh <- fmt.Errorf("%s cross-tenant api/ping err: %w", self, err)
				return
			}
			if r.StatusCode != http.StatusForbidden {
				errCh <- fmt.Errorf("%s cross-tenant api/ping to %s got %d, want 403", self, other, r.StatusCode)
				return
			}
			r, b, err = s.doReqErr(http.MethodGet, "/u/"+other+"/", nil, map[string]string{"Accept": "text/html"}, cookie)
			if err != nil {
				errCh <- fmt.Errorf("%s cross-tenant HTML err: %w", self, err)
				return
			}
			if r.StatusCode != http.StatusForbidden {
				errCh <- fmt.Errorf("%s cross-tenant HTML to %s got %d, want 403", self, other, r.StatusCode)
				return
			}
			r, b, err = s.doJSONErr(http.MethodGet, "/cloud-api/v1/me/status", nil, nil, cookie)
			if err != nil {
				errCh <- fmt.Errorf("%s /me/status err: %w", self, err)
				return
			}
			if r.StatusCode != http.StatusOK || !strings.Contains(string(b), `"`+self+`"`) {
				errCh <- fmt.Errorf("%s /me/status mismatch: status=%d body=%s", self, r.StatusCode, string(b))
				return
			}
		}

		// Own WebSocket succeeds, cross-tenant WebSocket forbidden (403)
		conn, br, status, err := s.dialTenantWSErr("/u/"+self+"/ws", cookie, nil)
		if err != nil {
			errCh <- fmt.Errorf("%s own ws dial err: %w", self, err)
			return
		}
		if !strings.Contains(status, "101") {
			_ = conn.Close()
			errCh <- fmt.Errorf("%s own ws status=%q, want 101", self, status)
			return
		}
		if _, err := conn.Write([]byte("ping-" + self + "\n")); err != nil {
			_ = conn.Close()
			errCh <- fmt.Errorf("%s own ws write err: %w", self, err)
			return
		}
		line, err := br.ReadString('\n')
		_ = conn.Close()
		if err != nil || line != "echo:"+self+":/ws:ping-"+self+"\n" {
			errCh <- fmt.Errorf("%s own ws echo=(%q, %v)", self, line, err)
			return
		}

		crossConn, _, crossStatus, err := s.dialTenantWSErr("/u/"+other+"/ws", cookie, nil)
		if err != nil {
			errCh <- fmt.Errorf("%s cross-tenant ws dial err: %w", self, err)
			return
		}
		_ = crossConn.Close()
		if !strings.Contains(crossStatus, "403") {
			errCh <- fmt.Errorf("%s cross-tenant ws to %s got %q, want 403", self, other, crossStatus)
			return
		}
	}

	wg.Add(2)
	go runTenant("alice", "bob", aliceCookie)
	go runTenant("bob", "alice", bobCookie)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Alice cannot revoke Bob's session ID
	resp, body = s.doJSON(http.MethodDelete, "/cloud-api/v1/me/sessions/"+bobSess.SessionID, nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusNotFound)

	// Export archives contain strictly each tenant's own files
	resp, aliceTar := s.doReq(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil, nil, aliceCookie)
	requireStatus(t, resp, aliceTar, http.StatusOK)
	resp, bobTar := s.doReq(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil, nil, bobCookie)
	requireStatus(t, resp, bobTar, http.StatusOK)

	aliceEntries := readTarGzEntries(t, aliceTar)
	bobEntries := readTarGzEntries(t, bobTar)
	if string(aliceEntries["secret.txt"]) != "alice-only-secret" {
		t.Fatalf("alice archive secret mismatch: %q", string(aliceEntries["secret.txt"]))
	}
	if string(bobEntries["secret.txt"]) != "bob-only-secret" {
		t.Fatalf("bob archive secret mismatch: %q", string(bobEntries["secret.txt"]))
	}
}

func TestTier4_HotReloadAndRecovery(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()
	userCookie, _, _ := s.seedUserWithSession("reloaduser", false)

	// 1. Update config via Admin API -> persists runtime-config.json
	resp, body := s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"idleTimeout": "18m",
		},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// 2. Edit runtime-config.json directly on disk
	cfgPath := filepath.Join(s.dataDir, config.RuntimeConfigFilename)
	if err := os.WriteFile(cfgPath, []byte(`{"idleTimeout":"25m","allowUserLogs":false}`+"\n"), 0o600); err != nil {
		t.Fatalf("write runtime-config.json: %v", err)
	}

	// 3. Reload reflects disk edit AND notifies live subscribers
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	afterEdit := decodeJSON[struct {
		FileExists bool           `json:"fileExists"`
		Dynamic    map[string]any `json:"dynamic"`
	}](t, body)
	if !afterEdit.FileExists || afterEdit.Dynamic["idleTimeout"] != "25m" || afterEdit.Dynamic["allowUserLogs"] != false {
		t.Fatalf("unexpected reloaded config after disk edit: %s", string(body))
	}
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusForbidden)

	// 4. Delete runtime-config.json -> reload cleanly reverts all overrides to baseline
	if err := os.Remove(cfgPath); err != nil {
		t.Fatalf("remove runtime-config.json: %v", err)
	}
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	afterDel := decodeJSON[struct {
		FileExists       bool            `json:"fileExists"`
		Dynamic          map[string]any  `json:"dynamic"`
		OverriddenFields map[string]bool `json:"overriddenFields"`
	}](t, body)
	if afterDel.FileExists || afterDel.Dynamic["allowUserLogs"] != true {
		t.Fatalf("expected recovery to baseline after file deletion: %s", string(body))
	}
	for k, v := range afterDel.OverriddenFields {
		if v {
			t.Fatalf("override %q remained true after deletion reload", k)
		}
	}
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusOK)
}

func TestTier4_CombinedProductionMuxSmoke(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	userCookie, _, _ := s.seedUserWithSession("smoker", false)
	adminCookie := s.adminLoginCookie()

	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusOK)

	checks := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		cookie  *http.Cookie
		want    int
	}{
		{"healthz", http.MethodGet, "/healthz", nil, nil, http.StatusOK},
		{"root redirect", http.MethodGet, "/", nil, userCookie, http.StatusFound},
		{"auth login page", http.MethodGet, "/auth/login", nil, nil, http.StatusOK},
		{"auth css asset", http.MethodGet, "/auth/assets/auth.css", nil, nil, http.StatusOK},
		{"admin login page", http.MethodGet, "/admin/login", nil, nil, http.StatusOK},
		{"admin dashboard", http.MethodGet, "/admin", nil, adminCookie, http.StatusOK},
		{"admin dashboard trailing slash", http.MethodGet, "/admin/", nil, adminCookie, http.StatusOK},
		{"admin js asset", http.MethodGet, "/admin/assets/app.js", nil, nil, http.StatusOK},
		{"admin config api", http.MethodGet, "/cloud-api/v1/admin/config", nil, adminCookie, http.StatusOK},
		{"portal account page", http.MethodGet, "/account", nil, userCookie, http.StatusOK},
		{"portal status api", http.MethodGet, "/cloud-api/v1/me/status", nil, userCookie, http.StatusOK},
		{"gateway shell asset", http.MethodGet, "/cloud-assets/workspace-shell.js", nil, nil, http.StatusOK},
		{"gateway tenant html", http.MethodGet, "/u/smoker/", map[string]string{"Accept": "text/html"}, userCookie, http.StatusOK},
		{"unknown route 404", http.MethodGet, "/no-such-route", nil, nil, http.StatusNotFound},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			r, b := s.doReq(tc.method, tc.path, nil, tc.headers, tc.cookie)
			requireStatus(t, r, b, tc.want)
		})
	}
}
