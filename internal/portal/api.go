package portal

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// Handler exposes authenticated per-tenant lifecycle controls and Desktop-compatible $DSH_HOME / Pi Home export/import.
type Handler struct {
	auth                    *auth.Authenticator
	manager                 *orchestrator.Manager
	maxImportBytes          atomic.Int64
	maxWorkspaceUploadBytes atomic.Int64
	allowUserLogs           atomic.Bool
}

// NewHandler creates the self-service /cloud-api/v1/me/* HTTP handler.
func NewHandler(a *auth.Authenticator, m *orchestrator.Manager, maxImportBytes int64) *Handler {
	if maxImportBytes <= 0 {
		maxImportBytes = runtime.DefaultMaxUncompressedBytes
	}
	h := &Handler{
		auth:    a,
		manager: m,
	}
	h.maxImportBytes.Store(maxImportBytes)
	h.maxWorkspaceUploadBytes.Store(defaultWorkspaceUploadLimitBytes)
	h.allowUserLogs.Store(true)
	return h
}

// SetMaxImportBytes hot-updates the maximum allowed archive import size.
func (h *Handler) SetMaxImportBytes(limit int64) {
	if limit > 0 {
		h.maxImportBytes.Store(limit)
	}
}

// SetMaxWorkspaceUploadBytes hot-updates the maximum per-file workspace upload size.
func (h *Handler) SetMaxWorkspaceUploadBytes(limit int64) {
	if limit > 0 {
		h.maxWorkspaceUploadBytes.Store(limit)
	}
}

// SetAllowUserLogs hot-updates whether tenants may inspect their own sanitized instance logs.
func (h *Handler) SetAllowUserLogs(enabled bool) {
	h.allowUserLogs.Store(enabled)
}

func (h *Handler) importLimit() int64 {
	if v := h.maxImportBytes.Load(); v > 0 {
		return v
	}
	return runtime.DefaultMaxUncompressedBytes
}

func parseAgentQuery(r *http.Request) (store.AgentType, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("agent"))
	if raw == "" {
		return store.AgentDSH, nil
	}
	return store.NormalizeAgentType(raw)
}

type authOpts struct {
	renew                   bool
	csrf                    bool
	blockMustChangePassword bool
}

// withUser enforces the route's CSRF, session authentication (sliding vs non-sliding),
// and MustChangePassword policies before invoking next.
func (h *Handler) withUser(opts authOpts, next func(http.ResponseWriter, *http.Request, auth.Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.csrf && h.auth.IsCrossSiteRequest(r) {
			httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeCSRFBlocked, "cross-site request rejected")
			return
		}
		var (
			principal auth.Principal
			err       error
		)
		if opts.renew {
			principal, err = h.auth.AuthenticateRequestAndRenew(w, r)
		} else {
			principal, err = h.auth.AuthenticateRequest(r)
		}
		if err != nil {
			httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, "authentication required")
			return
		}
		if opts.blockMustChangePassword && principal.MustChangePassword {
			httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodePasswordChangeRequired, "password change required")
			return
		}
		next(w, r, principal)
	}
}

func methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if allow != "" {
			w.Header().Set("Allow", allow)
		}
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
	}
}

