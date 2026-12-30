package auth

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// Register mounts all public user authentication routes (/auth/login, /auth/register, /auth/logout, /auth/assets/{name}).
func (a *Authenticator) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", a.handleLoginPage)
	mux.HandleFunc("POST /auth/login", a.requireSameOrigin(a.handleLoginSubmit))
	mux.HandleFunc("GET /auth/register", a.handleRegisterPage)
	mux.HandleFunc("POST /auth/register", a.requireSameOrigin(a.handleRegisterSubmit))
	mux.HandleFunc("GET /auth/logout", a.handleLogoutPage)
	mux.HandleFunc("POST /auth/logout", a.requireSameOrigin(a.handleLogoutSubmit))
	mux.HandleFunc("GET /auth/assets/{name}", a.HandleAsset)
}

func (a *Authenticator) requireSameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func wantsJSON(r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "application/json") {
		return true
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	return strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html")
}

func (a *Authenticator) postLoginRedirect(tenantID, defaultWorkspace, rawNext string, mustChangePassword bool) string {
	if mustChangePassword {
		return "/account?forcePasswordChange=1"
	}
	if safe := SanitizeNextURL(rawNext); safe != "" {
		return safe
	}
	ws := store.NormalizeWorkspaceKindOrDefault(defaultWorkspace)
	if store.IsPiWorkspace(ws) && a.PiEnabled() {
		return "/w/" + string(ws)
	}
	if store.IsSuperAgentWorkspace(ws) && a.SuperAgentEnabled() {
		return "/w/superagent"
	}
	return "/u/" + tenantID + "/"
}

// HandleLogin serves GET /auth/login (login UI) and POST /auth/login (username + password authentication).
func (a *Authenticator) HandleLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		a.handleLoginPage(w, r)
	case http.MethodPost:
		a.requireSameOrigin(a.handleLoginSubmit)(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *Authenticator) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	nextURL := SanitizeNextURL(r.URL.Query().Get("next"))
	if principal, err := a.AuthenticateRequestAndRenew(w, r); err == nil {
		http.Redirect(w, r, a.postLoginRedirect(principal.TenantID, string(principal.DefaultWorkspace), nextURL, principal.MustChangePassword), http.StatusFound)
		return
	}
	a.serveLoginPage(w, http.StatusOK, "", "", nextURL)
}

func (a *Authenticator) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if a.store == nil {
		http.Error(w, "authentication store unavailable", http.StatusServiceUnavailable)
		return
	}

	isJSON := strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))), "application/json")
	var username, password, rawNext string
	var rememberMe bool

	if isJSON {
		var body struct {
			Username   string `json:"username"`
			Password   string `json:"password"`
			RememberMe bool   `json:"rememberMe"`
			Next       string `json:"next"`
		}
		if err := httputil.DecodeJSON(w, r, 16<<10, &body); err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效"})
			return
		}
		username = NormalizeUsername(body.Username)
		password = body.Password
		rememberMe = body.RememberMe
		rawNext = body.Next
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := r.ParseForm(); err != nil {
			a.serveLoginPage(w, http.StatusBadRequest, "表单解析失败", "", "")
			return
		}
		username = NormalizeUsername(r.FormValue("username"))
		password = r.FormValue("password")
		rememberMe = r.FormValue("remember_me") == "1" || r.FormValue("remember_me") == "on" || r.FormValue("remember_me") == "true"
		rawNext = r.FormValue("next")
	}
	nextURL := SanitizeNextURL(rawNext)

	respondErr := func(status int, msg string) {
		if isJSON || wantsJSON(r) {
			httputil.WriteJSON(w, status, map[string]any{"error": msg})
			return
		}
		a.serveLoginPage(w, status, msg, username, nextURL)
	}

	if ok, retryAfter := a.AllowLoginAttempt(r, username); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
		respondErr(http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
		return
	}

	if username == "" || password == "" {
		respondErr(http.StatusBadRequest, "请输入用户名和密码")
		return
	}

	user, err := a.store.GetUser(r.Context(), username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			VerifyDummyPassword(password)
			respondErr(http.StatusUnauthorized, "用户名或密码错误")
			return
		}
		respondErr(http.StatusInternalServerError, "登录服务暂时不可用")
		return
	}

	if !VerifyPassword(password, user.PasswordHash) {
		respondErr(http.StatusUnauthorized, "用户名或密码错误")
		return
	}
	if user.Status != store.UserActive {
		respondErr(http.StatusForbidden, "该账号已被管理员停用，请联系管理员")
		return
	}

	rawToken, sess, err := a.CreateUserSession(r.Context(), user.Username, r.UserAgent(), a.ClientIP(r), rememberMe)
	if err != nil {
		respondErr(http.StatusInternalServerError, "创建登录会话失败")
		return
	}
	_ = a.store.TouchUserLastLogin(r.Context(), user.Username, time.Now().UTC())
	a.ClearWorkspaceSelectionOnLogin(w, nextURL)
	a.SetSessionCookie(w, rawToken, sess.ExpiresAt)

	dest := a.postLoginRedirect(user.Username, user.DefaultWorkspace, nextURL, user.MustChangePassword)
	if isJSON || wantsJSON(r) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"authenticated":      true,
			"username":           user.Username,
			"defaultWorkspace":   store.NormalizeWorkspaceKindOrDefault(user.DefaultWorkspace),
			"mustChangePassword": user.MustChangePassword,
			"redirect":           dest,
		})
		return
	}
	http.Redirect(w, r, dest, http.StatusFound)
}

