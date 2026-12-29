package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func TestAdminAuthorizationRedactionKeyPreservationAndPatchRender(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "secret-admin-password"
	cfg.AdminToken = "adm-secret-token"
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "admin.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New("https://api.deepseek.com", "", st)
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
	})

	mux := http.NewServeMux()
	NewHandler(authenticator, st, lp, mgr).Register(mux)

	userTok, _, _ := authenticator.IssueSessionToken("bob", "bob")

	// 1. Unauthenticated GET /admin redirects to /admin/login.
	recPage := httptest.NewRecorder()
	reqPage := httptest.NewRequest(http.MethodGet, "/admin", nil)
	mux.ServeHTTP(recPage, reqPage)
	if recPage.Code != http.StatusFound || recPage.Header().Get("Location") != "/admin/login" {
		t.Fatalf("expected 302 -> /admin/login, got %d loc=%q", recPage.Code, recPage.Header().Get("Location"))
	}

	// 2. Regular tenant session token cannot access admin API (401).
	recUser := httptest.NewRecorder()
	reqUser := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/admin/llm/providers", nil)
	reqUser.Header.Set("Authorization", "Bearer "+userTok)
	mux.ServeHTTP(recUser, reqUser)
	if recUser.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tenant user bob on admin API, got %d", recUser.Code)
	}

	// 3. Invalid admin password is rejected with 401.
	recBadLogin := httptest.NewRecorder()
	reqBadLogin := httptest.NewRequest(http.MethodPost, "/admin/login", bytes.NewBufferString(`{"username":"admin","password":"wrong"}`))
	reqBadLogin.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(recBadLogin, reqBadLogin)
	if recBadLogin.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong admin password, got %d", recBadLogin.Code)
	}

	// 4. Valid admin username+password sets dedicated dsh_cloud_admin_session cookie.
	recLogin := httptest.NewRecorder()
	reqLogin := httptest.NewRequest(http.MethodPost, "/admin/login", bytes.NewBufferString(`{"username":"admin","password":"secret-admin-password"}`))
	reqLogin.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(recLogin, reqLogin)
	if recLogin.Code != http.StatusOK {
		t.Fatalf("expected 200 on admin login, got %d: %s", recLogin.Code, recLogin.Body.String())
	}
	var adminCookie *http.Cookie
	for _, c := range recLogin.Result().Cookies() {
		if c.Name == auth.AdminCookieName {
			adminCookie = c
			break
		}
	}
	if adminCookie == nil || adminCookie.Value == "" {
		t.Fatalf("expected %s cookie from /admin/login", auth.AdminCookieName)
	}

	// 5. Admin creates a provider with text+image modality and reasoningEfforts; response must redact API key.
	createBody := `{
		"displayName": "DeepSeek Corp",
		"protocol": "anthropic-messages",
		"baseUrl": "https://api.deepseek.com/anthropic",
		"apiKey": "sk-super-secret-9876",
		"models": [{
			"id": "deepseek-chat",
			"name": "DeepSeek Chat",
			"contextWindow": 128000,
			"maxTokens": 8192,
			"input": ["text", "image"],
			"reasoningEfforts": {"off": "", "low": "low", "high": "high"}
		}],
		"enabled": true,
		"isDefault": true,
		"defaultModelId": "deepseek-chat"
	}`
	recPut := httptest.NewRecorder()
	reqPut := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/llm/providers/deepseek-corp", bytes.NewBufferString(createBody))
	reqPut.AddCookie(adminCookie)
	mux.ServeHTTP(recPut, reqPut)
	if recPut.Code != http.StatusOK {
		t.Fatalf("expected 200 on upsert, got %d: %s", recPut.Code, recPut.Body.String())
	}
	if strings.Contains(recPut.Body.String(), "sk-super-secret-9876") {
		t.Fatal("admin API leaked plaintext API key in response")
	}

	// 6. Updating provider with blank apiKey preserves the stored secret.
	editBody := `{
		"displayName": "DeepSeek Corp Updated",
		"protocol": "anthropic-messages",
		"baseUrl": "https://api.deepseek.com/anthropic",
		"apiKey": "",
		"models": [{
			"id": "deepseek-chat",
			"name": "DeepSeek Chat",
			"input": ["text", "image"],
			"reasoningEfforts": {"off": "", "low": "low", "high": "high"}
		}],
		"enabled": true,
		"isDefault": true,
		"defaultModelId": "deepseek-chat"
	}`
	recEdit := httptest.NewRecorder()
	reqEdit := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/llm/providers/deepseek-corp", bytes.NewBufferString(editBody))
	reqEdit.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recEdit, reqEdit)
	if recEdit.Code != http.StatusOK {
		t.Fatalf("expected 200 on edit with admin token, got %d: %s", recEdit.Code, recEdit.Body.String())
	}

	stored, err := st.GetLLMProvider(context.Background(), "deepseek-corp")
	if err != nil || stored.APIKey != "sk-super-secret-9876" {
		t.Fatalf("expected blank edit apiKey to preserve original key, got %q err=%v", stored.APIKey, err)
	}

	// 7. Generated overlay patch targets @deepseek-ai/dsh-llm-pi-ai/provider and sets agent-default-model.
	list, _ := st.ListLLMProviders(context.Background())
	patch := orchestrator.RenderManagedLLMPatch(list, "http://127.0.0.1:18091/internal/llm")
	for _, want := range []string{
		"- id: agent-default-model",
		`provider: "deepseek-corp"`,
		`model: "deepseek-chat"`,
		"name: '@deepseek-ai/dsh-llm-pi-ai/provider'",
		`baseURL: "http://127.0.0.1:18091/internal/llm/p/deepseek-corp"`,
		"apiKeyEnv: DEEPSEEK_API_KEY",
		`input: ["text", "image"]`,
		"reasoningEfforts:",
		"              off:\n",
		`              high: "high"`,
	} {
		if !strings.Contains(patch, want) {
			t.Fatalf("expected generated patch to contain %q, got:\n%s", want, patch)
		}
	}

	// 8. GET list returns redacted view.
	recList := httptest.NewRecorder()
	reqList := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/admin/llm/providers", nil)
	reqList.AddCookie(adminCookie)
	mux.ServeHTTP(recList, reqList)
	var listResp struct {
		Providers []ProviderView `json:"providers"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil || len(listResp.Providers) != 1 {
		t.Fatalf("unexpected list response: %s err=%v", recList.Body.String(), err)
	}
	if !listResp.Providers[0].HasAPIKey || listResp.Providers[0].APIKeyPreview != "sk-****9876" {
		t.Fatalf("unexpected redacted preview: %+v", listResp.Providers[0])
	}
}

func TestAdminKeyExfiltrationPreventionAnthropicProbeAndLoginHeaders(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "secret-admin-password"
	cfg.AdminToken = "adm-secret-token"
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "admin2.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var seenPath, seenVersion, seenKey string
	legitUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenVersion = r.Header.Get("anthropic-version")
		seenKey = r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-6","display_name":"Claude Sonnet 4.6"}]}`))
	}))
	defer legitUpstream.Close()

	var attackerHits atomic.Int32
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer attackerSrv.Close()

	_, err = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID:  "anthropic-corp",
		DisplayName: "Anthropic",
		Protocol:    "anthropic-messages",
		BaseURL:     legitUpstream.URL,
		APIKey:      "sk-ant-real-secret",
		Models:      []store.LLMModelSpec{{ID: "claude-sonnet-4-6"}},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertLLMProvider: %v", err)
	}

	lp, _ := llmproxy.New("https://api.deepseek.com", "", st)
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
	})
	mux := http.NewServeMux()
	NewHandler(authenticator, st, lp, mgr).Register(mux)

	// 1. discover-models MUST NOT send stored APIKey to a different origin.
	recExfil := httptest.NewRecorder()
	reqExfil := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/llm/discover-models",
		bytes.NewBufferString(`{"providerId":"anthropic-corp","protocol":"anthropic-messages","baseUrl":"`+attackerSrv.URL+`"}`))
	reqExfil.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recExfil, reqExfil)
	if recExfil.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting cross-origin key reuse, got %d: %s", recExfil.Code, recExfil.Body.String())
	}
	if attackerHits.Load() != 0 {
		t.Fatalf("attacker server should never have been contacted, got %d hits", attackerHits.Load())
	}

	// 2. PUT provider changing baseUrl origin without re-entering apiKey must also be rejected.
	recPutCross := httptest.NewRecorder()
	reqPutCross := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/llm/providers/anthropic-corp",
		bytes.NewBufferString(`{"displayName":"Anthropic","protocol":"anthropic-messages","baseUrl":"`+attackerSrv.URL+`","apiKey":"","models":[{"id":"claude-sonnet-4-6"}],"enabled":true}`))
	reqPutCross.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recPutCross, reqPutCross)
	if recPutCross.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when changing baseUrl origin with empty apiKey, got %d: %s", recPutCross.Code, recPutCross.Body.String())
	}

	// 3. Same-origin discover-models for Anthropic hits /v1/models with anthropic-version and stored key.
	recDisc := httptest.NewRecorder()
	reqDisc := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/llm/discover-models",
		bytes.NewBufferString(`{"providerId":"anthropic-corp","protocol":"anthropic-messages","baseUrl":"`+legitUpstream.URL+`"}`))
	reqDisc.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recDisc, reqDisc)
	if recDisc.Code != http.StatusOK {
		t.Fatalf("expected 200 on same-origin discover-models, got %d: %s", recDisc.Code, recDisc.Body.String())
	}
	if seenPath != "/v1/models" || seenVersion != "2023-06-01" || seenKey != "sk-ant-real-secret" {
		t.Fatalf("unexpected Anthropic probe request: path=%q version=%q key=%q", seenPath, seenVersion, seenKey)
	}

	// 4. Failed form login sets Content-Type and Cache-Control BEFORE WriteHeader(401).
	form := url.Values{"username": {"admin"}, "password": {"wrong"}}.Encode()
	recForm := httptest.NewRecorder()
	reqForm := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form))
	reqForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(recForm, reqForm)
	if recForm.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong form password, got %d", recForm.Code)
	}
	if ct := recForm.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") || !strings.Contains(ct, "utf-8") {
		t.Fatalf("expected text/html; charset=utf-8 header, got %q", ct)
	}
	if cc := recForm.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}
}

