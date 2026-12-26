package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/httputil"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

var (
	providerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	allowedProtocols  = map[string]bool{
		"openai-completions":   true,
		"openai-responses":     true,
		"anthropic-messages":   true,
		"google-generative-ai": true,
	}
	allowedInputs = map[string]bool{
		"text":  true,
		"image": true,
	}
	allowedReasoningLevels = map[string]bool{
		"off":     true,
		"minimal": true,
		"low":     true,
		"medium":  true,
		"high":    true,
		"xhigh":   true,
		"max":     true,
	}
)

// ProviderView is the redacted API representation of an admin-managed LLM provider.
// Plaintext upstream API keys are never returned to clients.
type ProviderView struct {
	ProviderID     string               `json:"providerId"`
	DisplayName    string               `json:"displayName"`
	Protocol       string               `json:"protocol"`
	BaseURL        string               `json:"baseUrl"`
	HasAPIKey      bool                 `json:"hasApiKey"`
	APIKeyPreview  string               `json:"apiKeyPreview,omitempty"`
	Models         []store.LLMModelSpec `json:"models"`
	Enabled        bool                 `json:"enabled"`
	IsDefault      bool                 `json:"isDefault"`
	DefaultModelID string               `json:"defaultModelId,omitempty"`
	UpdatedAt      time.Time            `json:"updatedAt"`
}

type upsertProviderRequest struct {
	DisplayName    string               `json:"displayName"`
	Protocol       string               `json:"protocol"`
	BaseURL        string               `json:"baseUrl"`
	APIKey         string               `json:"apiKey,omitempty"`
	Models         []store.LLMModelSpec `json:"models"`
	Enabled        bool                 `json:"enabled"`
	IsDefault      bool                 `json:"isDefault"`
	DefaultModelID string               `json:"defaultModelId,omitempty"`
}

// Handler serves /admin UI, /cloud-api/v1/admin/config*, and /cloud-api/v1/admin/llm/* REST endpoints.
type Handler struct {
	auth       *auth.Authenticator
	store      *store.Store
	llmProxy   *llmproxy.Proxy
	manager    *orchestrator.Manager
	runtimeCfg *config.RuntimeStore
	client     *http.Client
}

// NewHandler creates the admin management handler.
func NewHandler(a *auth.Authenticator, st *store.Store, lp *llmproxy.Proxy, mgr *orchestrator.Manager) *Handler {
	return &Handler{
		auth:     a,
		store:    st,
		llmProxy: lp,
		manager:  mgr,
		client: &http.Client{
			Timeout: 6 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// SetRuntimeConfig attaches the live dynamic runtime configuration store to the admin handler.
func (h *Handler) SetRuntimeConfig(rc *config.RuntimeStore) {
	h.runtimeCfg = rc
}

// Register mounts admin UI, static assets, dedicated admin login/logout, and API routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	// Admin UI, static assets, and login/logout (all method-qualified to avoid ServeMux conflicts with GET /admin/).
	mux.HandleFunc("GET /admin", h.handleAdminPage)
	mux.HandleFunc("GET /admin/", h.handleAdminPage)
	mux.HandleFunc("GET /admin/login", h.handleAdminLoginPage)
	mux.HandleFunc("POST /admin/login", h.handleAdminLoginSubmit)
	mux.HandleFunc("GET /admin/logout", h.handleAdminLogout)
	mux.HandleFunc("POST /admin/logout", h.handleAdminLogout)
	mux.HandleFunc("GET /admin/assets/{path...}", h.handleAdminAsset)

	// Dynamic runtime configuration API.
	mux.HandleFunc("GET /cloud-api/v1/admin/config", h.requireAdmin(h.requireRuntimeCfg(h.handleGetAdminConfig)))
	mux.HandleFunc("PUT /cloud-api/v1/admin/config", h.requireAdminMutate(h.requireRuntimeCfg(h.handleUpdateAdminConfig)))
	mux.HandleFunc("POST /cloud-api/v1/admin/config/reload", h.requireAdminMutate(h.requireRuntimeCfg(h.handleAdminConfigReload)))
	mux.HandleFunc("POST /cloud-api/v1/admin/config/reset", h.requireAdminMutate(h.requireRuntimeCfg(h.handleAdminConfigReset)))

	// Tenant instance management API.
	mux.HandleFunc("GET /cloud-api/v1/admin/instances", h.requireAdmin(h.requireManager(h.handleListInstances)))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances", h.requireAdminMutate(h.requireManager(h.handleCreateTenant)))
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}", h.requireAdmin(h.requireManager(h.withTenantID(h.handleGetInstance))))
	mux.HandleFunc("DELETE /cloud-api/v1/admin/instances/{tenantId}", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleDeleteTenant))))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances/{tenantId}/start", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleStartInstance))))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances/{tenantId}/stop", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleStopInstance))))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances/{tenantId}/restart", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleRestartInstance))))
	updateQuotas := h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleUpdateTenantQuotas)))
	mux.HandleFunc("PATCH /cloud-api/v1/admin/instances/{tenantId}/quotas", updateQuotas)
	mux.HandleFunc("PUT /cloud-api/v1/admin/instances/{tenantId}/quotas", updateQuotas)
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}/disk-usage", h.requireAdmin(h.requireManager(h.withTenantID(h.handleInstanceDiskUsage))))
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}/logs", h.requireAdmin(h.requireManager(h.withTenantID(h.handleInstanceLogs))))

	// User management API.
	mux.HandleFunc("GET /cloud-api/v1/admin/users", h.requireAdmin(h.requireStore(h.handleListUsers)))
	mux.HandleFunc("POST /cloud-api/v1/admin/users", h.requireAdminMutate(h.requireStore(h.handleCreateUser)))
	mux.HandleFunc("PATCH /cloud-api/v1/admin/users/{username}", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleUpdateUser))))
	mux.HandleFunc("DELETE /cloud-api/v1/admin/users/{username}", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleDeleteUser))))
	mux.HandleFunc("POST /cloud-api/v1/admin/users/{username}/reset-password", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleResetUserPassword))))
	mux.HandleFunc("POST /cloud-api/v1/admin/users/{username}/revoke-sessions", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleRevokeUserSessions))))

	// Unified LLM catalog & proxy management API.
	mux.HandleFunc("GET /cloud-api/v1/admin/llm/providers", h.requireAdmin(h.handleListProviders))
	mux.HandleFunc("PUT /cloud-api/v1/admin/llm/providers/{providerId}", h.requireAdminMutate(h.withProviderID(h.handleUpsertProvider)))
	mux.HandleFunc("DELETE /cloud-api/v1/admin/llm/providers/{providerId}", h.requireAdminMutate(h.withProviderID(h.handleDeleteProvider)))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/providers/{providerId}/test", h.requireAdminMutate(h.handleTestProvider))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/export", h.requireAdminMutate(h.handleExportLLMProviders))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/import", h.requireAdminMutate(h.handleImportLLMProviders))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/discover-models", h.requireAdminMutate(h.handleDiscoverModels))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/refresh-instances", h.requireAdminMutate(h.requireManager(h.handleRefreshInstances)))
}

