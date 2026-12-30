package portal

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type profileView struct {
	Username                 string                          `json:"username"`
	TenantID                 string                          `json:"tenantId"`
	DisplayName              string                          `json:"displayName"`
	Email                    string                          `json:"email"`
	DefaultWorkspace         store.WorkspaceKind             `json:"defaultWorkspace"`
	PiEnabled                bool                            `json:"piEnabled"`
	SuperAgentEnabled        bool                            `json:"superAgentEnabled"`
	PiRoamSharingEnabled     bool                            `json:"piRoamSharingEnabled"`
	NodePiRoamSharingEnabled bool                            `json:"nodePiRoamSharingEnabled"`
	MustChangePassword       bool                            `json:"mustChangePassword"`
	LastLoginAt              *time.Time                      `json:"lastLoginAt,omitempty"`
	CreatedAt                time.Time                       `json:"createdAt"`
	WorkspaceURL             string                          `json:"workspaceUrl"`
	SharedSuperAgents        []store.SharedSuperAgentSummary `json:"sharedSuperAgents,omitempty"`
}

func (h *Handler) buildProfileView(user store.UserRecord) profileView {
	piAvail := h.manager != nil && h.manager.PiAvailable()
	saAvail := h.manager != nil && h.manager.SuperAgentAvailable()
	nodeSharing := piAvail && h.manager.ConfigSnapshot().PiRoamSharingEnabled
	defWS := store.NormalizeWorkspaceKindOrDefault(user.DefaultWorkspace)
	wsURL := "/u/" + user.Username + "/"
	if store.IsPiWorkspace(defWS) && piAvail {
		wsURL = "/w/" + string(defWS)
	} else if store.IsSuperAgentWorkspace(defWS) && saAvail {
		wsURL = "/w/superagent"
	}
	return profileView{
		Username:                 user.Username,
		TenantID:                 user.Username,
		DisplayName:              user.DisplayName,
		Email:                    user.Email,
		DefaultWorkspace:         defWS,
		PiEnabled:                piAvail,
		SuperAgentEnabled:        saAvail,
		PiRoamSharingEnabled:     user.PiRoamSharingEnabled,
		NodePiRoamSharingEnabled: nodeSharing,
		MustChangePassword:       user.MustChangePassword,
		LastLoginAt:              user.LastLoginAt,
		CreatedAt:                user.CreatedAt,
		WorkspaceURL:             wsURL,
	}
}

