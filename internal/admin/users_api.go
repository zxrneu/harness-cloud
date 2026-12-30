package admin

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type adminUserView struct {
	Username           string              `json:"username"`
	DisplayName        string              `json:"displayName"`
	Email              string              `json:"email"`
	Status             store.UserStatus    `json:"status"`
	MustChangePassword bool                `json:"mustChangePassword"`
	ActiveSessionCount int                 `json:"activeSessionCount"`
	HasTenant          bool                `json:"hasTenant"`
	TenantState        store.InstanceState `json:"tenantState"`
	LLMTokenQuota      int64               `json:"llmTokenQuota"`
	LLMTokensUsed      int64               `json:"llmTokensUsed"`
	DiskQuotaBytes     int64               `json:"diskQuotaBytes"`
	LastLoginAt        *time.Time          `json:"lastLoginAt,omitempty"`
	CreatedAt          time.Time           `json:"createdAt"`
	UpdatedAt          time.Time           `json:"updatedAt"`
}

type unboundTenantView struct {
	TenantID      string              `json:"tenantId"`
	State         store.InstanceState `json:"state"`
	LLMTokensUsed int64               `json:"llmTokensUsed"`
	CreatedAt     time.Time           `json:"createdAt"`
}

type adminUsersListResponse struct {
	Users              []adminUserView     `json:"users"`
	UnboundTenants     []unboundTenantView `json:"unboundTenants"`
	Total              int                 `json:"total"`
	Active             int                 `json:"active"`
	Disabled           int                 `json:"disabled"`
	TotalSessions      int                 `json:"totalSessions"`
	SelfRegistrationOn bool                `json:"selfRegistrationOn"`
}

type createAdminUserRequest struct {
	Username           string `json:"username"`
	Password           string `json:"password"`
	DisplayName        string `json:"displayName,omitempty"`
	Email              string `json:"email,omitempty"`
	MustChangePassword *bool  `json:"mustChangePassword,omitempty"`
	LLMTokenQuota      *int64 `json:"llmTokenQuota,omitempty"`
	DiskQuotaBytes     *int64 `json:"diskQuotaBytes,omitempty"`
	StartNow           bool   `json:"startNow,omitempty"`
}

type updateAdminUserRequest struct {
	DisplayName  *string `json:"displayName,omitempty"`
	Email        *string `json:"email,omitempty"`
	Status       *string `json:"status,omitempty"`
	StopInstance bool    `json:"stopInstance,omitempty"`
}

type resetUserPasswordRequest struct {
	NewPassword        string `json:"newPassword"`
	MustChangePassword *bool  `json:"mustChangePassword,omitempty"`
}

type deleteAdminUserRequest struct {
	DeleteTenant    bool   `json:"deleteTenant,omitempty"`
	DeleteVolume    bool   `json:"deleteVolume,omitempty"`
	Force           bool   `json:"force,omitempty"`
	ConfirmUsername string `json:"confirmUsername,omitempty"`
}