func (h *Handler) handleAdminLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.auth.AuthenticateAdmin(r); err == nil {
		http.Redirect(w, r, "/admin", http.StatusFound)
		return
	}
	serveAdminLoginPage(w, http.StatusOK, "")
}

func (h *Handler) handleAdminLoginSubmit(w http.ResponseWriter, r *http.Request) {
	isJSON := strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json")
	var username, password string
	if isJSON {
		var body struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := httputil.DecodeJSON(w, r, 16<<10, &body); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		username, password = body.Username, body.Password
	} else {
		if err := r.ParseForm(); err != nil {
			serveAdminLoginPage(w, http.StatusBadRequest, "表单解析失败")
			return
		}
		username = r.FormValue("username")
		password = r.FormValue("password")
	}
	if !h.auth.VerifyAdminCredentials(username, password) {
		if isJSON {
			http.Error(w, "invalid admin username or password", http.StatusUnauthorized)
			return
		}
		serveAdminLoginPage(w, http.StatusUnauthorized, "管理员账号或密码错误")
		return
	}
	tok, exp, err := h.auth.IssueAdminToken(strings.TrimSpace(username))
	if err != nil {
		http.Error(w, "failed to issue admin session", http.StatusInternalServerError)
		return
	}
	h.auth.SetAdminCookie(w, tok, exp)
	if isJSON {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"authenticated": true, "username": strings.TrimSpace(username)})
		return
	}
	http.Redirect(w, r, "/admin", http.StatusFound)
}

func (h *Handler) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	h.auth.ClearAdminCookie(w)
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

func (h *Handler) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	principal, _, err := h.auth.AuthenticateAdmin(r)
	if err != nil {
		http.Redirect(w, r, "/admin/login", http.StatusFound)
		return
	}
	serveAdminPage(w, principal.Subject)
}

func (h *Handler) handleListProviders(w http.ResponseWriter, r *http.Request) {
	list, err := h.store.ListLLMProviders(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	views := make([]ProviderView, 0, len(list))
	for _, rec := range list {
		views = append(views, toProviderView(rec))
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"providers": views})
}

func (h *Handler) handleUpsertProvider(w http.ResponseWriter, r *http.Request, providerID string) {
	var req upsertProviderRequest
	if err := httputil.DecodeJSON(w, r, 1<<20, &req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	rec, err := validateAndNormalizeProvider(providerID, req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if rec.APIKey == "" {
		if existing, gErr := h.store.GetLLMProvider(r.Context(), providerID); gErr == nil && existing.APIKey != "" {
			if !httputil.SameOriginURL(rec.BaseURL, existing.BaseURL) {
				http.Error(w, "changing baseUrl origin requires providing apiKey again", http.StatusBadRequest)
				return
			}
		}
	}

	saved, err := h.store.UpsertLLMProvider(r.Context(), rec)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if h.llmProxy != nil {
		_ = h.llmProxy.ReloadProviders(r.Context())
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"provider": toProviderView(saved)})
}

func (h *Handler) handleDeleteProvider(w http.ResponseWriter, r *http.Request, providerID string) {
	if err := h.store.DeleteLLMProvider(r.Context(), providerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "provider not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if h.llmProxy != nil {
		_ = h.llmProxy.ReloadProviders(r.Context())
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "providerId": providerID})
}

