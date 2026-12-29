package portal

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/runtime"
)

const (
	defaultWorkspaceUploadLimitBytes int64 = 256 * 1024 * 1024
	maxFilesPerUploadRequest               = 500
)

type workspaceListResponse struct {
	Path               string                   `json:"path"`
	ShowHidden         bool                     `json:"showHidden"`
	Entries            []runtime.WorkspaceEntry `json:"entries"`
	DiskUsedBytes      int64                    `json:"diskUsedBytes"`
	DiskQuotaBytes     int64                    `json:"diskQuotaBytes"`
	MaxUploadFileBytes int64                    `json:"maxUploadFileBytes"`
	FilesSupported     bool                     `json:"filesSupported"`
}

type workspaceMkdirRequest struct {
	Path string `json:"path"`
}

type workspaceRenameRequest struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type workspaceDeleteRequest struct {
	Paths []string `json:"paths"`
}

type workspaceZipRequest struct {
	Paths []string `json:"paths"`
}

type workspaceExtractRequest struct {
	Path      string `json:"path"`
	TargetDir string `json:"targetDir,omitempty"`
	Conflict  string `json:"conflict,omitempty"`
}

type workspaceUploadResponse struct {
	Uploaded []runtime.SaveFileResult `json:"uploaded"`
}

func (h *Handler) maxUploadLimit() int64 {
	if v := h.maxWorkspaceUploadBytes.Load(); v > 0 {
		return v
	}
	return defaultWorkspaceUploadLimitBytes
}

func writeWorkspaceFSError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, runtime.ErrWorkspaceFilesUnsupported):
		httputil.WriteAPIError(w, http.StatusNotImplemented, httputil.ErrCodeServiceUnavailable, "workspace file operations are not supported by the active runtime driver")
	case errors.Is(err, runtime.ErrInvalidWorkspacePath), errors.Is(err, runtime.ErrUnsupportedArchive), errors.Is(err, runtime.ErrInvalidArchive):
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
	case errors.Is(err, runtime.ErrWorkspaceNotFound):
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, err.Error())
	case errors.Is(err, runtime.ErrWorkspaceConflict):
		httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())
	case errors.Is(err, runtime.ErrWorkspaceProtected), errors.Is(err, runtime.ErrWorkspaceSymlink):
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, err.Error())
	case errors.Is(err, runtime.ErrWorkspaceNotFile), errors.Is(err, runtime.ErrWorkspaceNotDir):
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
	case errors.Is(err, runtime.ErrWorkspaceFileTooBig):
		httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, err.Error())
	case errors.Is(err, runtime.ErrWorkspaceQuotaExceed):
		httputil.WriteAPIError(w, http.StatusInsufficientStorage, httputil.ErrCodeDiskQuotaExceeded, err.Error())
	case errors.Is(err, runtime.ErrWorkspaceZipTooBig):
		httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, err.Error())
	default:
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
	}
}

func formatAttachmentDisposition(filename string) string {
	clean := strings.ReplaceAll(strings.ReplaceAll(path.Base(filename), "\r", ""), "\n", "")
	clean = strings.ReplaceAll(clean, "\"", "_")
	if clean == "" || clean == "." || clean == "/" {
		clean = "download"
	}
	asciiFallback := strings.Map(func(r rune) rune {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';' {
			return r
		}
		return '_'
	}, clean)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, asciiFallback, url.PathEscape(clean))
}

func (h *Handler) handleListWorkspaceFiles(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	reqPath := r.URL.Query().Get("path")
	if strings.TrimSpace(reqPath) == "" {
		reqPath = "/default"
	}
	showHidden := r.URL.Query().Get("showHidden") == "1" || strings.EqualFold(r.URL.Query().Get("showHidden"), "true")

	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	dir, entries, err := wfs.ListDir(reqPath, showHidden)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	used, quota, _, _, _ := h.manager.WorkspaceDiskQuotaSnapshot(r.Context(), principal.TenantID)

	httputil.WriteJSON(w, http.StatusOK, workspaceListResponse{
		Path:               dir,
		ShowHidden:         showHidden,
		Entries:            entries,
		DiskUsedBytes:      used,
		DiskQuotaBytes:     quota,
		MaxUploadFileBytes: h.maxUploadLimit(),
		FilesSupported:     true,
	})
}

func (h *Handler) handleMkdirWorkspaceFile(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var req workspaceMkdirRequest
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	created, err := wfs.Mkdir(req.Path)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, map[string]any{"path": created})
}

