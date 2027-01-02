package e2etest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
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
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func TestTier1_AuthAndSessions(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	// 1. /auth/assets/auth.css (GET & HEAD)
	resp, cssBody := s.doReq(http.MethodGet, "/auth/assets/auth.css", nil, nil)
	requireStatus(t, resp, cssBody, http.StatusOK)
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/css") {
		t.Fatalf("auth.css Content-Type=%q, want text/css", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("auth.css Cache-Control=%q, want no-cache", resp.Header.Get("Cache-Control"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("auth.css X-Content-Type-Options=%q, want nosniff", resp.Header.Get("X-Content-Type-Options"))
	}
	for _, token := range []string{":root", "--bg", "--accent", "color-scheme"} {
		if !strings.Contains(string(cssBody), token) {
			t.Fatalf("auth.css missing expected token %q", token)
		}
	}
	headResp, headBody := s.doReq(http.MethodHead, "/auth/assets/auth.css", nil, nil)
	requireStatus(t, headResp, headBody, http.StatusOK)
	if len(headBody) != 0 {
		t.Fatalf("HEAD /auth/assets/auth.css returned %d bytes, want 0", len(headBody))
	}

	// 2. GET /auth/register page & POST /auth/register JSON
	resp, body := s.doReq(http.MethodGet, "/auth/register", nil, nil)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("GET /auth/register Cache-Control=%q, want no-store", resp.Header.Get("Cache-Control"))
	}

	userCookie := s.registerUser("alice", defaultUserPassword)
	if !userCookie.HttpOnly || userCookie.Path != "/" || userCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected session cookie attrs: %+v", userCookie)
	}

	// Already authenticated GET /auth/login redirects to workspace
	resp, body = s.doReq(http.MethodGet, "/auth/login", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusFound)
	if loc := resp.Header.Get("Location"); loc != "/u/alice/" {
		t.Fatalf("authed GET /auth/login Location=%q, want /u/alice/", loc)
	}

	// 3. GET /auth/logout returns confirm HTML and MUST NOT clear session cookie
	resp, body = s.doReq(http.MethodGet, "/auth/logout", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if cleared := findCookie(resp, auth.SessionCookieName); cleared != nil && cleared.MaxAge < 0 {
		t.Fatalf("GET /auth/logout must not clear %s cookie", auth.SessionCookieName)
	}
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusOK)

	// 4. POST /auth/logout clears cookie and invalidates DB session
	resp, body = s.doJSON(http.MethodPost, "/auth/logout", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusOK)
	out := decodeJSON[map[string]any](t, body)
	if out["loggedOut"] != true {
		t.Fatalf("POST /auth/logout body=%v, want loggedOut=true", out)
	}
	cleared := findCookie(resp, auth.SessionCookieName)
	if cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("POST /auth/logout did not clear session cookie: %+v", cleared)
	}
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusUnauthorized)

	// 5. POST /auth/login JSON + POST /admin/login JSON cookies
	resp, body, freshCookie := s.loginUser("alice", defaultUserPassword, false)
	requireStatus(t, resp, body, http.StatusOK)
	loginPayload := decodeJSON[map[string]any](t, body)
	if loginPayload["authenticated"] != true || loginPayload["username"] != "alice" {
		t.Fatalf("unexpected login response: %v", loginPayload)
	}
	if freshCookie == nil || freshCookie.Value == "" {
		t.Fatalf("POST /auth/login missing %s cookie", auth.SessionCookieName)
	}
	adminCookie := s.adminLoginCookie()
	if adminCookie.Name != auth.AdminCookieName {
		t.Fatalf("unexpected admin cookie name %q", adminCookie.Name)
	}

	// 6. Exported zero-prod-caller symbols: IssueSessionToken / VerifyToken / IssueAdminToken
	tok, exp, err := s.auth.IssueSessionToken("alice", "alice")
	if err != nil || tok == "" || !exp.After(time.Now()) {
		t.Fatalf("IssueSessionToken failed: tok=%q exp=%v err=%v", tok, exp, err)
	}
	principal, err := s.auth.VerifyToken(tok)
	if err != nil {
		t.Fatalf("VerifyToken(session) failed: %v", err)
	}
	if principal.TenantID != "alice" || principal.Subject != "alice" {
		t.Fatalf("unexpected principal: %+v", principal)
	}
	adminTok, _, err := s.auth.IssueAdminToken(defaultAdminUser)
	if err != nil {
		t.Fatalf("IssueAdminToken failed: %v", err)
	}
	if _, err := s.auth.VerifyToken(adminTok); err == nil {
		t.Fatalf("VerifyToken accepted admin token as tenant token; expected rejection")
	}

	// 7. Exported store.CreateUser zero-prod-caller contract
	ctx := context.Background()
	created, err := s.store.CreateUser(ctx, store.UserRecord{
		Username:     "directuser",
		DisplayName:  "Direct User",
		Email:        "direct@example.com",
		PasswordHash: getSharedPasswordHash(t),
		Status:       store.UserActive,
	})
	if err != nil {
		t.Fatalf("store.CreateUser failed: %v", err)
	}
	fetched, err := s.store.GetUser(ctx, created.Username)
	if err != nil || fetched.Username != "directuser" || fetched.Email != "direct@example.com" {
		t.Fatalf("store.GetUser after CreateUser failed: rec=%+v err=%v", fetched, err)
	}

	// 8. Exported auth.Handle{Login,Register,Logout,Asset} direct handler signatures
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		path    string
		want    int
	}{
		{"HandleLogin", s.auth.HandleLogin, "/auth/login", http.StatusOK},
		{"HandleRegister", s.auth.HandleRegister, "/auth/register", http.StatusOK},
		{"HandleLogout", s.auth.HandleLogout, "/auth/logout", http.StatusOK},
		{"HandleAsset", s.auth.HandleAsset, "/auth/assets/auth.css", http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		tc.handler(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("direct %s(%s) status=%d, want %d", tc.name, tc.path, rec.Code, tc.want)
		}
	}
}

