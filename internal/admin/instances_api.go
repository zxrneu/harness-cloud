package admin

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/httputil"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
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
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
	}
	seenTokenTenant := make(map[string]bool, len(items))
	for _, it := range items {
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
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if err := auth.ValidateTenantID(tenantID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	agent := store.AgentDSH
	if strings.TrimSpace(req.AgentType) != "" {
		parsedAgent, err := store.NormalizeAgentType(req.AgentType)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		agent = parsedAgent
	}
	if req.LLMTokenQuota != nil && *req.LLMTokenQuota < 0 {
		http.Error(w, "llmTokenQuota must be >= 0", http.StatusBadRequest)
		return
	}
	if req.DiskQuotaBytes != nil && *req.DiskQuotaBytes < 0 {
		http.Error(w, "diskQuotaBytes must be >= 0", http.StatusBadRequest)
		return
	}

	view, err := h.manager.ProvisionTenantForAgent(r.Context(), tenantID, agent, req.LLMTokenQuota, req.DiskQuotaBytes, req.StartNow)
	if err != nil {
		if errors.Is(err, orchestrator.ErrTenantAlreadyExists) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if errors.Is(err, orchestrator.ErrPiDisabled) || errors.Is(err, orchestrator.ErrPiUnsupportedByDriver) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.StartNow {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, map[string]any{"instance": view})
}

func (h *Handler) handleGetInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	view, err := h.manager.GetInstanceDetailForAgent(r.Context(), tenantID, agent)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleStartInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	view, err := h.manager.StartExistingInstanceForAgent(r.Context(), tenantID, agent)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleStopInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	force := parseForceFlag(w, r)
	view, err := h.manager.StopExistingInstanceForAgent(r.Context(), tenantID, agent, force)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleRestartInstance(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	force := parseForceFlag(w, r)
	view, err := h.manager.RestartInstanceForAgent(r.Context(), tenantID, agent, force)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleInstanceDiskUsage(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	usage, err := h.manager.ComputeDiskUsageForAgent(r.Context(), tenantID, string(agent))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, usage)
}

func (h *Handler) handleInstanceLogs(w http.ResponseWriter, r *http.Request, tenantID string) {
	agent, err := parseAdminAgentQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tail := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			http.Error(w, "tail must be a positive integer", http.StatusBadRequest)
			return
		}
		tail = n
	}
	logs, err := h.manager.ReadInstanceLogsForAgent(r.Context(), tenantID, agent, tail)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req updateQuotasRequest
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.LLMTokenQuota == nil && req.DiskQuotaBytes == nil && !req.ResetUsedTokens {
		http.Error(w, "specify at least one quota update or resetUsedTokens=true", http.StatusBadRequest)
		return
	}
	if req.LLMTokenQuota != nil && *req.LLMTokenQuota < 0 {
		http.Error(w, "llmTokenQuota must be >= 0", http.StatusBadRequest)
		return
	}
	if req.DiskQuotaBytes != nil && *req.DiskQuotaBytes < 0 {
		http.Error(w, "diskQuotaBytes must be >= 0", http.StatusBadRequest)
		return
	}
	view, err := h.manager.UpdateTenantQuotasForAgent(r.Context(), tenantID, agent, req.LLMTokenQuota, req.DiskQuotaBytes, req.ResetUsedTokens)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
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
		http.Error(w, "deleting host volume requires confirmTenantId matching tenantId", http.StatusBadRequest)
		return
	}

	if err := h.manager.DeleteTenant(r.Context(), tenantID, req.Force, req.DeleteVolume); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) || errors.Is(err, orchestrator.ErrTenantMaintenanceBusy) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":       true,
		"tenantId":      tenantID,
		"deletedVolume": req.DeleteVolume,
	})
}

func parseForceFlag(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("force") == "1" {
		return true
	}
	var body forceActionRequest
	if decoded, err := httputil.DecodeOptionalJSON(w, r, 8<<10, &body); err == nil && decoded {
		return body.Force
	}
	return false
}
