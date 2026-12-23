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
	mux.HandleFunc("/admin/login", h.handleAdminLogin)
	mux.HandleFunc("/admin/logout", h.handleAdminLogout)
	mux.HandleFunc("/admin/assets/", h.handleAdminAsset)
	mux.HandleFunc("/admin", h.handleAdminPage)
	mux.HandleFunc("/admin/", h.handleAdminPage)
	mux.HandleFunc("/cloud-api/v1/admin/config", h.handleAdminConfig)
	mux.HandleFunc("/cloud-api/v1/admin/config/reload", h.handleAdminConfigReload)
	mux.HandleFunc("/cloud-api/v1/admin/config/reset", h.handleAdminConfigReset)
	mux.HandleFunc("/cloud-api/v1/admin/instances", h.handleInstancesRoot)
	mux.HandleFunc("/cloud-api/v1/admin/instances/", h.handleInstanceItem)
	mux.HandleFunc("/cloud-api/v1/admin/users", h.handleUsersRoot)
	mux.HandleFunc("/cloud-api/v1/admin/users/", h.handleUserItem)
	mux.HandleFunc("/cloud-api/v1/admin/llm/providers", h.handleProvidersRoot)
	mux.HandleFunc("/cloud-api/v1/admin/llm/providers/", h.handleProviderItem)
	mux.HandleFunc("/cloud-api/v1/admin/llm/discover-models", h.handleDiscoverModels)
	mux.HandleFunc("/cloud-api/v1/admin/llm/refresh-instances", h.handleRefreshInstances)
}

func (h *Handler) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if _, _, err := h.auth.AuthenticateAdmin(r); err == nil {
			http.Redirect(w, r, "/admin", http.StatusFound)
			return
		}
		serveAdminLoginPage(w, http.StatusOK, "")
	case http.MethodPost:
		var username, password string
		if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			var body struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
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
			if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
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
		if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "username": strings.TrimSpace(username)})
			return
		}
		http.Redirect(w, r, "/admin", http.StatusFound)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	h.auth.ClearAdminCookie(w)
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

func (h *Handler) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, _, err := h.auth.AuthenticateAdmin(r)
	if err != nil {
		http.Redirect(w, r, "/admin/login", http.StatusFound)
		return
	}
	serveAdminPage(w, principal.Subject)
}