// Register mounts /account, /account/assets/*, and all /cloud-api/v1/me/* routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	// Account workbench UI (redirects to /auth/login on missing/expired session; GET also matches HEAD).
	mux.HandleFunc("GET /account", h.handleAccountPage)
	// Public static CSS/JS assets for the /account UI (no session cookie required, matching /auth/assets/ and /admin/assets/).
	mux.HandleFunc("GET /account/assets/{name}", h.handleAccountAsset)

	// Self-service account & session management (sliding renewal; permitted while MustChangePassword=true).
	mux.HandleFunc("GET /cloud-api/v1/me/profile", h.withUser(authOpts{renew: true}, h.handleGetProfile))
	mux.HandleFunc("PATCH /cloud-api/v1/me/profile", h.withUser(authOpts{renew: true, csrf: true}, h.handleUpdateProfile))
	mux.HandleFunc("POST /cloud-api/v1/me/password", h.withUser(authOpts{renew: true, csrf: true}, h.handleChangePassword))
	mux.HandleFunc("GET /cloud-api/v1/me/sessions", h.withUser(authOpts{renew: true}, h.handleListSessions))
	mux.HandleFunc("POST /cloud-api/v1/me/sessions/revoke-others", h.withUser(authOpts{renew: true, csrf: true}, h.handleRevokeOtherSessions))
	mux.HandleFunc("DELETE /cloud-api/v1/me/sessions/revoke-others", methodNotAllowed(http.MethodPost))
	mux.HandleFunc("DELETE /cloud-api/v1/me/sessions/{sessionId}", h.withUser(authOpts{renew: true, csrf: true}, h.handleDeleteSession))
	mux.HandleFunc("POST /cloud-api/v1/me/logout-all", h.withUser(authOpts{renew: true, csrf: true}, h.handleLogoutAll))

	// Passive polling / read-only diagnostics (non-sliding AuthenticateRequest so background polls do not extend sessions).
	mux.HandleFunc("GET /cloud-api/v1/me/status", h.withUser(authOpts{}, h.handleStatus))
	mux.HandleFunc("GET /cloud-api/v1/me/disk-usage", h.withUser(authOpts{}, h.handleDiskUsage))
	mux.HandleFunc("GET /cloud-api/v1/me/logs", h.withUser(authOpts{blockMustChangePassword: true}, h.handleLogs))

	// Workspace lifecycle & $DSH_HOME / Pi Home backup/restore (sliding renewal + CSRF + blocked until password changed).
	// GET export enforces CSRF even on GET because it quiesces/stops the tenant instance;
	// HEAD is explicitly rejected with 405 so Go 1.23 GET->HEAD matching cannot trigger a quiesce.
	mux.HandleFunc("POST /cloud-api/v1/me/start", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleStart))
	mux.HandleFunc("POST /cloud-api/v1/me/stop", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleStop))
	mux.HandleFunc("POST /cloud-api/v1/me/restart", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleRestart))
	mux.HandleFunc("GET /cloud-api/v1/me/dsh-home/export", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleExportHome))
	mux.HandleFunc("HEAD /cloud-api/v1/me/dsh-home/export", methodNotAllowed(http.MethodGet))
	mux.HandleFunc("POST /cloud-api/v1/me/dsh-home/import", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleImportHome))
	mux.HandleFunc("GET /cloud-api/v1/me/pi-home/export", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleExportPiHome))
	mux.HandleFunc("HEAD /cloud-api/v1/me/pi-home/export", methodNotAllowed(http.MethodGet))
	mux.HandleFunc("POST /cloud-api/v1/me/pi-home/import", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleImportPiHome))
	mux.HandleFunc("GET /cloud-api/v1/me/superagent-home/export", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleExportSuperAgentHome))
	mux.HandleFunc("HEAD /cloud-api/v1/me/superagent-home/export", methodNotAllowed(http.MethodGet))
	mux.HandleFunc("POST /cloud-api/v1/me/superagent-home/import", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleImportSuperAgentHome))

	// Owner-only Super-agent lifecycle, webhook verification settings, and collaborator allowlist APIs.
	mux.HandleFunc("GET /cloud-api/v1/me/superagent/settings", h.withUser(authOpts{renew: true, blockMustChangePassword: true}, h.handleGetSuperAgentSettings))
	mux.HandleFunc("PUT /cloud-api/v1/me/superagent/settings", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleUpdateSuperAgentSettings))
	mux.HandleFunc("GET /cloud-api/v1/me/superagent/collaborators", h.withUser(authOpts{renew: true, blockMustChangePassword: true}, h.handleListSuperAgentCollaborators))
	mux.HandleFunc("POST /cloud-api/v1/me/superagent/collaborators", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleUpsertSuperAgentCollaborator))
	mux.HandleFunc("DELETE /cloud-api/v1/me/superagent/collaborators/{username}", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleRemoveSuperAgentCollaborator))

	// Standalone widescreen workspace file manager UI and public static assets.
	mux.HandleFunc("GET /files", h.handleFilesPage)
	mux.HandleFunc("GET /files/assets/{name}", h.handleFilesAsset)

	// App Port Preview discovery, URL resolution, and revocable share links.
	mux.HandleFunc("GET /cloud-api/v1/me/ports", h.withUser(authOpts{blockMustChangePassword: true}, h.handleListPorts))
	mux.HandleFunc("POST /cloud-api/v1/me/ports/resolve", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleResolvePort))
	mux.HandleFunc("GET /cloud-api/v1/me/preview-shares", h.withUser(authOpts{blockMustChangePassword: true}, h.handleListPreviewShares))
	mux.HandleFunc("POST /cloud-api/v1/me/preview-shares", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleCreatePreviewShare))
	mux.HandleFunc("DELETE /cloud-api/v1/me/preview-shares/{shareId}", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleRevokePreviewShare))

	// Sleep-safe /workspace file manager APIs.
	mux.HandleFunc("GET /cloud-api/v1/me/files", h.withUser(authOpts{renew: true, blockMustChangePassword: true}, h.handleListWorkspaceFiles))
	mux.HandleFunc("POST /cloud-api/v1/me/files/mkdir", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleMkdirWorkspaceFile))
	mux.HandleFunc("POST /cloud-api/v1/me/files/upload", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleUploadWorkspaceFiles))
	mux.HandleFunc("GET /cloud-api/v1/me/files/download", h.withUser(authOpts{renew: true, blockMustChangePassword: true}, h.handleDownloadWorkspaceFile))
	mux.HandleFunc("GET /cloud-api/v1/me/files/download-zip", h.withUser(authOpts{renew: true, blockMustChangePassword: true}, h.handleDownloadWorkspaceZip))
	mux.HandleFunc("POST /cloud-api/v1/me/files/download-zip", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleDownloadWorkspaceZip))
	mux.HandleFunc("POST /cloud-api/v1/me/files/extract", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleExtractWorkspaceArchive))
	mux.HandleFunc("POST /cloud-api/v1/me/files/rename", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleRenameWorkspaceFile))
	mux.HandleFunc("POST /cloud-api/v1/me/files/delete", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleDeleteWorkspaceFiles))
}