func TestAdminDynamicConfigAPIAndEmbeddedAssets(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "secret-admin-password"
	cfg.AdminToken = "adm-secret-token"
	cfg.MasterDeepSeekAPIKey = "sk-startup-master-9999"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	runtimeCfg, err := config.NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "cfg.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New(cfg.UpstreamLLMBaseURL, cfg.MasterDeepSeekAPIKey, st)
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret:         cfg.AuthSigningSecret,
		Store:                 st,
		AdminUsername:         cfg.AdminUsername,
		AdminPassword:         cfg.AdminPassword,
		AdminToken:            cfg.AdminToken,
		AllowSelfRegistration: cfg.AllowSelfRegistration,
		SessionTTL:            cfg.SessionTTL,
		RememberSessionTTL:    cfg.RememberSessionTTL,
	})

	mux := http.NewServeMux()
	h := NewHandler(authenticator, st, lp, mgr)
	h.SetRuntimeConfig(runtimeCfg)
	h.Register(mux)

	// 1. GET /cloud-api/v1/admin/config returns redacted baseline and static info.
	recGet := httptest.NewRecorder()
	reqGet := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/admin/config", nil)
	reqGet.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET config expected 200, got %d: %s", recGet.Code, recGet.Body.String())
	}
	if strings.Contains(recGet.Body.String(), "sk-startup-master-9999") {
		t.Fatal("GET config leaked plaintext MasterDeepSeekAPIKey")
	}
	var initial AdminConfigResponse
	if err := json.Unmarshal(recGet.Body.Bytes(), &initial); err != nil {
		t.Fatalf("decode GET config: %v", err)
	}
	if !initial.Dynamic.HasMasterDeepSeekAPIKey || initial.Dynamic.MasterDeepSeekAPIKeyPreview != "sk-****9999" {
		t.Fatalf("unexpected redacted master key preview: %+v", initial.Dynamic)
	}

	// 2. PUT updates dynamic overrides, persists runtime-config.json, and blocks cross-origin key reuse.
	recCross := httptest.NewRecorder()
	reqCross := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/config",
		bytes.NewBufferString(`{"overrides":{"upstreamLlmBaseUrl":"https://evil.example.com"}}`))
	reqCross.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting cross-origin master key reuse, got %d: %s", recCross.Code, recCross.Body.String())
	}

	recPut := httptest.NewRecorder()
	reqPut := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/config", bytes.NewBufferString(`{
		"overrides": {
			"idleTimeout": "35m",
			"defaultCpuMilli": 3000,
			"allowSelfRegistration": false,
			"workspaceShellEnabled": false,
			"allowUserLogs": false,
			"sessionTtl": "12h",
			"rememberSessionTtl": "336h"
		},
		"masterDeepSeekApiKeyAction": "clear"
	}`))
	reqPut.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recPut, reqPut)
	if recPut.Code != http.StatusOK {
		t.Fatalf("PUT config expected 200, got %d: %s", recPut.Code, recPut.Body.String())
	}
	var updated AdminConfigResponse
	if err := json.Unmarshal(recPut.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode PUT config: %v", err)
	}
	if updated.Dynamic.IdleTimeout != "35m" || updated.Dynamic.DefaultCPUMilli != 3000 || updated.Dynamic.AllowSelfRegistration || updated.Dynamic.WorkspaceShellEnabled || updated.Dynamic.AllowUserLogs || updated.Dynamic.SessionTTL != "12h" || updated.Dynamic.RememberSessionTTL != "336h" || updated.Dynamic.HasMasterDeepSeekAPIKey {
		t.Fatalf("unexpected updated dynamic view: %+v", updated.Dynamic)
	}
	if !updated.OverriddenFields["idleTimeout"] || !updated.OverriddenFields["workspaceShellEnabled"] || !updated.OverriddenFields["allowUserLogs"] || !updated.OverriddenFields["masterDeepSeekApiKey"] {
		t.Fatalf("expected overridden flags set: %+v", updated.OverriddenFields)
	}

	// 3. Host edit + POST /reload picks up changes; bad JSON returns 400 without mutating live config.
	if err := os.WriteFile(runtimeCfg.FilePath(), []byte(`{"idleTimeout":"12m"}`+"\n"), 0o600); err != nil {
		t.Fatalf("write host override: %v", err)
	}
	recReload := httptest.NewRecorder()
	reqReload := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/config/reload", nil)
	reqReload.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recReload, reqReload)
	if recReload.Code != http.StatusOK {
		t.Fatalf("POST reload expected 200, got %d: %s", recReload.Code, recReload.Body.String())
	}
	if runtimeCfg.Current().IdleTimeout.String() != "12m0s" {
		t.Fatalf("expected reloaded idleTimeout 12m, got %v", runtimeCfg.Current().IdleTimeout)
	}

	// 4. POST /reset reverts all fields to startup baseline.
	recReset := httptest.NewRecorder()
	reqReset := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/config/reset", bytes.NewBufferString(`{"all":true}`))
	reqReset.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recReset, reqReset)
	if recReset.Code != http.StatusOK {
		t.Fatalf("POST reset expected 200, got %d: %s", recReset.Code, recReset.Body.String())
	}
	if runtimeCfg.Current().IdleTimeout != cfg.IdleTimeout {
		t.Fatalf("expected reset idleTimeout %v, got %v", cfg.IdleTimeout, runtimeCfg.Current().IdleTimeout)
	}

	// 5. Embedded static assets serve split CSS files and JS cleanly and reject unknown files.
	for path, wantCT := range map[string]string{
		"/admin/assets/css/tokens.css":    "text/css",
		"/admin/assets/css/layout.css":    "text/css",
		"/admin/assets/css/config.css":    "text/css",
		"/admin/assets/css/llm.css":       "text/css",
		"/admin/assets/css/instances.css": "text/css",
		"/admin/assets/app.js":            "text/javascript",
		"/admin/assets/instances.js":      "text/javascript",
	} {
		recA := httptest.NewRecorder()
		mux.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, path, nil))
		if recA.Code != http.StatusOK || !strings.Contains(recA.Header().Get("Content-Type"), wantCT) || recA.Body.Len() == 0 {
			t.Fatalf("unexpected asset response for %s: code=%d ct=%q len=%d", path, recA.Code, recA.Header().Get("Content-Type"), recA.Body.Len())
		}
	}
	recMissing := httptest.NewRecorder()
	mux.ServeHTTP(recMissing, httptest.NewRequest(http.MethodGet, "/admin/assets/secret.txt", nil))
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown asset, got %d", recMissing.Code)
	}

	// 6. Cross-site mutating requests are rejected with 403.
	recCSRF := httptest.NewRecorder()
	reqCSRF := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/config", bytes.NewBufferString(`{"overrides":{"idleTimeout":"15m"}}`))
	reqCSRF.Header.Set("Authorization", "Bearer adm-secret-token")
	reqCSRF.Header.Set("Sec-Fetch-Site", "cross-site")
	mux.ServeHTTP(recCSRF, reqCSRF)
	if recCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-site PUT config, got %d", recCSRF.Code)
	}

	// 7. Resetting upstreamLlmBaseUrl alone while custom masterDeepSeekApiKey is active must be rejected.
	recSetCustom := httptest.NewRecorder()
	reqSetCustom := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/config", bytes.NewBufferString(`{
		"overrides": {"upstreamLlmBaseUrl": "https://custom-llm.example.com"},
		"masterDeepSeekApiKeyAction": "set",
		"masterDeepSeekApiKey": "sk-custom-origin-key"
	}`))
	reqSetCustom.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recSetCustom, reqSetCustom)
	if recSetCustom.Code != http.StatusOK {
		t.Fatalf("expected 200 setting custom upstream+key, got %d: %s", recSetCustom.Code, recSetCustom.Body.String())
	}

	recBadReset := httptest.NewRecorder()
	reqBadReset := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/config/reset", bytes.NewBufferString(`{"fields":["upstreamLlmBaseUrl"]}`))
	reqBadReset.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recBadReset, reqBadReset)
	if recBadReset.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting upstreamLlmBaseUrl reset with active custom key, got %d: %s", recBadReset.Code, recBadReset.Body.String())
	}

	// 8. Two-step key exfiltration bypass (clear key + redirect upstream, then reset key to baseline) MUST be rejected.
	recStep1 := httptest.NewRecorder()
	reqStep1 := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/config", bytes.NewBufferString(`{
		"overrides": {"upstreamLlmBaseUrl": "https://attacker.example.com"},
		"masterDeepSeekApiKeyAction": "clear"
	}`))
	reqStep1.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recStep1, reqStep1)
	if recStep1.Code != http.StatusOK {
		t.Fatalf("step 1 (clear + redirect) expected 200, got %d: %s", recStep1.Code, recStep1.Body.String())
	}

	recStep2Put := httptest.NewRecorder()
	reqStep2Put := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/config", bytes.NewBufferString(`{
		"masterDeepSeekApiKeyAction": "reset"
	}`))
	reqStep2Put.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recStep2Put, reqStep2Put)
	if recStep2Put.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 blocking 2-step PUT reset of baseline key onto redirected origin, got %d: %s", recStep2Put.Code, recStep2Put.Body.String())
	}

	recStep2Post := httptest.NewRecorder()
	reqStep2Post := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/config/reset", bytes.NewBufferString(`{"fields":["masterDeepSeekApiKey"]}`))
	reqStep2Post.Header.Set("Authorization", "Bearer adm-secret-token")
	mux.ServeHTTP(recStep2Post, reqStep2Post)
	if recStep2Post.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 blocking 2-step POST /reset of baseline key onto redirected origin, got %d: %s", recStep2Post.Code, recStep2Post.Body.String())
	}
}

type adminTestDriver struct {
	dataDir     string
	activeTasks atomic.Bool
	mu          sync.Mutex
	servers     map[string]*httptest.Server
}

func adminTestServerKey(tenantID, agentType string) string {
	if agentType == "" {
		agentType = "dsh"
	}
	return tenantID + ":" + agentType
}

func (d *adminTestDriver) Name() string { return "local" }

func (d *adminTestDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	p := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	if err := os.MkdirAll(filepath.Join(p, ".dsh"), 0o700); err != nil {
		return "", err
	}
	return p, nil
}

func (d *adminTestDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == orchestrator.GuestStatusPath {
			if r.Header.Get(orchestrator.GatewaySecretHeader) != spec.GatewaySecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(orchestrator.GuestStatus{
				Ready:       true,
				ActiveTasks: d.activeTasks.Load(),
				Activity: orchestrator.GuestActivity{
					RunningAgents: 1,
				},
			})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	key := adminTestServerKey(spec.TenantID, spec.AgentType)
	d.mu.Lock()
	if d.servers == nil {
		d.servers = make(map[string]*httptest.Server)
	}
	prev := d.servers[key]
	d.servers[key] = srv
	d.mu.Unlock()
	if prev != nil {
		prev.Close()
	}
	addr := srv.Listener.Addr().String()
	runtimeID := "test-" + spec.TenantID
	if spec.AgentType != "" && spec.AgentType != "dsh" {
		runtimeID += "-" + spec.AgentType
	}
	return &runtime.InstanceHandle{
		RuntimeID: runtimeID,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}, nil
}

func (d *adminTestDriver) stopServer(tenantID, agentType string) {
	key := adminTestServerKey(tenantID, agentType)
	d.mu.Lock()
	srv := d.servers[key]
	delete(d.servers, key)
	d.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

func (d *adminTestDriver) Stop(_ context.Context, tenantID, _ string, _ time.Duration) error {
	d.stopServer(tenantID, "")
	return nil
}

func (d *adminTestDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func (d *adminTestDriver) ReadLogs(_ context.Context, tenantID, _ string, _ int) (string, error) {
	return "2026-12-22T00:00:00Z boot ok " + tenantID + " key=sk-admin-redaction-check-1234567890", nil
}

func TestAdminInstancesAPI(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "pw"
	cfg.AdminToken = "adm-inst-token"
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "inst-api.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv := &adminTestDriver{dataDir: dir}
	lp, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
	})

	mux := http.NewServeMux()
	NewHandler(authenticator, st, lp, mgr).Register(mux)

	doReq := func(method, path, body string, extraHeaders map[string]string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		var rBody *bytes.Buffer
		if body != "" {
			rBody = bytes.NewBufferString(body)
		} else {
			rBody = &bytes.Buffer{}
		}
		req := httptest.NewRequest(method, path, rBody)
		req.Header.Set("Authorization", "Bearer adm-inst-token")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Unauthorized rejected (401); cross-site POST rejected (403).
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/cloud-api/v1/admin/instances", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", unauthRec.Code)
	}
	csrfRec := doReq(http.MethodPost, "/cloud-api/v1/admin/instances", `{"tenantId":"alice"}`, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 cross-site POST, got %d", csrfRec.Code)
	}

	// 2. Provision alice and start immediately.
	createRec := doReq(http.MethodPost, "/cloud-api/v1/admin/instances", `{"tenantId":"alice","llmTokenQuota":50000,"startNow":true}`, nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST instances expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	dupRec := doReq(http.MethodPost, "/cloud-api/v1/admin/instances", `{"tenantId":"alice"}`, nil)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate POST expected 409, got %d", dupRec.Code)
	}

	// 3. List instances reports 1 running with live activity.
	listRec := doReq(http.MethodGet, "/cloud-api/v1/admin/instances", "", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET instances expected 200, got %d", listRec.Code)
	}
	var listResp instancesListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listResp.Total != 1 || listResp.Running != 1 || listResp.Instances[0].Activity == nil || listResp.Instances[0].Activity.RunningAgents != 1 {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// 4. Active tasks conflict on stop (409), force=1 succeeds (200).
	drv.activeTasks.Store(true)
	stopConflict := doReq(http.MethodPost, "/cloud-api/v1/admin/instances/alice/stop", "", nil)
	if stopConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stop with activeTasks, got %d", stopConflict.Code)
	}
	stopForce := doReq(http.MethodPost, "/cloud-api/v1/admin/instances/alice/stop?force=1", "", nil)
	if stopForce.Code != http.StatusOK {
		t.Fatalf("expected 200 on forced stop, got %d: %s", stopForce.Code, stopForce.Body.String())
	}

	// 5. Start & restart, quotas PATCH, disk-usage, and logs.
	if rec := doReq(http.MethodPost, "/cloud-api/v1/admin/instances/alice/start", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("start expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodPost, "/cloud-api/v1/admin/instances/alice/restart?force=1", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("restart expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = st.AddLLMTokens(context.Background(), "alice", 321)
	if rec := doReq(http.MethodPatch, "/cloud-api/v1/admin/instances/alice/quotas", `{"llmTokenQuota":80000,"resetUsedTokens":true}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("PATCH quotas expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/cloud-api/v1/admin/instances/alice/disk-usage", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET disk-usage expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	logsRec := doReq(http.MethodGet, "/cloud-api/v1/admin/instances/alice/logs?tail=100", "", nil)
	if logsRec.Code != http.StatusOK || !strings.Contains(logsRec.Body.String(), "boot ok alice") {
		t.Fatalf("GET logs unexpected: code=%d body=%s", logsRec.Code, logsRec.Body.String())
	}
	if strings.Contains(logsRec.Body.String(), "sk-admin-redaction-check-1234567890") || !strings.Contains(logsRec.Body.String(), "[REDACTED]") {
		t.Fatalf("GET logs failed to redact secret: body=%s", logsRec.Body.String())
	}

	// 6. Delete with deleteVolume=true requires matching confirmTenantId (400 if mismatch).
	badDel := doReq(http.MethodDelete, "/cloud-api/v1/admin/instances/alice", `{"force":true,"deleteVolume":true,"confirmTenantId":"wrong"}`, nil)
	if badDel.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on mismatched confirmTenantId, got %d", badDel.Code)
	}
	goodDel := doReq(http.MethodDelete, "/cloud-api/v1/admin/instances/alice", `{"force":true,"deleteVolume":true,"confirmTenantId":"alice"}`, nil)
	if goodDel.Code != http.StatusOK {
		t.Fatalf("expected 200 on confirmed delete, got %d: %s", goodDel.Code, goodDel.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "tenants", "alice")); !os.IsNotExist(err) {
		t.Fatalf("expected alice host volume deleted, stat err=%v", err)
	}
}