func (h *Handler) toAdminUserView(rec store.AdminUserRecord) adminUserView {
	state := rec.TenantState
	if h.manager != nil {
		if _, running := h.manager.GetRunningForAgent(rec.User.Username, store.AgentDSH); running {
			state = store.StateRunning
		} else if _, running := h.manager.GetRunningForAgent(rec.User.Username, store.AgentPi); running {
			state = store.StateRunning
		} else if _, running := h.manager.GetRunningForAgent(rec.User.Username, store.AgentSuperAgent); running {
			state = store.StateRunning
		}
	}
	return adminUserView{
		Username:           rec.User.Username,
		DisplayName:        rec.User.DisplayName,
		Email:              rec.User.Email,
		Status:             rec.User.Status,
		MustChangePassword: rec.User.MustChangePassword,
		ActiveSessionCount: rec.ActiveSessionCount,
		HasTenant:          rec.HasTenant,
		TenantState:        state,
		LLMTokenQuota:      rec.LLMTokenQuota,
		LLMTokensUsed:      rec.LLMTokensUsed,
		DiskQuotaBytes:     rec.DiskQuotaBytes,
		LastLoginAt:        rec.User.LastLoginAt,
		CreatedAt:          rec.User.CreatedAt,
		UpdatedAt:          rec.User.UpdatedAt,
	}
}

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	rows, err := h.store.ListAdminUsers(r.Context(), now)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	unboundRows, err := h.store.ListUnboundTenants(r.Context())
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	resp := adminUsersListResponse{
		Users:              make([]adminUserView, 0, len(rows)),
		UnboundTenants:     make([]unboundTenantView, 0, len(unboundRows)),
		Total:              len(rows),
		SelfRegistrationOn: h.auth.AllowSelfRegistration(),
	}
	for _, rec := range rows {
		if rec.User.Status == store.UserActive {
			resp.Active++
		} else {
			resp.Disabled++
		}
		resp.TotalSessions += rec.ActiveSessionCount
		resp.Users = append(resp.Users, h.toAdminUserView(rec))
	}
	for _, ut := range unboundRows {
		resp.UnboundTenants = append(resp.UnboundTenants, unboundTenantView{
			TenantID:      ut.Tenant.TenantID,
			State:         ut.Instance.State,
			LLMTokensUsed: ut.Tenant.LLMTokensUsed,
			CreatedAt:     ut.Tenant.CreatedAt,
		})
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req createAdminUserRequest
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	username := auth.NormalizeUsername(req.Username)
	// Allow adopting pre-existing historical tenants even if 1-char or up to 63 chars, while enforcing
	// standard ValidateUsername rules for brand new usernames.
	if _, existingTenantErr := h.store.GetTenant(r.Context(), username); existingTenantErr == nil {
		if err := auth.ValidateTenantID(username); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
	} else {
		if err := auth.ValidateUsername(username); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
	}
	displayName := strings.TrimSpace(req.DisplayName)
	email := strings.TrimSpace(req.Email)
	if err := auth.ValidateDisplayName(displayName); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if err := auth.ValidateEmail(email); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if err := auth.ValidatePassword(req.Password); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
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

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to hash password")
		return
	}

	mustChange := false
	if req.MustChangePassword != nil {
		mustChange = *req.MustChangePassword
	}

	tenantRec := store.TenantRecord{TenantID: username}
	if h.manager != nil {
		tenantRec, err = h.manager.PrepareTenantRecord(r.Context(), username, req.LLMTokenQuota, req.DiskQuotaBytes)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
			return
		}
	}

	created, err := h.store.CreateUserWithTenant(r.Context(), store.UserRecord{
		Username:           username,
		DisplayName:        displayName,
		Email:              email,
		PasswordHash:       hash,
		Status:             store.UserActive,
		MustChangePassword: mustChange,
	}, tenantRec, true)
	if err != nil {
		if errors.Is(err, store.ErrUserAlreadyExists) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, "user already exists")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	tenantState := store.StateStopped
	if req.StartNow && h.manager != nil {
		if _, err := h.manager.EnsureRunning(r.Context(), username); err != nil {
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "user created, but failed to start instance: "+err.Error())
			return
		}
		tenantState = store.StateRunning
	}

	persistedTenant, tErr := h.store.GetTenant(r.Context(), username)
	llmQuota := tenantRec.LLMTokenQuota
	diskQuota := tenantRec.DiskQuotaBytes
	var llmUsed int64
	if tErr == nil {
		llmQuota = persistedTenant.LLMTokenQuota
		diskQuota = persistedTenant.DiskQuotaBytes
		llmUsed = persistedTenant.LLMTokensUsed
	}
	if h.manager != nil {
		if _, running := h.manager.GetRunningForAgent(username, store.AgentDSH); running {
			tenantState = store.StateRunning
		} else if _, running := h.manager.GetRunningForAgent(username, store.AgentPi); running {
			tenantState = store.StateRunning
		} else if _, running := h.manager.GetRunningForAgent(username, store.AgentSuperAgent); running {
			tenantState = store.StateRunning
		}
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"user": adminUserView{
			Username:           created.Username,
			DisplayName:        created.DisplayName,
			Email:              created.Email,
			Status:             created.Status,
			MustChangePassword: created.MustChangePassword,
			HasTenant:          true,
			TenantState:        tenantState,
			LLMTokenQuota:      llmQuota,
			LLMTokensUsed:      llmUsed,
			DiskQuotaBytes:     diskQuota,
			CreatedAt:          created.CreatedAt,
			UpdatedAt:          created.UpdatedAt,
		},
	})
}

func (h *Handler) handleRevokeUserSessions(w http.ResponseWriter, r *http.Request, username string) {
	if _, err := h.store.GetUser(r.Context(), username); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "user not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	revoked, err := h.store.DeleteUserSessions(r.Context(), username, "")
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"username": username, "revoked": revoked})
}

