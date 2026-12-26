package portal

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/httputil"
)

type profileView struct {
	Username           string     `json:"username"`
	TenantID           string     `json:"tenantId"`
	DisplayName        string     `json:"displayName"`
	Email              string     `json:"email"`
	MustChangePassword bool       `json:"mustChangePassword"`
	LastLoginAt        *time.Time `json:"lastLoginAt,omitempty"`
	CreatedAt          time.Time  `json:"createdAt"`
	WorkspaceURL       string     `json:"workspaceUrl"`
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
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	serveAccountPage(w, principal.TenantID)
}

func (h *Handler) handleProfile(w http.ResponseWriter, r *http.Request) {
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	st := h.auth.Store()
	if st == nil {
		http.Error(w, "user account store unavailable", http.StatusServiceUnavailable)
		return
	}

	switch r.Method {
	case http.MethodGet:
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
			"profile": profileView{
				Username:           user.Username,
				TenantID:           user.Username,
				DisplayName:        user.DisplayName,
				Email:              user.Email,
				MustChangePassword: user.MustChangePassword,
				LastLoginAt:        user.LastLoginAt,
				CreatedAt:          user.CreatedAt,
				WorkspaceURL:       "/u/" + user.Username + "/",
			},
		})

	case http.MethodPatch:
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		var req struct {
			DisplayName string `json:"displayName"`
			Email       string `json:"email"`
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
		updated, err := st.UpdateUserProfile(r.Context(), principal.TenantID, displayName, email)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "user profile not found", http.StatusNotFound)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"profile": profileView{
				Username:           updated.Username,
				TenantID:           updated.Username,
				DisplayName:        updated.DisplayName,
				Email:              updated.Email,
				MustChangePassword: updated.MustChangePassword,
				LastLoginAt:        updated.LastLoginAt,
				CreatedAt:          updated.CreatedAt,
				WorkspaceURL:       "/u/" + updated.Username + "/",
			},
		})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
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

func (h *Handler) handleSessionsRoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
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

func (h *Handler) handleSessionItem(w http.ResponseWriter, r *http.Request) {
	if auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	st := h.auth.Store()
	if st == nil {
		http.Error(w, "user session store unavailable", http.StatusServiceUnavailable)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/cloud-api/v1/me/sessions/")
	if rest == "" || strings.Contains(rest, "/") {
		http.NotFound(w, r)
		return
	}
	if rest == "revoke-others" {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		revoked, err := st.DeleteUserSessions(r.Context(), principal.TenantID, principal.SessionID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"revoked": revoked})
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := st.DeleteSessionByID(r.Context(), principal.TenantID, rest); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if rest == principal.SessionID {
		h.auth.ClearSessionCookie(w)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "sessionId": rest})
}

func (h *Handler) handleLogoutAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if st := h.auth.Store(); st != nil {
		_, _ = st.DeleteUserSessions(r.Context(), principal.TenantID, "")
	}
	h.auth.ClearSessionCookie(w)
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"loggedOutAll": true})
}
