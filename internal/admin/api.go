package admin

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// Handler serves /admin UI, /cloud-api/v1/admin/config*, and /cloud-api/v1/admin/llm/* REST endpoints.
type Handler struct {
	auth       *auth.Authenticator
	store      *store.Store
	llmProxy   *llmproxy.Proxy
	manager    *orchestrator.Manager
	runtimeCfg *config.RuntimeStore
	client     *http.Client
}

// NewHandler creates the admin management handler.
func NewHandler(a *auth.Authenticator, st *store.Store, lp *llmproxy.Proxy, mgr *orchestrator.Manager) *Handler {
	return &Handler{
		auth:     a,
		store:    st,
		llmProxy: lp,
		manager:  mgr,
		client: &http.Client{
			Timeout: 6 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// SetRuntimeConfig attaches the live dynamic runtime configuration store to the admin handler.
func (h *Handler) SetRuntimeConfig(rc *config.RuntimeStore) {
	h.runtimeCfg = rc
}

// Register mounts admin UI, static assets, dedicated admin login/logout, and API routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	// Admin UI, static assets, and login/logout (exact /admin/{$} prevents swallowing unknown /admin/* paths).
	mux.HandleFunc("GET /admin", h.handleAdminPage)
	mux.HandleFunc("GET /admin/{$}", h.handleAdminPage)
	mux.HandleFunc("GET /admin/login", h.handleAdminLoginPage)
	mux.HandleFunc("POST /admin/login", h.handleAdminLoginSubmit)
	mux.HandleFunc("GET /admin/logout", h.handleAdminLogout)
	mux.HandleFunc("POST /admin/logout", h.handleAdminLogout)
	mux.HandleFunc("GET /admin/assets/{path...}", h.handleAdminAsset)

	// Dynamic runtime configuration API.
	mux.HandleFunc("GET /cloud-api/v1/admin/config", h.requireAdmin(h.requireRuntimeCfg(h.handleGetAdminConfig)))
	mux.HandleFunc("PUT /cloud-api/v1/admin/config", h.requireAdminMutate(h.requireRuntimeCfg(h.handleUpdateAdminConfig)))
	mux.HandleFunc("POST /cloud-api/v1/admin/config/reload", h.requireAdminMutate(h.requireRuntimeCfg(h.handleAdminConfigReload)))
	mux.HandleFunc("POST /cloud-api/v1/admin/config/reset", h.requireAdminMutate(h.requireRuntimeCfg(h.handleAdminConfigReset)))

	// Tenant instance management API.
	mux.HandleFunc("GET /cloud-api/v1/admin/instances", h.requireAdmin(h.requireManager(h.handleListInstances)))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances", h.requireAdminMutate(h.requireManager(h.handleCreateTenant)))
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}", h.requireAdmin(h.requireManager(h.withTenantID(h.handleGetInstance))))
	mux.HandleFunc("DELETE /cloud-api/v1/admin/instances/{tenantId}", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleDeleteTenant))))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances/{tenantId}/start", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleStartInstance))))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances/{tenantId}/stop", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleStopInstance))))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances/{tenantId}/restart", h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleRestartInstance))))
	updateQuotas := h.requireAdminMutate(h.requireManager(h.withTenantID(h.handleUpdateTenantQuotas)))
	mux.HandleFunc("PATCH /cloud-api/v1/admin/instances/{tenantId}/quotas", updateQuotas)
	mux.HandleFunc("PUT /cloud-api/v1/admin/instances/{tenantId}/quotas", updateQuotas)
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}/disk-usage", h.requireAdmin(h.requireManager(h.withTenantID(h.handleInstanceDiskUsage))))
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}/logs", h.requireAdmin(h.requireManager(h.withTenantID(h.handleInstanceLogs))))
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}/superagent/settings", h.requireAdmin(h.requireStore(h.requireManager(h.withTenantID(h.handleAdminGetSuperAgentSettings)))))
	mux.HandleFunc("PUT /cloud-api/v1/admin/instances/{tenantId}/superagent/settings", h.requireAdminMutate(h.requireStore(h.requireManager(h.withTenantID(h.handleAdminUpdateSuperAgentSettings)))))
	mux.HandleFunc("GET /cloud-api/v1/admin/instances/{tenantId}/superagent/collaborators", h.requireAdmin(h.requireStore(h.requireManager(h.withTenantID(h.handleAdminListSuperAgentCollaborators)))))
	mux.HandleFunc("POST /cloud-api/v1/admin/instances/{tenantId}/superagent/collaborators", h.requireAdminMutate(h.requireStore(h.requireManager(h.withTenantID(h.handleAdminUpsertSuperAgentCollaborator)))))
	mux.HandleFunc("DELETE /cloud-api/v1/admin/instances/{tenantId}/superagent/collaborators/{username}", h.requireAdminMutate(h.requireStore(h.requireManager(h.withTenantID(h.handleAdminRemoveSuperAgentCollaborator)))))

	// User management API.
	mux.HandleFunc("GET /cloud-api/v1/admin/users", h.requireAdmin(h.requireStore(h.handleListUsers)))
	mux.HandleFunc("POST /cloud-api/v1/admin/users", h.requireAdminMutate(h.requireStore(h.handleCreateUser)))
	mux.HandleFunc("PATCH /cloud-api/v1/admin/users/{username}", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleUpdateUser))))
	mux.HandleFunc("DELETE /cloud-api/v1/admin/users/{username}", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleDeleteUser))))
	mux.HandleFunc("POST /cloud-api/v1/admin/users/{username}/reset-password", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleResetUserPassword))))
	mux.HandleFunc("POST /cloud-api/v1/admin/users/{username}/revoke-sessions", h.requireAdminMutate(h.requireStore(h.withUsername(h.handleRevokeUserSessions))))

	// Unified LLM catalog & proxy management API.
	mux.HandleFunc("GET /cloud-api/v1/admin/llm/providers", h.requireAdmin(h.requireStore(h.handleListProviders)))
	mux.HandleFunc("PUT /cloud-api/v1/admin/llm/providers/{providerId}", h.requireAdminMutate(h.requireStore(h.withProviderID(h.handleUpsertProvider))))
	mux.HandleFunc("DELETE /cloud-api/v1/admin/llm/providers/{providerId}", h.requireAdminMutate(h.requireStore(h.withProviderID(h.handleDeleteProvider))))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/providers/{providerId}/test", h.requireAdminMutate(h.requireStore(h.withProviderID(h.handleTestProvider))))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/export", h.requireAdminMutate(h.requireStore(h.handleExportLLMProviders)))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/import", h.requireAdminMutate(h.requireStore(h.handleImportLLMProviders)))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/discover-models", h.requireAdminMutate(h.requireStore(h.handleDiscoverModels)))
	mux.HandleFunc("POST /cloud-api/v1/admin/llm/refresh-instances", h.requireAdminMutate(h.requireManager(h.handleRefreshInstances)))
}