func (h *Handler) handleTestProvider(w http.ResponseWriter, r *http.Request) {
	providerID := r.PathValue("providerId")
	prov, err := h.store.GetLLMProvider(r.Context(), providerID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "provider not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, probeURL, err := buildModelsProbeRequest(ctx, prov.Protocol, prov.BaseURL, prov.APIKey)
	if err != nil {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	resp, err := h.client.Do(req)
	if err != nil {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "connection failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 500 && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":      ok,
		"status":  resp.StatusCode,
		"message": fmt.Sprintf("GET %s -> HTTP %d", probeURL, resp.StatusCode),
	})
}

func (h *Handler) handleDiscoverModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProviderID string `json:"providerId,omitempty"`
		Protocol   string `json:"protocol"`
		BaseURL    string `json:"baseUrl"`
		APIKey     string `json:"apiKey,omitempty"`
	}
	if err := httputil.DecodeJSON(w, r, 256<<10, &req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	parsedURL, err := url.Parse(baseURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		http.Error(w, "baseUrl must be a valid http:// or https:// URL", http.StatusBadRequest)
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" && strings.TrimSpace(req.ProviderID) != "" {
		if existing, gErr := h.store.GetLLMProvider(r.Context(), strings.TrimSpace(req.ProviderID)); gErr == nil && existing.APIKey != "" {
			if !httputil.SameOriginURL(baseURL, existing.BaseURL) {
				http.Error(w, "cannot reuse stored apiKey for a different baseUrl origin", http.StatusBadRequest)
				return
			}
			apiKey = existing.APIKey
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	httpReq, probeURL, err := buildModelsProbeRequest(ctx, req.Protocol, baseURL, apiKey)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	resp, err := h.client.Do(httpReq)
	if err != nil {
		http.Error(w, "upstream models fetch failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		http.Error(w, fmt.Sprintf("upstream %s returned HTTP %d", probeURL, resp.StatusCode), http.StatusBadGateway)
		return
	}

	var payload struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			Name        string `json:"name"`
		} `json:"data"`
		Models []struct {
			Name             string `json:"name"`
			DisplayName      string `json:"displayName"`
			InputTokenLimit  int    `json:"inputTokenLimit"`
			OutputTokenLimit int    `json:"outputTokenLimit"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		http.Error(w, "failed to parse upstream models JSON: "+err.Error(), http.StatusBadGateway)
		return
	}

	seen := make(map[string]bool)
	models := make([]store.LLMModelSpec, 0, len(payload.Data)+len(payload.Models))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(item.DisplayName)
		if name == "" {
			name = strings.TrimSpace(item.Name)
		}
		models = append(models, store.LLMModelSpec{ID: id, Name: name, Input: []string{"text"}})
	}
	for _, item := range payload.Models {
		id := strings.TrimPrefix(strings.TrimSpace(item.Name), "models/")
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, store.LLMModelSpec{
			ID:            id,
			Name:          strings.TrimSpace(item.DisplayName),
			ContextWindow: item.InputTokenLimit,
			MaxTokens:     item.OutputTokenLimit,
			Input:         []string{"text"},
		})
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (h *Handler) handleRefreshInstances(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1"
	summary := h.manager.RefreshRunningInstances(r.Context(), force)
	httputil.WriteJSON(w, http.StatusOK, summary)
}

func toProviderView(rec store.LLMProviderRecord) ProviderView {
	return ProviderView{
		ProviderID:     rec.ProviderID,
		DisplayName:    rec.DisplayName,
		Protocol:       rec.Protocol,
		BaseURL:        rec.BaseURL,
		HasAPIKey:      rec.APIKey != "",
		APIKeyPreview:  maskAPIKey(rec.APIKey),
		Models:         rec.Models,
		Enabled:        rec.Enabled,
		IsDefault:      rec.IsDefault,
		DefaultModelID: rec.DefaultModelID,
		UpdatedAt:      rec.UpdatedAt,
	}
}

func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:3] + "****" + key[len(key)-4:]
}

func buildModelsProbeRequest(ctx context.Context, protocol, baseURL, apiKey string) (*http.Request, string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	probeURL := trimmed + "/models"
	if protocol == "anthropic-messages" && !strings.HasSuffix(trimmed, "/v1") {
		probeURL = trimmed + "/v1/models"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return nil, "", err
	}
	if protocol == "anthropic-messages" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if apiKey != "" {
		switch protocol {
		case "anthropic-messages":
			req.Header.Set("x-api-key", apiKey)
			req.Header.Set("Authorization", "Bearer "+apiKey)
		case "google-generative-ai":
			req.Header.Set("x-goog-api-key", apiKey)
		default:
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	return req, probeURL, nil
}
