package admin

import (
	"embed"
	"html"
	"net/http"
	"strings"

	"github.com/deepseek-ai/dsh-cloud/internal/webassets"
)

//go:generate npm --prefix frontend run build
//go:embed assets/index.html assets/login.html assets/*.js assets/css/*.css
var adminAssets embed.FS

var adminTokensCSS []byte

func init() {
	raw, err := adminAssets.ReadFile("assets/css/tokens.css")
	if err != nil {
		panic("admin: missing embedded assets/css/tokens.css: " + err.Error())
	}
	adminTokensCSS = webassets.ComposeCSS(webassets.TokensCSS, raw)
}

// adminAssetContentTypes is the explicit allowlist of static assets served under /admin/assets/.
var adminAssetContentTypes = map[string]string{
	"css/tokens.css":    "text/css; charset=utf-8",
	"css/layout.css":    "text/css; charset=utf-8",
	"css/config.css":    "text/css; charset=utf-8",
	"css/llm.css":       "text/css; charset=utf-8",
	"css/instances.css": "text/css; charset=utf-8",

	"app.js":             "text/javascript; charset=utf-8",
	"format.js":          "text/javascript; charset=utf-8",
	"dom.js":             "text/javascript; charset=utf-8",
	"config_schema.js":   "text/javascript; charset=utf-8",
	"config_view.js":     "text/javascript; charset=utf-8",
	"llm_model.js":       "text/javascript; charset=utf-8",
	"llm_view.js":        "text/javascript; charset=utf-8",
	"instances_model.js": "text/javascript; charset=utf-8",
	"instance_drawer.js": "text/javascript; charset=utf-8",
	"instance_modals.js": "text/javascript; charset=utf-8",
	"instances.js":       "text/javascript; charset=utf-8",
	"users.js":           "text/javascript; charset=utf-8",
}

func serveAdminPage(w http.ResponseWriter, adminUser string) {
	raw, err := adminAssets.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, "admin ui unavailable", http.StatusInternalServerError)
		return
	}
	rendered := strings.ReplaceAll(string(raw), "{{ADMIN_USER}}", html.EscapeString(adminUser))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(rendered))
}

func serveAdminLoginPage(w http.ResponseWriter, status int, errMsg string) {
	raw, err := adminAssets.ReadFile("assets/login.html")
	if err != nil {
		http.Error(w, "admin login ui unavailable", http.StatusInternalServerError)
		return
	}
	errBlock := ""
	if errMsg != "" {
		errBlock = `<div class="alert alert-danger" role="alert">` + html.EscapeString(errMsg) + `</div>`
	}
	rendered := strings.ReplaceAll(string(raw), "{{ERROR_BLOCK}}", errBlock)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(rendered))
}

func (h *Handler) handleAdminAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("path")
	if name == "" {
		name = strings.TrimPrefix(r.URL.Path, "/admin/assets/")
	}
	contentType, ok := adminAssetContentTypes[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	var (
		data []byte
		err  error
	)
	if name == "css/tokens.css" {
		data = adminTokensCSS
	} else {
		data, err = adminAssets.ReadFile("assets/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}