type meStatusView struct {
	orchestrator.TenantStatus
	AllowUserLogs     bool                           `json:"allowUserLogs"`
	PiEnabled         bool                           `json:"piEnabled"`
	SuperAgentEnabled bool                           `json:"superAgentEnabled"`
	DefaultWorkspace  store.WorkspaceKind            `json:"defaultWorkspace"`
	Workspaces        map[string]store.InstanceState `json:"workspaces,omitempty"`
}

type meDiskUsageView struct {
	TenantID   string    `json:"tenantId"`
	AgentType  string    `json:"agentType,omitempty"`
	UsedBytes  int64     `json:"usedBytes"`
	FileCount  int       `json:"fileCount"`
	QuotaBytes int64     `json:"quotaBytes"`
	Exists     bool      `json:"exists"`
	ComputedAt time.Time `json:"computedAt"`
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	piAvail := h.manager.PiAvailable()
	saAvail := h.manager.SuperAgentAvailable()
	if agent == store.AgentPi && !piAvail {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !saAvail {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	status, err := h.manager.StatusForAgent(r.Context(), principal.TenantID, agent)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	status.MaxImportArchiveBytes = h.importLimit()
	defWS := principal.DefaultWorkspace
	if defWS == "" {
		defWS = store.NormalizeWorkspaceKindOrDefault(h.manager.ConfigSnapshot().DefaultWorkspace)
	}
	if store.IsPiWorkspace(defWS) && !piAvail {
		defWS = store.WorkspaceDSH
	}
	if store.IsSuperAgentWorkspace(defWS) && !saAvail {
		defWS = store.WorkspaceDSH
	}
	workspaces := map[string]store.InstanceState{
		string(store.AgentDSH): store.StateStopped,
	}
	if agent == store.AgentDSH {
		workspaces[string(store.AgentDSH)] = status.State
	} else if _, running := h.manager.GetRunningForAgent(principal.TenantID, store.AgentDSH); running {
		workspaces[string(store.AgentDSH)] = store.StateRunning
	}
	if piAvail {
		if agent == store.AgentPi {
			workspaces[string(store.AgentPi)] = status.State
		} else if _, running := h.manager.GetRunningForAgent(principal.TenantID, store.AgentPi); running {
			workspaces[string(store.AgentPi)] = store.StateRunning
		} else {
			workspaces[string(store.AgentPi)] = store.StateStopped
		}
	}
	if saAvail {
		if agent == store.AgentSuperAgent {
			workspaces[string(store.AgentSuperAgent)] = status.State
		} else if _, running := h.manager.GetRunningForAgent(principal.TenantID, store.AgentSuperAgent); running {
			workspaces[string(store.AgentSuperAgent)] = store.StateRunning
		} else {
			workspaces[string(store.AgentSuperAgent)] = store.StateStopped
		}
	}
	httputil.WriteJSON(w, http.StatusOK, meStatusView{
		TenantStatus:      status,
		AllowUserLogs:     h.allowUserLogs.Load(),
		PiEnabled:         piAvail,
		SuperAgentEnabled: saAvail,
		DefaultWorkspace:  defWS,
		Workspaces:        workspaces,
	})
}

func (h *Handler) handleDiskUsage(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	// Ensure the tenant and agent instance row exist without triggering an unnecessary live guest HTTP probe.
	if _, err := h.manager.EnsureTenantRecordForAgent(r.Context(), principal.TenantID, agent); err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	usage, err := h.manager.ComputeDiskUsageForAgent(r.Context(), principal.TenantID, string(agent))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant workspace not initialized")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, meDiskUsageView{
		TenantID:   usage.TenantID,
		AgentType:  usage.AgentType,
		UsedBytes:  usage.UsedBytes,
		FileCount:  usage.FileCount,
		QuotaBytes: usage.QuotaBytes,
		Exists:     usage.Exists,
		ComputedAt: usage.ComputedAt,
	})
}