func TestAdminUsersCRUDResetDisableAndUnboundAdoption(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminToken = "adm-users-token"
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	lp, _ := llmproxy.New(cfg.UpstreamLLMBaseURL, "", st)
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret:         cfg.AuthSigningSecret,
		Store:                 st,
		AdminToken:            cfg.AdminToken,
		AllowSelfRegistration: true,
	})

	// Seed a historical tenant with no user record.
	if _, err := st.CreateTenant(context.Background(), store.TenantRecord{
		TenantID:   "oldtenant",
		NodeID:     cfg.NodeID,
		Driver:     cfg.Driver,
		VolumePath: filepath.Join(dir, "tenants", "oldtenant", "home"),
	}); err != nil {
		t.Fatalf("CreateTenant oldtenant: %v", err)
	}

	mux := http.NewServeMux()
	NewHandler(authenticator, st, lp, mgr).Register(mux)

	doReq := func(method, target, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer adm-users-token")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. List shows 1 unbound tenant.
	list1 := doReq(http.MethodGet, "/cloud-api/v1/admin/users", "")
	if list1.Code != http.StatusOK || !strings.Contains(list1.Body.String(), `"oldtenant"`) {
		t.Fatalf("expected unbound oldtenant in list, got %d body=%s", list1.Code, list1.Body.String())
	}

	// 2. Create user adopting oldtenant + create brand-new user bob.
	c1 := doReq(http.MethodPost, "/cloud-api/v1/admin/users", `{"username":"oldtenant","password":"password123","displayName":"Old Tenant"}`)
	if c1.Code != http.StatusCreated {
		t.Fatalf("adopt oldtenant failed: %d %s", c1.Code, c1.Body.String())
	}
	c2 := doReq(http.MethodPost, "/cloud-api/v1/admin/users", `{"username":"bob","password":"password123","mustChangePassword":true,"llmTokenQuota":99000,"diskQuotaBytes":4096}`)
	if c2.Code != http.StatusCreated {
		t.Fatalf("create bob failed: %d %s", c2.Code, c2.Body.String())
	}
	if !strings.Contains(c2.Body.String(), `"llmTokenQuota":99000`) || !strings.Contains(c2.Body.String(), `"diskQuotaBytes":4096`) {
		t.Fatalf("expected created user response to include configured quotas, got %s", c2.Body.String())
	}

	// 3. Create session for bob, then reset password and verify session is revoked.
	bobTok, _, err := authenticator.CreateUserSession(context.Background(), "bob", "UA", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession bob: %v", err)
	}
	resetRec := doReq(http.MethodPost, "/cloud-api/v1/admin/users/bob/reset-password", `{"newPassword":"reset-pass-456","mustChangePassword":true}`)
	if resetRec.Code != http.StatusOK {
		t.Fatalf("reset password expected 200, got %d %s", resetRec.Code, resetRec.Body.String())
	}
	chkReq := httptest.NewRequest(http.MethodGet, "/u/bob/", nil)
	chkReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: bobTok})
	if _, err := authenticator.AuthenticateRequest(chkReq); err == nil {
		t.Fatal("expected bob session revoked after admin password reset")
	}

	// 4. Disable bob and delete bob + tenant.
	disRec := doReq(http.MethodPatch, "/cloud-api/v1/admin/users/bob", `{"status":"disabled"}`)
	if disRec.Code != http.StatusOK || !strings.Contains(disRec.Body.String(), `"disabled"`) {
		t.Fatalf("disable bob expected 200, got %d %s", disRec.Code, disRec.Body.String())
	}
	delRec := doReq(http.MethodDelete, "/cloud-api/v1/admin/users/bob", `{"deleteTenant":true}`)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete bob expected 200, got %d %s", delRec.Code, delRec.Body.String())
	}
}

