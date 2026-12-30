package admin

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type instancesListResponse struct {
	Instances             []orchestrator.AdminInstanceView `json:"instances"`
	Total                 int                              `json:"total"`
	Running               int                              `json:"running"`
	Stopped               int                              `json:"stopped"`
	Transitioning         int                              `json:"transitioning"`
	ActiveTasksCount      int                              `json:"activeTasksCount"`
	TotalTokensUsed       int64                            `json:"totalTokensUsed"`
	Driver                string                           `json:"driver"`
	NodeID                string                           `json:"nodeId"`
	PublicBaseURL         string                           `json:"publicBaseUrl"`
	DefaultLLMTokenQuota  int64                            `json:"defaultLlmTokenQuota"`
	DefaultDiskQuotaBytes int64                            `json:"defaultDiskQuotaBytes"`
	PiAvailable           bool                             `json:"piAvailable"`
	SuperAgentAvailable   bool                             `json:"superAgentAvailable"`
	KeepAliveSuperAgents  int                              `json:"keepAliveSuperAgents"`
}

type createTenantRequest struct {
	TenantID       string `json:"tenantId"`
	AgentType      string `json:"agentType,omitempty"`
	LLMTokenQuota  *int64 `json:"llmTokenQuota,omitempty"`
	DiskQuotaBytes *int64 `json:"diskQuotaBytes,omitempty"`
	StartNow       bool   `json:"startNow,omitempty"`
}

func parseAdminAgentQuery(r *http.Request) (store.AgentType, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("agent"))
	if raw == "" {
		return store.AgentDSH, nil
	}
	return store.NormalizeAgentType(raw)
}

type updateQuotasRequest struct {
	LLMTokenQuota   *int64 `json:"llmTokenQuota,omitempty"`
	DiskQuotaBytes  *int64 `json:"diskQuotaBytes,omitempty"`
	ResetUsedTokens bool   `json:"resetUsedTokens,omitempty"`
}

type deleteTenantRequest struct {
	Force           bool   `json:"force,omitempty"`
	DeleteVolume    bool   `json:"deleteVolume,omitempty"`
	ConfirmTenantID string `json:"confirmTenantId,omitempty"`
}

type forceActionRequest struct {
	Force bool `json:"force,omitempty"`
}

func (h *Handler) handleListInstances(w http.ResponseWriter, r *http.Request) {
	items, err := h.manager.ListInstances(r.Context())
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	cfg := h.manager.ConfigSnapshot()
	resp := instancesListResponse{
		Instances:             items,
		Total:                 len(items),
		Driver:                h.manager.DriverName(),
		NodeID:                cfg.NodeID,
		PublicBaseURL:         cfg.PublicBaseURL,
		DefaultLLMTokenQuota:  cfg.DefaultLLMTokenQuota,
		DefaultDiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		PiAvailable:           h.manager.PiAvailable(),
		SuperAgentAvailable:   h.manager.SuperAgentAvailable(),
	}
	seenTokenTenant := make(map[string]bool, len(items))
	for _, it := range items {
		if it.AgentType == store.AgentSuperAgent && it.KeepAlive {
			resp.KeepAliveSuperAgents++
		}
		if !seenTokenTenant[it.TenantID] {
			seenTokenTenant[it.TenantID] = true
			resp.TotalTokensUsed += it.LLMTokensUsed
		}
		if it.ActiveTasks {
			resp.ActiveTasksCount++
		}
		switch it.State {
		case store.StateRunning:
			resp.Running++
		case store.StateStopped:
			resp.Stopped++
		default:
			resp.Transitioning++
		}
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	var req createTenantRequest
	if err := httputil.DecodeJSON(w, r, 64<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if err := auth.ValidateTenantID(tenantID); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	agent := store.AgentDSH
	if strings.TrimSpace(req.AgentType) != "" {
		parsedAgent, err := store.NormalizeAgentType(req.AgentType)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		agent = parsedAgent
	}
	if req.LLMTokenQuota != nil && *req.LLMTokenQuota < 0 {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "llmTokenQuota must be >= 0")
		return
	}
	if req.DiskQuotaBytes != nil && *req.DiskQuotaBytes < 0 {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "diskQuotaBytes must be >= 0")
		return
	}

	view, err := h.manager.ProvisionTenantForAgent(r.Context(), tenantID, agent, req.LLMTokenQuota, req.DiskQuotaBytes, req.StartNow)
	if err != nil {
		if errors.Is(err, orchestrator.ErrTenantAlreadyExists) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrPiDisabled) || errors.Is(err, orchestrator.ErrPiUnsupportedByDriver) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodePiUnavailable, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrSuperAgentDisabled) || errors.Is(err, orchestrator.ErrSuperAgentUnsupportedByDriver) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeSuperAgentUnavailable, err.Error())
			return
		}
		if req.StartNow {
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, map[string]any{"instance": view})
}

