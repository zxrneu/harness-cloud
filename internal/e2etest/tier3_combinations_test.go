package e2etest

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
)

func TestTier3_DynamicConfigLiveSubscriptionPropagation(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()

	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// Baseline: user logs enabled, workspace shell injected, self-registration allowed
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs?tail=20", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doReq(http.MethodGet, "/u/alice/", nil, map[string]string{"Accept": "text/html"}, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `id="dsh-cloud-shell-script"`) {
		t.Fatalf("expected baseline workspace HTML to contain shell script")
	}

	_ = s.registerUser("bob", defaultUserPassword)

	// Toggle all 3 OFF via PUT /cloud-api/v1/admin/config
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"allowUserLogs":         false,
			"workspaceShellEnabled": false,
			"allowSelfRegistration": false,
		},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// Verify immediate live propagation to Portal, Gateway, and Auth
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs?tail=20", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusForbidden)
	logsErr := decodeJSON[map[string]any](t, body)
	if logsErr["disabled"] != true {
		t.Fatalf("expected disabled=true when allowUserLogs=false, got %s", string(body))
	}

	resp, body = s.doReq(http.MethodGet, "/u/alice/", nil, map[string]string{"Accept": "text/html"}, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), `id="dsh-cloud-shell-script"`) {
		t.Fatalf("workspace HTML still injected shell script after workspaceShellEnabled=false")
	}

	resp, body = s.doJSON(http.MethodPost, "/auth/register", map[string]any{
		"username":        "charlie",
		"password":        defaultUserPassword,
		"confirmPassword": defaultUserPassword,
	}, nil)
	requireStatus(t, resp, body, http.StatusForbidden)

	// Re-enable all 3 and verify live recovery
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"allowUserLogs":         true,
			"workspaceShellEnabled": true,
			"allowSelfRegistration": true,
		},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs?tail=20", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doReq(http.MethodGet, "/u/alice/", nil, map[string]string{"Accept": "text/html"}, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `id="dsh-cloud-shell-script"`) {
		t.Fatalf("workspace HTML did not recover shell injection after workspaceShellEnabled=true")
	}

	_ = s.registerUser("charlie", defaultUserPassword)
}

