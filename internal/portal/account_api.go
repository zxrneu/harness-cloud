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
	Username                 string              `json:"username"`
	TenantID                 string              `json:"tenantId"`
	DisplayName              string              `json:"displayName"`
	Email                    string              `json:"email"`
	DefaultWorkspace         store.WorkspaceKind `json:"defaultWorkspace"`
	PiEnabled                bool                `json:"piEnabled"`
	PiRoamSharingEnabled     bool                `json:"piRoamSharingEnabled"`
	NodePiRoamSharingEnabled bool                `json:"nodePiRoamSharingEnabled"`
	MustChangePassword       bool                `json:"mustChangePassword"`
	LastLoginAt              *time.Time          `json:"lastLoginAt,omitempty"`
	CreatedAt                time.Time           `json:"createdAt"`
	WorkspaceURL             string              `json:"workspaceUrl"`
}

func (h *Handler) buildProfileView(user store.UserRecord) profileView {
	piAvail := h.manager != nil && h.manager.PiAvailable()
	nodeSharing := piAvail && h.manager.ConfigSnapshot().PiRoamSharingEnabled
	defWS := store.NormalizeWorkspaceKindOrDefault(user.DefaultWorkspace)
	wsURL := "/u/" + user.Username + "/"
	if defWS != store.WorkspaceDSH && piAvail {
		wsURL = "/w/" + string(defWS)
	}
	return profileView{
		Username:                 user.Username,
		TenantID:                 user.Username,
		DisplayName:              user.DisplayName,
		Email:                    user.Email,
		DefaultWorkspace:         defWS,
		PiEnabled:                piAvail,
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
		http.Error(w, "user account store unavailable", http.StatusServiceUnavailable)
		return
	}
	user, err := st.GetUser(r.Context(), principal.TenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "user profile not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"profile": h.buildProfileView(user),
	})
}

func (h *Handler) handleUpdateProfile(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		http.Error(w, "user account store unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		DisplayName          string  `json:"displayName"`
		Email                string  `json:"email"`
		DefaultWorkspace     *string `json:"defaultWorkspace,omitempty"`
		PiRoamSharingEnabled *bool   `json:"piRoamSharingEnabled,omitempty"`
	}
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		http.Error(w, "invalid json payload", http.StatusBadRequest)
		return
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
	var nextWS *store.WorkspaceKind
	if req.DefaultWorkspace != nil && strings.TrimSpace(*req.DefaultWorkspace) != "" {
		ws, err := store.NormalizeWorkspaceKind(*req.DefaultWorkspace)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if ws != store.WorkspaceDSH && (h.manager == nil || !h.manager.PiAvailable()) {
			http.Error(w, "pi agent is unavailable on this node", http.StatusBadRequest)
			return
		}
		nextWS = &ws
	}
	prevUser, prevErr := st.GetUser(r.Context(), principal.TenantID)
	updated, err := st.UpdateUserProfile(r.Context(), principal.TenantID, displayName, email)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "user profile not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if nextWS != nil {
		updated, err = st.UpdateUserDefaultWorkspace(r.Context(), principal.TenantID, string(*nextWS))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if req.PiRoamSharingEnabled != nil {
		updated, err = st.UpdateUserPiRoamSharing(r.Context(), principal.TenantID, *req.PiRoamSharingEnabled)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	piRestartRecommended := false
	if prevErr == nil && prevUser.DisplayName != updated.DisplayName && h.manager != nil {
		if _, running := h.manager.GetRunningForAgent(principal.TenantID, store.AgentPi); running {
			piRestartRecommended = true
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"profile":              h.buildProfileView(updated),
		"piRestartRecommended": piRestartRecommended,
	})
}

func (h *Handler) handleChangePassword(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		http.Error(w, "user account store unavailable", http.StatusServiceUnavailable)
		return
	}

	var req struct {
		CurrentPassword string  `json:"currentPassword"`
		NewPassword     string  `json:"newPassword"`
		ConfirmPassword *string `json:"confirmPassword,omitempty"`
	}
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		http.Error(w, "invalid json payload", http.StatusBadRequest)
		return
	}
	if req.CurrentPassword == "" {
		http.Error(w, "请输入当前密码", http.StatusBadRequest)
		return
	}
	if err := auth.ValidatePassword(req.NewPassword); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.ConfirmPassword != nil && req.NewPassword != *req.ConfirmPassword {
		http.Error(w, "两次输入的新密码不一致", http.StatusBadRequest)
		return
	}

	user, err := st.GetUser(r.Context(), principal.TenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "user account not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !auth.VerifyPassword(req.CurrentPassword, user.PasswordHash) {
		http.Error(w, "当前密码不正确", http.StatusUnauthorized)
		return
	}

	newHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		http.Error(w, "failed to hash password", http.StatusInternalServerError)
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
		rawTok, newSess, sessErr := h.auth.CreateUserSession(r.Context(), user.Username, r.UserAgent(), auth.ClientIP(r), rememberMe)
		if sessErr != nil {
			http.Error(w, "failed to rotate session", http.StatusInternalServerError)
			return
		}
		keepSessionID = newSess.SessionID
		if _, err := st.UpdateUserPassword(r.Context(), user.Username, newHash, false, keepSessionID); err != nil {
			_ = st.DeleteSessionByID(r.Context(), user.Username, keepSessionID)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		h.auth.SetSessionCookie(w, rawTok, newSess.ExpiresAt)
	} else {
		if _, err := st.UpdateUserPassword(r.Context(), user.Username, newHash, false, ""); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"updated":            true,
		"mustChangePassword": false,
		"workspaceUrl":       "/u/" + user.Username + "/",
	})
}

func (h *Handler) handleListSessions(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		http.Error(w, "user session store unavailable", http.StatusServiceUnavailable)
		return
	}
	rows, err := st.ListUserSessions(r.Context(), principal.TenantID, time.Now().UTC())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
		http.Error(w, "user session store unavailable", http.StatusServiceUnavailable)
		return
	}
	revoked, err := st.DeleteUserSessions(r.Context(), principal.TenantID, principal.SessionID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
}

func (h *Handler) handleDeleteSession(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	st := h.auth.Store()
	if st == nil {
		http.Error(w, "user session store unavailable", http.StatusServiceUnavailable)
		return
	}
	sessionID := r.PathValue("sessionId")
	if sessionID == "" || strings.Contains(sessionID, "/") {
		http.NotFound(w, r)
		return
	}
	if sessionID == "revoke-others" {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := st.DeleteSessionByID(r.Context(), principal.TenantID, sessionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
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