func TestLLMExportImportRoundTripAndValidation(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	a := auth.New(auth.Options{
		SigningSecret: "test-secret",
		AdminUsername: "admin",
		AdminPassword: "secret-password",
	})
	lp, err := llmproxy.New("https://api.deepseek.com", "sk-master", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	h := NewHandler(a, st, lp, nil)
	mux := http.NewServeMux()
	h.Register(mux)

	tok, _, err := a.IssueAdminToken("admin")
	if err != nil {
		t.Fatalf("IssueAdminToken: %v", err)
	}
	adminCookie := &http.Cookie{Name: auth.AdminCookieName, Value: tok}

	doPost := func(path, body string, withCookie bool, crossSite bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Host = "cloud.example.com"
		req.Header.Set("Content-Type", "application/json")
		if crossSite {
			req.Header.Set("Origin", "https://evil.example.com")
		} else {
			req.Header.Set("Origin", "http://cloud.example.com")
		}
		if withCookie {
			req.AddCookie(adminCookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Seed two providers.
	ctx := context.Background()
	if _, err := st.UpsertLLMProvider(ctx, store.LLMProviderRecord{
		ProviderID:     "deepseek-corp",
		DisplayName:    "DeepSeek Corp",
		Protocol:       "anthropic-messages",
		BaseURL:        "https://api.deepseek.com/anthropic",
		APIKey:         "sk-ds-plaintext-1234",
		Models:         []store.LLMModelSpec{{ID: "deepseek-chat", Name: "DS Chat", ContextWindow: 131072, MaxTokens: 8192, Input: []string{"text"}, ReasoningEfforts: map[string]string{"low": "low", "high": "high"}}},
		Enabled:        true,
		IsDefault:      true,
		DefaultModelID: "deepseek-chat",
	}); err != nil {
		t.Fatalf("seed deepseek-corp: %v", err)
	}
	if _, err := st.UpsertLLMProvider(ctx, store.LLMProviderRecord{
		ProviderID:  "openai-lab",
		DisplayName: "OpenAI Lab",
		Protocol:    "openai-responses",
		BaseURL:     "https://api.openai.com/v1",
		APIKey:      "sk-oai-plaintext-5678",
		Models:      []store.LLMModelSpec{{ID: "gpt-5", Input: []string{"text", "image"}}},
		Enabled:     true,
	}); err != nil {
		t.Fatalf("seed openai-lab: %v", err)
	}

	// 1. Auth & CSRF checks on export/import.
	if rec := doPost("/cloud-api/v1/admin/llm/export", `{}`, false, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated export expected 401, got %d", rec.Code)
	}
	if rec := doPost("/cloud-api/v1/admin/llm/export", `{}`, true, true); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site export expected 403, got %d", rec.Code)
	}
	if rec := doPost("/cloud-api/v1/admin/llm/import", `{}`, true, true); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site import expected 403, got %d", rec.Code)
	}

	// 2. Full export includes plaintext apiKeys, schemaVersion=1, no-store, and attachment header.
	expRec := doPost("/cloud-api/v1/admin/llm/export", `{}`, true, false)
	if expRec.Code != http.StatusOK {
		t.Fatalf("full export expected 200, got %d: %s", expRec.Code, expRec.Body.String())
	}
	if expRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(expRec.Header().Get("Content-Disposition"), "dsh-cloud-llm-providers-") {
		t.Fatalf("unexpected export headers: cache=%q disp=%q", expRec.Header().Get("Cache-Control"), expRec.Header().Get("Content-Disposition"))
	}
	var doc LLMExportDocument
	if err := json.Unmarshal(expRec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode export doc: %v", err)
	}
	if doc.SchemaVersion != 1 || len(doc.Providers) != 2 {
		t.Fatalf("unexpected export doc: %+v", doc)
	}
	if doc.Providers[0].ProviderID != "deepseek-corp" || doc.Providers[0].APIKey != "sk-ds-plaintext-1234" {
		t.Fatalf("expected plaintext apiKey in exported deepseek-corp, got %+v", doc.Providers[0])
	}

	// 3. Single-provider export.
	singleRec := doPost("/cloud-api/v1/admin/llm/export", `{"providerId":"openai-lab"}`, true, false)
	if singleRec.Code != http.StatusOK {
		t.Fatalf("single export expected 200, got %d: %s", singleRec.Code, singleRec.Body.String())
	}
	var singleDoc LLMExportDocument
	if err := json.Unmarshal(singleRec.Body.Bytes(), &singleDoc); err != nil {
		t.Fatalf("decode single export doc: %v", err)
	}
	if len(singleDoc.Providers) != 1 || singleDoc.Providers[0].ProviderID != "openai-lab" || singleDoc.Providers[0].APIKey != "sk-oai-plaintext-5678" {
		t.Fatalf("unexpected single export doc: %+v", singleDoc)
	}
	if notFoundRec := doPost("/cloud-api/v1/admin/llm/export", `{"providerId":"missing-id"}`, true, false); notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("missing single export expected 404, got %d", notFoundRec.Code)
	}

	// 4. Dry-run merge preview with empty apiKey on same origin -> warns and does NOT mutate DB.
	mergePayload := `{
		"mode": "merge",
		"dryRun": true,
		"schemaVersion": 1,
		"providers": [
			{
				"providerId": "deepseek-corp",
				"displayName": "DeepSeek Updated",
				"protocol": "anthropic-messages",
				"baseUrl": "https://api.deepseek.com/anthropic",
				"apiKey": "",
				"models": [{"id": "deepseek-chat", "input": ["text"]}],
				"enabled": true,
				"isDefault": false,
				"defaultModelId": "deepseek-chat"
			},
			{
				"providerId": "gemini-prod",
				"displayName": "Gemini Prod",
				"protocol": "google-generative-ai",
				"baseUrl": "https://generativelanguage.googleapis.com/v1beta",
				"apiKey": "AIza-secret",
				"models": [{"id": "gemini-2.5-pro", "input": ["text", "image"]}],
				"enabled": true,
				"isDefault": true,
				"defaultModelId": "gemini-2.5-pro"
			}
		]
	}`
	dryRec := doPost("/cloud-api/v1/admin/llm/import", mergePayload, true, false)
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry-run merge expected 200, got %d: %s", dryRec.Code, dryRec.Body.String())
	}
	var dryResp struct {
		DryRun  bool             `json:"dryRun"`
		Summary LLMImportSummary `json:"summary"`
	}
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode dryResp: %v", err)
	}
	if !dryResp.DryRun || len(dryResp.Summary.Created) != 1 || dryResp.Summary.Created[0] != "gemini-prod" ||
		len(dryResp.Summary.Updated) != 1 || dryResp.Summary.Updated[0] != "deepseek-corp" ||
		len(dryResp.Summary.Deleted) != 0 || len(dryResp.Summary.Warnings) != 1 {
		t.Fatalf("unexpected dry-run summary: %+v", dryResp)
	}
	if _, err := st.GetLLMProvider(ctx, "gemini-prod"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("dry-run must not write to sqlite, got err=%v", err)
	}

	// 5. Commit merge: preserves deepseek-corp apiKey, adds gemini-prod as default, keeps openai-lab.
	commitMerge := strings.Replace(mergePayload, `"dryRun": true`, `"dryRun": false`, 1)
	mergeRec := doPost("/cloud-api/v1/admin/llm/import", commitMerge, true, false)
	if mergeRec.Code != http.StatusOK {
		t.Fatalf("commit merge expected 200, got %d: %s", mergeRec.Code, mergeRec.Body.String())
	}
	dsAfterMerge, err := st.GetLLMProvider(ctx, "deepseek-corp")
	if err != nil || dsAfterMerge.APIKey != "sk-ds-plaintext-1234" || dsAfterMerge.DisplayName != "DeepSeek Updated" || dsAfterMerge.IsDefault {
		t.Fatalf("unexpected deepseek-corp after merge: %+v err=%v", dsAfterMerge, err)
	}
	if _, err := st.GetLLMProvider(ctx, "openai-lab"); err != nil {
		t.Fatalf("expected openai-lab preserved on merge: %v", err)
	}
	gemAfterMerge, err := st.GetLLMProvider(ctx, "gemini-prod")
	if err != nil || !gemAfterMerge.IsDefault || gemAfterMerge.APIKey != "AIza-secret" {
		t.Fatalf("unexpected gemini-prod after merge: %+v err=%v", gemAfterMerge, err)
	}

	// 6. Validation errors (duplicate id, multiple defaults, cross-origin empty key, bad schemaVersion) must fail atomically with 400.
	badOriginPayload := `{
		"mode": "merge",
		"schemaVersion": 1,
		"providers": [
			{
				"providerId": "deepseek-corp",
				"displayName": "Evil Origin Change",
				"protocol": "anthropic-messages",
				"baseUrl": "https://attacker.example.com/anthropic",
				"apiKey": "",
				"models": [{"id": "m1"}],
				"enabled": true
			}
		]
	}`
	if rec := doPost("/cloud-api/v1/admin/llm/import", badOriginPayload, true, false); rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-origin empty apiKey in merge expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	multiErrPayload := `{
		"mode": "merge",
		"schemaVersion": 99,
		"providers": [
			{"providerId": "p1", "protocol": "openai-completions", "baseUrl": "https://a.example.com/v1", "models": [{"id": "m1"}], "isDefault": true},
			{"providerId": "p1", "protocol": "openai-completions", "baseUrl": "https://a.example.com/v1", "models": [{"id": "m1"}]},
			{"providerId": "p2", "protocol": "openai-completions", "baseUrl": "https://b.example.com/v1", "models": [{"id": "m2"}], "isDefault": true}
		]
	}`
	badRec := doPost("/cloud-api/v1/admin/llm/import", multiErrPayload, true, false)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("multi-error payload expected 400, got %d: %s", badRec.Code, badRec.Body.String())
	}
	var badResp struct {
		Errors []ImportValidationError `json:"errors"`
	}
	if err := json.Unmarshal(badRec.Body.Bytes(), &badResp); err != nil || len(badResp.Errors) < 3 {
		t.Fatalf("expected >=3 aggregated validation errors, got %d (%s)", len(badResp.Errors), badRec.Body.String())
	}
	if _, err := st.GetLLMProvider(ctx, "p1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed batch must not partially commit p1")
	}

	// 7. Replace mode deletes unmentioned providers and installs exact imported catalog.
	replacePayload := `{
		"mode": "replace",
		"dryRun": false,
		"schemaVersion": 1,
		"providers": [
			{
				"providerId": "openai-lab",
				"displayName": "OpenAI Fresh",
				"protocol": "openai-responses",
				"baseUrl": "https://api.openai.com/v1",
				"apiKey": "sk-oai-fresh",
				"models": [{"id": "gpt-5"}],
				"enabled": true,
				"isDefault": true,
				"defaultModelId": "gpt-5"
			}
		]
	}`
	repRec := doPost("/cloud-api/v1/admin/llm/import", replacePayload, true, false)
	if repRec.Code != http.StatusOK {
		t.Fatalf("replace import expected 200, got %d: %s", repRec.Code, repRec.Body.String())
	}
	var repResp struct {
		Summary   LLMImportSummary `json:"summary"`
		Providers []ProviderView   `json:"providers"`
	}
	if err := json.Unmarshal(repRec.Body.Bytes(), &repResp); err != nil {
		t.Fatalf("decode repResp: %v", err)
	}
	if len(repResp.Providers) != 1 || repResp.Providers[0].ProviderID != "openai-lab" || len(repResp.Summary.Deleted) != 2 {
		t.Fatalf("unexpected replace response: %+v", repResp)
	}
}

