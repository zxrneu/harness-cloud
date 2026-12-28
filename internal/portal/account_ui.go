package portal

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html"
	"net/http"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/webassets"
)

//go:embed assets/account.html assets/account.css assets/account.js assets/account-backup.js
var accountAssets embed.FS

type accountStaticAsset struct {
	contentType string
	embedPath   string // non-empty => read from accountAssets
	bytes       []byte // non-empty => serve pre-embedded shared slice
}

// accountStaticAssets is the explicit allowlist of public static assets served under /account/assets/.
// assets/account.html is intentionally excluded (served only via authenticated /account).
var accountStaticAssets = map[string]accountStaticAsset{
	"account.css":       {contentType: "text/css; charset=utf-8", embedPath: "assets/account.css"},
	"cloud-common.js":   {contentType: "text/javascript; charset=utf-8", bytes: webassets.CloudCommonJS},
	"account.js":        {contentType: "text/javascript; charset=utf-8", embedPath: "assets/account.js"},
	"account-backup.js": {contentType: "text/javascript; charset=utf-8", embedPath: "assets/account-backup.js"},
}

var accountAssetETags map[string]string

func init() {
	accountAssetETags = make(map[string]string, len(accountStaticAssets))
	for name, asset := range accountStaticAssets {
		data := asset.bytes
		if data == nil {
			if b, err := accountAssets.ReadFile(asset.embedPath); err == nil {
				data = b
			}
		}
		if len(data) > 0 {
			sum := sha256.Sum256(data)
			accountAssetETags[name] = `"` + hex.EncodeToString(sum[:8]) + `"`
		}
	}
}

func serveAccountPage(w http.ResponseWriter, username string) {
	raw, err := accountAssets.ReadFile("assets/account.html")
	if err != nil {
		http.Error(w, "account ui unavailable", http.StatusInternalServerError)
		return
	}
	rendered := strings.ReplaceAll(string(raw), "{{USERNAME}}", html.EscapeString(username))
	auth.SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(rendered))
}

func (h *Handler) handleAccountAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := r.PathValue("name")
	if name == "" {
		name = strings.TrimPrefix(r.URL.Path, "/account/assets/")
	}
	asset, ok := accountStaticAssets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data := asset.bytes
	if data == nil {
		var err error
		data, err = accountAssets.ReadFile(asset.embedPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if etag := accountAssetETags[name]; etag != "" {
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
