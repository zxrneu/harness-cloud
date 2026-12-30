package portal

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type discoveredPortView struct {
	orchestrator.DiscoveredPort
	PreviewURL      string `json:"previewUrl,omitempty"`
	OpenURL         string `json:"openUrl,omitempty"`
	PathFallbackURL string `json:"pathFallbackUrl,omitempty"`
}

type mePortsResponse struct {
	TenantID            string                     `json:"tenantId"`
	AgentType           store.AgentType            `json:"agentType"`
	Running             bool                       `json:"running"`
	Mode                orchestrator.PreviewMode   `json:"mode"`
	PreviewBaseDomain   string                     `json:"previewBaseDomain,omitempty"`
	PathFallbackEnabled bool                       `json:"pathFallbackEnabled"`
	SharingEnabled      bool                       `json:"sharingEnabled"`
	Ports               []discoveredPortView       `json:"ports"`
	Shares              []store.PreviewShareRecord `json:"shares"`
	ProbeError          string                     `json:"probeError,omitempty"`
}

type resolvePortRequest struct {
	Agent string `json:"agent,omitempty"`
	Port  int    `json:"port"`
}

type resolvePortResponse struct {
	TenantID  string          `json:"tenantId"`
	AgentType store.AgentType `json:"agentType"`
	Port      int             `json:"port"`
	orchestrator.PreviewURLResolution
}

type createPreviewShareRequest struct {
	Agent string `json:"agent,omitempty"`
	Port  int    `json:"port"`
	TTL   string `json:"ttl"`
	Label string `json:"label,omitempty"`
}

type createPreviewShareResponse struct {
	Share    store.PreviewShareRecord `json:"share"`
	ShareURL string                   `json:"shareUrl"`
	Mode     orchestrator.PreviewMode `json:"mode"`
}

func (h *Handler) handleListPorts(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}

	slug, err := h.manager.GetTenantPreviewSlug(r.Context(), principal.TenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	cfg := h.manager.ConfigSnapshot()
	baseDomain, mode := h.manager.EffectivePreviewBaseDomain()

	running, ports, probeErr := h.manager.ListListeningPorts(r.Context(), principal.TenantID, agent)
	portViews := make([]discoveredPortView, 0, len(ports))
	for _, p := range ports {
		resolved := h.manager.ResolvePreviewURL(principal.TenantID, slug, agent, p.Port)
		portViews = append(portViews, discoveredPortView{
			DiscoveredPort:  p,
			PreviewURL:      resolved.PreviewURL,
			OpenURL:         resolved.OpenURL,
			PathFallbackURL: resolved.PathFallbackURL,
		})
	}

	shares, sErr := h.manager.ListActivePreviewShares(r.Context(), principal.TenantID, agent)
	if sErr != nil {
		shares = []store.PreviewShareRecord{}
	}

	resp := mePortsResponse{
		TenantID:            principal.TenantID,
		AgentType:           agent,
		Running:             running,
		Mode:                mode,
		PreviewBaseDomain:   baseDomain,
		PathFallbackEnabled: cfg.PreviewPathFallbackEnabled,
		SharingEnabled:      cfg.PreviewSharingEnabled,
		Ports:               portViews,
		Shares:              shares,
	}
	if probeErr != nil {
		resp.ProbeError = probeErr.Error()
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleResolvePort(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var req resolvePortRequest
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	agent := store.AgentDSH
	if strings.TrimSpace(req.Agent) != "" {
		a, err := store.NormalizeAgentType(req.Agent)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		agent = a
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	if err := orchestrator.ValidatePreviewPort(req.Port); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	slug, err := h.manager.GetTenantPreviewSlug(r.Context(), principal.TenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	resolved := h.manager.ResolvePreviewURL(principal.TenantID, slug, agent, req.Port)
	httputil.WriteJSON(w, http.StatusOK, resolvePortResponse{
		TenantID:             principal.TenantID,
		AgentType:            agent,
		Port:                 req.Port,
		PreviewURLResolution: resolved,
	})
}

func (h *Handler) handleListPreviewShares(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var agent store.AgentType
	if raw := strings.TrimSpace(r.URL.Query().Get("agent")); raw != "" {
		a, err := store.NormalizeAgentType(raw)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		agent = a
	}
	shares, err := h.manager.ListActivePreviewShares(r.Context(), principal.TenantID, agent)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"sharingEnabled": h.manager.ConfigSnapshot().PreviewSharingEnabled,
		"shares":         shares,
	})
}

func (h *Handler) handleCreatePreviewShare(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var req createPreviewShareRequest
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	agent := store.AgentDSH
	if strings.TrimSpace(req.Agent) != "" {
		a, err := store.NormalizeAgentType(req.Agent)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		agent = a
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	if err := orchestrator.ValidatePreviewPort(req.Port); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	ttl, err := orchestrator.ParsePreviewShareTTL(req.TTL)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if len(req.Label) > 64 {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "label must be at most 64 characters")
		return
	}

	slug, err := h.manager.GetTenantPreviewSlug(r.Context(), principal.TenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	// Ensure preview routing is actually configured before storing a share token.
	if _, _, checkErr := h.manager.BuildPreviewShareURL(principal.TenantID, slug, agent, req.Port, "check"); checkErr != nil {
		httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeInvalidRequest, checkErr.Error())
		return
	}

	shareRec, rawToken, err := h.manager.CreatePreviewShare(r.Context(), principal.TenantID, agent, req.Port, ttl, req.Label)
	if err != nil {
		if errors.Is(err, orchestrator.ErrSuperAgentDisabled) {
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrPreviewSharingDisabled) {
			httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrInvalidPreviewPort) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	shareURL, mode, err := h.manager.BuildPreviewShareURL(principal.TenantID, slug, agent, req.Port, rawToken)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, createPreviewShareResponse{
		Share:    shareRec,
		ShareURL: shareURL,
		Mode:     mode,
	})
}

func (h *Handler) handleRevokePreviewShare(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	shareID := strings.TrimSpace(r.PathValue("shareId"))
	if shareID == "" {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "shareId is required")
		return
	}
	if err := h.manager.RevokePreviewShare(r.Context(), principal.TenantID, shareID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "preview share not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"revoked": true, "shareId": shareID})
}
