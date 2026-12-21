package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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