func (h *Handler) handleLogs(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	if !h.allowUserLogs.Load() {
		httputil.WriteJSON(w, http.StatusForbidden, map[string]any{
			"code":     httputil.ErrCodeForbidden,
			"error":    "管理员已关闭用户自助日志查看功能",
			"disabled": true,
		})
		return
	}
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	tail := 200
	if rawTail := strings.TrimSpace(r.URL.Query().Get("tail")); rawTail != "" {
		parsed, parseErr := strconv.Atoi(rawTail)
		if parseErr != nil || parsed <= 0 {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid tail parameter")
			return
		}
		tail = parsed
	}
	// Ensure tenant exists cleanly before reading logs without triggering an extra guest probe.
	if _, err := h.manager.EnsureTenantRecordForAgent(r.Context(), principal.TenantID, agent); err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	logs, err := h.manager.ReadInstanceLogsForAgent(r.Context(), principal.TenantID, agent, tail)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "tenant workspace not initialized")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	cfgSnap := h.manager.ConfigSnapshot()
	logs.Logs = httputil.SanitizeLogs(logs.Logs, cfgSnap.DataDir, cfgSnap.HostDataDir)
	httputil.WriteJSON(w, http.StatusOK, logs)
}

func (h *Handler) handleStart(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	if _, err := h.manager.EnsureRunningForAgent(r.Context(), principal.TenantID, agent); err != nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
		return
	}
	status, _ := h.manager.StatusForAgent(r.Context(), principal.TenantID, agent)
	httputil.WriteJSON(w, http.StatusOK, status)
}

func (h *Handler) handleStop(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	force := r.URL.Query().Get("force") == "1"
	if err := h.manager.StopInstanceForAgent(r.Context(), principal.TenantID, agent, force); err != nil {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	status, _ := h.manager.StatusForAgent(r.Context(), principal.TenantID, agent)
	httputil.WriteJSON(w, http.StatusOK, status)
}

func (h *Handler) handleRestart(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	force := r.URL.Query().Get("force") == "1"
	if err := h.manager.StopInstanceForAgent(r.Context(), principal.TenantID, agent, force); err != nil {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	if _, err := h.manager.EnsureRunningForAgent(r.Context(), principal.TenantID, agent); err != nil {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())
		return
	}
	status, _ := h.manager.StatusForAgent(r.Context(), principal.TenantID, agent)
	httputil.WriteJSON(w, http.StatusOK, status)
}

// lazyArchiveWriter defers setting download response headers until the first byte of the
// archive stream is actually written, allowing pre-write export failures to return proper HTTP error codes.
type lazyArchiveWriter struct {
	w        http.ResponseWriter
	filename string
	wrote    bool
}

func (lw *lazyArchiveWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !lw.wrote {
		lw.w.Header().Set("Content-Type", "application/gzip")
		lw.w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", lw.filename))
		lw.w.Header().Set("Cache-Control", "no-store")
		lw.wrote = true
	}
	return lw.w.Write(p)
}

// handleExportHome stops the tenant instance cleanly and streams a Desktop-compatible .dsh (or .pi when ?agent=pi) tar.gz archive.
func (h *Handler) handleExportHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	h.exportAgentHome(w, r, principal, agent)
}

