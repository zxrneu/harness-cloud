package admin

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

//go:generate npm --prefix frontend run build
//go:embed assets/index.html assets/login.html assets/*.js assets/css/*.css
var adminAssets embed.FS

var (
	adminTokensCSS  []byte
	adminAssetETags map[string]string
)

func init() {
	raw, err := adminAssets.ReadFile("assets/css/tokens.css")
	if err != nil {
		panic("admin: missing embedded assets/css/tokens.css: " + err.Error())
	}
	adminTokensCSS = webassets.ComposeCSS(webassets.TokensCSS, raw)
	adminAssetETags = make(map[string]string, len(adminAssetContentTypes))
	for name := range adminAssetContentTypes {
		var data []byte
		if name == "css/tokens.css" {
			data = adminTokensCSS
		} else if b, rErr := adminAssets.ReadFile("assets/" + name); rErr == nil {
			data = b
		}
		if len(data) > 0 {
			sum := sha256.Sum256(data)
			adminAssetETags[name] = `"` + hex.EncodeToString(sum[:8]) + `"`
		}
	}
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
	auth.SetHTMLSecurityHeaders(w)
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
	auth.SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(rendered))
}

const adminLogoutConfirmHTML = `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <meta name="color-scheme" content="light dark" />
  <title>Harness Cloud — 退出管理控制台</title>
  <link rel="stylesheet" href="/auth/assets/auth.css" />
</head>
<body class="auth-body">
  <main class="auth-shell">
    <section class="auth-card" aria-labelledby="admin-logout-heading">
      <div class="auth-brand">
        <div>
          <h1 id="admin-logout-heading">退出管理控制台</h1>
          <p class="muted-text">确认退出当前管理员浏览器会话并吊销凭证？</p>
        </div>
      </div>
      <form method="POST" action="/admin/logout" style="display:flex;gap:0.75rem;">
        <a href="/admin" class="btn btn-secondary" style="flex:1;">取消</a>
        <button type="submit" class="btn btn-danger" style="flex:1;">确认退出</button>
      </form>
    </section>
  </main>
</body>
</html>`

func serveAdminLogoutConfirmPage(w http.ResponseWriter) {
	auth.SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(adminLogoutConfirmHTML))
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
	if etag := adminAssetETags[name]; etag != "" {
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
