package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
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

func (h *Handler) handleUsersRoot(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if h.store == nil {
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.handleListUsers(w, r)
	case http.MethodPost:
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleCreateUser(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	rows, err := h.store.ListAdminUsers(r.Context(), now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	unboundRows, err := h.store.ListUnboundTenants(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp := adminUsersListResponse{
		Users:              make([]adminUserView, 0, len(rows)),
		UnboundTenants:     make([]unboundTenantView, 0, len(unboundRows)),
		Total:              len(rows),
		SelfRegistrationOn: h.auth.AllowSelfRegistration(),
	}
	for _, rec := range rows {
		state := rec.TenantState
		if h.manager != nil {
			if _, running := h.manager.GetRunning(rec.User.Username); running {
				state = store.StateRunning
			}
		}
		if rec.User.Status == store.UserActive {
			resp.Active++
		} else {
			resp.Disabled++
		}
		resp.TotalSessions += rec.ActiveSessionCount
		resp.Users = append(resp.Users, adminUserView{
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
		})
	}
	for _, ut := range unboundRows {
		resp.UnboundTenants = append(resp.UnboundTenants, unboundTenantView{
			TenantID:      ut.Tenant.TenantID,
			State:         ut.Instance.State,
			LLMTokensUsed: ut.Tenant.LLMTokensUsed,
			CreatedAt:     ut.Tenant.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req createAdminUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	username := auth.NormalizeUsername(req.Username)
	// Allow adopting pre-existing historical tenants even if 1-char or up to 63 chars, while enforcing
	// standard ValidateUsername rules for brand new usernames.
	if _, existingTenantErr := h.store.GetTenant(r.Context(), username); existingTenantErr == nil {
		if err := auth.ValidateTenantID(username); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	} else {
		if err := auth.ValidateUsername(username); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	displayName := strings.TrimSpace(req.DisplayName)
	email := strings.TrimSpace(req.Email)
	if err := auth.ValidateDisplayName(displayName); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := auth.ValidateEmail(email); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := auth.ValidatePassword(req.Password); err != nil {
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

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		http.Error(w, "failed to hash password", http.StatusInternalServerError)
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
			http.Error(w, err.Error(), http.StatusInternalServerError)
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
			http.Error(w, "user already exists", http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	tenantState := store.StateStopped
	if req.StartNow && h.manager != nil {
		if _, err := h.manager.EnsureRunning(r.Context(), username); err != nil {
			http.Error(w, "user created, but failed to start instance: "+err.Error(), http.StatusServiceUnavailable)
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
		if _, running := h.manager.GetRunning(username); running {
			tenantState = store.StateRunning
		}
	}

	writeJSON(w, http.StatusCreated, map[string]any{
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

func (h *Handler) handleUserItem(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if h.store == nil {
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/cloud-api/v1/admin/users/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	var username, action string
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		username = rest[:slash]
		action = rest[slash+1:]
	} else {
		username = rest
	}
	if strings.Contains(action, "/") {
		http.NotFound(w, r)
		return
	}
	username = auth.NormalizeUsername(username)
	if err := auth.ValidateTenantID(username); err != nil {
		http.Error(w, "invalid username", http.StatusBadRequest)
		return
	}

	switch action {
	case "":
		switch r.Method {
		case http.MethodPatch:
			if auth.IsCrossSiteRequest(r) {
				http.Error(w, "cross-site request rejected", http.StatusForbidden)
				return
			}
			h.handleUpdateUser(w, r, username)
		case http.MethodDelete:
			if auth.IsCrossSiteRequest(r) {
				http.Error(w, "cross-site request rejected", http.StatusForbidden)
				return
			}
			h.handleDeleteUser(w, r, username)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case "reset-password":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleResetUserPassword(w, r, username)

	case "revoke-sessions":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		if _, err := h.store.GetUser(r.Context(), username); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "user not found", http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		revoked, err := h.store.DeleteUserSessions(r.Context(), username, "")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"username": username, "revoked": revoked})

	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) handleUpdateUser(w http.ResponseWriter, r *http.Request, username string) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req updateAdminUserRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	cur, err := h.store.GetUser(r.Context(), username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "user not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	updated := cur
	if req.DisplayName != nil || req.Email != nil {
		nextDisplay := cur.DisplayName
		if req.DisplayName != nil {
			nextDisplay = strings.TrimSpace(*req.DisplayName)
		}
		nextEmail := cur.Email
		if req.Email != nil {
			nextEmail = strings.TrimSpace(*req.Email)
		}
		if err := auth.ValidateDisplayName(nextDisplay); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := auth.ValidateEmail(nextEmail); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		updated, err = h.store.UpdateUserProfile(r.Context(), username, nextDisplay, nextEmail)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	var instanceStopped bool
	var stopInstanceErr string
	if req.Status != nil {
		nextStatus := store.UserStatus(strings.ToLower(strings.TrimSpace(*req.Status)))
		if nextStatus != store.UserActive && nextStatus != store.UserDisabled {
			http.Error(w, "status must be active or disabled", http.StatusBadRequest)
			return
		}
		updated, err = h.store.UpdateUserStatus(r.Context(), username, nextStatus)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if nextStatus == store.UserDisabled && req.StopInstance && h.manager != nil {
			if stopErr := h.manager.StopInstance(r.Context(), username, false); stopErr != nil {
				stopInstanceErr = stopErr.Error()
			} else {
				instanceStopped = true
			}
		}
	}

	resp := map[string]any{
		"user": adminUserView{
			Username:           updated.Username,
			DisplayName:        updated.DisplayName,
			Email:              updated.Email,
			Status:             updated.Status,
			MustChangePassword: updated.MustChangePassword,
			LastLoginAt:        updated.LastLoginAt,
			CreatedAt:          updated.CreatedAt,
			UpdatedAt:          updated.UpdatedAt,
		},
	}
	if req.StopInstance {
		resp["instanceStopped"] = instanceStopped
		if stopInstanceErr != "" {
			resp["stopInstanceError"] = stopInstanceErr
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleResetUserPassword(w http.ResponseWriter, r *http.Request, username string) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req resetUserPasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := auth.ValidatePassword(req.NewPassword); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	mustChange := true
	if req.MustChangePassword != nil {
		mustChange = *req.MustChangePassword
	}
	hash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		http.Error(w, "failed to hash password", http.StatusInternalServerError)
		return
	}
	updated, err := h.store.UpdateUserPassword(r.Context(), username, hash, mustChange, "")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "user not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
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
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		var body deleteAdminUserRequest
		err := json.NewDecoder(r.Body).Decode(&body)
		if err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err == nil {
			if body.DeleteTenant {
				req.DeleteTenant = true
			}
			if body.DeleteVolume {
				req.DeleteVolume = true
				req.DeleteTenant = true
			}
			if body.Force {
				req.Force = true
			}
			if strings.TrimSpace(body.ConfirmUsername) != "" {
				req.ConfirmUsername = auth.NormalizeUsername(body.ConfirmUsername)
			}
		}
	}

	if req.DeleteVolume && req.ConfirmUsername != username {
		http.Error(w, "deleting host volume requires confirmUsername matching username", http.StatusBadRequest)
		return
	}

	if _, err := h.store.GetUser(r.Context(), username); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "user not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if req.DeleteTenant && h.manager != nil {
		if err := h.manager.DeleteTenant(r.Context(), username, req.Force, req.DeleteVolume); err != nil && !errors.Is(err, sql.ErrNoRows) {
			if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) || errors.Is(err, orchestrator.ErrTenantMaintenanceBusy) {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	if err := h.store.DeleteUser(r.Context(), username); err != nil && !errors.Is(err, sql.ErrNoRows) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":       true,
		"username":      username,
		"deletedTenant": req.DeleteTenant,
		"deletedVolume": req.DeleteVolume,
	})
}
