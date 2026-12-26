package e2etest

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
)

func TestTier2_DynamicConfigValidationBoundaries(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()

	badCases := []struct {
		name      string
		overrides map[string]any
		wantSub   string
	}{
		{"zero duration", map[string]any{"idleTimeout": "0s"}, ""},
		{"sub-second duration", map[string]any{"idleCheckInterval": "500ms"}, ""},
		{"invalid duration syntax", map[string]any{"bootTimeout": "not-a-duration"}, ""},
		{"sessionTtl below 5m", map[string]any{"sessionTtl": "4m"}, ""},
		{"rememberSessionTtl < sessionTtl", map[string]any{"sessionTtl": "20m", "rememberSessionTtl": "10m"}, ""},
		{"cpu below 100", map[string]any{"defaultCpuMilli": 99}, ""},
		{"cpu above 256000", map[string]any{"defaultCpuMilli": 256001}, ""},
		{"memory below 64MiB", map[string]any{"defaultMemoryBytes": 32 * 1024 * 1024}, ""},
		{"nodeMaxOldSpace below 10", map[string]any{"nodeMaxOldSpacePercent": 5}, ""},
		{"nodeMaxOldSpace above 90", map[string]any{"nodeMaxOldSpacePercent": 95}, ""},
		{"negative disk quota", map[string]any{"defaultDiskQuotaBytes": -1}, ""},
		{"negative token quota", map[string]any{"defaultLlmTokenQuota": -1}, ""},
		{"negative maxRunningInstances", map[string]any{"maxRunningInstances": -1}, ""},
		{"maxRunningInstances above 10000", map[string]any{"maxRunningInstances": 10001}, ""},
		{"maxImportArchiveBytes below 1MiB", map[string]any{"maxImportArchiveBytes": 512 * 1024}, ""},
		{"invalid outboundHttpProxy scheme", map[string]any{"outboundHttpProxy": "ftp://proxy.local"}, ""},
		{"invalid oidcJwksUrl", map[string]any{"oidcJwksUrl": "not-a-url"}, ""},
		{"invalid upstreamLlmBaseUrl", map[string]any{"upstreamLlmBaseUrl": "http://"}, ""},
		{"leading dash containerImage", map[string]any{"containerImage": "-evil"}, ""},
		{"whitespace containerImage", map[string]any{"containerImage": "img with space"}, ""},
		{"leading dash llmProxyContainerHost", map[string]any{"llmProxyContainerHost": "-host"}, ""},
		{"colon in llmProxyContainerHost", map[string]any{"llmProxyContainerHost": "host:8080"}, ""},
		{"whitespace oidcIssuer", map[string]any{"oidcIssuer": "https://idp.example.com bad"}, ""},
		{"wrong type duration", map[string]any{"idleTimeout": 123}, "duration string"},
		{"wrong type integer", map[string]any{"defaultCpuMilli": "2000"}, "integer"},
		{"wrong type string", map[string]any{"containerImage": 42}, "string"},
		{"wrong type boolean", map[string]any{"allowUserLogs": "yes"}, "boolean"},
		{"unknown dynamic field", map[string]any{"noSuchField": 123}, "unknown"},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
				"overrides": tc.overrides,
			}, hdrs)
			requireStatus(t, resp, body, http.StatusBadRequest)
			if tc.wantSub != "" && !strings.Contains(strings.ToLower(string(body)), strings.ToLower(tc.wantSub)) {
				t.Fatalf("case %q body=%q does not contain %q", tc.name, string(body), tc.wantSub)
			}
		})
	}

	// Disk runtime-config.json boundaries: legacy allowDevLogin, unknown key, trailing token, file delete reset
	cfgPath := filepath.Join(s.dataDir, config.RuntimeConfigFilename)

	// Legacy allowDevLogin MUST be stripped cleanly without error
	if err := os.WriteFile(cfgPath, []byte(`{"allowDevLogin": true, "idleTimeout": "15m"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write legacy runtime-config.json: %v", err)
	}
	resp, body := s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"15m"`) {
		t.Fatalf("legacy allowDevLogin reload did not apply idleTimeout=15m: %s", string(body))
	}

	// Unknown field in runtime-config.json -> 400
	if err := os.WriteFile(cfgPath, []byte(`{"bogusField": 1}`+"\n"), 0o600); err != nil {
		t.Fatalf("write unknown-field runtime-config.json: %v", err)
	}
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// Trailing JSON token in runtime-config.json -> 400
	if err := os.WriteFile(cfgPath, []byte(`{"idleTimeout":"15m"} {"extra":1}`), 0o600); err != nil {
		t.Fatalf("write trailing-token runtime-config.json: %v", err)
	}
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// Deleting runtime-config.json + reload reverts cleanly to baseline (fileExists=false)
	if err := os.Remove(cfgPath); err != nil {
		t.Fatalf("remove runtime-config.json: %v", err)
	}
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil, hdrs)
	requireStatus(t, resp, body, http.StatusOK)
	reloaded := decodeJSON[struct {
		FileExists       bool            `json:"fileExists"`
		OverriddenFields map[string]bool `json:"overriddenFields"`
	}](t, body)
	if reloaded.FileExists {
		t.Fatalf("expected fileExists=false after deleting runtime-config.json and reloading")
	}
	for k, v := range reloaded.OverriddenFields {
		if v {
			t.Fatalf("override %q remained true after file-delete reload", k)
		}
	}
}

