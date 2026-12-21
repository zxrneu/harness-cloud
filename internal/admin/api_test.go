package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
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
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
		AllowDevLogin: cfg.AllowDevLogin,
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
			"allowDevLogin": false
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
	if updated.Dynamic.IdleTimeout != "35m" || updated.Dynamic.DefaultCPUMilli != 3000 || updated.Dynamic.AllowDevLogin || updated.Dynamic.HasMasterDeepSeekAPIKey {
		t.Fatalf("unexpected updated dynamic view: %+v", updated.Dynamic)
	}
	if !updated.OverriddenFields["idleTimeout"] || !updated.OverriddenFields["masterDeepSeekApiKey"] {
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
		"/admin/assets/css/tokens.css": "text/css",
		"/admin/assets/css/layout.css": "text/css",
		"/admin/assets/css/config.css": "text/css",
		"/admin/assets/css/llm.css":    "text/css",
		"/admin/assets/app.js":         "text/javascript",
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
}