type sessionView struct {
	SessionID  string    `json:"sessionId"`
	IsCurrent  bool      `json:"isCurrent"`
	UserAgent  string    `json:"userAgent"`
	IPAddr     string    `json:"ipAddr"`
	RememberMe bool      `json:"rememberMe"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

func (h *Handler) handleAccountPage(w http.ResponseWriter, r *http.Request) {
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	serveAccountPage(w, principal.TenantID)
}

func (h *Handler) handleGetProfile(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "user account store unavailable")
		return
	}
	user, err := st.GetUser(r.Context(), principal.TenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "user profile not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	pv := h.buildProfileView(user)
	if h.manager != nil && h.manager.SuperAgentAvailable() {
		if shared, sErr := h.manager.ListSharedSuperAgentsForUser(r.Context(), principal.TenantID); sErr == nil {
			pv.SharedSuperAgents = shared
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"profile": pv,
	})
}

func (h *Handler) handleUpdateProfile(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "user account store unavailable")
		return
	}
	var req struct {
		DisplayName          *string `json:"displayName,omitempty"`
		Email                *string `json:"email,omitempty"`
		DefaultWorkspace     *string `json:"defaultWorkspace,omitempty"`
		PiRoamSharingEnabled *bool   `json:"piRoamSharingEnabled,omitempty"`
	}
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload")
		return
	}
	var (
		displayNamePtr *string
		emailPtr       *string
		wsPtr          *store.WorkspaceKind
	)
	if req.DisplayName != nil {
		dn := strings.TrimSpace(*req.DisplayName)
		if err := auth.ValidateDisplayName(dn); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		displayNamePtr = &dn
	}
	if req.Email != nil {
		em := strings.TrimSpace(*req.Email)
		if err := auth.ValidateEmail(em); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		emailPtr = &em
	}
	if req.DefaultWorkspace != nil && strings.TrimSpace(*req.DefaultWorkspace) != "" {
		ws, err := store.NormalizeWorkspaceKind(*req.DefaultWorkspace)
		if err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		if store.IsPiWorkspace(ws) && (h.manager == nil || !h.manager.PiAvailable()) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
			return
		}
		if store.IsSuperAgentWorkspace(ws) && (h.manager == nil || !h.manager.SuperAgentAvailable()) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
			return
		}
		wsPtr = &ws
	}

	prevUser, prevErr := st.GetUser(r.Context(), principal.TenantID)
	updated, err := st.UpdateUserSettings(r.Context(), principal.TenantID, displayNamePtr, emailPtr, wsPtr, req.PiRoamSharingEnabled)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "user profile not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	piRestartRecommended := false
	if prevErr == nil && prevUser.DisplayName != updated.DisplayName && h.manager != nil {
		if _, running := h.manager.GetRunningForAgent(principal.TenantID, store.AgentPi); running {
			piRestartRecommended = true
		}
	}
	pv := h.buildProfileView(updated)
	if h.manager != nil && h.manager.SuperAgentAvailable() {
		if shared, sErr := h.manager.ListSharedSuperAgentsForUser(r.Context(), principal.TenantID); sErr == nil {
			pv.SharedSuperAgents = shared
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"profile":              pv,
		"piRestartRecommended": piRestartRecommended,
	})
}

func (h *Handler) handleChangePassword(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "user account store unavailable")
		return
	}

	var req struct {
		CurrentPassword string  `json:"currentPassword"`
		NewPassword     string  `json:"newPassword"`
		ConfirmPassword *string `json:"confirmPassword,omitempty"`
	}
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload")
		return
	}
	if req.CurrentPassword == "" {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "请输入当前密码")
		return
	}
	if err := auth.ValidatePassword(req.NewPassword); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if req.ConfirmPassword != nil && req.NewPassword != *req.ConfirmPassword {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "两次输入的新密码不一致")
		return
	}

	user, err := st.GetUser(r.Context(), principal.TenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "user account not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	if !auth.VerifyPassword(req.CurrentPassword, user.PasswordHash) {
		httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "当前密码不正确")
		return
	}

	newHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to hash password")
		return
	}

	// Rotate the current browser session (preserving rememberMe preference) and revoke all prior sessions.
	keepSessionID := ""
	if principal.SessionID != "" {
		rememberMe := false
		if sessions, listErr := st.ListUserSessions(r.Context(), user.Username, time.Now().UTC()); listErr == nil {
			for _, s := range sessions {
				if s.SessionID == principal.SessionID {
					rememberMe = s.RememberMe
					break
				}
			}
		}
		rawTok, newSess, sessErr := h.auth.CreateUserSession(r.Context(), user.Username, r.UserAgent(), h.auth.ClientIP(r), rememberMe)
		if sessErr != nil {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to rotate session")
			return
		}
		keepSessionID = newSess.SessionID
		if _, err := st.UpdateUserPassword(r.Context(), user.Username, newHash, false, keepSessionID); err != nil {
			_ = st.DeleteSessionByID(r.Context(), user.Username, keepSessionID)
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
			return
		}
		h.auth.SetSessionCookie(w, rawTok, newSess.ExpiresAt)
	} else {
		if _, err := st.UpdateUserPassword(r.Context(), user.Username, newHash, false, ""); err != nil {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
			return
		}
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"updated":            true,
		"mustChangePassword": false,
		"workspaceUrl":       h.buildProfileView(user).WorkspaceURL,
	})
}

func (h *Handler) handleListSessions(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "user session store unavailable")
		return
	}
	rows, err := st.ListUserSessions(r.Context(), principal.TenantID, time.Now().UTC())
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	out := make([]sessionView, 0, len(rows))
	for _, s := range rows {
		out = append(out, sessionView{
			SessionID:  s.SessionID,
			IsCurrent:  s.SessionID == principal.SessionID && principal.SessionID != "",
			UserAgent:  s.UserAgent,
			IPAddr:     s.IPAddr,
			RememberMe: s.RememberMe,
			CreatedAt:  s.CreatedAt,
			LastSeenAt: s.LastSeenAt,
			ExpiresAt:  s.ExpiresAt,
		})
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

func (h *Handler) handleRevokeOtherSessions(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "user session store unavailable")
		return
	}
	revoked, err := st.DeleteUserSessions(r.Context(), principal.TenantID, principal.SessionID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
}

func (h *Handler) handleDeleteSession(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "user session store unavailable")
		return
	}
	sessionID := r.PathValue("sessionId")
	if sessionID == "" || strings.Contains(sessionID, "/") {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "session not found")
		return
	}
	if sessionID == "revoke-others" {
		w.Header().Set("Allow", http.MethodPost)
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	if err := st.DeleteSessionByID(r.Context(), principal.TenantID, sessionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "session not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	if sessionID == principal.SessionID {
		h.auth.ClearSessionCookie(w)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "sessionId": sessionID})
}

func (h *Handler) handleLogoutAll(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	if st := h.auth.Store(); st != nil {
		_, _ = st.DeleteUserSessions(r.Context(), principal.TenantID, "")
	}
	h.auth.ClearSessionCookie(w)
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"loggedOutAll": true})
}