func (h *Handler) handleGetInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	view, err := h.manager.GetInstanceDetailForAgent(r.Context(), tenantID, agent)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleStartInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	view, err := h.manager.StartExistingInstanceForAgent(r.Context(), tenantID, agent)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		if errors.Is(err, orchestrator.ErrPiDisabled) || errors.Is(err, orchestrator.ErrPiUnsupportedByDriver) {
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrSuperAgentDisabled) || errors.Is(err, orchestrator.ErrSuperAgentUnsupportedByDriver) {
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleStopInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	force, err := parseForceFlag(w, r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	view, err := h.manager.StopExistingInstanceForAgent(r.Context(), tenantID, agent, force)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleRestartInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	force, err := parseForceFlag(w, r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	view, err := h.manager.RestartInstanceForAgent(r.Context(), tenantID, agent, force)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleInstanceDiskUsage(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	usage, err := h.manager.ComputeDiskUsageForAgent(r.Context(), tenantID, string(agent))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, usage)
}

func (h *Handler) handleInstanceLogs(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	tail := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "tail must be a positive integer")
			return
		}
		tail = n
	}
	logs, err := h.manager.ReadInstanceLogsForAgent(r.Context(), tenantID, agent, tail)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	if logs.Logs != "" {
		logs.Logs = httputil.SanitizeLogs(logs.Logs)
	}
	httputil.WriteJSON(w, http.StatusOK, logs)
}

func (h *Handler) handleUpdateTenantQuotas(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	var req updateQuotasRequest
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	if req.LLMTokenQuota == nil && req.DiskQuotaBytes == nil && !req.ResetUsedTokens {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "specify at least one quota update or resetUsedTokens=true")
		return
	}
	if req.LLMTokenQuota != nil && *req.LLMTokenQuota < 0 {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "llmTokenQuota must be >= 0")
		return
	}
	if req.DiskQuotaBytes != nil && *req.DiskQuotaBytes < 0 {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "diskQuotaBytes must be >= 0")
		return
	}
	view, err := h.manager.UpdateTenantQuotasForAgent(r.Context(), tenantID, agent, req.LLMTokenQuota, req.DiskQuotaBytes, req.ResetUsedTokens)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleDeleteTenant(w http.ResponseWriter, r *http.Request, tenantID string) {
	req := deleteTenantRequest{
		Force:           r.URL.Query().Get("force") == "1",
		DeleteVolume:    r.URL.Query().Get("deleteVolume") == "1",
		ConfirmTenantID: strings.TrimSpace(r.URL.Query().Get("confirmTenantId")),
	}
	var body deleteTenantRequest
	decoded, err := httputil.DecodeOptionalJSON(w, r, 16<<10, &body)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	if decoded {
		if body.Force {
			req.Force = true
		}
		if body.DeleteVolume {
			req.DeleteVolume = true
		}
		if strings.TrimSpace(body.ConfirmTenantID) != "" {
			req.ConfirmTenantID = strings.TrimSpace(body.ConfirmTenantID)
		}
	}

	if req.DeleteVolume && req.ConfirmTenantID != tenantID {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "deleting host volume requires confirmTenantId matching tenantId")
		return
	}

	if err := h.manager.DeleteTenant(r.Context(), tenantID, req.Force, req.DeleteVolume); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant not found")
			return
		}
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrTenantMaintenanceBusy) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeMaintenanceInProgress, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":       true,
		"tenantId":      tenantID,
		"deletedVolume": req.DeleteVolume,
	})
}

func parseForceFlag(w http.ResponseWriter, r *http.Request) (bool, error) {
	force := r.URL.Query().Get("force") == "1"
	var body forceActionRequest
	decoded, err := httputil.DecodeOptionalJSON(w, r, 8<<10, &body)
	if err != nil {
		return false, err
	}
	if decoded && body.Force {
		force = true
	}
	return force, nil
}