func (h *Handler) handleExportPiHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	h.exportAgentHome(w, r, principal, store.AgentPi)
}

func (h *Handler) handleExportSuperAgentHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	h.exportAgentHome(w, r, principal, store.AgentSuperAgent)
}

func (h *Handler) exportAgentHome(w http.ResponseWriter, r *http.Request, principal auth.Principal, agent store.AgentType) {
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	force := r.URL.Query().Get("force") == "1"
	dotDir := ".dsh"
	filenamePrefix := "dsh-home-"
	switch agent {
	case store.AgentPi:
		dotDir = ".pi"
		filenamePrefix = "pi-home-"
	case store.AgentSuperAgent:
		dotDir = ".dsh"
		filenamePrefix = "superagent-home-"
	}
	lw := &lazyArchiveWriter{
		w:        w,
		filename: filenamePrefix + principal.TenantID + ".tar.gz",
	}
	err := h.manager.WithQuiescedTenantForAgent(r.Context(), principal.TenantID, agent, force, func(volumePath string) error {
		if agent == store.AgentDSH {
			if archiver, ok := h.manager.Driver().(runtime.HomeArchiver); ok {
				return archiver.ExportDshHome(r.Context(), principal.TenantID, lw)
			}
		}
		targetHome := filepath.Join(volumePath, dotDir)
		if fi, statErr := os.Lstat(targetHome); statErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to export symlinked %s directory", dotDir)
			}
			if !fi.IsDir() {
				return fmt.Errorf("%s path is not a directory", dotDir)
			}
		} else if errors.Is(statErr, os.ErrNotExist) {
			if err := os.MkdirAll(targetHome, 0o700); err != nil {
				return err
			}
		} else {
			return statErr
		}
		return archiveDshHome(targetHome, lw)
	})
	if err != nil && !lw.wrote {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrTenantMaintenanceBusy) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeMaintenanceInProgress, "工作区正在执行其他维护操作，请稍后重试")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
	}
}

var errDiskQuotaExceeded = errors.New("import would exceed tenant disk quota")

// handleImportHome stops the tenant instance, validates a Desktop ~/.dsh (or ~/.pi when ?agent=pi) tar.gz archive, and swaps it atomically.
func (h *Handler) handleImportHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	agent, err := parseAgentQuery(r)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	h.importAgentHome(w, r, principal, agent)
}

func (h *Handler) handleImportPiHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	h.importAgentHome(w, r, principal, store.AgentPi)
}

func (h *Handler) handleImportSuperAgentHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	h.importAgentHome(w, r, principal, store.AgentSuperAgent)
}

func (h *Handler) importAgentHome(w http.ResponseWriter, r *http.Request, principal auth.Principal, agent store.AgentType) {
	if agent == store.AgentPi && !h.manager.PiAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodePiUnavailable, "pi agent is unavailable on this node")
		return
	}
	if agent == store.AgentSuperAgent && !h.manager.SuperAgentAvailable() {
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeSuperAgentUnavailable, "super-agent is unavailable on this node")
		return
	}
	force := r.URL.Query().Get("force") == "1"
	limit := h.importLimit()
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dotDir := ".dsh"
	if agent == store.AgentPi {
		dotDir = ".pi"
	}

	var diskQuotaBytes int64
	err := h.manager.WithQuiescedTenantForAgent(r.Context(), principal.TenantID, agent, force, func(volumePath string) error {
		var otherBytes int64
		if usage, uErr := h.manager.ComputeDiskUsageForAgent(r.Context(), principal.TenantID, "all"); uErr == nil && usage.QuotaBytes > 0 {
			diskQuotaBytes = usage.QuotaBytes
			existingDotBytes := dirRegularSize(filepath.Join(volumePath, dotDir))
			if usage.UsedBytes > existingDotBytes {
				otherBytes = usage.UsedBytes - existingDotBytes
			}
			if otherBytes >= diskQuotaBytes {
				return errDiskQuotaExceeded
			}
		}
		if agent == store.AgentDSH {
			if archiver, ok := h.manager.Driver().(runtime.HomeArchiver); ok {
				effLimit := limit
				if diskQuotaBytes > 0 {
					if rem := diskQuotaBytes - otherBytes; rem < effLimit {
						effLimit = rem
					}
				}
				return archiver.ImportDshHome(r.Context(), principal.TenantID, r.Body, effLimit)
			}
		}
		return replaceAgentHomeFromTarGz(volumePath, dotDir, r.Body, limit, diskQuotaBytes, otherBytes)
	})
	if err != nil {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
			return
		}
		if errors.Is(err, orchestrator.ErrTenantMaintenanceBusy) {
			httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeMaintenanceInProgress, "工作区正在执行其他维护操作，请稍后重试")
			return
		}
		if errors.Is(err, errDiskQuotaExceeded) {
			httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeDiskQuotaExceeded, fmt.Sprintf("导入后磁盘占用将超过租户配额（%d MiB）", diskQuotaBytes/(1024*1024)))
			return
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, fmt.Sprintf("上传归档体积超过限制（最大 %d MiB）", limit/(1024*1024)))
			return
		}
		if errors.Is(err, runtime.ErrInvalidArchive) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		slog.Default().Error("portal: import agent home archive failed", "tenant", principal.TenantID, "agent", agent, "error", err)
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, fmt.Sprintf("failed to import %s archive", dotDir))
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"imported": true, "tenantId": principal.TenantID, "agentType": agent})
}