func TestTier1_DynamicConfig27FieldsAndFirecrackerStatic(t *testing.T) {
	t.Parallel()
	s := newTestStack(t, func(cfg *config.Config) {
		cfg.Driver = "podman"
	})
	hdrs := s.adminHeaders()

	// 1. GET /cloud-api/v1/admin/config & Firecracker StaticConfigView fields
	resp, body := s.doJSON(http.MethodGet, "/cloud-api/v1/admin/config", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	type adminCfgResp struct {
		FilePath                string          `json:"filePath"`
		FileExists              bool            `json:"fileExists"`
		Static                  map[string]any  `json:"static"`
		Dynamic                 map[string]any  `json:"dynamic"`
		Defaults                map[string]any  `json:"defaults"`
		OverriddenFields        map[string]bool `json:"overriddenFields"`
		AffectedContainerFields []string        `json:"affectedContainerFields"`
	}
	initial := decodeJSON[adminCfgResp](t, body)
	if initial.FileExists {
		t.Fatalf("expected fileExists=false before first save")
	}
	if initial.Static["firecrackerKernelPath"] != "/var/lib/dsh-cloud/vmlinux" ||
		initial.Static["firecrackerRootfsPath"] != "/var/lib/dsh-cloud/rootfs.ext4" ||
		initial.Static["firecrackerJailerPath"] != "/usr/bin/jailer" ||
		initial.Static["firecrackerEnableSnap"] != true {
		t.Fatalf("unexpected Firecracker static fields: %+v", initial.Static)
	}
	if len(initial.OverriddenFields) != 43 {
		t.Fatalf("overriddenFields len=%d, want 43", len(initial.OverriddenFields))
	}

	// 2. PUT /cloud-api/v1/admin/config exercising ALL 43 DynamicOverrides fields
	all36 := map[string]any{
		"idleTimeout":                "20m",
		"idleCheckInterval":          "30s",
		"scheduleWakeLead":           "25s",
		"scheduleMinAwake":           "3m",
		"bootTimeout":                "1m",
		"wakeHoldTimeout":            "15s",
		"stopGracePeriod":            "12s",
		"defaultCpuMilli":            3000,
		"defaultMemoryBytes":         int64(1073741824),
		"nodeMaxOldSpacePercent":     60,
		"defaultDiskQuotaBytes":      int64(5368709120),
		"defaultLlmTokenQuota":       int64(500000),
		"maxRunningInstances":        25,
		"maxImportArchiveBytes":      int64(2097152),
		"maxWorkspaceUploadBytes":    int64(134217728),
		"outboundHttpProxy":          "http://proxy.internal:3128",
		"containerImage":             "localhost/dsh-cloud-guest:v2",
		"piEnabled":                  true,
		"piRoamSharingEnabled":       true,
		"piContainerImage":           "localhost/dsh-cloud-pi:v2",
		"superAgentEnabled":          true,
		"superAgentContainerImage":   "localhost/harness-cloud-superagent:v2",
		"superAgentCpuMilli":         4000,
		"superAgentMemoryBytes":      int64(2147483648),
		"superAgentMaxKeepAlive":     5,
		"superAgentWebhookMinAwake":  "6m",
		"defaultWorkspace":           "pi-web",
		"cubeSandboxTemplateId":      "tmpl-custom-v2",
		"llmProxyContainerHost":      "llm-host.internal",
		"llmProxyAllowAllPaths":      true,
		"allowSelfRegistration":      false,
		"workspaceShellEnabled":      false,
		"allowUserLogs":              false,
		"previewBaseDomain":          "preview.example.com",
		"previewPathFallbackEnabled": false,
		"previewSharingEnabled":      true,
		"sessionTtl":                 "30m",
		"rememberSessionTtl":         "2h",
		"oidcIssuer":                 "https://idp.example.com",
		"oidcJwksUrl":                "https://idp.example.com/.well-known/jwks.json",
		"oidcAudience":               "harness-cloud-aud",
		"upstreamLlmBaseUrl":         "https://llm.override.example.com",
	}
	newMasterKey := "sk-override-newkey-987654"
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides":                  all36,
		"masterDeepSeekApiKeyAction": "set",
		"masterDeepSeekApiKey":       newMasterKey,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), newMasterKey) {
		t.Fatalf("PUT /admin/config leaked plaintext masterDeepSeekApiKey in response")
	}
	updated := decodeJSON[adminCfgResp](t, body)
	if !updated.FileExists {
		t.Fatalf("expected fileExists=true after PUT")
	}
	for key, isOverridden := range updated.OverriddenFields {
		if !isOverridden {
			t.Fatalf("expected overriddenFields[%q]=true after setting all 37 fields", key)
		}
	}
	// Assert effective Dynamic values for EVERY ONE of the 42 non-secret fields
	wantDynamic := map[string]any{
		"idleTimeout":                "20m",
		"idleCheckInterval":          "30s",
		"scheduleWakeLead":           "25s",
		"scheduleMinAwake":           "3m",
		"bootTimeout":                "1m",
		"wakeHoldTimeout":            "15s",
		"stopGracePeriod":            "12s",
		"defaultCpuMilli":            float64(3000),
		"defaultMemoryBytes":         float64(1073741824),
		"nodeMaxOldSpacePercent":     float64(60),
		"defaultDiskQuotaBytes":      float64(5368709120),
		"defaultLlmTokenQuota":       float64(500000),
		"maxRunningInstances":        float64(25),
		"maxImportArchiveBytes":      float64(2097152),
		"maxWorkspaceUploadBytes":    float64(134217728),
		"outboundHttpProxy":          "http://proxy.internal:3128",
		"containerImage":             "localhost/dsh-cloud-guest:v2",
		"piEnabled":                  true,
		"piRoamSharingEnabled":       true,
		"piContainerImage":           "localhost/dsh-cloud-pi:v2",
		"superAgentEnabled":          true,
		"superAgentContainerImage":   "localhost/harness-cloud-superagent:v2",
		"superAgentCpuMilli":         float64(4000),
		"superAgentMemoryBytes":      float64(2147483648),
		"superAgentMaxKeepAlive":     float64(5),
		"superAgentWebhookMinAwake":  "6m",
		"defaultWorkspace":           "pi-web",
		"cubeSandboxTemplateId":      "tmpl-custom-v2",
		"llmProxyContainerHost":      "llm-host.internal",
		"llmProxyAllowAllPaths":      true,
		"allowSelfRegistration":      false,
		"workspaceShellEnabled":      false,
		"allowUserLogs":              false,
		"previewBaseDomain":          "preview.example.com",
		"previewPathFallbackEnabled": false,
		"previewSharingEnabled":      true,
		"sessionTtl":                 "30m",
		"rememberSessionTtl":         "2h",
		"oidcIssuer":                 "https://idp.example.com",
		"oidcJwksUrl":                "https://idp.example.com/.well-known/jwks.json",
		"oidcAudience":               "harness-cloud-aud",
		"upstreamLlmBaseUrl":         "https://llm.override.example.com",
	}
	if len(wantDynamic) != len(all36) {
		t.Fatalf("wantDynamic has %d entries, want %d", len(wantDynamic), len(all36))
	}
	for k, want := range wantDynamic {
		if got := updated.Dynamic[k]; got != want {
			t.Fatalf("updated.Dynamic[%q]=%#v (%T), want %#v (%T)", k, got, got, want, want)
		}
	}
	if updated.Dynamic["hasMasterDeepSeekApiKey"] != true || updated.Dynamic["masterDeepSeekApiKeyPreview"] != "sk-****7654" {
		t.Fatalf("unexpected masterDeepSeekApiKey redaction: has=%v preview=%v",
			updated.Dynamic["hasMasterDeepSeekApiKey"], updated.Dynamic["masterDeepSeekApiKeyPreview"])
	}
	if len(updated.AffectedContainerFields) != 10 {
		t.Fatalf("affectedContainerFields=%v, want all 10 container fields", updated.AffectedContainerFields)
	}

	// Verify live RuntimeStore.Current() reflects all 37 effective fields
	eff := s.runtimeCfg.Current()
	if eff.IdleTimeout != 20*time.Minute ||
		eff.IdleCheckInterval != 30*time.Second ||
		eff.ScheduleWakeLead != 25*time.Second ||
		eff.ScheduleMinAwake != 3*time.Minute ||
		eff.BootTimeout != time.Minute ||
		eff.WakeHoldTimeout != 15*time.Second ||
		eff.StopGracePeriod != 12*time.Second ||
		eff.DefaultCPUMilli != 3000 ||
		eff.DefaultMemoryBytes != 1073741824 ||
		eff.NodeMaxOldSpacePercent != 60 ||
		eff.DefaultDiskQuotaBytes != 5368709120 ||
		eff.DefaultLLMTokenQuota != 500000 ||
		eff.MaxRunningInstances != 25 ||
		eff.MaxImportArchiveBytes != 2097152 ||
		eff.MaxWorkspaceUploadBytes != 134217728 ||
		eff.OutboundHTTPProxy != "http://proxy.internal:3128" ||
		eff.ContainerImage != "localhost/dsh-cloud-guest:v2" ||
		eff.PiEnabled != true ||
		eff.PiRoamSharingEnabled != true ||
		eff.PiContainerImage != "localhost/dsh-cloud-pi:v2" ||
		eff.DefaultWorkspace != "pi-web" ||
		eff.CubeSandboxTemplateID != "tmpl-custom-v2" ||
		eff.LLMProxyContainerHost != "llm-host.internal" ||
		eff.LLMProxyAllowAllPaths != true ||
		eff.AllowSelfRegistration != false ||
		eff.WorkspaceShellEnabled != false ||
		eff.AllowUserLogs != false ||
		eff.PreviewBaseDomain != "preview.example.com" ||
		eff.PreviewPathFallbackEnabled != false ||
		eff.PreviewSharingEnabled != true ||
		eff.SessionTTL != 30*time.Minute ||
		eff.RememberSessionTTL != 2*time.Hour ||
		eff.OIDCIssuer != "https://idp.example.com" ||
		eff.OIDCJWKSURL != "https://idp.example.com/.well-known/jwks.json" ||
		eff.OIDCAudience != "harness-cloud-aud" ||
		eff.UpstreamLLMBaseURL != "https://llm.override.example.com" ||
		eff.MasterDeepSeekAPIKey != newMasterKey {
		t.Fatalf("runtimeCfg.Current() did not reflect all 37 updated effective fields: %+v", eff)
	}

	// Verify runtime-config.json on disk with 0600 permissions
	cfgPath := filepath.Join(s.dataDir, config.RuntimeConfigFilename)
	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat runtime-config.json: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("runtime-config.json perm=%o, want 0600", perm)
	}

	// 3. Clearing fields via JSON null reverts both overridden flags and effective values to defaults
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"idleTimeout":   nil,
			"allowUserLogs": nil,
		},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	afterNull := decodeJSON[adminCfgResp](t, body)
	if afterNull.OverriddenFields["idleTimeout"] || afterNull.OverriddenFields["allowUserLogs"] {
		t.Fatalf("JSON null did not clear idleTimeout/allowUserLogs overrides")
	}
	if afterNull.Dynamic["idleTimeout"] != initial.Defaults["idleTimeout"] {
		t.Fatalf("afterNull.Dynamic[idleTimeout]=%#v, want default %#v", afterNull.Dynamic["idleTimeout"], initial.Defaults["idleTimeout"])
	}
	if afterNull.Dynamic["allowUserLogs"] != initial.Defaults["allowUserLogs"] {
		t.Fatalf("afterNull.Dynamic[allowUserLogs]=%#v, want default %#v", afterNull.Dynamic["allowUserLogs"], initial.Defaults["allowUserLogs"])
	}
	if !afterNull.OverriddenFields["defaultCpuMilli"] || afterNull.Dynamic["stopGracePeriod"] != "12s" {
		t.Fatalf("unrelated overrides should remain set: defaultCpuMilli=%v stopGracePeriod=%v",
			afterNull.OverriddenFields["defaultCpuMilli"], afterNull.Dynamic["stopGracePeriod"])
	}
	if effAfterNull := s.runtimeCfg.Current(); effAfterNull.AllowUserLogs != true || effAfterNull.StopGracePeriod != 12*time.Second {
		t.Fatalf("runtimeCfg.Current() after null clear: allowUserLogs=%v stopGracePeriod=%v",
			effAfterNull.AllowUserLogs, effAfterNull.StopGracePeriod)
	}

	// 4. Reload from disk preserves remaining overrides
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	reloaded := decodeJSON[adminCfgResp](t, body)
	if reloaded.Dynamic["defaultCpuMilli"] != float64(3000) {
		t.Fatalf("reloaded defaultCpuMilli=%v, want 3000", reloaded.Dynamic["defaultCpuMilli"])
	}

	// 5. Partial reset & full reset
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reset", map[string]any{
		"fields": []string{"defaultCpuMilli", "workspaceShellEnabled"},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	partial := decodeJSON[adminCfgResp](t, body)
	if partial.OverriddenFields["defaultCpuMilli"] || partial.OverriddenFields["workspaceShellEnabled"] {
		t.Fatalf("partial reset did not clear requested fields")
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reset", map[string]any{
		"all": true,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	resetAll := decodeJSON[adminCfgResp](t, body)
	for key, isOverridden := range resetAll.OverriddenFields {
		if isOverridden {
			t.Fatalf("reset all left field %q overridden", key)
		}
	}

	// 6. Exported RuntimeStore.Apply, OverriddenMap, Count, Clone, ClearField
	idleStr := "17m"
	allowLogs := false
	ov := config.DynamicOverrides{
		IdleTimeout:   &idleStr,
		AllowUserLogs: &allowLogs,
	}
	if ov.Count() != 2 {
		t.Fatalf("DynamicOverrides.Count()=%d, want 2", ov.Count())
	}
	ovMap := ov.OverriddenMap()
	if len(ovMap) != 43 || !ovMap["idleTimeout"] || !ovMap["allowUserLogs"] || ovMap["defaultCpuMilli"] {
		t.Fatalf("unexpected OverriddenMap: len=%d idle=%v logs=%v cpu=%v",
			len(ovMap), ovMap["idleTimeout"], ovMap["allowUserLogs"], ovMap["defaultCpuMilli"])
	}
	cloned := ov.Clone()
	if !cloned.ClearField("allowUserLogs") || cloned.Count() != 1 || ov.Count() != 2 {
		t.Fatalf("Clone/ClearField mutated original or failed: orig=%d cloned=%d", ov.Count(), cloned.Count())
	}
	appliedCfg, err := s.runtimeCfg.Apply(cloned)
	if err != nil {
		t.Fatalf("RuntimeStore.Apply failed: %v", err)
	}
	if appliedCfg.IdleTimeout != 17*time.Minute {
		t.Fatalf("RuntimeStore.Apply IdleTimeout=%v, want 17m", appliedCfg.IdleTimeout)
	}
}

