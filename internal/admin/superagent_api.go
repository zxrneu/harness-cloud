package admin

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type adminSuperAgentSettingsView struct {
	TenantID                   string     `json:"tenantId"`
	KeepAlive                  bool       `json:"keepAlive"`
	WebhookEnabled             bool       `json:"webhookEnabled"`
	HasGitHubWebhookSecret     bool       `json:"hasGitHubWebhookSecret"`
	HasGitLabWebhookSecret     bool       `json:"hasGitLabWebhookSecret"`
	HasFeishuVerificationToken bool       `json:"hasFeishuVerificationToken"`
	HasFeishuEncryptKey        bool       `json:"hasFeishuEncryptKey"`
	GitHubWebhookURL           string     `json:"githubWebhookUrl"`
	GitLabWebhookURL           string     `json:"gitlabWebhookUrl"`
	FeishuWebhookURL           string     `json:"feishuWebhookUrl"`
	PanelURL                   string     `json:"panelUrl"`
	LastWebhookAt              *time.Time `json:"lastWebhookAt,omitempty"`
	LastWebhookSource          string     `json:"lastWebhookSource,omitempty"`
	LastWebhookEvent           string     `json:"lastWebhookEvent,omitempty"`
	MaxKeepAlive               int        `json:"maxKeepAlive"`
	GeneratedGitHubSecret      string     `json:"generatedGitHubWebhookSecret,omitempty"`
	GeneratedGitLabSecret      string     `json:"generatedGitLabWebhookSecret,omitempty"`
	GeneratedFeishuToken       string     `json:"generatedFeishuVerificationToken,omitempty"`
	GeneratedFeishuEncryptKey  string     `json:"generatedFeishuEncryptKey,omitempty"`
}

type adminSuperAgentCollaboratorView struct {
	Username    string                           `json:"username"`
	DisplayName string                           `json:"displayName,omitempty"`
	Role        store.SuperAgentCollaboratorRole `json:"role"`
	AddedBy     string                           `json:"addedBy,omitempty"`
	CreatedAt   time.Time                        `json:"createdAt"`
	UpdatedAt   time.Time                        `json:"updatedAt"`
}

func applyAdminSecretAction(current, action, supplied string) (next string, generated string, err error) {
	act := strings.ToLower(strings.TrimSpace(action))
	if act == "" && strings.TrimSpace(supplied) != "" {
		act = "set"
	}
	switch act {
	case "", "keep":
		return current, "", nil
	case "clear":
		return "", "", nil
	case "set":
		val := strings.TrimSpace(supplied)
		if len(val) < 8 {
			return "", "", errors.New("webhook secret/token must be at least 8 characters")
		}
		return val, "", nil
	case "generate":
		buf := make([]byte, 24)
		if _, gErr := rand.Read(buf); gErr != nil {
			return "", "", gErr
		}
		gen := hex.EncodeToString(buf)
		return gen, gen, nil
	default:
		return "", "", errors.New("unsupported secret action (expected keep, set, generate, or clear)")
	}
}

func (h *Handler) buildAdminSuperAgentSettingsView(rec store.SuperAgentSettingsRecord) adminSuperAgentSettingsView {
	cfg := h.manager.ConfigSnapshot()
	base := strings.TrimRight(cfg.PublicBaseURL, "/")
	return adminSuperAgentSettingsView{
		TenantID:                   rec.TenantID,
		KeepAlive:                  rec.KeepAlive,
		WebhookEnabled:             rec.WebhookEnabled,
		HasGitHubWebhookSecret:     strings.TrimSpace(rec.GitHubWebhookSecret) != "",
		HasGitLabWebhookSecret:     strings.TrimSpace(rec.GitLabWebhookSecret) != "",
		HasFeishuVerificationToken: strings.TrimSpace(rec.FeishuVerificationToken) != "",
		HasFeishuEncryptKey:        strings.TrimSpace(rec.FeishuEncryptKey) != "",
		GitHubWebhookURL:           base + "/webhooks/superagent/" + rec.TenantID + "/github",
		GitLabWebhookURL:           base + "/webhooks/superagent/" + rec.TenantID + "/gitlab",
		FeishuWebhookURL:           base + "/webhooks/superagent/" + rec.TenantID + "/feishu",
		PanelURL:                   "/s/" + rec.TenantID + "/",
		LastWebhookAt:              rec.LastWebhookAt,
		LastWebhookSource:          rec.LastWebhookSource,
		LastWebhookEvent:           rec.LastWebhookEvent,
		MaxKeepAlive:               cfg.SuperAgentMaxKeepAlive,
	}
}

func (h *Handler) handleAdminGetSuperAgentSettings(w http.ResponseWriter, r *http.Request, tenantID string) {
	if _, err := h.store.GetTenant(r.Context(), tenantID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	rec, err := h.manager.GetSuperAgentSettings(r.Context(), tenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"settings": h.buildAdminSuperAgentSettingsView(rec),
	})
}