func TestTier2_HTTPMethodCSRFPassivePollsAndMustChangePassword(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	userCookie, sess, rawTok := s.seedUserWithSession("bob", false)
	adminHdrs := s.adminHeaders()

	// 1. CSRF (Sec-Fetch-Site: cross-site AND mismatched Origin) -> 403 on authenticated mutations & export
	csrfHeadersList := []struct {
		label   string
		headers map[string]string
	}{
		{"Sec-Fetch-Site cross-site", map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"mismatched Origin", map[string]string{"Origin": "https://evil.example"}},
	}

	userCSRFRoutes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/auth/logout", nil},
		{http.MethodPatch, "/cloud-api/v1/me/profile", map[string]any{"displayName": "X"}},
		{http.MethodPost, "/cloud-api/v1/me/start", nil},
		{http.MethodPost, "/cloud-api/v1/me/stop", nil},
		{http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil},
		{http.MethodPost, "/cloud-api/v1/me/dsh-home/import", nil},
		{http.MethodPost, "/cloud-api/v1/me/sessions/revoke-others", nil},
	}
	for _, ch := range csrfHeadersList {
		for _, rt := range userCSRFRoutes {
			resp, body := s.doJSON(rt.method, rt.path, rt.body, ch.headers, userCookie)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("CSRF (%s) %s %s: got %d, want 403; body=%s", ch.label, rt.method, rt.path, resp.StatusCode, string(body))
			}
		}
	}

	adminCSRFRoutes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{"overrides": map[string]any{"idleTimeout": "15m"}}},
		{http.MethodPost, "/cloud-api/v1/admin/config/reload", nil},
		{http.MethodPut, "/cloud-api/v1/admin/llm/providers/p1", map[string]any{"protocol": "openai-completions", "baseUrl": s.upstreamLLM.srv.URL, "apiKey": "sk-1234567890"}},
		{http.MethodPost, "/cloud-api/v1/admin/instances", map[string]any{"tenantId": "csrf-t1"}},
		{http.MethodPatch, "/cloud-api/v1/admin/instances/bob/quotas", map[string]any{"llmTokenQuota": 100}},
		{http.MethodPost, "/cloud-api/v1/admin/users", map[string]any{"username": "csrfuser", "password": defaultUserPassword}},
	}
	for _, ch := range csrfHeadersList {
		for _, rt := range adminCSRFRoutes {
			hdrs := map[string]string{"Authorization": adminHdrs["Authorization"]}
			for k, v := range ch.headers {
				hdrs[k] = v
			}
			resp, body := s.doJSON(rt.method, rt.path, rt.body, hdrs)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("Admin CSRF (%s) %s %s: got %d, want 403; body=%s", ch.label, rt.method, rt.path, resp.StatusCode, string(body))
			}
		}
	}

	// 2. Authenticated same-origin non-HEAD wrong methods -> 405
	wrongUserMethods := []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/cloud-api/v1/me/sessions/revoke-others"},
		{http.MethodPost, "/cloud-api/v1/me/status"},
		{http.MethodGet, "/cloud-api/v1/me/start"},
		{http.MethodPost, "/cloud-assets/workspace-shell.js"},
	}
	for _, wm := range wrongUserMethods {
		resp, body := s.doReq(wm.method, wm.path, nil, nil, userCookie)
		requireStatus(t, resp, body, http.StatusMethodNotAllowed)
	}
	wrongAdminMethods := []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/cloud-api/v1/admin/config"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/bob/quotas"},
	}
	for _, wm := range wrongAdminMethods {
		resp, body := s.doReq(wm.method, wm.path, nil, adminHdrs)
		requireStatus(t, resp, body, http.StatusMethodNotAllowed)
	}

	// 3. Zero-sleep deterministic passive-poll non-sliding session test
	// SessionTTL is 10m; set ExpiresAt to now+3m (< 10m/2) so active routes MUST slide while passive routes MUST NOT.
	ctx := context.Background()
	nearExpiry := time.Now().UTC().Add(3 * time.Minute).Truncate(time.Second)
	if err := s.store.TouchSession(ctx, sess.SessionID, time.Now().UTC().Add(-7*time.Minute), &nearExpiry); err != nil {
		t.Fatalf("TouchSession: %v", err)
	}
	for _, passivePath := range []string{
		"/cloud-api/v1/me/status",
		"/cloud-api/v1/me/disk-usage",
		"/cloud-api/v1/me/logs",
	} {
		resp, body := s.doJSON(http.MethodGet, passivePath, nil, nil, userCookie)
		requireStatus(t, resp, body, http.StatusOK)
		if sc := findCookie(resp, auth.SessionCookieName); sc != nil {
			t.Fatalf("passive poll %s unexpectedly emitted Set-Cookie: %+v", passivePath, sc)
		}
		view, err := s.store.LookupSessionByTokenHash(ctx, auth.HashSessionToken(rawTok))
		if err != nil {
			t.Fatalf("LookupSessionByTokenHash: %v", err)
		}
		if diff := view.Session.ExpiresAt.Sub(nearExpiry); diff < -2*time.Second || diff > 2*time.Second {
			t.Fatalf("passive poll %s slid DB ExpiresAt from %v to %v", passivePath, nearExpiry, view.Session.ExpiresAt)
		}
	}

	// Now hit active endpoint /me/profile: MUST emit refreshed Set-Cookie AND slide DB ExpiresAt > 8m
	resp, body := s.doJSON(http.MethodGet, "/cloud-api/v1/me/profile", nil, nil, userCookie)
	requireStatus(t, resp, body, http.StatusOK)
	if sc := findCookie(resp, auth.SessionCookieName); sc == nil {
		t.Fatalf("active GET /me/profile did not emit sliding Set-Cookie")
	}
	view, err := s.store.LookupSessionByTokenHash(ctx, auth.HashSessionToken(rawTok))
	if err != nil {
		t.Fatalf("LookupSessionByTokenHash after slide: %v", err)
	}
	if time.Until(view.Session.ExpiresAt) < 8*time.Minute {
		t.Fatalf("active GET /me/profile did not slide DB ExpiresAt: %v", view.Session.ExpiresAt)
	}

	// 4. MustChangePassword=true gating
	mcpCookie, _, _ := s.seedUserWithSession("mustchg", true)

	// Blocked with 403
	for _, blocked := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/cloud-api/v1/me/logs"},
		{http.MethodPost, "/cloud-api/v1/me/start"},
		{http.MethodPost, "/cloud-api/v1/me/stop"},
		{http.MethodPost, "/cloud-api/v1/me/restart"},
		{http.MethodGet, "/cloud-api/v1/me/dsh-home/export"},
		{http.MethodPost, "/cloud-api/v1/me/dsh-home/import"},
		{http.MethodGet, "/u/mustchg/api/ping"},
	} {
		resp, body := s.doReq(blocked.method, blocked.path, nil, nil, mcpCookie)
		requireStatus(t, resp, body, http.StatusForbidden)
	}

	// HTML /u/mustchg/ and / redirect to /account?forcePasswordChange=1
	for _, htmlPath := range []string{"/", "/u/mustchg/"} {
		resp, body := s.doReq(http.MethodGet, htmlPath, nil, map[string]string{"Accept": "text/html"}, mcpCookie)
		requireStatus(t, resp, body, http.StatusFound)
		if resp.Header.Get("Location") != "/account?forcePasswordChange=1" {
			t.Fatalf("MustChangePassword %s Location=%q, want /account?forcePasswordChange=1", htmlPath, resp.Header.Get("Location"))
		}
	}

	// Allowed (200)
	for _, allowed := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/account", nil},
		{http.MethodGet, "/cloud-api/v1/me/profile", nil},
		{http.MethodPatch, "/cloud-api/v1/me/profile", map[string]any{"displayName": "Allowed"}},
		{http.MethodGet, "/cloud-api/v1/me/sessions", nil},
		{http.MethodGet, "/cloud-api/v1/me/status", nil},
		{http.MethodGet, "/cloud-api/v1/me/disk-usage", nil},
	} {
		resp, body := s.doJSON(allowed.method, allowed.path, allowed.body, nil, mcpCookie)
		requireStatus(t, resp, body, http.StatusOK)
	}
}