func TestTier1_AdminLLMProvidersCRUDExportImport(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()

	// Initially empty
	resp, body := s.doJSON(http.MethodGet, "/cloud-api/v1/admin/llm/providers", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	listResp := decodeJSON[struct {
		Providers []map[string]any `json:"providers"`
	}](t, body)
	if len(listResp.Providers) != 0 {
		t.Fatalf("expected 0 initial providers, got %d", len(listResp.Providers))
	}

	// PUT create provider with secret key
	secretKey := "sk-deepseek-secret-123456"
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/llm/providers/deepseek", map[string]any{
		"displayName":    "DeepSeek Official",
		"protocol":       "openai-completions",
		"baseUrl":        s.upstreamLLM.srv.URL,
		"apiKey":         secretKey,
		"enabled":        true,
		"isDefault":      true,
		"defaultModelId": "deepseek-chat",
		"models": []map[string]any{
			{"id": "deepseek-chat", "name": "DeepSeek Chat", "input": []string{"text"}},
		},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), secretKey) {
		t.Fatalf("PUT provider response leaked plaintext API key")
	}
	putResp := decodeJSON[struct {
		Provider map[string]any `json:"provider"`
	}](t, body)
	if putResp.Provider["hasApiKey"] != true || putResp.Provider["apiKeyPreview"] != "sk-****3456" {
		t.Fatalf("unexpected provider key preview: %+v", putResp.Provider)
	}

	// GET list never leaks plaintext key
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/llm/providers", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), secretKey) {
		t.Fatalf("GET providers leaked plaintext API key")
	}

	// POST /test probes fake upstream /models
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/providers/deepseek/test", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	testResp := decodeJSON[map[string]any](t, body)
	if testResp["ok"] != true {
		t.Fatalf("provider /test returned ok=%v body=%s", testResp["ok"], string(body))
	}

	// POST /discover-models reuses stored API key for same-origin provider
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/discover-models", map[string]any{
		"providerId": "deepseek",
		"protocol":   "openai-completions",
		"baseUrl":    s.upstreamLLM.srv.URL,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	discResp := decodeJSON[struct {
		Models []map[string]any `json:"models"`
	}](t, body)
	if len(discResp.Models) < 2 {
		t.Fatalf("discover-models returned %d models, want >= 2", len(discResp.Models))
	}

	// POST /export includes Content-Disposition attachment & plaintext key
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/export", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	cd := resp.Header.Get("Content-Disposition")
	if !strings.Contains(cd, "attachment;") || !strings.Contains(cd, ".json") {
		t.Fatalf("export Content-Disposition=%q, want attachment .json", cd)
	}
	if !strings.Contains(string(body), secretKey) {
		t.Fatalf("export document did not contain plaintext apiKey")
	}

	// POST /import dryRun: true MUST NOT mutate DB
	anthropicProv := map[string]any{
		"providerId":     "anthropic",
		"displayName":    "Anthropic",
		"protocol":       "anthropic-messages",
		"baseUrl":        s.upstreamLLM.srv.URL,
		"apiKey":         "sk-ant-key-abcdef1234",
		"enabled":        true,
		"isDefault":      false,
		"defaultModelId": "claude-sonnet",
		"models":         []map[string]any{{"id": "claude-sonnet", "name": "Claude Sonnet"}},
	}
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/import", map[string]any{
		"mode":          "merge",
		"dryRun":        true,
		"schemaVersion": 1,
		"providers":     []any{anthropicProv},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	dryResp := decodeJSON[struct {
		DryRun  bool `json:"dryRun"`
		Summary struct {
			Created []string `json:"created"`
		} `json:"summary"`
	}](t, body)
	if !dryResp.DryRun || len(dryResp.Summary.Created) != 1 || dryResp.Summary.Created[0] != "anthropic" {
		t.Fatalf("unexpected dryRun response: %s", string(body))
	}
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/llm/providers", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), `"anthropic"`) {
		t.Fatalf("dryRun import mutated SQLite DB")
	}

	// POST /import mode: merge commits anthropic alongside deepseek
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/import", map[string]any{
		"mode":          "merge",
		"dryRun":        false,
		"schemaVersion": 1,
		"providers":     []any{anthropicProv},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	mergeResp := decodeJSON[struct {
		Providers []map[string]any `json:"providers"`
	}](t, body)
	if len(mergeResp.Providers) != 2 {
		t.Fatalf("after merge expected 2 providers, got %d", len(mergeResp.Providers))
	}

	// POST /import mode: replace replaces all prior providers with gemini
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/import", map[string]any{
		"mode":          "replace",
		"dryRun":        false,
		"schemaVersion": 1,
		"providers": []any{map[string]any{
			"providerId":     "gemini",
			"displayName":    "Gemini",
			"protocol":       "google-generative-ai",
			"baseUrl":        s.upstreamLLM.srv.URL,
			"apiKey":         "AIza-test-gemini-9999",
			"enabled":        true,
			"isDefault":      true,
			"defaultModelId": "gemini-2.5-pro",
			"models":         []map[string]any{{"id": "gemini-2.5-pro", "name": "Gemini 2.5 Pro"}},
		}},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	repResp := decodeJSON[struct {
		Summary struct {
			Created []string `json:"created"`
			Deleted []string `json:"deleted"`
		} `json:"summary"`
		Providers []map[string]any `json:"providers"`
	}](t, body)
	if len(repResp.Providers) != 1 || len(repResp.Summary.Deleted) != 2 {
		t.Fatalf("replace import unexpected result: %s", string(body))
	}

	// DELETE provider & verify 404 on second delete
	resp, body = s.doJSON(http.MethodDelete, "/cloud-api/v1/admin/llm/providers/gemini", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodDelete, "/cloud-api/v1/admin/llm/providers/gemini", nil, hdrs)
	requireStatus(t, resp, body, http.StatusNotFound)
}

