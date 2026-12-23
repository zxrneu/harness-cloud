package admin

import (
	"embed"
	"html"
	"net/http"
	"strings"
)

//go:generate tsc -p frontend/tsconfig.json
//go:embed assets/index.html assets/login.html assets/*.js assets/css/*.css
var adminAssets embed.FS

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
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/admin/assets/")
	var assetPath, contentType string
	switch name {
	case "css/tokens.css", "css/layout.css", "css/config.css", "css/llm.css", "css/instances.css":
		assetPath = "assets/" + name
		contentType = "text/css; charset=utf-8"
	case "app.js", "instances.js", "users.js":
		assetPath = "assets/" + name
		contentType = "text/javascript; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	data, err := adminAssets.ReadFile(assetPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}