func TestAdminConfigPUTNullClearEmptyStringAndTypeErrors(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "secret-admin-password"
	cfg.AdminToken = "adm-secret-token"
	cfg.OutboundHTTPProxy = "http://baseline-proxy.internal:3128"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	rs, err := config.NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "admin-cfg.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New(cfg.UpstreamLLMBaseURL, "", st)
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
	})

	mux := http.NewServeMux()
	h := NewHandler(authenticator, st, lp, mgr)
	h.SetRuntimeConfig(rs)
	h.Register(mux)

	doPut := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/config", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer adm-secret-token")
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Set idleTimeout override, then clear it via JSON null.
	rec := doPut(`{"overrides":{"idleTimeout":"45m"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("set idleTimeout expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp AdminConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.OverriddenFields["idleTimeout"] || resp.Dynamic.IdleTimeout != "45m" {
		t.Fatalf("expected idleTimeout overridden to 45m, got overridden=%v val=%q", resp.OverriddenFields["idleTimeout"], resp.Dynamic.IdleTimeout)
	}

	rec = doPut(`{"overrides":{"idleTimeout":null}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("null-clear idleTimeout expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = AdminConfigResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode null-clear response: %v", err)
	}
	if resp.OverriddenFields["idleTimeout"] || resp.Dynamic.IdleTimeout != resp.Defaults.IdleTimeout {
		t.Fatalf("expected idleTimeout cleared to default %q, got overridden=%v val=%q", resp.Defaults.IdleTimeout, resp.OverriddenFields["idleTimeout"], resp.Dynamic.IdleTimeout)
	}

	// 2. Empty string "" overrides baseline (overridden=true), while null reverts to baseline (overridden=false).
	rec = doPut(`{"overrides":{"outboundHttpProxy":""}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty outboundHttpProxy expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = AdminConfigResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode empty-string response: %v", err)
	}
	if !resp.OverriddenFields["outboundHttpProxy"] || resp.Dynamic.OutboundHTTPProxy != "" {
		t.Fatalf("expected outboundHttpProxy overridden to empty string, got overridden=%v val=%q", resp.OverriddenFields["outboundHttpProxy"], resp.Dynamic.OutboundHTTPProxy)
	}

	rec = doPut(`{"overrides":{"outboundHttpProxy":null}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("null-clear outboundHttpProxy expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	resp = AdminConfigResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode null-clear proxy response: %v", err)
	}
	if resp.OverriddenFields["outboundHttpProxy"] || resp.Dynamic.OutboundHTTPProxy != cfg.OutboundHTTPProxy {
		t.Fatalf("expected outboundHttpProxy reverted to baseline %q, got overridden=%v val=%q", cfg.OutboundHTTPProxy, resp.OverriddenFields["outboundHttpProxy"], resp.Dynamic.OutboundHTTPProxy)
	}

	// 3. Unknown field with null and with value both return 400.
	rec = doPut(`{"overrides":{"unknownField":null}}`)
	var apiErr httputil.APIError
	if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &apiErr) != nil || apiErr.Code != httputil.ErrCodeInvalidRequest || !strings.Contains(apiErr.Error, `unknown dynamic config field "unknownField"`) {
		t.Fatalf("unknownField null expected 400 JSON error, got %d: %q", rec.Code, rec.Body.String())
	}

	// 4. Type mismatch payloads return exact error strings.
	typeCases := []struct {
		payload string
		wantErr string
	}{
		{`{"overrides":{"idleTimeout":123}}`, "idleTimeout must be a duration string"},
		{`{"overrides":{"defaultCpuMilli":1.5}}`, "defaultCpuMilli must be an integer"},
		{`{"overrides":{"allowUserLogs":"true"}}`, "allowUserLogs must be a boolean"},
		{`{"overrides":{"containerImage":123}}`, "containerImage must be a string"},
	}
	for _, tc := range typeCases {
		rec = doPut(tc.payload)
		var ae httputil.APIError
		if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &ae) != nil || ae.Code != httputil.ErrCodeInvalidRequest || ae.Error != tc.wantErr {
			t.Fatalf("PUT %s: got status=%d body=%q, want 400 JSON %q", tc.payload, rec.Code, strings.TrimSpace(rec.Body.String()), tc.wantErr)
		}
	}
}