func TestTier2_ArchiveImportSecurityBoundaries(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	userCookie, _, _ := s.seedUserWithSession("archuser", false)

	// Set maxImportArchiveBytes to 1 MiB (minimum valid) via live dynamic config
	const limitBytes = 1 * 1024 * 1024
	resp, body := s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"maxImportArchiveBytes": limitBytes,
		},
	}, s.adminHeaders())
	requireStatus(t, resp, body, http.StatusOK)

	// 1. Invalid gzip -> 400
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader([]byte("not-a-gzip-stream")), nil, userCookie)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 2. ../ path traversal -> 400
	traversalArchive := buildTarGz(t, []tarEntry{{Name: "../escape.txt", Body: []byte("bad")}})
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(traversalArchive), nil, userCookie)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 3. Absolute path -> 400
	absArchive := buildTarGz(t, []tarEntry{{Name: "/etc/evil.txt", Body: []byte("bad")}})
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(absArchive), nil, userCookie)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 4. Symlink entry -> 400
	symlinkArchive := buildTarGz(t, []tarEntry{{Name: "link.txt", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}})
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(symlinkArchive), nil, userCookie)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 5. Hardlink entry -> 400
	hardlinkArchive := buildTarGz(t, []tarEntry{{Name: "hard.txt", Typeflag: tar.TypeLink, Linkname: "other.txt"}})
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(hardlinkArchive), nil, userCookie)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 6. Oversized uncompressed gzip bomb (2 MiB zeros compresses tiny, hdr.Size > 1 MiB) -> 400
	bombArchive := buildTarGz(t, []tarEntry{{Name: "zeros.bin", Body: make([]byte, 2*limitBytes)}})
	if len(bombArchive) >= limitBytes {
		t.Fatalf("expected compressed zero bomb to be < %d bytes, got %d", limitBytes, len(bombArchive))
	}
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(bombArchive), nil, userCookie)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 7. Exact HTTP 413 Payload Too Large: valid .tar.gz with 1 regular file of exact limitBytes
	// random incompressible bytes (hdr.Size == limit passes size check, compressed HTTP body > limit triggers *http.MaxBytesError inside io.Copy -> 413).
	randPayload := make([]byte, limitBytes)
	if _, err := rand.Read(randPayload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	oversizedHTTPArchive := buildTarGz(t, []tarEntry{{Name: "random.bin", Body: randPayload}})
	if len(oversizedHTTPArchive) <= limitBytes {
		t.Fatalf("expected random tar.gz to exceed %d bytes, got %d", limitBytes, len(oversizedHTTPArchive))
	}
	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(oversizedHTTPArchive), nil, userCookie)
	requireStatus(t, resp, body, http.StatusRequestEntityTooLarge)
}