func (h *Handler) handleUpdateUser(w http.ResponseWriter, r *http.Request, username string) {
	var req updateAdminUserRequest
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	cur, err := h.store.GetUser(r.Context(), username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "user not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	var (
		updateProfile bool
		nextDisplay   string
		nextEmail     string
		updateStatus  bool
		nextStatus    store.UserStatus
	)
	if req.DisplayName != nil || req.Email != nil {
		updateProfile = true
		nextDisplay = cur.DisplayName
		if req.DisplayName != nil {
			nextDisplay = strings.TrimSpace(*req.DisplayName)
		}
		nextEmail = cur.Email
		if req.Email != nil {
			nextEmail = strings.TrimSpace(*req.Email)
		}
		if err := auth.ValidateDisplayName(nextDisplay); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		if err := auth.ValidateEmail(nextEmail); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
	}
	if req.Status != nil {
		updateStatus = true
		nextStatus = store.UserStatus(strings.ToLower(strings.TrimSpace(*req.Status)))
		if nextStatus != store.UserActive && nextStatus != store.UserDisabled {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "status must be active or disabled")
			return
		}
	}

	updated := cur
	if updateProfile {
		updated, err = h.store.UpdateUserProfile(r.Context(), username, nextDisplay, nextEmail)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
			return
		}
	}

	var instanceStopped bool
	var stopInstanceErr string
	if updateStatus {
		updated, err = h.store.UpdateUserStatus(r.Context(), username, nextStatus)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
			return
		}
		if nextStatus == store.UserDisabled && h.manager != nil {
			h.manager.RevokeCollaboratorEverywhere(r.Context(), username)
		}
		if nextStatus == store.UserDisabled && req.StopInstance && h.manager != nil {
			var stopErrs []string
			if stopErr := h.manager.StopInstanceForAgent(r.Context(), username, store.AgentDSH, false); stopErr != nil {
				stopErrs = append(stopErrs, "dsh: "+stopErr.Error())
			}
			if stopErr := h.manager.StopInstanceForAgent(r.Context(), username, store.AgentPi, false); stopErr != nil {
				stopErrs = append(stopErrs, "pi: "+stopErr.Error())
			}
			if stopErr := h.manager.StopInstanceForAgent(r.Context(), username, store.AgentSuperAgent, false); stopErr != nil {
				stopErrs = append(stopErrs, "superagent: "+stopErr.Error())
			}
			if len(stopErrs) > 0 {
				stopInstanceErr = strings.Join(stopErrs, "; ")
			} else {
				instanceStopped = true
			}
		}
	}

	var userView adminUserView
	if adminRec, gErr := h.store.GetAdminUser(r.Context(), username, time.Now().UTC()); gErr == nil {
		userView = h.toAdminUserView(adminRec)
	} else {
		userView = adminUserView{
			Username:           updated.Username,
			DisplayName:        updated.DisplayName,
			Email:              updated.Email,
			Status:             updated.Status,
			MustChangePassword: updated.MustChangePassword,
			LastLoginAt:        updated.LastLoginAt,
			CreatedAt:          updated.CreatedAt,
			UpdatedAt:          updated.UpdatedAt,
		}
	}

	resp := map[string]any{
		"user": userView,
	}
	if req.StopInstance {
		resp["instanceStopped"] = instanceStopped
		if stopInstanceErr != "" {
			resp["stopInstanceError"] = stopInstanceErr
		}
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleResetUserPassword(w http.ResponseWriter, r *http.Request, username string) {
	var req resetUserPasswordRequest
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	if err := auth.ValidatePassword(req.NewPassword); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	mustChange := true
	if req.MustChangePassword != nil {
		mustChange = *req.MustChangePassword
	}
	hash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to hash password")
		return
	}
	updated, err := h.store.UpdateUserPassword(r.Context(), username, hash, mustChange, "")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "user not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"username":           updated.Username,
		"passwordReset":      true,
		"mustChangePassword": updated.MustChangePassword,
	})
}

func (h *Handler) handleDeleteUser(w http.ResponseWriter, r *http.Request, username string) {
	req := deleteAdminUserRequest{
		DeleteTenant:    r.URL.Query().Get("deleteTenant") == "1",
		DeleteVolume:    r.URL.Query().Get("deleteVolume") == "1",
		Force:           r.URL.Query().Get("force") == "1",
		ConfirmUsername: auth.NormalizeUsername(r.URL.Query().Get("confirmUsername")),
	}
	var body deleteAdminUserRequest
	decoded, err := httputil.DecodeOptionalJSON(w, r, 16<<10, &body)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	if decoded {
		if body.DeleteTenant {
			req.DeleteTenant = true
		}
		if body.DeleteVolume {
			req.DeleteVolume = true
		}
		if body.Force {
			req.Force = true
		}
		if strings.TrimSpace(body.ConfirmUsername) != "" {
			req.ConfirmUsername = auth.NormalizeUsername(body.ConfirmUsername)
		}
	}
	if req.DeleteVolume {
		req.DeleteTenant = true
	}

	if req.DeleteVolume && req.ConfirmUsername != username {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "deleting host volume requires confirmUsername matching username")
		return
	}
	if req.DeleteTenant && h.manager == nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "orchestrator manager is not configured")
		return
	}

	if _, err := h.store.GetUser(r.Context(), username); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "user not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	deletedTenant := false
	deletedVolume := false
	if req.DeleteTenant {
		delErr := h.manager.DeleteTenant(r.Context(), username, req.Force, req.DeleteVolume)
		if delErr != nil && !errors.Is(delErr, sql.ErrNoRows) {
			if errors.Is(delErr, orchestrator.ErrActiveTasksBlockStop) {
				httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, delErr.Error())
				return
			}
			if errors.Is(delErr, orchestrator.ErrTenantMaintenanceBusy) {
				httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeMaintenanceInProgress, delErr.Error())
				return
			}
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, delErr.Error())
			return
		}
		if delErr == nil {
			deletedTenant = true
			deletedVolume = req.DeleteVolume
		}
	}

	if err := h.store.DeleteUser(r.Context(), username); err != nil && !errors.Is(err, sql.ErrNoRows) {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":       true,
		"username":      username,
		"deletedTenant": deletedTenant,
		"deletedVolume": deletedVolume,
	})
}