// HandleRegister serves GET /auth/register (registration UI) and POST /auth/register (open self-registration).
func (a *Authenticator) HandleRegister(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		a.handleRegisterPage(w, r)
	case http.MethodPost:
		a.requireSameOrigin(a.handleRegisterSubmit)(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *Authenticator) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	nextURL := SanitizeNextURL(r.URL.Query().Get("next"))
	if principal, err := a.AuthenticateRequestAndRenew(w, r); err == nil {
		http.Redirect(w, r, a.postLoginRedirect(principal.TenantID, string(principal.DefaultWorkspace), nextURL, principal.MustChangePassword), http.StatusFound)
		return
	}
	a.serveRegisterPage(w, http.StatusOK, "", "", "", "", string(a.DefaultWorkspace()), nextURL)
}

func (a *Authenticator) handleRegisterSubmit(w http.ResponseWriter, r *http.Request) {
	if a.store == nil {
		http.Error(w, "authentication store unavailable", http.StatusServiceUnavailable)
		return
	}

	isJSON := strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))), "application/json")
	var username, displayName, email, password, confirmPassword, rawWorkspace, rawNext string
	var hasConfirm bool

	if isJSON {
		var body struct {
			Username         string  `json:"username"`
			DisplayName      string  `json:"displayName"`
			Email            string  `json:"email"`
			Password         string  `json:"password"`
			ConfirmPassword  *string `json:"confirmPassword,omitempty"`
			DefaultWorkspace string  `json:"defaultWorkspace,omitempty"`
			Next             string  `json:"next"`
		}
		if err := httputil.DecodeJSON(w, r, 16<<10, &body); err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效"})
			return
		}
		username = NormalizeUsername(body.Username)
		displayName = strings.TrimSpace(body.DisplayName)
		email = strings.TrimSpace(body.Email)
		password = body.Password
		if body.ConfirmPassword != nil {
			confirmPassword = *body.ConfirmPassword
			hasConfirm = true
		}
		rawWorkspace = strings.TrimSpace(body.DefaultWorkspace)
		rawNext = body.Next
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := r.ParseForm(); err != nil {
			a.serveRegisterPage(w, http.StatusBadRequest, "表单解析失败", "", "", "", string(a.DefaultWorkspace()), "")
			return
		}
		username = NormalizeUsername(r.FormValue("username"))
		displayName = strings.TrimSpace(r.FormValue("display_name"))
		email = strings.TrimSpace(r.FormValue("email"))
		password = r.FormValue("password")
		confirmPassword = r.FormValue("confirm_password")
		hasConfirm = true
		rawWorkspace = strings.TrimSpace(r.FormValue("default_workspace"))
		rawNext = r.FormValue("next")
	}
	nextURL := SanitizeNextURL(rawNext)

	chosenWS := a.DefaultWorkspace()
	if rawWorkspace != "" {
		ws, err := store.NormalizeWorkspaceKind(rawWorkspace)
		if err != nil {
			if isJSON || wantsJSON(r) {
				httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的默认工作区类型"})
				return
			}
			a.serveRegisterPage(w, http.StatusBadRequest, "无效的默认工作区类型", username, displayName, email, string(chosenWS), nextURL)
			return
		}
		if store.IsPiWorkspace(ws) && !a.PiEnabled() {
			if isJSON || wantsJSON(r) {
				httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "当前节点未启用 Pi Agent 工作区"})
				return
			}
			a.serveRegisterPage(w, http.StatusBadRequest, "当前节点未启用 Pi Agent 工作区", username, displayName, email, string(store.WorkspaceDSH), nextURL)
			return
		}
		if store.IsSuperAgentWorkspace(ws) && !a.SuperAgentEnabled() {
			if isJSON || wantsJSON(r) {
				httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "当前节点未启用 SuperAgent 工作区"})
				return
			}
			a.serveRegisterPage(w, http.StatusBadRequest, "当前节点未启用 SuperAgent 工作区", username, displayName, email, string(store.WorkspaceDSH), nextURL)
			return
		}
		chosenWS = ws
	}

	respondErr := func(status int, msg string) {
		if isJSON || wantsJSON(r) {
			httputil.WriteJSON(w, status, map[string]any{"error": msg})
			return
		}
		a.serveRegisterPage(w, status, msg, username, displayName, email, string(chosenWS), nextURL)
	}

	if !a.AllowSelfRegistration() {
		respondErr(http.StatusForbidden, "当前已关闭自助注册，请联系管理员开通账号")
		return
	}
	if ok, retryAfter := a.AllowRegisterAttempt(r); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
		respondErr(http.StatusTooManyRequests, "注册请求过于频繁，请稍后再试")
		return
	}
	if err := ValidateUsername(username); err != nil {
		respondErr(http.StatusBadRequest, err.Error())
		return
	}
	if err := ValidateDisplayName(displayName); err != nil {
		respondErr(http.StatusBadRequest, err.Error())
		return
	}
	if err := ValidateEmail(email); err != nil {
		respondErr(http.StatusBadRequest, err.Error())
		return
	}
	if err := ValidatePassword(password); err != nil {
		respondErr(http.StatusBadRequest, err.Error())
		return
	}
	if hasConfirm && password != confirmPassword {
		respondErr(http.StatusBadRequest, "两次输入的密码不一致")
		return
	}

	// Pre-check username & tenant collisions before hashing or provisioning disk volumes.
	if _, err := a.store.GetUser(r.Context(), username); err == nil {
		respondErr(http.StatusConflict, "该用户名已被注册，请更换其他用户名")
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		respondErr(http.StatusInternalServerError, "注册失败，请稍后重试")
		return
	}
	if _, err := a.store.GetTenant(r.Context(), username); err == nil {
		respondErr(http.StatusConflict, "该用户名不可用，请更换其他用户名或联系管理员")
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		respondErr(http.StatusInternalServerError, "注册失败，请稍后重试")
		return
	}

	passwordHash, err := HashPassword(password)
	if err != nil {
		if errors.Is(err, ErrPasswordHashBusy) {
			respondErr(http.StatusServiceUnavailable, "注册服务繁忙，请稍后重试")
			return
		}
		respondErr(http.StatusInternalServerError, "密码加密失败，请稍后重试")
		return
	}

	tenantRec := store.TenantRecord{TenantID: username}
	var createdVolumePath string
	if a.buildTenantRecord != nil {
		tenantRec, err = a.buildTenantRecord(r.Context(), username)
		if err != nil {
			respondErr(http.StatusInternalServerError, "初始化租户空间失败，请稍后重试")
			return
		}
		createdVolumePath = strings.TrimSpace(tenantRec.VolumePath)
	}

	user, err := a.store.CreateUserWithTenant(r.Context(), store.UserRecord{
		Username:             username,
		DisplayName:          displayName,
		Email:                email,
		PasswordHash:         passwordHash,
		DefaultWorkspace:     string(chosenWS),
		PiRoamSharingEnabled: false,
		Status:               store.UserActive,
	}, tenantRec, false)
	if err != nil {
		if createdVolumePath != "" && !errors.Is(err, store.ErrTenantAlreadyExists) {
			_ = os.RemoveAll(createdVolumePath)
		}
		if errors.Is(err, store.ErrUserAlreadyExists) {
			respondErr(http.StatusConflict, "该用户名已被注册，请更换其他用户名")
			return
		}
		if errors.Is(err, store.ErrTenantAlreadyExists) {
			respondErr(http.StatusConflict, "该用户名不可用，请更换其他用户名或联系管理员")
			return
		}
		respondErr(http.StatusInternalServerError, "注册失败，请稍后重试")
		return
	}

	rawToken, sess, err := a.CreateUserSession(r.Context(), user.Username, r.UserAgent(), a.ClientIP(r), false)
	if err != nil {
		respondErr(http.StatusInternalServerError, "注册成功但创建会话失败，请前往登录页登录")
		return
	}
	_ = a.store.TouchUserLastLogin(r.Context(), user.Username, time.Now().UTC())
	a.ClearWorkspaceSelectionOnLogin(w, nextURL)
	a.SetSessionCookie(w, rawToken, sess.ExpiresAt)

	dest := a.postLoginRedirect(user.Username, user.DefaultWorkspace, nextURL, false)
	if isJSON || wantsJSON(r) {
		httputil.WriteJSON(w, http.StatusCreated, map[string]any{
			"registered":       true,
			"username":         user.Username,
			"defaultWorkspace": store.NormalizeWorkspaceKindOrDefault(user.DefaultWorkspace),
			"redirect":         dest,
		})
		return
	}
	http.Redirect(w, r, dest, http.StatusFound)
}

// HandleLogout revokes the current session on POST /auth/logout (with CSRF protection)
// and serves a safe confirmation page on GET /auth/logout to prevent cross-site logout CSRF.
func (a *Authenticator) HandleLogout(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		a.handleLogoutPage(w, r)
	case http.MethodPost:
		a.requireSameOrigin(a.handleLogoutSubmit)(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *Authenticator) handleLogoutPage(w http.ResponseWriter, _ *http.Request) {
	a.serveLogoutConfirmPage(w)
}

func (a *Authenticator) handleLogoutSubmit(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(SessionCookieName); err == nil && strings.TrimSpace(cookie.Value) != "" && a.store != nil {
		_ = a.store.DeleteSessionByHash(r.Context(), HashSessionToken(strings.TrimSpace(cookie.Value)))
	}
	a.ClearSessionCookie(w)
	if wantsJSON(r) {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"loggedOut": true})
		return
	}
	http.Redirect(w, r, "/auth/login", http.StatusFound)
}