func TestTier3_AdminLLMProvidersToLiveProxyRoutingAndQuota(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()

	// 1. Admin creates p1 (OpenAI) via PUT and p2 (Anthropic) via import merge
	resp, body := s.doJSON(http.MethodPut, "/cloud-api/v1/admin/llm/providers/p1", map[string]any{
		"displayName":    "Provider One",
		"protocol":       "openai-completions",
		"baseUrl":        s.upstreamLLM.srv.URL,
		"apiKey":         "sk-live-p1-secret",
		"enabled":        true,
		"isDefault":      true,
		"defaultModelId": "deepseek-chat",
		"models":         []map[string]any{{"id": "deepseek-chat", "name": "DeepSeek Chat"}},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/import", map[string]any{
		"mode":          "merge",
		"dryRun":        false,
		"schemaVersion": 1,
		"providers": []any{map[string]any{
			"providerId":     "p2",
			"displayName":    "Provider Two",
			"protocol":       "anthropic-messages",
			"baseUrl":        s.upstreamLLM.srv.URL,
			"apiKey":         "sk-ant-live-p2",
			"enabled":        true,
			"isDefault":      false,
			"defaultModelId": "claude-sonnet",
			"models":         []map[string]any{{"id": "claude-sonnet", "name": "Claude Sonnet"}},
		}},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// 2. Start tenant alice and capture per-boot LLM virtual token from StartSpec
	aliceCookie, _, _ := s.seedUserWithSession("alice", false)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	spec, ok := s.driver.LastStartSpec("alice")
	if !ok || !strings.HasPrefix(spec.LLMVirtualToken, "dsh_vt_") {
		t.Fatalf("expected valid dsh_vt_* virtual token in StartSpec, got ok=%v tok=%q", ok, spec.LLMVirtualToken)
	}

	callLLM := func(path string, authHdr, authVal string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, s.llmSrv.URL+path, strings.NewReader(`{"model":"deepseek-chat"}`))
		if err != nil {
			t.Fatalf("NewRequest(%s): %v", path, err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(authHdr, authVal)
		r, err := s.client.Do(req)
		if err != nil {
			t.Fatalf("llmProxy call(%s): %v", path, err)
		}
		b, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			t.Fatalf("read llmProxy body: %v", err)
		}
		return r, b
	}

	// 3. Non-streaming JSON call to p1 (+30 tokens), verify real upstream key injected & virtual token scrubbed
	resp, body = callLLM("/internal/llm/p/p1/v1/chat/completions", "Authorization", "Bearer "+spec.LLMVirtualToken)
	requireStatus(t, resp, body, http.StatusOK)
	lastCall, ok := s.upstreamLLM.LastCall()
	if !ok || lastCall.Authorization != "Bearer sk-live-p1-secret" || strings.Contains(lastCall.Authorization, "dsh_vt_") {
		t.Fatalf("p1 upstream auth header mismatch: %+v", lastCall)
	}

	// 4. Streaming SSE call to p1 (+30 tokens -> total 60)
	resp, body = callLLM("/internal/llm/p/p1/v1/chat/completions?stream=1", "Authorization", "Bearer "+spec.LLMVirtualToken)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("streaming SSE response missing [DONE]: %s", string(body))
	}

	// 5. Anthropic provider p2 call via x-api-key (+40 tokens -> total 100)
	resp, body = callLLM("/internal/llm/p/p2/v1/messages", "x-api-key", spec.LLMVirtualToken)
	requireStatus(t, resp, body, http.StatusOK)
	lastCall, _ = s.upstreamLLM.LastCall()
	if lastCall.XAPIKey != "sk-ant-live-p2" {
		t.Fatalf("p2 upstream x-api-key=%q, want sk-ant-live-p2", lastCall.XAPIKey)
	}

	// Verify SQLite accounted all 100 tokens (poll briefly because llmproxy records usage right after flushing HTTP body)
	deadline := time.Now().Add(2 * time.Second)
	var used int64
	for time.Now().Before(deadline) {
		tenantRec, err := s.store.GetTenant(context.Background(), "alice")
		if err != nil {
			t.Fatalf("GetTenant(alice): %v", err)
		}
		used = tenantRec.LLMTokensUsed
		if used == 100 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if used != 100 {
		t.Fatalf("SQLite LLMTokensUsed=%d, want 100", used)
	}

	// 6. Admin sets llmTokenQuota=100 via PATCH -> next request returns 429
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/instances/alice/quotas", map[string]any{
		"llmTokenQuota": int64(100),
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = callLLM("/internal/llm/p/p1/v1/chat/completions", "Authorization", "Bearer "+spec.LLMVirtualToken)
	requireStatus(t, resp, body, http.StatusTooManyRequests)

	// Reset used tokens via PUT -> requests succeed again
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/instances/alice/quotas", map[string]any{
		"resetUsedTokens": true,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = callLLM("/internal/llm/p/p1/v1/chat/completions", "Authorization", "Bearer "+spec.LLMVirtualToken)
	requireStatus(t, resp, body, http.StatusOK)
}

func TestTier3_AdminPasswordResetToUserPasswordRotationUnlock(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()

	// Create user with 2 active sessions
	sessA, _, _ := s.seedUserWithSession("alice", false)
	rawB, _, err := s.auth.CreateUserSession(context.Background(), "alice", "device-b", "127.0.0.2", false)
	if err != nil {
		t.Fatalf("CreateUserSession B: %v", err)
	}
	sessB := &http.Cookie{Name: auth.SessionCookieName, Value: rawB}

	// Admin resets password with mustChangePassword=true
	const tempPass = "TempResetPass!123"
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/admin/users/alice/reset-password", map[string]any{
		"newPassword":        tempPass,
		"mustChangePassword": true,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// Both prior sessions must be invalidated (401)
	for i, c := range []*http.Cookie{sessA, sessB} {
		resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, c)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("old session %d still accepted after admin reset-password: status=%d body=%s", i, resp.StatusCode, string(body))
		}
	}

	// User logs in with temp password (plus a second concurrent session to verify revocation on rotation)
	resp, body, tempSess1 := s.loginUser("alice", tempPass, false)
	requireStatus(t, resp, body, http.StatusOK)
	loginOut := decodeJSON[map[string]any](t, body)
	if loginOut["mustChangePassword"] != true {
		t.Fatalf("expected mustChangePassword=true after login, got %v", loginOut)
	}
	rawTemp2, _, err := s.auth.CreateUserSession(context.Background(), "alice", "device-temp2", "127.0.0.3", false)
	if err != nil {
		t.Fatalf("CreateUserSession temp2: %v", err)
	}
	tempSess2 := &http.Cookie{Name: auth.SessionCookieName, Value: rawTemp2}

	// While mustChangePassword=true, portal start & workspace API are blocked (403)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, tempSess1)
	requireStatus(t, resp, body, http.StatusForbidden)
	resp, body = s.doReq(http.MethodGet, "/u/alice/api/ping", nil, nil, tempSess1)
	requireStatus(t, resp, body, http.StatusForbidden)

	// User rotates password via /cloud-api/v1/me/password using tempSess1
	const finalPass = "FinalStrongPass!456"
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/password", map[string]any{
		"currentPassword": tempPass,
		"newPassword":     finalPass,
		"confirmPassword": finalPass,
	}, nil, tempSess1)
	requireStatus(t, resp, body, http.StatusOK)
	pwOut := decodeJSON[map[string]any](t, body)
	if pwOut["updated"] != true || pwOut["mustChangePassword"] != false {
		t.Fatalf("unexpected /me/password response: %v", pwOut)
	}
	rotatedCookie := findCookie(resp, auth.SessionCookieName)
	if rotatedCookie == nil || rotatedCookie.Value == "" || rotatedCookie.Value == tempSess1.Value {
		t.Fatalf("expected fresh rotated session cookie after /me/password")
	}

	// Both old tempSess1 and other tempSess2 must now be revoked (401)
	for name, old := range map[string]*http.Cookie{"tempSess1": tempSess1, "tempSess2": tempSess2} {
		resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, old)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s was not revoked after password change: status=%d", name, resp.StatusCode)
		}
	}

	// New rotated cookie immediately unlocks portal start & workspace API
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, rotatedCookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doReq(http.MethodGet, "/u/alice/api/ping", nil, nil, rotatedCookie)
	requireStatus(t, resp, body, http.StatusOK)
}