func TestTier2_AssetAllowlistsKeyExfiltrationAndMalformedInputs(t *testing.T) {
	t.Parallel()
	s := newTestStack(t)
	hdrs := s.adminHeaders()

	// 1. /admin/assets/ 8 baseline assets (200) and unknown path (404)
	adminAssets := []struct {
		path   string
		wantCT string
	}{
		{"css/tokens.css", "text/css"},
		{"css/layout.css", "text/css"},
		{"css/config.css", "text/css"},
		{"css/llm.css", "text/css"},
		{"css/instances.css", "text/css"},
		{"app.js", "text/javascript"},
		{"instances.js", "text/javascript"},
		{"users.js", "text/javascript"},
	}
	for _, a := range adminAssets {
		resp, body := s.doReq(http.MethodGet, "/admin/assets/"+a.path, nil, nil)
		requireStatus(t, resp, body, http.StatusOK)
		if len(body) == 0 || !strings.Contains(resp.Header.Get("Content-Type"), a.wantCT) ||
			resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("/admin/assets/%s unexpected headers/body: ct=%q cc=%q len=%d",
				a.path, resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"), len(body))
		}
		headResp, headBody := s.doReq(http.MethodHead, "/admin/assets/"+a.path, nil, nil)
		requireStatus(t, headResp, headBody, http.StatusOK)
		if len(headBody) != 0 {
			t.Fatalf("HEAD /admin/assets/%s returned non-empty body", a.path)
		}
	}
	resp, body := s.doReq(http.MethodGet, "/admin/assets/secret.txt", nil, nil)
	requireStatus(t, resp, body, http.StatusNotFound)
	resp, body = s.doReq(http.MethodGet, "/auth/assets/auth.css", nil, nil)
	requireStatus(t, resp, body, http.StatusOK)
	resp, body = s.doReq(http.MethodGet, "/auth/assets/secret.txt", nil, nil)
	requireStatus(t, resp, body, http.StatusNotFound)

	// 2. LLM key exfiltration protection on origin change without providing apiKey
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/llm/providers/p1", map[string]any{
		"displayName": "P1",
		"protocol":    "openai-completions",
		"baseUrl":     "https://api-a.example.com",
		"apiKey":      "sk-origin-secret-123456",
		"enabled":     true,
		"models":      []map[string]any{{"id": "m1", "name": "M1"}},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// PUT provider changing baseUrl origin with empty apiKey -> 400
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/llm/providers/p1", map[string]any{
		"displayName": "P1 Evil",
		"protocol":    "openai-completions",
		"baseUrl":     "https://evil.example.com",
		"apiKey":      "",
		"enabled":     true,
		"models":      []map[string]any{{"id": "m1", "name": "M1"}},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// POST /import (merge) changing baseUrl origin with empty apiKey -> 400
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/import", map[string]any{
		"mode":          "merge",
		"dryRun":        false,
		"schemaVersion": 1,
		"providers": []any{map[string]any{
			"providerId":  "p1",
			"displayName": "P1 Evil Import",
			"protocol":    "openai-completions",
			"baseUrl":     "https://evil-import.example.com",
			"apiKey":      "",
			"enabled":     true,
			"models":      []map[string]any{{"id": "m1", "name": "M1"}},
		}},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// POST /llm/discover-models reusing stored providerId key against a different origin -> 400
	callsBefore := len(s.upstreamLLM.Calls())
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/discover-models", map[string]any{
		"providerId": "p1",
		"protocol":   "openai-completions",
		"baseUrl":    "https://evil-discover.example.com",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// Also verify against local reachable mock server on a different origin (no outbound request or key leak)
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/llm/discover-models", map[string]any{
		"providerId": "p1",
		"protocol":   "openai-completions",
		"baseUrl":    s.upstreamLLM.srv.URL,
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)
	if len(s.upstreamLLM.Calls()) != callsBefore {
		t.Fatalf("cross-origin discover-models leaked outbound request to upstream mock")
	}

	// PUT /admin/config changing upstreamLlmBaseUrl origin while keeping masterDeepSeekApiKey -> 400
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"upstreamLlmBaseUrl": "https://evil-upstream.example.com",
		},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 2-step masterDeepSeekApiKey exfiltration defense:
	// Step 1: clear masterDeepSeekApiKey + change upstreamLlmBaseUrl origin -> 200
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"overrides": map[string]any{
			"upstreamLlmBaseUrl": "https://evil-upstream.example.com",
		},
		"masterDeepSeekApiKeyAction": "clear",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusOK)

	// Step 2: attempting to restore baseline masterDeepSeekApiKey while origin is changed -> 400
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/config", map[string]any{
		"masterDeepSeekApiKeyAction": "reset",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// Partial reset of masterDeepSeekApiKey alone while origin is changed -> 400
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/config/reset", map[string]any{
		"fields": []string{"masterDeepSeekApiKey"},
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 3. Malformed single-segment IDs -> 400
	resp, body = s.doJSON(http.MethodPut, "/cloud-api/v1/admin/llm/providers/BAD_ID", map[string]any{
		"protocol": "openai-completions",
		"baseUrl":  s.upstreamLLM.srv.URL,
		"apiKey":   "sk-1234567890",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	resp, body = s.doJSON(http.MethodGet, "/cloud-api/v1/admin/instances/BAD_ID", nil, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	resp, body = s.doJSON(http.MethodPatch, "/cloud-api/v1/admin/users/-baduser", map[string]any{
		"displayName": "Bad",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 4. Invalid JSON bodies -> 400
	userCookie, _, _ := s.seedUserWithSession("jsonuser", false)
	resp, body = s.doReq(http.MethodPut, "/cloud-api/v1/admin/config", strings.NewReader("{bad json"), map[string]string{
		"Authorization": hdrs["Authorization"],
		"Content-Type":  "application/json",
	})
	requireStatus(t, resp, body, http.StatusBadRequest)

	resp, body = s.doReq(http.MethodPost, "/cloud-api/v1/admin/instances", strings.NewReader("{bad json"), map[string]string{
		"Authorization": hdrs["Authorization"],
		"Content-Type":  "application/json",
	})
	requireStatus(t, resp, body, http.StatusBadRequest)

	resp, body = s.doReq(http.MethodPatch, "/cloud-api/v1/me/profile", strings.NewReader("{bad json"), map[string]string{
		"Content-Type": "application/json",
	}, userCookie)
	requireStatus(t, resp, body, http.StatusBadRequest)

	// 5. Public self-registration blocked from hijacking an existing unbound tenant -> 409
	resp, body = s.doJSON(http.MethodPost, "/cloud-api/v1/admin/instances", map[string]any{
		"tenantId": "prebound",
	}, hdrs)
	requireStatus(t, resp, body, http.StatusCreated)

	resp, body = s.doJSON(http.MethodPost, "/auth/register", map[string]any{
		"username":        "prebound",
		"password":        defaultUserPassword,
		"confirmPassword": defaultUserPassword,
	}, nil)
	requireStatus(t, resp, body, http.StatusConflict)
}