func (h *Handler) handleProvidersRoot(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	list, err := h.store.ListLLMProviders(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	views := make([]ProviderView, 0, len(list))
	for _, rec := range list {
		views = append(views, toProviderView(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": views})
}

func (h *Handler) handleProviderItem(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/cloud-api/v1/admin/llm/providers/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(rest, "/test") {
		providerID := strings.TrimSuffix(rest, "/test")
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleTestProvider(w, r, providerID)
		return
	}
	if strings.Contains(rest, "/") || !providerIDPattern.MatchString(rest) {
		http.Error(w, "invalid provider id", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleUpsertProvider(w, r, rest)
	case http.MethodDelete:
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleDeleteProvider(w, r, rest)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleUpsertProvider(w http.ResponseWriter, r *http.Request, providerID string) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req upsertProviderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !allowedProtocols[req.Protocol] {
		http.Error(w, "unsupported protocol: must be openai-completions, openai-responses, anthropic-messages, or google-generative-ai", http.StatusBadRequest)
		return
	}
	parsedURL, err := url.Parse(strings.TrimSpace(req.BaseURL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		http.Error(w, "baseUrl must be a valid http:// or https:// URL", http.StatusBadRequest)
		return
	}
	cleanModels := make([]store.LLMModelSpec, 0, len(req.Models))
	seen := make(map[string]struct{}, len(req.Models))
	for _, m := range req.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			http.Error(w, fmt.Sprintf("duplicate model id %q", id), http.StatusBadRequest)
			return
		}
		seen[id] = struct{}{}
		cleanInputs := make([]string, 0, len(m.Input))
		seenIn := make(map[string]bool, 2)
		for _, in := range m.Input {
			norm := strings.ToLower(strings.TrimSpace(in))
			if allowedInputs[norm] && !seenIn[norm] {
				seenIn[norm] = true
				cleanInputs = append(cleanInputs, norm)
			}
		}
		if len(cleanInputs) == 0 {
			cleanInputs = []string{"text"}
		}

		var cleanReasoning map[string]string
		if len(m.ReasoningEfforts) > 0 {
			cleanReasoning = make(map[string]string, len(m.ReasoningEfforts))
			hasNonOff := false
			for rawLvl, rawVal := range m.ReasoningEfforts {
				lvl := strings.ToLower(strings.TrimSpace(rawLvl))
				if !allowedReasoningLevels[lvl] {
					http.Error(w, fmt.Sprintf("unsupported reasoning level %q on model %q", rawLvl, id), http.StatusBadRequest)
					return
				}
				val := strings.TrimSpace(rawVal)
				if lvl != "off" {
					if val == "" {
						val = lvl
					}
					hasNonOff = true
				}
				cleanReasoning[lvl] = val
			}
			if !hasNonOff {
				http.Error(w, fmt.Sprintf("model %q reasoningEfforts must include at least one level besides off", id), http.StatusBadRequest)
				return
			}
		}

		cleanModels = append(cleanModels, store.LLMModelSpec{
			ID:               id,
			Name:             strings.TrimSpace(m.Name),
			ContextWindow:    m.ContextWindow,
			MaxTokens:        m.MaxTokens,
			Input:            cleanInputs,
			ReasoningEfforts: cleanReasoning,
		})
	}
	if len(cleanModels) == 0 {
		http.Error(w, "at least one model id is required", http.StatusBadRequest)
		return
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = providerID
	}
	defaultModelID := strings.TrimSpace(req.DefaultModelID)
	if defaultModelID != "" {
		if _, ok := seen[defaultModelID]; !ok {
			http.Error(w, fmt.Sprintf("defaultModelId %q is not in models list", defaultModelID), http.StatusBadRequest)
			return
		}
	}

	cleanBaseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	cleanAPIKey := strings.TrimSpace(req.APIKey)
	if cleanAPIKey == "" {
		if existing, gErr := h.store.GetLLMProvider(r.Context(), providerID); gErr == nil && existing.APIKey != "" {
			if !sameURLOrigin(cleanBaseURL, existing.BaseURL) {
				http.Error(w, "changing baseUrl origin requires providing apiKey again", http.StatusBadRequest)
				return
			}
		}
	}

	saved, err := h.store.UpsertLLMProvider(r.Context(), store.LLMProviderRecord{
		ProviderID:     providerID,
		DisplayName:    displayName,
		Protocol:       req.Protocol,
		BaseURL:        cleanBaseURL,
		APIKey:         cleanAPIKey,
		Models:         cleanModels,
		Enabled:        req.Enabled,
		IsDefault:      req.IsDefault,
		DefaultModelID: defaultModelID,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if h.llmProxy != nil {
		_ = h.llmProxy.ReloadProviders(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": toProviderView(saved)})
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
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "providerId": providerID})
}

func (h *Handler) handleTestProvider(w http.ResponseWriter, r *http.Request, providerID string) {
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
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	resp, err := h.client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "connection failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 500 && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      ok,
		"status":  resp.StatusCode,
		"message": fmt.Sprintf("GET %s -> HTTP %d", probeURL, resp.StatusCode),
	})
}

func (h *Handler) handleDiscoverModels(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	var req struct {
		ProviderID string `json:"providerId,omitempty"`
		Protocol   string `json:"protocol"`
		BaseURL    string `json:"baseUrl"`
		APIKey     string `json:"apiKey,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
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
			if !sameURLOrigin(baseURL, existing.BaseURL) {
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
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (h *Handler) handleRefreshInstances(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	force := r.URL.Query().Get("force") == "1"
	summary := h.manager.RefreshRunningInstances(r.Context(), force)
	writeJSON(w, http.StatusOK, summary)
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

func sameURLOrigin(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