func TestTier3_PortalDshHomeExportModifyImportWithQuiesce(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	aliceCookie, _, _ := s.seedUserWithSession("alice", false)

	// Start live instance
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if _, running := s.manager.GetRunning("alice"); !running {
		t.Fatalf("expected alice to be running")
	}

	// Write files under .dsh/ including cache/ (must be excluded from export)
	dshDir := s.tenantDshDir("alice")
	if err := os.MkdirAll(filepath.Join(dshDir, "sessions"), 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dshDir, "cache"), 0o700); err != nil {
		t.Fatalf("mkdir cache: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dshDir, "config.yaml"), []byte("theme: dark\n"), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dshDir, "sessions", "s1.json"), []byte(`{"id":"s1"}`), 0o600); err != nil {
		t.Fatalf("write s1.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dshDir, "cache", "tmp.bin"), []byte("skip-me"), 0o600); err != nil {
		t.Fatalf("write cache/tmp.bin: %v", err)
	}

	// Export while running -> quiesces/stops instance and excludes cache/
	resp, archiveBytes := s.doReq(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil, nil, aliceCookie)
	requireStatus(t, resp, archiveBytes, http.StatusOK)
	if resp.Header.Get("Content-Type") != "application/gzip" {
		t.Fatalf("export Content-Type=%q, want application/gzip", resp.Header.Get("Content-Type"))
	}
	if _, running := s.manager.GetRunning("alice"); running {
		t.Fatalf("expected export to quiesce/stop running instance")
	}
	entries := readTarGzEntries(t, archiveBytes)
	if string(entries["config.yaml"]) != "theme: dark\n" {
		t.Fatalf("exported config.yaml=%q, want theme: dark", string(entries["config.yaml"]))
	}
	if string(entries["sessions/s1.json"]) != `{"id":"s1"}` {
		t.Fatalf("exported sessions/s1.json=%q", string(entries["sessions/s1.json"]))
	}
	for name := range entries {
		if strings.HasPrefix(name, "cache/") {
			t.Fatalf("exported archive unexpectedly included cache entry %q", name)
		}
	}

	// Mutate .dsh/ on disk & restart instance
	if err := os.WriteFile(filepath.Join(dshDir, "config.yaml"), []byte("theme: corrupted\n"), 0o600); err != nil {
		t.Fatalf("mutate config.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dshDir, "extra.txt"), []byte("stale-file"), 0o600); err != nil {
		t.Fatalf("write extra.txt: %v", err)
	}
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// Import original archive while running -> quiesces instance and restores original contents
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(archiveBytes), nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if _, running := s.manager.GetRunning("alice"); running {
		t.Fatalf("expected import to quiesce/stop running instance")
	}

	gotCfg, err := os.ReadFile(filepath.Join(dshDir, "config.yaml"))
	if err != nil || string(gotCfg) != "theme: dark\n" {
		t.Fatalf("restored config.yaml=(%q, %v), want theme: dark", string(gotCfg), err)
	}
	if _, err := os.Stat(filepath.Join(dshDir, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected extra.txt to be replaced/removed by import, err=%v", err)
	}

	// Restart workspace & verify healthy proxy
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doReq(http.MethodGet, "/u/alice/api/ping", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// Active tasks block non-forced stop and export (409 Conflict), while ?force=1 overrides (200 OK)
	s.driver.SetActiveTasks("alice", true)
	defer s.driver.SetActiveTasks("alice", false)

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/stop", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusConflict)
	if _, running := s.manager.GetRunning("alice"); !running {
		t.Fatalf("expected alice to remain running after active-task stop conflict")
	}

	resp, body = s.doReq(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusConflict)
	if _, running := s.manager.GetRunning("alice"); !running {
		t.Fatalf("expected alice to remain running after active-task export conflict")
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/stop?force=1", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if _, running := s.manager.GetRunning("alice"); running {
		t.Fatalf("expected ?force=1 stop to stop alice despite active tasks")
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, aliceCookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, forcedTar := s.doReq(http.MethodGet, "/cloud-api/v1/me/dsh-home/export?force=1", nil, nil, aliceCookie)
	requireStatus(t, resp, forcedTar, http.StatusOK)
	if _, running := s.manager.GetRunning("alice"); running {
		t.Fatalf("expected ?force=1 export to quiesce alice despite active tasks")
	}
	forcedEntries := readTarGzEntries(t, forcedTar)
	if string(forcedEntries["config.yaml"]) != "theme: dark\n" {
		t.Fatalf("forced export config.yaml=%q, want theme: dark", string(forcedEntries["config.yaml"]))
	}
}