func TestTier1_AdminInstancesAndUsers(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()

	// 1. Pre-create tenant instance & list/detail
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/admin/instances", map[string]any{
		"tenantId":       "orphan",
		"llmTokenQuota":  int64(50000),
		"diskQuotaBytes": int64(2 * 1024 * 1024 * 1024),
	}, hdrs)
	requireStatus(t, resp, body, http.StatusCreated)

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/instances", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"orphan"`) {
		t.Fatalf("instances list missing orphan: %s", string(body))
	}

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/instances/orphan", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// 2. Quotas via BOTH PATCH and PUT
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/instances/orphan/quotas", map[string]any{
		"llmTokenQuota": int64(80000),
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `80000`) {
		t.Fatalf("PATCH quotas did not reflect 80000: %s", string(body))
	}
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/instances/orphan/quotas", map[string]any{
		"llmTokenQuota":   int64(90000),
		"resetUsedTokens": true,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `90000`) {
		t.Fatalf("PUT quotas did not reflect 90000: %s", string(body))
	}

	// 3. Start, logs, disk-usage, restart, stop
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/instances/orphan/start", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"running"`) {
		t.Fatalf("start did not transition orphan to running: %s", string(body))
	}

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/instances/orphan/logs?tail=50", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	logsView := decodeJSON[map[string]any](t, body)
	logsText, ok := logsView["logs"].(string)
	if logsView["supported"] != true || !ok || !strings.Contains(logsText, "booted orphan") {
		t.Fatalf("unexpected admin logs view: %s", string(body))
	}

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/instances/orphan/disk-usage", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	duView := decodeJSON[map[string]any](t, body)
	if duView["exists"] != true {
		t.Fatalf("unexpected admin disk-usage view: %s", string(body))
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/instances/orphan/restart", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if s.driver.StartCount("orphan") < 2 {
		t.Fatalf("restart did not re-start orphan instance")
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/instances/orphan/stop", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// 4. Users: list unbound tenant, adopt via POST /users, patch, disable, revoke, reset-password, delete
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/users", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	usersList := decodeJSON[struct {
		UnboundTenants []map[string]any `json:"unboundTenants"`
	}](t, body)
	if len(usersList.UnboundTenants) != 1 || usersList.UnboundTenants[0]["tenantId"] != "orphan" {
		t.Fatalf("expected orphan in unboundTenants, got: %s", string(body))
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/users", map[string]any{
		"username":    "orphan",
		"password":    defaultUserPassword,
		"displayName": "Orphan Adopted",
		"email":       "orphan@example.com",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusCreated)

	// Update profile
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/users/orphan", map[string]any{
		"displayName": "Orphan Renamed",
		"email":       "renamed@example.com",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// Disable user revokes active sessions
	rawTok, _, err := s.auth.CreateUserSession(context.Background(), "orphan", "agent", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	orphanCookie := &http.Cookie{Name: auth.SessionCookieName, Value: rawTok}
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/users/orphan", map[string]any{
		"status": "disabled",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, orphanCookie)
	requireStatus(t, resp, body, http.StatusUnauthorized)

	// Re-enable, create session, revoke-sessions, reset-password
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/users/orphan", map[string]any{
		"status": "active",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	_, _, err = s.auth.CreateUserSession(context.Background(), "orphan", "agent", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/users/orphan/revoke-sessions", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	revResp := decodeJSON[map[string]any](t, body)
	revokedCount, ok := revResp["revoked"].(float64)
	if !ok || revokedCount < 1 {
		t.Fatalf("revoke-sessions revoked=%v, want >= 1", revResp["revoked"])
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/users/orphan/reset-password", map[string]any{
		"newPassword":        "NewAdminReset!99",
		"mustChangePassword": true,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// Delete user (keep tenant), then delete instance with deleteVolume confirmation check
	resp, body = s.doJSON(http.MethodDelete, "/cloud-api/v1/admin/users/orphan", map[string]any{
		"deleteTenant": false,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// deleteVolume without confirmTenantId -> 400
	resp, body = s.doJSON(http.MethodDelete, "/cloud-api/v1/admin/instances/orphan", map[string]any{
		"deleteVolume": true,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// deleteVolume with matching confirmTenantId -> 200 and removes tenant dir
	resp, body = s.doJSON(http.MethodDelete, "/cloud-api/v1/admin/instances/orphan", map[string]any{
		"deleteVolume":    true,
		"confirmTenantId": "orphan",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if _, err := os.Stat(filepath.Join(s.dataDir, "tenants", "orphan")); !os.IsNotExist(err) {
		t.Fatalf("expected tenant directory to be removed after deleteVolume=true, err=%v", err)
	}
}

func TestTier1_PortalAccountAndSelfService(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	// Unauthenticated /account redirects to login
	resp, body := s.doReq(http.MethodGet, "/account", nil, nil)
	requireStatus(t, resp, body, http.StatusFound)
	if !strings.HasPrefix(resp.Header.Get("Location"), "/auth/login") {
		t.Fatalf("unauth /account Location=%q, want /auth/login...", resp.Header.Get("Location"))
	}

	cookie, _, _ := s.seedUserWithSession("carol", false)

	// Authenticated GET /account HTML
	resp, body = s.doReq(http.MethodGet, "/account", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/html") || !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("/account headers ct=%q cc=%q", resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"))
	}
	html := string(body)
	for _, want := range []string{"carol", "/u/carol/", "/auth/assets/auth.css", "dsh-cloud-color-scheme", "force-change-banner", "/auth/logout"} {
		if !strings.Contains(html, want) {
			t.Fatalf("/account HTML missing %q", want)
		}
	}
	if strings.Contains(html, "{{USERNAME}}") {
		t.Fatalf("/account HTML left unreplaced {{USERNAME}} placeholder")
	}

	// Profile GET & PATCH
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/me/profile", map[string]any{
		"displayName": "Carol Updated",
		"email":       "carol.new@example.com",
	}, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), "Carol Updated") {
		t.Fatalf("PATCH /me/profile did not update displayName: %s", string(body))
	}

	// Password change: wrong current -> 401; valid -> 200 + rotated cookie
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/password", map[string]any{
		"currentPassword": "WrongPass!999",
		"newPassword":     "CarolNewPass!123",
	}, nil, cookie)
	requireStatus(t, resp, body, http.StatusUnauthorized)

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/password", map[string]any{
		"currentPassword": defaultUserPassword,
		"newPassword":     "CarolNewPass!123",
		"confirmPassword": "CarolNewPass!123",
	}, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	rotated := findCookie(resp, auth.SessionCookieName)
	if rotated == nil || rotated.Value == "" || rotated.Value == cookie.Value {
		t.Fatalf("POST /me/password did not rotate session cookie")
	}
	cookie = rotated

	// Sessions list, delete single session, revoke-others
	_, sess2, err := s.auth.CreateUserSession(context.Background(), "carol", "browser-2", "127.0.0.2", false)
	if err != nil {
		t.Fatalf("CreateUserSession 2: %v", err)
	}
	_, _, err = s.auth.CreateUserSession(context.Background(), "carol", "browser-3", "127.0.0.3", false)
	if err != nil {
		t.Fatalf("CreateUserSession 3: %v", err)
	}

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/sessions", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	sessList := decodeJSON[struct {
		Sessions []map[string]any `json:"sessions"`
	}](t, body)
	if len(sessList.Sessions) != 3 {
		t.Fatalf("expected 3 sessions, got %d", len(sessList.Sessions))
	}

	resp, body = s.doJSON(http.MethodDelete, "/cloud-api/v1/me/sessions/"+sess2.SessionID, nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/sessions/revoke-others", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	revOut := decodeJSON[map[string]any](t, body)
	revokedOthers, ok := revOut["revoked"].(float64)
	if !ok || revokedOthers != 1 {
		t.Fatalf("revoke-others revoked=%v, want 1", revOut["revoked"])
	}

	// Status, start, disk-usage (no host path leak), logs (redacted secrets), restart, stop
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/status", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/start", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/disk-usage", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), s.dataDir) || strings.Contains(string(body), "volumePath") {
		t.Fatalf("/me/disk-usage leaked host path: %s", string(body))
	}

	s.driver.SetLogs("carol", "token=dsh_vt_SuperSecretToken999 cookie=dsh_cloud_session=sesssecret123 key=sk-secretapikey987654321098765 Authorization: Bearer supersecretbearer path="+s.dataDir+"/tenants/carol\n")
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/logs?tail=50", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	logsJSON := string(body)
	for _, leaked := range []string{"dsh_vt_SuperSecretToken999", "sesssecret123", "sk-secretapikey987654321098765", "supersecretbearer", s.dataDir} {
		if strings.Contains(logsJSON, leaked) {
			t.Fatalf("/me/logs leaked unredacted secret %q in: %s", leaked, logsJSON)
		}
	}

	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/restart", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/stop", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)

	// Export & import $DSH_HOME
	if err := os.WriteFile(filepath.Join(s.tenantDshDir("carol"), "notes.txt"), []byte("hello carol"), 0o600); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	resp, archiveBytes := s.doReq(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil, nil, cookie)
	requireStatus(t, resp, archiveBytes, http.StatusOK)
	entries := readTarGzEntries(t, archiveBytes)
	if string(entries["notes.txt"]) != "hello carol" {
		t.Fatalf("exported archive missing notes.txt: %v", entries)
	}

	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(archiveBytes), nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)

	// Logout all invalidates current session
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/me/logout-all", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusUnauthorized)
}

