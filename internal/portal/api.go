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

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/httputil"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
)

// Handler exposes authenticated per-tenant lifecycle controls and Desktop-compatible $DSH_HOME export/import.
type Handler struct {
	auth           *auth.Authenticator
	manager        *orchestrator.Manager
	maxImportBytes atomic.Int64
	allowUserLogs  atomic.Bool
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
	h.allowUserLogs.Store(true)
	return h
}

// SetMaxImportBytes hot-updates the maximum allowed $DSH_HOME import archive size.
func (h *Handler) SetMaxImportBytes(limit int64) {
	if limit > 0 {
		h.maxImportBytes.Store(limit)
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

type authOpts struct {
	renew                   bool
	csrf                    bool
	blockMustChangePassword bool
}

// withUser enforces the route's CSRF, session authentication (sliding vs non-sliding),
// and MustChangePassword policies before invoking next.
func (h *Handler) withUser(opts authOpts, next func(http.ResponseWriter, *http.Request, auth.Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if opts.csrf && auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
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
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if opts.blockMustChangePassword && principal.MustChangePassword {
			http.Error(w, "password change required", http.StatusForbidden)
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
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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

	// Workspace lifecycle & $DSH_HOME backup/restore (sliding renewal + CSRF + blocked until password changed).
	// GET /cloud-api/v1/me/dsh-home/export enforces CSRF even on GET because it quiesces/stops the tenant instance;
	// HEAD is explicitly rejected with 405 so Go 1.23 GET->HEAD matching cannot trigger a quiesce.
	mux.HandleFunc("POST /cloud-api/v1/me/start", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleStart))
	mux.HandleFunc("POST /cloud-api/v1/me/stop", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleStop))
	mux.HandleFunc("POST /cloud-api/v1/me/restart", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleRestart))
	mux.HandleFunc("GET /cloud-api/v1/me/dsh-home/export", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleExportHome))
	mux.HandleFunc("HEAD /cloud-api/v1/me/dsh-home/export", methodNotAllowed(http.MethodGet))
	mux.HandleFunc("POST /cloud-api/v1/me/dsh-home/import", h.withUser(authOpts{renew: true, csrf: true, blockMustChangePassword: true}, h.handleImportHome))
}

type meStatusView struct {
	orchestrator.TenantStatus
	AllowUserLogs bool `json:"allowUserLogs"`
}

