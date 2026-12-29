package portal

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/webassets"
)

//go:embed assets/files.html assets/files.css assets/files.js
var filesAssets embed.FS

type filesStaticAsset struct {
	contentType string
	embedPath   string
	bytes       []byte
}

var filesStaticAssets = map[string]filesStaticAsset{
	"files.css":             {contentType: "text/css; charset=utf-8", embedPath: "assets/files.css"},
	"cloud-common.js":       {contentType: "text/javascript; charset=utf-8", bytes: webassets.CloudCommonJS},
	"workspace-files-ui.js": {contentType: "text/javascript; charset=utf-8", bytes: webassets.WorkspaceFilesUIJS},
	"files.js":              {contentType: "text/javascript; charset=utf-8", embedPath: "assets/files.js"},
}

var filesAssetETags map[string]string

func init() {
	filesAssetETags = make(map[string]string, len(filesStaticAssets))
	for name, asset := range filesStaticAssets {
		data := asset.bytes
		if data == nil {
			if b, err := filesAssets.ReadFile(asset.embedPath); err == nil {
				data = b
			}
		}
		if len(data) > 0 {
			sum := sha256.Sum256(data)
			filesAssetETags[name] = `"` + hex.EncodeToString(sum[:8]) + `"`
		}
	}
}

func (h *Handler) handleFilesPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	principal, err := h.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		loginTarget := "/auth/login"
		if next := auth.SanitizeNextURL(r.URL.RequestURI()); next != "" {
			loginTarget += "?next=" + url.QueryEscape(next)
		}
		http.Redirect(w, r, loginTarget, http.StatusFound)
		return
	}
	if principal.MustChangePassword {
		http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
		return
	}
	raw, err := filesAssets.ReadFile("assets/files.html")
	if err != nil {
		http.Error(w, "files ui unavailable", http.StatusInternalServerError)
		return
	}
	rendered := strings.ReplaceAll(string(raw), "{{USERNAME}}", html.EscapeString(principal.TenantID))
	auth.SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(rendered))
	}
}

func (h *Handler) handleFilesAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := r.PathValue("name")
	if name == "" {
		name = strings.TrimPrefix(r.URL.Path, "/files/assets/")
	}
	asset, ok := filesStaticAssets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data := asset.bytes
	if data == nil {
		var err error
		data, err = filesAssets.ReadFile(asset.embedPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if etag := filesAssetETags[name]; etag != "" {
		w.Header().Set("ETag", etag)
		if match := strings.TrimSpace(r.Header.Get("If-None-Match")); match != "" && match == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}
