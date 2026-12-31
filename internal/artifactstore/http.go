package artifactstore

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

var artifactIDPattern = regexp.MustCompile(`^art_[a-zA-Z0-9_-]{8,128}$`)

type listArtifactsResponse struct {
	Artifacts []store.ArtifactRecord `json:"artifacts"`
}

// WritePromoteError maps artifactstore promotion errors to standardized HTTP status codes and APIError envelopes.
func WritePromoteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidArtifactPath), errors.Is(err, ErrArtifactNotRegular):
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
	case errors.Is(err, ErrArtifactSymlink), errors.Is(err, ErrArtifactForbidden):
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, err.Error())
	case errors.Is(err, ErrArtifactNotFound):
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, err.Error())
	case errors.Is(err, ErrArtifactQuotaExceeded):
		httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeDiskQuotaExceeded, err.Error())
	case errors.Is(err, ErrArtifactTooLarge):
		httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, err.Error())
	default:
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
	}
}

// ServeList handles GET /cloud-api/v1/me/artifacts without waking any tenant sandbox.
func (s *Store) ServeList(w http.ResponseWriter, r *http.Request, callerTenantID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	if err := auth.ValidateTenantID(callerTenantID); err != nil {
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, "invalid caller tenant")
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	items, err := s.store.ListArtifactsByTenant(r.Context(), callerTenantID, sessionID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to list artifacts")
		return
	}
	if items == nil {
		items = make([]store.ArtifactRecord, 0)
	}
	httputil.WriteJSON(w, http.StatusOK, listArtifactsResponse{Artifacts: items})
}

// ServeDownload handles GET /cloud-api/v1/me/artifacts/{artifactId} directly from out-of-sandbox storage
// (0 sandbox wake), enforcing strict cross-tenant 403 isolation and Content-Security-Policy: sandbox.
func (s *Store) ServeDownload(w http.ResponseWriter, r *http.Request, callerTenantID, artifactID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	if err := auth.ValidateTenantID(callerTenantID); err != nil {
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, "invalid caller tenant")
		return
	}
	artifactID = strings.TrimSpace(artifactID)
	if !artifactIDPattern.MatchString(artifactID) {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "artifact not found")
		return
	}

	rec, err := s.store.GetArtifact(r.Context(), artifactID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "artifact not found")
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to load artifact metadata")
		return
	}
	if rec.TenantID != callerTenantID {
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, "cross-tenant artifact access forbidden")
		return
	}

	tenantDir := filepath.Join(s.dataDir, "artifacts", rec.TenantID)
	dirInfo, err := os.Lstat(tenantDir)
	if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "artifact blob missing")
		return
	}
	tenantRoot, err := os.OpenRoot(tenantDir)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "artifact blob missing")
		return
	}
	defer tenantRoot.Close()

	blobInfo, err := tenantRoot.Lstat(rec.ArtifactID)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "artifact blob missing")
		return
	}
	if blobInfo.Mode()&os.ModeSymlink != 0 || !blobInfo.Mode().IsRegular() {
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, "artifact blob failed integrity check")
		return
	}

	f, err := tenantRoot.OpenFile(rec.ArtifactID, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "artifact blob missing")
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "artifact blob missing")
		return
	}

	ct := strings.TrimSpace(rec.MimeType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	dispMode := "inline"
	if r.URL.Query().Get("download") == "1" || strings.EqualFold(r.URL.Query().Get("download"), "true") {
		dispMode = "attachment"
	}

	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
	if rec.SHA256 != "" {
		w.Header().Set("ETag", `"`+rec.SHA256+`"`)
	}
	w.Header().Set("Content-Disposition", formatContentDisposition(dispMode, rec.Filename))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, f)
	}
}

func formatContentDisposition(mode, filename string) string {
	clean := strings.ReplaceAll(strings.ReplaceAll(path.Base(filename), "\r", ""), "\n", "")
	clean = strings.ReplaceAll(clean, "\"", "_")
	if clean == "" || clean == "." || clean == "/" {
		clean = "artifact"
	}
	asciiFallback := strings.Map(func(r rune) rune {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';' {
			return r
		}
		return '_'
	}, clean)
	return fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`, mode, asciiFallback, url.PathEscape(clean))
}