func archiveDshHome(dshHome string, dst io.Writer) error {
	return runtime.ArchiveDir(dshHome, dst, func(slashRel string, _ os.FileInfo) bool {
		// Exclude rebuildable cache and platform-specific node_modules from portable home archives.
		return slashRel == "cache" || strings.HasPrefix(slashRel, "cache/") ||
			strings.Contains("/"+slashRel+"/", "/node_modules/")
	})
}

func dirRegularSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if fi, infoErr := d.Info(); infoErr == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func replaceAgentHomeFromTarGz(volumePath, dotDir string, src io.Reader, maxUncompressedBytes, diskQuotaBytes, otherUsedBytes int64) error {
	stageDir, err := os.MkdirTemp(volumePath, dotDir+"-import-*")
	if err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if err := runtime.ExtractTarGz(stageDir, src, maxUncompressedBytes); err != nil {
		return err
	}
	if diskQuotaBytes > 0 {
		extractedBytes := dirRegularSize(stageDir)
		if otherUsedBytes+extractedBytes > diskQuotaBytes {
			return errDiskQuotaExceeded
		}
	}
	if dotDir == ".pi" {
		_ = os.MkdirAll(filepath.Join(stageDir, "agent"), 0o700)
	}
	if os.Getuid() == 0 {
		matchVolumeOwnershipNoFollow(volumePath, stageDir)
	}

	liveDir := filepath.Join(volumePath, dotDir)
	backupDir := filepath.Join(volumePath, fmt.Sprintf("%s.bak.%d", dotDir, time.Now().UTC().UnixNano()))
	hadBackup := false
	if _, err := os.Lstat(liveDir); err == nil {
		if err := os.Rename(liveDir, backupDir); err != nil {
			return fmt.Errorf("backup existing %s: %w", dotDir, err)
		}
		hadBackup = true
	}
	if err := os.Rename(stageDir, liveDir); err != nil {
		// Best-effort rollback of previous directory on swap failure.
		if hadBackup {
			_ = os.Rename(backupDir, liveDir)
		}
		return fmt.Errorf("activate imported %s: %w", dotDir, err)
	}
	success = true
	if hadBackup {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

// matchVolumeOwnershipNoFollow recursively Lchowns extracted .dsh files/dirs to match
// volumePath's owner when the control plane runs as UID 0 (e.g. rootful Podman/Docker containers
// running guests as 1000:1000). Symlinks are skipped and never followed.
func matchVolumeOwnershipNoFollow(volumePath, targetDir string) {
	fi, err := os.Lstat(volumePath)
	if err != nil {
		return
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid == 0 && st.Gid == 0) {
		return
	}
	lchownTreeNoFollow(targetDir, int(st.Uid), int(st.Gid))
}

func lchownTreeNoFollow(root string, uid, gid int) {
	fi, err := os.Lstat(root)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return
	}
	_ = os.Lchown(root, uid, gid)
	if !fi.IsDir() {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		lchownTreeNoFollow(filepath.Join(root, entry.Name()), uid, gid)
	}
}
