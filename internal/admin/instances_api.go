package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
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
}

type createTenantRequest struct {
	TenantID       string `json:"tenantId"`
	LLMTokenQuota  *int64 `json:"llmTokenQuota,omitempty"`
	DiskQuotaBytes *int64 `json:"diskQuotaBytes,omitempty"`
	StartNow       bool   `json:"startNow,omitempty"`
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

func (h *Handler) handleInstancesRoot(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if h.manager == nil {
		http.Error(w, "orchestrator manager unavailable", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.handleListInstances(w, r)
	case http.MethodPost:
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleCreateTenant(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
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
	}
	for _, it := range items {
		resp.TotalTokensUsed += it.LLMTokensUsed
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
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req createTenantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if err := auth.ValidateTenantID(tenantID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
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

	view, err := h.manager.ProvisionTenant(r.Context(), tenantID, req.LLMTokenQuota, req.DiskQuotaBytes, req.StartNow)
	if err != nil {
		if errors.Is(err, orchestrator.ErrTenantAlreadyExists) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if req.StartNow {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"instance": view})
}

func (h *Handler) handleInstanceItem(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if h.manager == nil {
		http.Error(w, "orchestrator manager unavailable", http.StatusServiceUnavailable)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/cloud-api/v1/admin/instances/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	var tenantID, action string
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		tenantID = rest[:slash]
		action = rest[slash+1:]
	} else {
		tenantID = rest
	}
	if strings.Contains(action, "/") {
		http.NotFound(w, r)
		return
	}
	if err := auth.ValidateTenantID(tenantID); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	switch action {
	case "":
		switch r.Method {
		case http.MethodGet:
			view, err := h.manager.GetInstanceDetail(r.Context(), tenantID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					http.Error(w, "tenant not found", http.StatusNotFound)
					return
				}
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"instance": view})
		case http.MethodDelete:
			if auth.IsCrossSiteRequest(r) {
				http.Error(w, "cross-site request rejected", http.StatusForbidden)
				return
			}
			h.handleDeleteTenant(w, r, tenantID)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case "start":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		view, err := h.manager.StartExistingInstance(r.Context(), tenantID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "tenant not found", http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"instance": view})

	case "stop":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		force := parseForceFlag(w, r)
		view, err := h.manager.StopExistingInstance(r.Context(), tenantID, force)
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
		writeJSON(w, http.StatusOK, map[string]any{"instance": view})

	case "restart":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		force := parseForceFlag(w, r)
		view, err := h.manager.RestartInstance(r.Context(), tenantID, force)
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
		writeJSON(w, http.StatusOK, map[string]any{"instance": view})

	case "quotas":
		if r.Method != http.MethodPatch && r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleUpdateTenantQuotas(w, r, tenantID)

	case "disk-usage":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		usage, err := h.manager.ComputeDiskUsage(r.Context(), tenantID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "tenant not found", http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, usage)

	case "logs":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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
		logs, err := h.manager.ReadInstanceLogs(r.Context(), tenantID, tail)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "tenant not found", http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, logs)

	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) handleUpdateTenantQuotas(w http.ResponseWriter, r *http.Request, tenantID string) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req updateQuotasRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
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
	view, err := h.manager.UpdateTenantQuotas(r.Context(), tenantID, req.LLMTokenQuota, req.DiskQuotaBytes, req.ResetUsedTokens)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instance": view})
}

func (h *Handler) handleDeleteTenant(w http.ResponseWriter, r *http.Request, tenantID string) {
	req := deleteTenantRequest{
		Force:           r.URL.Query().Get("force") == "1",
		DeleteVolume:    r.URL.Query().Get("deleteVolume") == "1",
		ConfirmTenantID: strings.TrimSpace(r.URL.Query().Get("confirmTenantId")),
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		var body deleteTenantRequest
		err := json.NewDecoder(r.Body).Decode(&body)
		if err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err == nil {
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
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":       true,
		"tenantId":      tenantID,
		"deletedVolume": req.DeleteVolume,
	})
}

func parseForceFlag(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("force") == "1" {
		return true
	}
	if r.Body == nil {
		return false
	}
	var body forceActionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err == nil {
		return body.Force
	}
	return false
}
