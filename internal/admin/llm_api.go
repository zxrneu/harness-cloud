package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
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

func (h *Handler) handleListProviders(w http.ResponseWriter, r *http.Request) {
	list, err := h.store.ListLLMProviders(r.Context())
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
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
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	rec, err := validateAndNormalizeProvider(providerID, req)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if rec.APIKey == "" {
		if existing, gErr := h.store.GetLLMProvider(r.Context(), providerID); gErr == nil && existing.APIKey != "" {
			if !httputil.SameOriginURL(rec.BaseURL, existing.BaseURL) {
				httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "changing baseUrl origin requires providing apiKey again")
				return
			}
		}
	}

	saved, err := h.store.UpsertLLMProvider(r.Context(), rec)
	if err != nil {
		if errors.Is(err, store.ErrOriginChangeRequiresAPIKey) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "changing baseUrl origin requires providing apiKey again")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	if h.llmProxy != nil {
		h.llmProxy.UpsertProviderCache(saved)
		if err := h.llmProxy.ReloadProviders(r.Context()); err != nil {
			slog.Warn("admin failed to reload llmproxy providers after upsert", "provider", providerID, "error", err)
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"provider": toProviderView(saved)})
}

func (h *Handler) handleDeleteProvider(w http.ResponseWriter, r *http.Request, providerID string) {
	if err := h.store.DeleteLLMProvider(r.Context(), providerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "provider not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	if h.llmProxy != nil {
		h.llmProxy.EvictProvider(providerID)
		if err := h.llmProxy.ReloadProviders(r.Context()); err != nil {
			slog.Warn("admin failed to reload llmproxy providers after delete", "provider", providerID, "error", err)
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "providerId": providerID})
}

func (h *Handler) handleTestProvider(w http.ResponseWriter, r *http.Request, providerID string) {
	prov, err := h.store.GetLLMProvider(r.Context(), providerID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "provider not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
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
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json: "+err.Error())
		return
	}
	protocol := strings.TrimSpace(req.Protocol)
	if protocol == "" {
		protocol = "openai-completions"
	}
	if !allowedProtocols[protocol] {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, fmt.Sprintf("unsupported protocol %q", protocol))
		return
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	parsedURL, err := url.Parse(baseURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Hostname() == "" {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "baseUrl must be a valid http:// or https:// URL")
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" && strings.TrimSpace(req.ProviderID) != "" {
		if existing, gErr := h.store.GetLLMProvider(r.Context(), strings.TrimSpace(req.ProviderID)); gErr == nil && existing.APIKey != "" {
			if !httputil.SameOriginURL(baseURL, existing.BaseURL) {
				httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "cannot reuse stored apiKey for a different baseUrl origin")
				return
			}
			apiKey = existing.APIKey
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	httpReq, probeURL, err := buildModelsProbeRequest(ctx, protocol, baseURL, apiKey)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	resp, err := h.client.Do(httpReq)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadGateway, httputil.ErrCodeServiceUnavailable, "upstream models fetch failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httputil.WriteAPIError(w, http.StatusBadGateway, httputil.ErrCodeServiceUnavailable, fmt.Sprintf("upstream %s returned HTTP %d", probeURL, resp.StatusCode))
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
		httputil.WriteAPIError(w, http.StatusBadGateway, httputil.ErrCodeServiceUnavailable, "failed to parse upstream models JSON: "+err.Error())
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
	force, err := parseForceFlag(w, r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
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

func buildModelsProbeRequest(ctx context.Context, protocol, baseURL, apiKey string) (*http.Request, string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, "", errors.New("baseUrl must be a valid http:// or https:// URL")
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if protocol == "anthropic-messages" && !strings.HasSuffix(cleanPath, "/v1") {
		u.Path = cleanPath + "/v1/models"
	} else {
		u.Path = cleanPath + "/models"
	}
	u.RawPath = ""
	probeURL := u.String()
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