func (h *Handler) handleAdminUpdateSuperAgentSettings(w http.ResponseWriter, r *http.Request, tenantID string) {
	if _, err := h.store.GetTenant(r.Context(), tenantID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	var req struct {
		KeepAlive                     *bool  `json:"keepAlive,omitempty"`
		WebhookEnabled                *bool  `json:"webhookEnabled,omitempty"`
		GitHubWebhookSecretAction     string `json:"githubWebhookSecretAction,omitempty"`
		GitHubWebhookSecret           string `json:"githubWebhookSecret,omitempty"`
		GitLabWebhookSecretAction     string `json:"gitlabWebhookSecretAction,omitempty"`
		GitLabWebhookSecret           string `json:"gitlabWebhookSecret,omitempty"`
		FeishuVerificationTokenAction string `json:"feishuVerificationTokenAction,omitempty"`
		FeishuVerificationToken       string `json:"feishuVerificationToken,omitempty"`
		FeishuEncryptKeyAction        string `json:"feishuEncryptKeyAction,omitempty"`
		FeishuEncryptKey              string `json:"feishuEncryptKey,omitempty"`
		StartIfKeepAlive              bool   `json:"startIfKeepAlive,omitempty"`
	}
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload")
		return
	}
	cur, err := h.manager.GetSuperAgentSettings(r.Context(), tenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	next := cur
	next.TenantID = tenantID
	if req.KeepAlive != nil {
		next.KeepAlive = *req.KeepAlive
	}
	if req.WebhookEnabled != nil {
		next.WebhookEnabled = *req.WebhookEnabled
	}
	ghNext, ghGen, err := applyAdminSecretAction(cur.GitHubWebhookSecret, req.GitHubWebhookSecretAction, req.GitHubWebhookSecret)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "githubWebhookSecret: "+err.Error())
		return
	}
	glNext, glGen, err := applyAdminSecretAction(cur.GitLabWebhookSecret, req.GitLabWebhookSecretAction, req.GitLabWebhookSecret)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "gitlabWebhookSecret: "+err.Error())
		return
	}
	fsTokNext, fsTokGen, err := applyAdminSecretAction(cur.FeishuVerificationToken, req.FeishuVerificationTokenAction, req.FeishuVerificationToken)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "feishuVerificationToken: "+err.Error())
		return
	}
	fsEncNext, fsEncGen, err := applyAdminSecretAction(cur.FeishuEncryptKey, req.FeishuEncryptKeyAction, req.FeishuEncryptKey)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "feishuEncryptKey: "+err.Error())
		return
	}
	next.GitHubWebhookSecret = ghNext
	next.GitLabWebhookSecret = glNext
	next.FeishuVerificationToken = fsTokNext
	next.FeishuEncryptKey = fsEncNext

	if next.KeepAlive {
		if _, ensureErr := h.manager.EnsureTenantRecordForAgent(r.Context(), tenantID, store.AgentSuperAgent); ensureErr != nil {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, ensureErr.Error())
			return
		}
	}

	saved, err := h.manager.UpdateSuperAgentSettings(r.Context(), next, req.StartIfKeepAlive)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		if errors.Is(err, orchestrator.ErrSuperAgentKeepAliveLimitReached) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	view := h.buildAdminSuperAgentSettingsView(saved)
	view.GeneratedGitHubSecret = ghGen
	view.GeneratedGitLabSecret = glGen
	view.GeneratedFeishuToken = fsTokGen
	view.GeneratedFeishuEncryptKey = fsEncGen
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"settings": view,
	})
}

func (h *Handler) handleAdminListSuperAgentCollaborators(w http.ResponseWriter, r *http.Request, tenantID string) {
	if _, err := h.store.GetTenant(r.Context(), tenantID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	items, err := h.manager.ListSuperAgentCollaborators(r.Context(), tenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	out := make([]adminSuperAgentCollaboratorView, 0, len(items))
	for _, it := range items {
		out = append(out, adminSuperAgentCollaboratorView{
			Username:    it.Username,
			DisplayName: it.DisplayName,
			Role:        it.Role,
			AddedBy:     it.AddedBy,
			CreatedAt:   it.CreatedAt,
			UpdatedAt:   it.UpdatedAt,
		})
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"collaborators": out,
	})
}

func (h *Handler) handleAdminUpsertSuperAgentCollaborator(w http.ResponseWriter, r *http.Request, tenantID string) {
	var req struct {
		Username string `json:"username"`
		Role     string `json:"role,omitempty"`
	}
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload")
		return
	}
	role, err := store.NormalizeSuperAgentCollaboratorRole(req.Role)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	saved, err := h.manager.UpsertSuperAgentCollaborator(r.Context(), tenantID, strings.ToLower(strings.TrimSpace(req.Username)), role, "admin")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"collaborator": adminSuperAgentCollaboratorView{
			Username:    saved.Username,
			DisplayName: saved.DisplayName,
			Role:        saved.Role,
			AddedBy:     saved.AddedBy,
			CreatedAt:   saved.CreatedAt,
			UpdatedAt:   saved.UpdatedAt,
		},
	})
}

func (h *Handler) handleAdminRemoveSuperAgentCollaborator(w http.ResponseWriter, r *http.Request, tenantID string) {
	if _, err := h.store.GetTenant(r.Context(), tenantID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	username := strings.ToLower(strings.TrimSpace(r.PathValue("username")))
	removed, err := h.manager.RemoveSuperAgentCollaborator(r.Context(), tenantID, username)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"removed":  removed,
		"username": username,
	})
}