func (h *Handler) handleUploadWorkspaceFiles(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	targetDirRaw := r.URL.Query().Get("path")
	if strings.TrimSpace(targetDirRaw) == "" {
		targetDirRaw = "/default"
	}
	targetDir, _, err := runtime.NormalizeWorkspacePath(targetDirRaw)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	policy, err := runtime.ParseConflictPolicy(r.URL.Query().Get("conflict"), runtime.ConflictFail)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}

	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	_, _, remainingQuota, enforceQuota, err := h.manager.WorkspaceDiskQuotaSnapshot(r.Context(), principal.TenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "expected multipart/form-data upload: "+err.Error())
		return
	}

	maxFile := h.maxUploadLimit()
	uploaded := make([]runtime.SaveFileResult, 0)
	pendingRelPath := ""
	totalParts := 0
	const maxMultipartPartsPerUpload = maxFilesPerUploadRequest * 3

	for {
		part, pErr := mr.NextPart()
		if errors.Is(pErr, io.EOF) {
			break
		}
		if pErr != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "read multipart upload: "+pErr.Error())
			return
		}
		totalParts++
		if totalParts > maxMultipartPartsPerUpload {
			_ = part.Close()
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "too many multipart sections in one upload request")
			return
		}
		formName := part.FormName()
		if formName == "relativePath" {
			rawRel, _ := io.ReadAll(io.LimitReader(part, 4096))
			_ = part.Close()
			pendingRelPath = strings.TrimSpace(string(rawRel))
			continue
		}
		if formName != "file" && formName != "files" {
			_ = part.Close()
			continue
		}
		if len(uploaded) >= maxFilesPerUploadRequest {
			_ = part.Close()
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, fmt.Sprintf("too many files in one upload batch (max %d)", maxFilesPerUploadRequest))
			return
		}

		relName := pendingRelPath
		pendingRelPath = ""
		if relName == "" {
			relName = strings.TrimSpace(part.FileName())
		}
		relName = strings.TrimLeft(relName, "/")
		if relName == "" {
			_ = part.Close()
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "uploaded file is missing a filename")
			return
		}

		destPath := "/" + relName
		if targetDir != "/" {
			destPath = targetDir + "/" + relName
		}

		saved, saveErr := wfs.SaveFile(destPath, part, runtime.SaveFileOptions{
			Conflict:            policy,
			MaxFileBytes:        maxFile,
			EnforceQuota:        enforceQuota,
			RemainingQuotaBytes: remainingQuota,
		})
		_ = part.Close()
		if saveErr != nil {
			writeWorkspaceFSError(w, saveErr)
			return
		}
		if enforceQuota {
			remainingQuota -= saved.Size - saved.ReplacedSize
			if remainingQuota < 0 {
				remainingQuota = 0
			}
		}
		uploaded = append(uploaded, saved)
	}

	if len(uploaded) == 0 {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "no files were provided in upload")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, workspaceUploadResponse{Uploaded: uploaded})
}

func (h *Handler) handleDownloadWorkspaceFile(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if reqPath == "" {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "path is required")
		return
	}
	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	f, entry, err := wfs.OpenFileForDownload(reqPath)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer f.Close()

	ct := mime.TypeByExtension(entry.Ext)
	if ct == "" || strings.HasPrefix(ct, "text/html") || strings.Contains(ct, "svg") || strings.Contains(ct, "javascript") {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", formatAttachmentDisposition(entry.Name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", entry.Size))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, f)
	}
}

func (h *Handler) handleDownloadWorkspaceZip(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var paths []string
	if r.Method == http.MethodPost {
		var req workspaceZipRequest
		if err := httputil.DecodeJSON(w, r, 128<<10, &req); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
			return
		}
		paths = req.Paths
	} else {
		p := strings.TrimSpace(r.URL.Query().Get("path"))
		if p != "" {
			paths = []string{p}
		}
	}
	if len(paths) == 0 {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "at least one path is required")
		return
	}

	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	// Pre-validate path syntax, existence, and symlink safety before writing HTTP 200 headers.
	if err := wfs.ValidateZipPaths(paths); err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	zipName := "workspace-files.zip"
	if len(paths) == 1 {
		if disp, _, nErr := runtime.NormalizeWorkspacePath(paths[0]); nErr == nil {
			if disp == "/" {
				zipName = "workspace.zip"
			} else {
				zipName = path.Base(disp) + ".zip"
			}
		}
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", formatAttachmentDisposition(zipName))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = wfs.WriteZip(paths, w)
}

func (h *Handler) handleExtractWorkspaceArchive(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var req workspaceExtractRequest
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	policy, err := runtime.ParseConflictPolicy(req.Conflict, runtime.ConflictRename)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}

	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	_, _, remainingQuota, enforceQuota, err := h.manager.WorkspaceDiskQuotaSnapshot(r.Context(), principal.TenantID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}

	res, err := wfs.ExtractArchive(req.Path, req.TargetDir, runtime.ExtractOptions{
		Conflict:            policy,
		MaxExtractBytes:     h.importLimit(),
		EnforceQuota:        enforceQuota,
		RemainingQuotaBytes: remainingQuota,
	})
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, res)
}

func (h *Handler) handleRenameWorkspaceFile(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var req workspaceRenameRequest
	if err := httputil.DecodeJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	newPath, err := wfs.Rename(req.From, req.To)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"path": newPath})
}

func (h *Handler) handleDeleteWorkspaceFiles(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	var req workspaceDeleteRequest
	if err := httputil.DecodeJSON(w, r, 128<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	wfs, err := h.manager.OpenWorkspaceFS(r.Context(), principal.TenantID)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	defer wfs.Close()

	deleted, err := wfs.Delete(req.Paths)
	if err != nil {
		writeWorkspaceFSError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}