func TestTier1_GatewayProxyShellInjectionAndWakingPage(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)

	// /healthz & unauthenticated /
	resp, body := s.doReq(http.MethodGet, "/healthz", nil, nil)
	requireStatus(t, resp, body, http.StatusOK)
	if string(body) != "ok\n" {
		t.Fatalf("/healthz body=%q, want ok\\n", string(body))
	}
	resp, body = s.doReq(http.MethodGet, "/", nil, nil)
	requireStatus(t, resp, body, http.StatusFound)
	if resp.Header.Get("Location") != "/auth/login" {
		t.Fatalf("unauth / Location=%q, want /auth/login", resp.Header.Get("Location"))
	}

	cookie, _, _ := s.seedUserWithSession("dave", false)

	// Authenticated / redirects to /u/dave/, bare /u/dave redirects to /u/dave/
	resp, body = s.doReq(http.MethodGet, "/", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusFound)
	if resp.Header.Get("Location") != "/u/dave/" {
		t.Fatalf("authed / Location=%q, want /u/dave/", resp.Header.Get("Location"))
	}
	resp, body = s.doReq(http.MethodGet, "/u/dave", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusFound)
	if resp.Header.Get("Location") != "/u/dave/" {
		t.Fatalf("bare /u/dave Location=%q, want /u/dave/", resp.Header.Get("Location"))
	}

	// External probe to /_dsh_cloud/status blocked with 404
	resp, body = s.doReq(http.MethodGet, "/u/dave/_dsh_cloud/status", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusNotFound)

	// When stopped: passive poll & WS MUST return 503 and NOT auto-wake
	resp, body = s.doReq(http.MethodGet, "/u/dave/api/experimental-inspector/bootstrap", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusServiceUnavailable)
	if resp.Header.Get("Retry-After") == "" {
		t.Fatalf("stopped passive poll missing Retry-After")
	}
	conn, _, statusLine := s.dialTenantWS("/u/dave/ws", cookie, nil)
	_ = conn.Close()
	if !strings.Contains(statusLine, "503") {
		t.Fatalf("stopped WS upgrade got %q, want 503", statusLine)
	}
	if _, running := s.manager.GetRunning("dave"); running {
		t.Fatalf("passive poll or WS unexpectedly woke stopped tenant dave")
	}

	// Stopped top-level HTML returns waking page (200) and triggers cold-start
	resp, body = s.doReq(http.MethodGet, "/u/dave/", nil, map[string]string{"Accept": "text/html"}, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	wakingHTML := string(body)
	for _, want := range []string{"正在唤醒你的 DeepSeek Harness 工作区", "/account", "/auth/logout", "dsh-cloud-color-scheme", "dave"} {
		if !strings.Contains(wakingHTML, want) {
			t.Fatalf("waking page missing %q", want)
		}
	}
	s.waitUntilRunning("dave", 5*time.Second)

	// Workspace shell asset dynamic ETag, ?v= Cache-Control, strong & weak 304, HEAD
	resp, shellJS := s.doReq(http.MethodGet, "/cloud-assets/workspace-shell.js", nil, nil)
	requireStatus(t, resp, shellJS, http.StatusOK)
	if !strings.Contains(resp.Header.Get("Content-Type"), "application/javascript") ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("unexpected workspace-shell.js headers: %+v", resp.Header)
	}
	etag := resp.Header.Get("ETag")
	ver := strings.Trim(etag, `"`)
	if ver == "" {
		t.Fatalf("workspace-shell.js missing ETag")
	}
	for _, marker := range []string{"dsh-cloud-shell", "__dshCloudShellMounted", "dsh-cloud-color-scheme", "dsh-cloud-shell-pos-v1", "/cloud-api/v1/me/status"} {
		if !strings.Contains(string(shellJS), marker) {
			t.Fatalf("workspace-shell.js missing marker %q", marker)
		}
	}

	// Versioned ?v=<etag> returns public, max-age=86400
	resp, body = s.doReq(http.MethodGet, "/cloud-assets/workspace-shell.js?v="+ver, nil, nil)
	requireStatus(t, resp, body, http.StatusOK)
	if resp.Header.Get("Cache-Control") != "public, max-age=86400" {
		t.Fatalf("versioned workspace-shell.js Cache-Control=%q, want public, max-age=86400", resp.Header.Get("Cache-Control"))
	}
	// If-None-Match strong and weak W/ -> 304
	for _, inm := range []string{etag, "W/" + etag} {
		resp, body = s.doReq(http.MethodGet, "/cloud-assets/workspace-shell.js", nil, map[string]string{"If-None-Match": inm})
		requireStatus(t, resp, body, http.StatusNotModified)
	}
	// HEAD returns 200 with empty body and Content-Length > 0
	resp, body = s.doReq(http.MethodHead, "/cloud-assets/workspace-shell.js", nil, nil)
	requireStatus(t, resp, body, http.StatusOK)
	if len(body) != 0 || resp.ContentLength <= 0 {
		t.Fatalf("HEAD workspace-shell.js len=%d contentLength=%d", len(body), resp.ContentLength)
	}

	// Running HTML workspace injects shell script with matching ?v=<etag>
	wantTag := `<script id="dsh-cloud-shell-script" src="/cloud-assets/workspace-shell.js?v=` + ver + `" data-tenant="dave" data-workspace="dsh" data-agent="dsh" defer></script>`
	resp, body = s.doReq(http.MethodGet, "/u/dave/", nil, map[string]string{"Accept": "text/html"}, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), wantTag) {
		t.Fatalf("running HTML missing injected tag %q\nbody=%s", wantTag, string(body))
	}

	// Gzipped HTML injection decompresses and injects cleanly
	resp, body = s.doReq(http.MethodGet, "/u/dave/gzip-page", nil, map[string]string{"Accept": "text/html"}, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), wantTag) || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("gzipped HTML injection failed: ce=%q body=%s", resp.Header.Get("Content-Encoding"), string(body))
	}

	// Attachment HTML MUST NOT be injected
	resp, body = s.doReq(http.MethodGet, "/u/dave/download.html", nil, map[string]string{"Accept": "text/html"}, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	if strings.Contains(string(body), "dsh-cloud-shell-script") {
		t.Fatalf("attachment HTML should not receive shell script injection")
	}

	// CSP relaxation when guest emits script-src 'none'
	resp, body = s.doReq(http.MethodGet, "/u/dave/?csp=none", nil, map[string]string{"Accept": "text/html"}, cookie)
	requireStatus(t, resp, body, http.StatusOK)
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "'self'") || strings.Contains(csp, "'none'") {
		t.Fatalf("CSP was not relaxed properly: %q", csp)
	}

	// Header scrubbing & Set-Cookie Path rewrite (use valid JWT so auth succeeds while verifying Authorization is stripped upstream)
	jwtTok, _, err := s.auth.IssueSessionToken("dave", "dave")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	resp, body = s.doReq(http.MethodGet, "/u/dave/api/ping", nil, map[string]string{
		"Authorization":     "Bearer " + jwtTok,
		"x-dsh-cloud-spoof": "evil",
	}, cookie, &http.Cookie{Name: "custom_keep", Value: "yes"})
	requireStatus(t, resp, body, http.StatusOK)
	ping := decodeJSON[map[string]any](t, body)
	if ping["authHeader"] != "" || ping["spoofedHeader"] != "" || ping["gatewaySecretOK"] != true {
		t.Fatalf("gateway header scrubbing failed: %+v", ping)
	}
	cookieHdr, ok := ping["cookieHeader"].(string)
	if !ok || strings.Contains(cookieHdr, auth.SessionCookieName) || !strings.Contains(cookieHdr, "custom_keep=yes") {
		t.Fatalf("gateway cookie scrubbing failed: ok=%v header=%q", ok, cookieHdr)
	}
	innerCookie := findCookie(resp, "dsh_inner")
	if innerCookie == nil || innerCookie.Path != "/u/dave/" || innerCookie.Domain != "" {
		t.Fatalf("gateway Set-Cookie rewrite failed: %+v", innerCookie)
	}

	// Relative Location rewrite vs external Location untouched
	resp, body = s.doReq(http.MethodGet, "/u/dave/redirect-rel", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusFound)
	if resp.Header.Get("Location") != "/u/dave/settings?tab=1" {
		t.Fatalf("relative Location=%q, want /u/dave/settings?tab=1", resp.Header.Get("Location"))
	}
	resp, body = s.doReq(http.MethodGet, "/u/dave/redirect-ext", nil, nil, cookie)
	requireStatus(t, resp, body, http.StatusFound)
	if resp.Header.Get("Location") != "https://example.com/ext" {
		t.Fatalf("external Location=%q, want https://example.com/ext", resp.Header.Get("Location"))
	}

	// Bidirectional WebSocket proxy
	conn, br, statusLine := s.dialTenantWS("/u/dave/ws", cookie, nil)
	defer conn.Close()
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("running WS upgrade status=%q, want 101", statusLine)
	}
	if _, err := conn.Write([]byte("hello-ws\n")); err != nil {
		t.Fatalf("write ws payload: %v", err)
	}
	echoed, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read ws echo: %v", err)
	}
	if echoed != "echo:dave:/ws:hello-ws\n" {
		t.Fatalf("ws echo=%q, want echo:dave:/ws:hello-ws\\n", echoed)
	}
}