func (h *Handler) handleAdminLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, _, err := h.auth.AuthenticateAdminAndRenew(w, r); err == nil {
		http.Redirect(w, r, "/admin", http.StatusFound)
		return
	}
	serveAdminLoginPage(w, http.StatusOK, "")
}

func (h *Handler) handleAdminLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if h.auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	isJSON := strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json")
	if ok, retryAfter := h.auth.AllowAdminLoginAttempt(r); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())))
		if isJSON {
			httputil.WriteAPIError(w, http.StatusTooManyRequests, httputil.ErrCodeRateLimited, "管理员登录尝试过于频繁，请稍后再试")
			return
		}
		serveAdminLoginPage(w, http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
		return
	}
	var username, password string
	if isJSON {
		var body struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := httputil.DecodeJSON(w, r, 16<<10, &body); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json")
			return
		}
		username, password = body.Username, body.Password
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if err := r.ParseForm(); err != nil {
			serveAdminLoginPage(w, http.StatusBadRequest, "表单解析失败")
			return
		}
		username = r.FormValue("username")
		password = r.FormValue("password")
	}
	if !h.auth.VerifyAdminCredentials(username, password) {
		if isJSON {
			httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "invalid admin username or password")
			return
		}
		serveAdminLoginPage(w, http.StatusUnauthorized, "管理员账号或密码错误")
		return
	}
	tok, exp, err := h.auth.CreateAdminSession(r.Context(), strings.TrimSpace(username), r.UserAgent(), h.auth.ClientIP(r))
	if err != nil {
		if isJSON {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to issue admin session")
			return
		}
		http.Error(w, "failed to issue admin session", http.StatusInternalServerError)
		return
	}
	h.auth.SetAdminCookie(w, tok, exp)
	if isJSON {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"authenticated": true, "username": strings.TrimSpace(username)})
		return
	}
	http.Redirect(w, r, "/admin", http.StatusFound)
}

func (h *Handler) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		serveAdminLogoutConfirmPage(w)
		return
	}
	if h.auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	h.auth.RevokeAdminSession(r.Context(), r)
	h.auth.ClearAdminCookie(w)
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

func (h *Handler) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	principal, _, err := h.auth.AuthenticateAdminAndRenew(w, r)
	if err != nil {
		http.Redirect(w, r, "/admin/login", http.StatusFound)
		return
	}
	serveAdminPage(w, principal.Subject)
}

func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:3] + "****" + key[len(key)-4:]
}