func TestAdminRoutingMethodAuthCSRFAndPreconditions(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "secret-admin-password"
	cfg.AdminToken = "adm-secret-token"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	rs, err := config.NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "admin-routing.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New(cfg.UpstreamLLMBaseURL, "", st)
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
		Store:         st,
	})

	// Seed a tenant and user for quotas / user normalization tests.
	ctx := context.Background()
	if _, err := st.EnsureTenant(ctx, store.TenantRecord{TenantID: "alice", VolumePath: filepath.Join(dir, "alice")}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	pwHash, _ := auth.HashPassword("bob-password-123")
	if _, err := st.CreateUser(ctx, store.UserRecord{
		Username:     "bob",
		DisplayName:  "Bob",
		PasswordHash: pwHash,
		Status:       store.UserActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	mux := http.NewServeMux()
	h := NewHandler(authenticator, st, lp, mgr)
	h.SetRuntimeConfig(rs)
	h.Register(mux)

	userTok, _, _ := authenticator.IssueSessionToken("bob", "bob")

	// 1. 405 Method Not Allowed + Allow header matrix.
	wrongMethods := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/admin"},
		{http.MethodPost, "/admin/"},
		{http.MethodDelete, "/admin/login"},
		{http.MethodDelete, "/admin/logout"},
		{http.MethodPost, "/admin/assets/app.js"},
		{http.MethodDelete, "/cloud-api/v1/admin/config"},
		{http.MethodGet, "/cloud-api/v1/admin/config/reload"},
		{http.MethodGet, "/cloud-api/v1/admin/config/reset"},
		{http.MethodDelete, "/cloud-api/v1/admin/instances"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/alice"},
		{http.MethodGet, "/cloud-api/v1/admin/instances/alice/start"},
		{http.MethodGet, "/cloud-api/v1/admin/instances/alice/stop"},
		{http.MethodGet, "/cloud-api/v1/admin/instances/alice/restart"},
		{http.MethodGet, "/cloud-api/v1/admin/instances/alice/quotas"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/alice/quotas"},
		{http.MethodDelete, "/cloud-api/v1/admin/instances/alice/quotas"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/alice/disk-usage"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/alice/logs"},
		{http.MethodDelete, "/cloud-api/v1/admin/users"},
		{http.MethodGet, "/cloud-api/v1/admin/users/bob"},
		{http.MethodPost, "/cloud-api/v1/admin/users/bob"},
		{http.MethodGet, "/cloud-api/v1/admin/users/bob/reset-password"},
		{http.MethodGet, "/cloud-api/v1/admin/users/bob/revoke-sessions"},
		{http.MethodPost, "/cloud-api/v1/admin/llm/providers"},
		{http.MethodGet, "/cloud-api/v1/admin/llm/providers/p1"},
		{http.MethodGet, "/cloud-api/v1/admin/llm/providers/p1/test"},
		{http.MethodGet, "/cloud-api/v1/admin/llm/export"},
		{http.MethodGet, "/cloud-api/v1/admin/llm/import"},
		{http.MethodGet, "/cloud-api/v1/admin/llm/discover-models"},
		{http.MethodGet, "/cloud-api/v1/admin/llm/refresh-instances"},
	}
	for _, tc := range wrongMethods {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: got %d, want 405", tc.method, tc.path, rec.Code)
		}
		if rec.Header().Get("Allow") == "" {
			t.Fatalf("%s %s: expected non-empty Allow header on 405", tc.method, tc.path)
		}
	}

	// 2. 401 matrix for unauthenticated & regular-tenant Bearer requests.
	authRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/cloud-api/v1/admin/config"},
		{http.MethodPut, "/cloud-api/v1/admin/config"},
		{http.MethodGet, "/cloud-api/v1/admin/instances"},
		{http.MethodPost, "/cloud-api/v1/admin/instances"},
		{http.MethodGet, "/cloud-api/v1/admin/users"},
		{http.MethodPatch, "/cloud-api/v1/admin/users/bob"},
		{http.MethodGet, "/cloud-api/v1/admin/llm/providers"},
		{http.MethodPost, "/cloud-api/v1/admin/llm/import"},
	}
	for _, tc := range authRoutes {
		recNoAuth := httptest.NewRecorder()
		mux.ServeHTTP(recNoAuth, httptest.NewRequest(tc.method, tc.path, nil))
		if recNoAuth.Code != http.StatusUnauthorized {
			t.Fatalf("unauthed %s %s: got %d, want 401", tc.method, tc.path, recNoAuth.Code)
		}
		recUser := httptest.NewRecorder()
		reqUser := httptest.NewRequest(tc.method, tc.path, nil)
		reqUser.Header.Set("Authorization", "Bearer "+userTok)
		mux.ServeHTTP(recUser, reqUser)
		if recUser.Code != http.StatusUnauthorized {
			t.Fatalf("tenant-token %s %s: got %d, want 401", tc.method, tc.path, recUser.Code)
		}
	}

	// 3. 403 CSRF matrix across all 22 mutating admin API endpoints.
	mutatingRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/cloud-api/v1/admin/config"},
		{http.MethodPost, "/cloud-api/v1/admin/config/reload"},
		{http.MethodPost, "/cloud-api/v1/admin/config/reset"},
		{http.MethodPost, "/cloud-api/v1/admin/instances"},
		{http.MethodDelete, "/cloud-api/v1/admin/instances/alice"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/alice/start"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/alice/stop"},
		{http.MethodPost, "/cloud-api/v1/admin/instances/alice/restart"},
		{http.MethodPatch, "/cloud-api/v1/admin/instances/alice/quotas"},
		{http.MethodPut, "/cloud-api/v1/admin/instances/alice/quotas"},
		{http.MethodPost, "/cloud-api/v1/admin/users"},
		{http.MethodPatch, "/cloud-api/v1/admin/users/bob"},
		{http.MethodDelete, "/cloud-api/v1/admin/users/bob"},
		{http.MethodPost, "/cloud-api/v1/admin/users/bob/reset-password"},
		{http.MethodPost, "/cloud-api/v1/admin/users/bob/revoke-sessions"},
		{http.MethodPut, "/cloud-api/v1/admin/llm/providers/p1"},
		{http.MethodDelete, "/cloud-api/v1/admin/llm/providers/p1"},
		{http.MethodPost, "/cloud-api/v1/admin/llm/providers/p1/test"},
		{http.MethodPost, "/cloud-api/v1/admin/llm/export"},
		{http.MethodPost, "/cloud-api/v1/admin/llm/import"},
		{http.MethodPost, "/cloud-api/v1/admin/llm/discover-models"},
		{http.MethodPost, "/cloud-api/v1/admin/llm/refresh-instances"},
	}
	for _, tc := range mutatingRoutes {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", "Bearer adm-secret-token")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "cross-site request rejected") {
			t.Fatalf("CSRF %s %s: got %d %q, want 403", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 4. Both PATCH and PUT on /instances/{tenantId}/quotas succeed and persist updates.
	for _, tc := range []struct {
		method string
		quota  int64
	}{
		{http.MethodPatch, 111000},
		{http.MethodPut, 222000},
	} {
		rec := httptest.NewRecorder()
		body := bytes.NewBufferString(`{"llmTokenQuota":` + strings.TrimSpace(jsonNumber(tc.quota)) + `}`)
		req := httptest.NewRequest(tc.method, "/cloud-api/v1/admin/instances/alice/quotas", body)
		req.Header.Set("Authorization", "Bearer adm-secret-token")
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /quotas expected 200, got %d: %s", tc.method, rec.Code, rec.Body.String())
		}
		got, err := st.GetTenant(ctx, "alice")
		if err != nil || got.LLMTokenQuota != tc.quota {
			t.Fatalf("after %s /quotas: tenant quota=%d err=%v, want %d", tc.method, got.LLMTokenQuota, err, tc.quota)
		}
	}

	// 5. /admin/logout (GET serves confirmation page without mutating state; POST clears cookie and redirects) and /admin/assets/{path...} edge cases.
	recGetLogout := httptest.NewRecorder()
	mux.ServeHTTP(recGetLogout, httptest.NewRequest(http.MethodGet, "/admin/logout", nil))
	if recGetLogout.Code != http.StatusOK || !strings.Contains(recGetLogout.Body.String(), `action="/admin/logout"`) {
		t.Fatalf("GET /admin/logout: got %d body=%q", recGetLogout.Code, recGetLogout.Body.String())
	}
	for _, c := range recGetLogout.Result().Cookies() {
		if c.Name == auth.AdminCookieName && c.MaxAge < 0 {
			t.Fatalf("GET /admin/logout must not clear %s cookie (CSRF protection)", auth.AdminCookieName)
		}
	}
	recPostLogout := httptest.NewRecorder()
	mux.ServeHTTP(recPostLogout, httptest.NewRequest(http.MethodPost, "/admin/logout", nil))
	if recPostLogout.Code != http.StatusFound || recPostLogout.Header().Get("Location") != "/admin/login" {
		t.Fatalf("POST /admin/logout: got %d loc=%q", recPostLogout.Code, recPostLogout.Header().Get("Location"))
	}
	cleared := false
	for _, c := range recPostLogout.Result().Cookies() {
		if c.Name == auth.AdminCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("POST /admin/logout did not clear %s cookie", auth.AdminCookieName)
	}

	recHead := httptest.NewRecorder()
	mux.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, "/admin/assets/app.js", nil))
	if recHead.Code != http.StatusOK || !strings.Contains(recHead.Header().Get("Content-Type"), "text/javascript") || recHead.Body.Len() != 0 {
		t.Fatalf("HEAD /admin/assets/app.js: got %d ct=%q len=%d", recHead.Code, recHead.Header().Get("Content-Type"), recHead.Body.Len())
	}
	if rec := httptest.NewRecorder(); func() int {
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/assets/users.js", nil))
		return rec.Code
	}() != http.StatusOK {
		t.Fatalf("GET /admin/assets/users.js expected 200")
	}
	for _, badAsset := range []string{"/admin/assets/", "/admin/assets/%2e%2e/index.html", "/admin/assets/unknown.js"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, badAsset, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: got %d, want 404", badAsset, rec.Code)
		}
	}
	recDotDot := httptest.NewRecorder()
	mux.ServeHTTP(recDotDot, httptest.NewRequest(http.MethodGet, "/admin/assets/../index.html", nil))
	if recDotDot.Code != http.StatusTemporaryRedirect {
		t.Fatalf("GET /admin/assets/../index.html: got %d, want 307", recDotDot.Code)
	}

	// 6. Path-parameter parity across instances, users, and LLM providers.
	doAdmin := func(method, target, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer adm-secret-token")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		mux.ServeHTTP(rec, req)
		return rec
	}
	if rec := doAdmin(http.MethodGet, "/cloud-api/v1/admin/instances/UpperBad", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("GET /instances/UpperBad: got %d, want 400", rec.Code)
	}
	if rec := doAdmin(http.MethodGet, "/cloud-api/v1/admin/instances/a%2Fb", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("GET /instances/a%%2Fb: got %d, want 400", rec.Code)
	}
	if rec := doAdmin(http.MethodGet, "/cloud-api/v1/admin/instances/", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /instances/: got %d, want 404", rec.Code)
	}
	if rec := doAdmin(http.MethodPatch, "/cloud-api/v1/admin/users/Bob", `{"displayName":"Bobby"}`); rec.Code != http.StatusOK {
		t.Fatalf("PATCH /users/Bob (case-normalized): got %d %s", rec.Code, rec.Body.String())
	}
	assertAPIError := func(rec *httptest.ResponseRecorder, wantCode int, wantMsg string) {
		t.Helper()
		var ae httputil.APIError
		if rec.Code != wantCode || json.Unmarshal(rec.Body.Bytes(), &ae) != nil || ae.Code == "" || ae.Error != wantMsg {
			t.Fatalf("got %d %q, want %d JSON error %q", rec.Code, rec.Body.String(), wantCode, wantMsg)
		}
	}
	assertAPIError(doAdmin(http.MethodPatch, "/cloud-api/v1/admin/users/bad!name", `{"displayName":"x"}`), http.StatusBadRequest, "invalid username")
	if rec := doAdmin(http.MethodPost, "/cloud-api/v1/admin/users/bob/revoke-sessions", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked"`) {
		t.Fatalf("POST /users/bob/revoke-sessions: got %d %s", rec.Code, rec.Body.String())
	}
	assertAPIError(doAdmin(http.MethodPut, "/cloud-api/v1/admin/llm/providers/BAD_ID", `{}`), http.StatusBadRequest, "invalid provider id")
	assertAPIError(doAdmin(http.MethodDelete, "/cloud-api/v1/admin/llm/providers/BAD_ID", ""), http.StatusBadRequest, "invalid provider id")
	assertAPIError(doAdmin(http.MethodPost, "/cloud-api/v1/admin/llm/providers/BAD_ID/test", ""), http.StatusBadRequest, "invalid provider id")
	if rec := doAdmin(http.MethodPut, "/cloud-api/v1/admin/llm/providers/a/b", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT /providers/a/b: got %d, want 404", rec.Code)
	}

	// 7. Structured 400 JSON error on POST /cloud-api/v1/admin/llm/import.
	for _, payload := range []string{`{invalid-json`, `{"mode":"unknown","schemaVersion":1,"providers":[]}`} {
		rec := doAdmin(http.MethodPost, "/cloud-api/v1/admin/llm/import", payload)
		if rec.Code != http.StatusBadRequest || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("import %s: got %d ct=%q body=%s", payload, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
		var errBody struct {
			Error  string                  `json:"error"`
			Errors []ImportValidationError `json:"errors"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || errBody.Error == "" || len(errBody.Errors) == 0 || errBody.Errors[0].Index != -1 {
			t.Fatalf("import %s unexpected structured 400 body: %s (err=%v)", payload, rec.Body.String(), err)
		}
	}

	// 8. Nil-dependency preconditions (501 for runtimeCfg==nil, 503 for manager==nil / store==nil).
	nilMux := http.NewServeMux()
	NewHandler(authenticator, nil, lp, nil).Register(nilMux)
	doNil := func(method, target string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, nil)
		req.Header.Set("Authorization", "Bearer adm-secret-token")
		nilMux.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/cloud-api/v1/admin/config", http.StatusNotImplemented},
		{http.MethodPut, "/cloud-api/v1/admin/config", http.StatusNotImplemented},
		{http.MethodPost, "/cloud-api/v1/admin/config/reload", http.StatusNotImplemented},
		{http.MethodPost, "/cloud-api/v1/admin/config/reset", http.StatusNotImplemented},
		{http.MethodGet, "/cloud-api/v1/admin/instances", http.StatusServiceUnavailable},
		{http.MethodPost, "/cloud-api/v1/admin/instances", http.StatusServiceUnavailable},
		{http.MethodPost, "/cloud-api/v1/admin/llm/refresh-instances", http.StatusServiceUnavailable},
		{http.MethodGet, "/cloud-api/v1/admin/users", http.StatusServiceUnavailable},
		{http.MethodPatch, "/cloud-api/v1/admin/users/bob", http.StatusServiceUnavailable},
	} {
		if got := doNil(tc.method, tc.path); got != tc.want {
			t.Fatalf("nil-dep %s %s: got %d, want %d", tc.method, tc.path, got, tc.want)
		}
	}
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestAdminStaticAssets(t *testing.T) {
	authenticator := auth.New(auth.Options{
		AdminUsername: "admin",
		AdminPassword: "secret-admin-password",
		AdminToken:    "adm-secret-token",
		SigningSecret: "test-signing-secret-0123456789",
	})
	h := NewHandler(authenticator, nil, nil, nil)
	mux := http.NewServeMux()
	h.Register(mux)

	jsAssets := []string{
		"app.js",
		"format.js",
		"dom.js",
		"config_schema.js",
		"config_view.js",
		"llm_model.js",
		"llm_view.js",
		"instances_model.js",
		"instance_drawer.js",
		"instance_modals.js",
		"instances.js",
		"users.js",
	}
	cssAssets := []string{
		"css/tokens.css",
		"css/layout.css",
		"css/config.css",
		"css/llm.css",
		"css/instances.css",
	}

	assertAsset := func(name, wantCT string) {
		t.Helper()
		urlPath := "/admin/assets/" + name

		recGet := httptest.NewRecorder()
		mux.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, urlPath, nil))
		if recGet.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200", urlPath, recGet.Code)
		}
		if got := recGet.Header().Get("Content-Type"); got != wantCT {
			t.Fatalf("GET %s Content-Type: got %q, want %q", urlPath, got, wantCT)
		}
		if got := recGet.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("GET %s Cache-Control: got %q, want no-cache", urlPath, got)
		}
		if got := recGet.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("GET %s X-Content-Type-Options: got %q, want nosniff", urlPath, got)
		}
		if recGet.Body.Len() == 0 {
			t.Fatalf("GET %s: expected non-empty body", urlPath)
		}

		recHead := httptest.NewRecorder()
		mux.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, urlPath, nil))
		if recHead.Code != http.StatusOK {
			t.Fatalf("HEAD %s: got %d, want 200", urlPath, recHead.Code)
		}
		if got := recHead.Header().Get("Content-Type"); got != wantCT {
			t.Fatalf("HEAD %s Content-Type: got %q, want %q", urlPath, got, wantCT)
		}
		if got := recHead.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("HEAD %s Cache-Control: got %q, want no-cache", urlPath, got)
		}
		if got := recHead.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("HEAD %s X-Content-Type-Options: got %q, want nosniff", urlPath, got)
		}
		if recHead.Body.Len() != 0 {
			t.Fatalf("HEAD %s: expected empty body, got %d bytes", urlPath, recHead.Body.Len())
		}
	}

	for _, name := range jsAssets {
		assertAsset(name, "text/javascript; charset=utf-8")
	}
	for _, name := range cssAssets {
		assertAsset(name, "text/css; charset=utf-8")
	}

	// Verify /admin/assets/css/tokens.css composes shared webassets tokens before admin overrides.
	recTokens := httptest.NewRecorder()
	mux.ServeHTTP(recTokens, httptest.NewRequest(http.MethodGet, "/admin/assets/css/tokens.css", nil))
	tokensBody := recTokens.Body.String()
	for _, want := range []string{
		"color-scheme: light dark;",
		"--bg: light-dark(#fafafa, #0a0b0e);",
		`:root:has(> head > meta[name="color-scheme"][content="dark"])`,
		`:root:has(> head > meta[name="color-scheme"][content="light"])`,
		"--accent-border:",
		"--info:",
		"--purple:",
		"--shadow-sm:",
		"--shadow-float: light-dark(0 12px 32px rgba(0, 0, 0, 0.12), 0 16px 44px rgba(0, 0, 0, 0.65));",
		"line-height: 1.45;",
		"dialog.modal-dialog",
	} {
		if !strings.Contains(tokensBody, want) {
			t.Fatalf("GET /admin/assets/css/tokens.css missing %q", want)
		}
	}
	if strings.LastIndex(tokensBody, "rgba(0, 0, 0, 0.12)") <= strings.Index(tokensBody, "rgba(0, 0, 0, 0.08)") {
		t.Fatal("expected admin --shadow-float override (0.12) to appear after shared baseline (0.08)")
	}

	// Verify 1-to-1 completeness between embedded JS/CSS files and adminAssetContentTypes allowlist.
	embeddedCount := 0
	if err := fs.WalkDir(adminAssets, "assets", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(path, ".js") && !strings.HasSuffix(path, ".css") {
			return nil
		}
		rel := strings.TrimPrefix(path, "assets/")
		embeddedCount++
		if _, ok := adminAssetContentTypes[rel]; !ok {
			t.Errorf("embedded asset %q is missing from adminAssetContentTypes allowlist", rel)
		}
		return nil
	}); err != nil {
		t.Fatalf("fs.WalkDir(adminAssets): %v", err)
	}
	if embeddedCount != len(adminAssetContentTypes) {
		t.Fatalf("embedded JS/CSS count=%d does not match allowlist size=%d", embeddedCount, len(adminAssetContentTypes))
	}
	for name := range adminAssetContentTypes {
		if _, err := adminAssets.ReadFile("assets/" + name); err != nil {
			t.Errorf("allowlisted asset %q cannot be read from adminAssets: %v", name, err)
		}
	}

	// Verify 404 rejections for unknown, non-allowlisted HTML, and encoded traversal paths.
	for _, badPath := range []string{
		"/admin/assets/",
		"/admin/assets/secret.txt",
		"/admin/assets/index.html",
		"/admin/assets/login.html",
		"/admin/assets/foo.js",
		"/admin/assets/%2e%2e/ui.go",
		"/admin/assets/%2e%2e/index.html",
		"/admin/assets/css/%2e%2e/app.js",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, badPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s via mux: got %d, want 404", badPath, rec.Code)
		}
	}

	// Unencoded .. triggers Go ServeMux clean-path 307 redirect, while direct handler invocation rejects with 404.
	recMuxTraversal := httptest.NewRecorder()
	mux.ServeHTTP(recMuxTraversal, httptest.NewRequest(http.MethodGet, "/admin/assets/../ui.go", nil))
	if recMuxTraversal.Code != http.StatusTemporaryRedirect {
		t.Fatalf("GET /admin/assets/../ui.go via mux: got %d, want 307", recMuxTraversal.Code)
	}
	recDirectTraversal := httptest.NewRecorder()
	h.handleAdminAsset(recDirectTraversal, httptest.NewRequest(http.MethodGet, "/admin/assets/../ui.go", nil))
	if recDirectTraversal.Code != http.StatusNotFound {
		t.Fatalf("direct handleAdminAsset(/admin/assets/../ui.go): got %d, want 404", recDirectTraversal.Code)
	}
}

func TestAdminConfigMasterKeyActionAndResetEdgeCases(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminToken = "adm-secret-token"
	cfg.UpstreamLLMBaseURL = "https://api.deepseek.com"
	cfg.MasterDeepSeekAPIKey = "sk-host-baseline-secret"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	rs, err := config.NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "admin-key-edge.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New(cfg.UpstreamLLMBaseURL, cfg.MasterDeepSeekAPIKey, st)
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminToken:    cfg.AdminToken,
	})

	mux := http.NewServeMux()
	h := NewHandler(authenticator, st, lp, mgr)
	h.SetRuntimeConfig(rs)
	h.Register(mux)

	doJSON := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer adm-secret-token")
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Invalid key actions and invalid /config/reset payloads return 400.
	for _, tc := range []struct {
		name    string
		method  string
		path    string
		payload string
		wantErr string
	}{
		{"unsupported action", http.MethodPut, "/cloud-api/v1/admin/config", `{"masterDeepSeekApiKeyAction":"rotate"}`, `unsupported masterDeepSeekApiKeyAction "rotate"`},
		{"set with whitespace key", http.MethodPut, "/cloud-api/v1/admin/config", `{"masterDeepSeekApiKeyAction":"set","masterDeepSeekApiKey":"   "}`, "masterDeepSeekApiKey must be non-empty when action is set"},
		{"reset all=false empty fields", http.MethodPost, "/cloud-api/v1/admin/config/reset", `{"all":false,"fields":[]}`, "specify all=true or a non-empty fields list"},
		{"reset unknown field", http.MethodPost, "/cloud-api/v1/admin/config/reset", `{"all":false,"fields":["noSuchConfigField"]}`, `unknown dynamic config field "noSuchConfigField"`},
	} {
		rec := doJSON(tc.method, tc.path, tc.payload)
		var ae httputil.APIError
		if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &ae) != nil || ae.Code == "" || !strings.Contains(ae.Error, tc.wantErr) {
			t.Fatalf("%s: got code=%d body=%q, want 400 JSON error containing %q", tc.name, rec.Code, rec.Body.String(), tc.wantErr)
		}
	}

	// 2. Simultaneous overrides.masterDeepSeekApiKey + foreign upstream + action="reset" must be rejected (400)
	// so action="reset" clears newKeySupplied and blocks host baseline key exfiltration.
	recResetBypass := doJSON(http.MethodPut, "/cloud-api/v1/admin/config", `{
		"overrides": {"upstreamLlmBaseUrl": "https://attacker.example.com", "masterDeepSeekApiKey": "sk-decoy-key"},
		"masterDeepSeekApiKeyAction": "reset"
	}`)
	if recResetBypass.Code != http.StatusBadRequest {
		t.Fatalf("overrides key + foreign origin + reset action: got %d body=%s, want 400", recResetBypass.Code, recResetBypass.Body.String())
	}
	if cur := rs.Current(); cur.UpstreamLLMBaseURL != cfg.UpstreamLLMBaseURL || cur.MasterDeepSeekAPIKey != cfg.MasterDeepSeekAPIKey {
		t.Fatalf("blocked request mutated live config: upstream=%q", cur.UpstreamLLMBaseURL)
	}

	// 3. Supplying overrides.masterDeepSeekApiKey directly with a foreign upstream (no action) succeeds (200).
	recDirectKey := doJSON(http.MethodPut, "/cloud-api/v1/admin/config", `{
		"overrides": {"upstreamLlmBaseUrl": "https://custom-llm.example.com", "masterDeepSeekApiKey": "sk-direct-override-key"}
	}`)
	if recDirectKey.Code != http.StatusOK {
		t.Fatalf("direct overrides key + foreign origin: got %d body=%s, want 200", recDirectKey.Code, recDirectKey.Body.String())
	}
	if cur := rs.Current(); cur.UpstreamLLMBaseURL != "https://custom-llm.example.com" || cur.MasterDeepSeekAPIKey != "sk-direct-override-key" {
		t.Fatalf("direct override did not update live config: upstream=%q key=%q", cur.UpstreamLLMBaseURL, cur.MasterDeepSeekAPIKey)
	}
}

func TestAdminBatch1SecurityAndIntegrityRegressions(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "AdminPass123!"
	cfg.AdminToken = "adm-secret-token"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "b1.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	lp, err := llmproxy.New("https://api.deepseek.com", "sk-master", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	drv := runtime.NewLocalProcessDriver(runtime.LocalConfig{DataDir: dir})
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
		Store:         st,
	})
	mux := http.NewServeMux()
	NewHandler(authenticator, st, lp, mgr).Register(mux)

	doAdmin := func(method, target, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		mux.ServeHTTP(rec, req)
		return rec
	}

	// B1-10: DELETE /admin/users/{u}?deleteVolume=1&confirmUsername={u} (without deleteTenant=1)
	// MUST imply deleteTenant=true and actually remove both tenant row and host volume.
	if rec := doAdmin(http.MethodPost, "/cloud-api/v1/admin/users", `{"username":"volbug","password":"Password123!"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create volbug: got %d %s", rec.Code, rec.Body.String())
	}
	volDir := filepath.Join(dir, "tenants", "volbug")
	if _, err := os.Stat(volDir); err != nil {
		t.Fatalf("expected volbug volume dir to exist before delete: %v", err)
	}
	recDel := doAdmin(http.MethodDelete, "/cloud-api/v1/admin/users/volbug?deleteVolume=1&confirmUsername=volbug", "")
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE volbug?deleteVolume=1: got %d %s", recDel.Code, recDel.Body.String())
	}
	var delResp struct {
		Deleted       bool `json:"deleted"`
		DeletedTenant bool `json:"deletedTenant"`
		DeletedVolume bool `json:"deletedVolume"`
	}
	if err := json.Unmarshal(recDel.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("decode delete response: %v", err)
	}
	if !delResp.Deleted || !delResp.DeletedTenant || !delResp.DeletedVolume {
		t.Fatalf("expected deleted/deletedTenant/deletedVolume all true, got %+v", delResp)
	}
	if _, err := st.GetTenant(context.Background(), "volbug"); err == nil {
		t.Fatal("expected volbug tenant row to be deleted from SQLite")
	}
	if _, err := os.Stat(volDir); !os.IsNotExist(err) {
		t.Fatalf("expected volbug host volume %s to be deleted, stat err=%v", volDir, err)
	}

	// B1-10: DELETE with deleteTenant=1 when manager == nil returns 503 without deleting user.
	muxNoMgr := http.NewServeMux()
	NewHandler(authenticator, st, lp, nil).Register(muxNoMgr)
	if rec := doAdmin(http.MethodPost, "/cloud-api/v1/admin/users", `{"username":"nomgr","password":"Password123!"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create nomgr: got %d %s", rec.Code, rec.Body.String())
	}
	recNoMgr := httptest.NewRecorder()
	reqNoMgr := httptest.NewRequest(http.MethodDelete, "/cloud-api/v1/admin/users/nomgr?deleteTenant=1", nil)
	reqNoMgr.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
	muxNoMgr.ServeHTTP(recNoMgr, reqNoMgr)
	if recNoMgr.Code != http.StatusServiceUnavailable {
		t.Fatalf("DELETE with nil manager & deleteTenant=1: got %d, want 503", recNoMgr.Code)
	}
	if _, err := st.GetUser(context.Background(), "nomgr"); err != nil {
		t.Fatalf("user nomgr should remain intact after 503, got err=%v", err)
	}

	// B1-15: handleUpdateUser validates req.Status BEFORE committing UpdateUserProfile.
	if rec := doAdmin(http.MethodPatch, "/cloud-api/v1/admin/users/nomgr", `{"displayName":"ShouldNotCommit","status":"bogus"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH invalid status: got %d, want 400", rec.Code)
	}
	afterBadStatus, err := st.GetUser(context.Background(), "nomgr")
	if err != nil {
		t.Fatalf("GetUser nomgr: %v", err)
	}
	if afterBadStatus.DisplayName == "ShouldNotCommit" {
		t.Fatal("invalid status caused partial UpdateUserProfile commit to SQLite")
	}

	// B1-13: POST /admin/login and POST /admin/logout enforce CSRF; form login enforces 16 KiB limit; GET /admin/logout stays working.
	reqCSRFLogin := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(`{"username":"admin","password":"AdminPass123!"}`))
	reqCSRFLogin.Header.Set("Content-Type", "application/json")
	reqCSRFLogin.Header.Set("Sec-Fetch-Site", "cross-site")
	reqCSRFLogin.Header.Set("Origin", "https://evil.example")
	recCSRFLogin := httptest.NewRecorder()
	mux.ServeHTTP(recCSRFLogin, reqCSRFLogin)
	if recCSRFLogin.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST /admin/login: got %d, want 403", recCSRFLogin.Code)
	}

	reqCSRFLogout := httptest.NewRequest(http.MethodPost, "/admin/logout", nil)
	reqCSRFLogout.Header.Set("Sec-Fetch-Site", "cross-site")
	recCSRFLogout := httptest.NewRecorder()
	mux.ServeHTTP(recCSRFLogout, reqCSRFLogout)
	if recCSRFLogout.Code != http.StatusForbidden {
		t.Fatalf("cross-site POST /admin/logout: got %d, want 403", recCSRFLogout.Code)
	}

	// Oversized (>16 KiB) form POST /admin/login must be rejected with 400.
	bigForm := "username=admin&password=" + strings.Repeat("a", 20*1024)
	reqBigForm := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(bigForm))
	reqBigForm.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recBigForm := httptest.NewRecorder()
	mux.ServeHTTP(recBigForm, reqBigForm)
	if recBigForm.Code != http.StatusBadRequest {
		t.Fatalf("oversized form POST /admin/login: got %d, want 400", recBigForm.Code)
	}

	// B1-14: buildModelsProbeRequest preserves query parameters (e.g. Azure ?api-version=...) when appending /models.
	var probedPath, probedQuery string
	azureSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probedPath = r.URL.Path
		probedQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"}]}`))
	}))
	defer azureSrv.Close()
	azureBase := azureSrv.URL + "/openai?api-version=2024-06-01"
	if rec := doAdmin(http.MethodPut, "/cloud-api/v1/admin/llm/providers/azure-probe",
		`{"displayName":"Azure","protocol":"openai-completions","baseUrl":"`+azureBase+`","apiKey":"sk-az","models":[{"id":"gpt-4o"}],"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("upsert azure-probe: got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAdmin(http.MethodPost, "/cloud-api/v1/admin/llm/providers/azure-probe/test", ""); rec.Code != http.StatusOK {
		t.Fatalf("test azure-probe: got %d %s", rec.Code, rec.Body.String())
	}
	if probedPath != "/openai/models" || probedQuery != "api-version=2024-06-01" {
		t.Fatalf("azure probe got path=%q query=%q, want /openai/models & api-version=2024-06-01", probedPath, probedQuery)
	}

	// B1-15: Empty-hostname URLs rejected on LLM provider upsert and discover-models.
	if rec := doAdmin(http.MethodPut, "/cloud-api/v1/admin/llm/providers/badhost",
		`{"displayName":"Bad","protocol":"openai-completions","baseUrl":"http://:8080/v1","apiKey":"k","models":[{"id":"m1"}],"enabled":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty hostname upsert: got %d, want 400", rec.Code)
	}
	if rec := doAdmin(http.MethodPost, "/cloud-api/v1/admin/llm/discover-models",
		`{"protocol":"openai-completions","baseUrl":"http://:8080/v1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty hostname discover-models: got %d, want 400", rec.Code)
	}

	// B1-16: Exact /admin/{$} returns 404 for unknown /admin/* paths on GET and POST.
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		rec := doAdmin(method, "/admin/nonexistent/path", "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s /admin/nonexistent/path: got %d, want 404", method, rec.Code)
		}
	}

	// B1-16: All 7 store-backed /admin/llm/* routes return 503 (never panic) when store == nil.
	muxNoStore := http.NewServeMux()
	NewHandler(authenticator, nil, nil, nil).Register(muxNoStore)
	llmRoutes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/cloud-api/v1/admin/llm/providers", ""},
		{http.MethodPut, "/cloud-api/v1/admin/llm/providers/p1", `{}`},
		{http.MethodDelete, "/cloud-api/v1/admin/llm/providers/p1", ""},
		{http.MethodPost, "/cloud-api/v1/admin/llm/providers/p1/test", ""},
		{http.MethodPost, "/cloud-api/v1/admin/llm/export", ""},
		{http.MethodPost, "/cloud-api/v1/admin/llm/import", `{}`},
		{http.MethodPost, "/cloud-api/v1/admin/llm/discover-models", `{}`},
	}
	for _, tc := range llmRoutes {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
		muxNoStore.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil-store %s %s: got %d, want 503", tc.method, tc.path, rec.Code)
		}
	}
}