func TestTier1_FirecrackerPhase1Contract(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()

	drv := runtime.NewFirecrackerDriver(runtime.FirecrackerConfig{
		DataDir:             dataDir,
		KernelImagePath:     "/var/lib/dsh-cloud/vmlinux",
		RootfsImagePath:     "/var/lib/dsh-cloud/rootfs.ext4",
		EnableSnapshotState: true,
	})
	if drv.Name() != "firecracker" {
		t.Fatalf("FirecrackerDriver.Name()=%q, want firecracker", drv.Name())
	}

	vol, err := drv.EnsureVolume(ctx, "alice", 0)
	if err != nil {
		t.Fatalf("EnsureVolume: %v", err)
	}
	wantVol := filepath.Join(dataDir, "tenants", "alice", "home.ext4")
	if vol != wantVol {
		t.Fatalf("EnsureVolume=%q, want %q", vol, wantVol)
	}
	if _, err := os.Stat(filepath.Dir(vol)); err != nil {
		t.Fatalf("EnsureVolume did not create parent dir: %v", err)
	}

	if _, err := drv.Start(ctx, runtime.StartSpec{TenantID: "alice"}); !errors.Is(err, runtime.ErrFirecrackerPhase2Pending) {
		t.Fatalf("FirecrackerDriver.Start err=%v, want wrapping ErrFirecrackerPhase2Pending", err)
	}
	if err := drv.Stop(ctx, "alice", "fc-1", time.Second); err != nil {
		t.Fatalf("FirecrackerDriver.Stop err=%v, want nil", err)
	}
	managed, err := drv.ListManaged(ctx)
	if err != nil || len(managed) != 0 {
		t.Fatalf("FirecrackerDriver.ListManaged=(%v, %v), want empty/nil", managed, err)
	}

	// DialFirecrackerVsock handshake success & error rejection
	sockDir, err := os.MkdirTemp("/tmp", "fc-e2e-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	okSock := filepath.Join(sockDir, "ok.sock")
	okLn, err := net.Listen("unix", okSock)
	if err != nil {
		t.Fatalf("listen unix ok: %v", err)
	}
	t.Cleanup(func() { _ = okLn.Close() })

	go func() {
		conn, err := okLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		line, err := r.ReadString('\n')
		if err != nil || line != "CONNECT 3080\n" {
			_, _ = conn.Write([]byte("ERR bad-connect\n"))
			return
		}
		_, _ = conn.Write([]byte("OK 10240\nready-payload\n"))
	}()

	vsockConn, err := runtime.DialFirecrackerVsock(ctx, okSock, 3080)
	if err != nil {
		t.Fatalf("DialFirecrackerVsock ok failed: %v", err)
	}
	payload, err := bufio.NewReader(vsockConn).ReadString('\n')
	_ = vsockConn.Close()
	if err != nil || payload != "ready-payload\n" {
		t.Fatalf("DialFirecrackerVsock payload=(%q, %v), want ready-payload\\n", payload, err)
	}

	badSock := filepath.Join(sockDir, "bad.sock")
	badLn, err := net.Listen("unix", badSock)
	if err != nil {
		t.Fatalf("listen unix bad: %v", err)
	}
	t.Cleanup(func() { _ = badLn.Close() })
	go func() {
		conn, err := badLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadString('\n')
		_, _ = conn.Write([]byte("ERR refused\n"))
	}()
	if c, err := runtime.DialFirecrackerVsock(ctx, badSock, 3080); err == nil {
		_ = c.Close()
		t.Fatalf("DialFirecrackerVsock succeeded on non-OK reply; want error")
	}

	// BuildTapIsolationRules with AllowPublicInternet=true & false
	policyAllow := runtime.DefaultNetworkPolicy(18091, "")
	rulesAllow := strings.Join(runtime.BuildTapIsolationRules("tap-alice", "172.16.0.1", policyAllow), "\n")
	for _, want := range []string{
		"ct state established,related accept",
		"ip daddr 172.16.0.1 tcp dport 18091 accept",
		"169.254.169.254 drop",
		"10.0.0.0/8 drop",
		"172.16.0.0/12 drop",
		"192.168.0.0/16 drop",
		"127.0.0.0/8 drop",
		`iifname "tap-alice" accept`,
	} {
		if !strings.Contains(rulesAllow, want) {
			t.Fatalf("BuildTapIsolationRules(allow) missing %q in:\n%s", want, rulesAllow)
		}
	}

	policyDeny := policyAllow
	policyDeny.AllowPublicInternet = false
	rulesDeny := strings.Join(runtime.BuildTapIsolationRules("tap-alice", "172.16.0.1", policyDeny), "\n")
	if !strings.Contains(rulesDeny, `iifname "tap-alice" drop`) {
		t.Fatalf("BuildTapIsolationRules(deny) missing final drop rule:\n%s", rulesDeny)
	}
}
