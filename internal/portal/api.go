package portal

import (
	"archive/tar"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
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
		maxImportBytes = 512 * 1024 * 1024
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
	return 512 * 1024 * 1024
}

// Register mounts /account and all /cloud-api/v1/me/* routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/account", h.handleAccountPage)
	mux.HandleFunc("/cloud-api/v1/me/profile", h.handleProfile)
	mux.HandleFunc("/cloud-api/v1/me/password", h.handleChangePassword)
	mux.HandleFunc("/cloud-api/v1/me/sessions", h.handleSessionsRoot)
	mux.HandleFunc("/cloud-api/v1/me/sessions/", h.handleSessionItem)
	mux.HandleFunc("/cloud-api/v1/me/logout-all", h.handleLogoutAll)
	mux.HandleFunc("/cloud-api/v1/me/status", h.handleStatus)
	mux.HandleFunc("/cloud-api/v1/me/disk-usage", h.handleDiskUsage)
	mux.HandleFunc("/cloud-api/v1/me/logs", h.handleLogs)
	mux.HandleFunc("/cloud-api/v1/me/start", h.handleStart)
	mux.HandleFunc("/cloud-api/v1/me/stop", h.handleStop)
	mux.HandleFunc("/cloud-api/v1/me/restart", h.handleRestart)
	mux.HandleFunc("/cloud-api/v1/me/dsh-home/export", h.handleExportHome)
	mux.HandleFunc("/cloud-api/v1/me/dsh-home/import", h.handleImportHome)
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

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, err := h.auth.AuthenticateRequest(r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	status, err := h.manager.Status(r.Context(), principal.TenantID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	status.MaxImportArchiveBytes = h.importLimit()
	writeJSON(w, http.StatusOK, meStatusView{
		TenantStatus:  status,
		AllowUserLogs: h.allowUserLogs.Load(),
	})
}

func (h *Handler) handleDiskUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, err := h.auth.AuthenticateRequest(r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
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
	writeJSON(w, http.StatusOK, meDiskUsageView{
		TenantID:   usage.TenantID,
		UsedBytes:  usage.UsedBytes,
		FileCount:  usage.FileCount,
		QuotaBytes: usage.QuotaBytes,
		Exists:     usage.Exists,
		ComputedAt: usage.ComputedAt,
	})
}

func (h *Handler) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, err := h.auth.AuthenticateRequest(r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if principal.MustChangePassword {
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}
	if !h.allowUserLogs.Load() {
		writeJSON(w, http.StatusForbidden, map[string]any{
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
	writeJSON(w, http.StatusOK, logs)
}

func (h *Handler) handleStart(w http.ResponseWriter, r *http.Request) {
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
	if principal.MustChangePassword {
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}
	if _, err := h.manager.EnsureRunning(r.Context(), principal.TenantID); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	status, _ := h.manager.Status(r.Context(), principal.TenantID)
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) handleStop(w http.ResponseWriter, r *http.Request) {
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
	if principal.MustChangePassword {
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}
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
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) handleRestart(w http.ResponseWriter, r *http.Request) {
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
	if principal.MustChangePassword {
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}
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
	writeJSON(w, http.StatusOK, status)
}

// handleExportHome stops the tenant instance cleanly and streams a Desktop-compatible .dsh tar.gz archive.
func (h *Handler) handleExportHome(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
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
	if principal.MustChangePassword {
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}
	force := r.URL.Query().Get("force") == "1"
	headersWritten := false
	err = h.manager.WithQuiescedTenant(r.Context(), principal.TenantID, force, func(volumePath string) error {
		if archiver, ok := h.manager.Driver().(runtime.HomeArchiver); ok {
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "dsh-home-"+principal.TenantID+".tar.gz"))
			w.Header().Set("Cache-Control", "no-store")
			headersWritten = true
			return archiver.ExportDshHome(r.Context(), principal.TenantID, w)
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
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "dsh-home-"+principal.TenantID+".tar.gz"))
		w.Header().Set("Cache-Control", "no-store")
		headersWritten = true
		return archiveDshHome(dshHome, w)
	})
	if err != nil && !headersWritten {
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
func (h *Handler) handleImportHome(w http.ResponseWriter, r *http.Request) {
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
	if principal.MustChangePassword {
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}
	force := r.URL.Query().Get("force") == "1"
	limit := h.importLimit()
	r.Body = http.MaxBytesReader(w, r.Body, limit)

	err = h.manager.WithQuiescedTenant(r.Context(), principal.TenantID, force, func(volumePath string) error {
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
		if errors.Is(err, errInvalidArchive) || errors.Is(err, runtime.ErrInvalidArchive) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"imported": true, "tenantId": principal.TenantID})
}

var errInvalidArchive = errors.New("invalid archive")

const maxImportEntries = 50000

func archiveDshHome(dshHome string, dst io.Writer) error {
	gz := gzip.NewWriter(dst)
	tw := tar.NewWriter(gz)

	walkErr := filepath.Walk(dshHome, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dshHome, path)
		if err != nil || rel == "." {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		// Exclude rebuildable cache and platform-specific node_modules from portable $DSH_HOME archives.
		if slashRel == "cache" || strings.HasPrefix(slashRel, "cache/") ||
			strings.Contains("/"+slashRel+"/", "/node_modules/") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Export only regular files and directories; skip symlinks, sockets, FIFOs, and device nodes.
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = slashRel
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if walkErr != nil {
		_ = tw.Close()
		_ = gz.Close()
		return walkErr
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return err
	}
	return gz.Close()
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

	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip stream: %v", errInvalidArchive, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var totalBytes int64
	entryCount := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: invalid tar stream: %v", errInvalidArchive, err)
		}
		entryCount++
		if entryCount > maxImportEntries {
			return fmt.Errorf("%w: archive exceeds maximum entry count (%d)", errInvalidArchive, maxImportEntries)
		}
		// Reject symlinks, hardlinks, and device nodes to prevent container escape.
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("%w: unsupported archive entry type %d for %q", errInvalidArchive, hdr.Typeflag, hdr.Name)
		}
		clean := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if clean == "." || clean == "" {
			continue
		}
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: illegal path %q", errInvalidArchive, hdr.Name)
		}
		target := filepath.Join(stageDir, clean)
		if !strings.HasPrefix(target, stageDir+string(filepath.Separator)) {
			return fmt.Errorf("%w: path escapes target root %q", errInvalidArchive, hdr.Name)
		}
		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if hdr.Size < 0 || hdr.Size > maxUncompressedBytes-totalBytes {
			return fmt.Errorf("%w: uncompressed size exceeds limit", errInvalidArchive)
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(tr, maxUncompressedBytes-totalBytes+1))
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		totalBytes += n
		if totalBytes > maxUncompressedBytes {
			return fmt.Errorf("%w: uncompressed size exceeds limit", errInvalidArchive)
		}
	}

	liveDir := filepath.Join(volumePath, ".dsh")
	backupDir := filepath.Join(volumePath, fmt.Sprintf(".dsh.bak.%d", time.Now().UTC().UnixNano()))
	hadBackup := false
	if _, err := os.Stat(liveDir); err == nil {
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

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