type meDiskUsageView struct {
	TenantID   string    `json:"tenantId"`
	UsedBytes  int64     `json:"usedBytes"`
	FileCount  int       `json:"fileCount"`
	QuotaBytes int64     `json:"quotaBytes"`
	Exists     bool      `json:"exists"`
	ComputedAt time.Time `json:"computedAt"`
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	status, err := h.manager.Status(r.Context(), principal.TenantID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	status.MaxImportArchiveBytes = h.importLimit()
	httputil.WriteJSON(w, http.StatusOK, meStatusView{
		TenantStatus:  status,
		AllowUserLogs: h.allowUserLogs.Load(),
	})
}

func (h *Handler) handleDiskUsage(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	// Ensure the tenant row exists without triggering an unnecessary live guest HTTP probe.
	if _, err := h.manager.EnsureTenantRecord(r.Context(), principal.TenantID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	usage, err := h.manager.ComputeDiskUsage(r.Context(), principal.TenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant workspace not initialized", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, meDiskUsageView{
		TenantID:   usage.TenantID,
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
			"error":    "管理员已关闭用户自助日志查看功能",
			"disabled": true,
		})
		return
	}
	tail := 200
	if rawTail := strings.TrimSpace(r.URL.Query().Get("tail")); rawTail != "" {
		parsed, parseErr := strconv.Atoi(rawTail)
		if parseErr != nil || parsed <= 0 {
			http.Error(w, "invalid tail parameter", http.StatusBadRequest)
			return
		}
		tail = parsed
	}
	// Ensure tenant exists cleanly before reading logs without triggering an extra guest probe.
	if _, err := h.manager.EnsureTenantRecord(r.Context(), principal.TenantID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	logs, err := h.manager.ReadInstanceLogs(r.Context(), principal.TenantID, tail)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "tenant workspace not initialized", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	cfgSnap := h.manager.ConfigSnapshot()
	logs.Logs = sanitizeTenantLogs(logs.Logs, cfgSnap.DataDir, cfgSnap.HostDataDir)
	httputil.WriteJSON(w, http.StatusOK, logs)
}

func (h *Handler) handleStart(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	if _, err := h.manager.EnsureRunning(r.Context(), principal.TenantID); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	status, _ := h.manager.Status(r.Context(), principal.TenantID)
	httputil.WriteJSON(w, http.StatusOK, status)
}

func (h *Handler) handleStop(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	force := r.URL.Query().Get("force") == "1"
	if err := h.manager.StopInstance(r.Context(), principal.TenantID, force); err != nil {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	status, _ := h.manager.Status(r.Context(), principal.TenantID)
	httputil.WriteJSON(w, http.StatusOK, status)
}

func (h *Handler) handleRestart(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	force := r.URL.Query().Get("force") == "1"
	if err := h.manager.StopInstance(r.Context(), principal.TenantID, force); err != nil {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := h.manager.EnsureRunning(r.Context(), principal.TenantID); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	status, _ := h.manager.Status(r.Context(), principal.TenantID)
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

// handleExportHome stops the tenant instance cleanly and streams a Desktop-compatible .dsh tar.gz archive.
func (h *Handler) handleExportHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	force := r.URL.Query().Get("force") == "1"
	lw := &lazyArchiveWriter{
		w:        w,
		filename: "dsh-home-" + principal.TenantID + ".tar.gz",
	}
	err := h.manager.WithQuiescedTenant(r.Context(), principal.TenantID, force, func(volumePath string) error {
		if archiver, ok := h.manager.Driver().(runtime.HomeArchiver); ok {
			return archiver.ExportDshHome(r.Context(), principal.TenantID, lw)
		}
		dshHome := filepath.Join(volumePath, ".dsh")
		if fi, statErr := os.Lstat(dshHome); statErr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return errors.New("refusing to export symlinked .dsh directory")
			}
			if !fi.IsDir() {
				return errors.New(".dsh path is not a directory")
			}
		} else if errors.Is(statErr, os.ErrNotExist) {
			if err := os.MkdirAll(dshHome, 0o700); err != nil {
				return err
			}
		} else {
			return statErr
		}
		return archiveDshHome(dshHome, lw)
	})
	if err != nil && !lw.wrote {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if errors.Is(err, orchestrator.ErrTenantMaintenanceBusy) {
			http.Error(w, "工作区正在执行其他维护操作，请稍后重试", http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// handleImportHome stops the tenant instance, validates a Desktop ~/.dsh tar.gz archive, and swaps it atomically.
func (h *Handler) handleImportHome(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	force := r.URL.Query().Get("force") == "1"
	limit := h.importLimit()
	r.Body = http.MaxBytesReader(w, r.Body, limit)

	err := h.manager.WithQuiescedTenant(r.Context(), principal.TenantID, force, func(volumePath string) error {
		if archiver, ok := h.manager.Driver().(runtime.HomeArchiver); ok {
			return archiver.ImportDshHome(r.Context(), principal.TenantID, r.Body, limit)
		}
		return replaceDshHomeFromTarGz(volumePath, r.Body, limit)
	})
	if err != nil {
		if errors.Is(err, orchestrator.ErrActiveTasksBlockStop) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if errors.Is(err, orchestrator.ErrTenantMaintenanceBusy) {
			http.Error(w, "工作区正在执行其他维护操作，请稍后重试", http.StatusConflict)
			return
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, fmt.Sprintf("上传归档体积超过限制（最大 %d MiB）", limit/(1024*1024)), http.StatusRequestEntityTooLarge)
			return
		}
		if errors.Is(err, runtime.ErrInvalidArchive) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		slog.Default().Error("portal: import $DSH_HOME archive failed", "tenant", principal.TenantID, "error", err)
		http.Error(w, "failed to import $DSH_HOME archive", http.StatusInternalServerError)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"imported": true, "tenantId": principal.TenantID})
}

func archiveDshHome(dshHome string, dst io.Writer) error {
	return runtime.ArchiveDir(dshHome, dst, func(slashRel string, _ os.FileInfo) bool {
		// Exclude rebuildable cache and platform-specific node_modules from portable $DSH_HOME archives.
		return slashRel == "cache" || strings.HasPrefix(slashRel, "cache/") ||
			strings.Contains("/"+slashRel+"/", "/node_modules/")
	})
}

func replaceDshHomeFromTarGz(volumePath string, src io.Reader, maxUncompressedBytes int64) error {
	stageDir, err := os.MkdirTemp(volumePath, ".dsh-import-*")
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
	if os.Getuid() == 0 {
		matchVolumeOwnershipNoFollow(volumePath, stageDir)
	}

	liveDir := filepath.Join(volumePath, ".dsh")
	backupDir := filepath.Join(volumePath, fmt.Sprintf(".dsh.bak.%d", time.Now().UTC().UnixNano()))
	hadBackup := false
	if _, err := os.Lstat(liveDir); err == nil {
		if err := os.Rename(liveDir, backupDir); err != nil {
			return fmt.Errorf("backup existing .dsh: %w", err)
		}
		hadBackup = true
	}
	if err := os.Rename(stageDir, liveDir); err != nil {
		// Best-effort rollback of previous .dsh on swap failure.
		if hadBackup {
			_ = os.Rename(backupDir, liveDir)
		}
		return fmt.Errorf("activate imported .dsh: %w", err)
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
