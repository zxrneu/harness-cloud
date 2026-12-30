package auth

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/webassets"
)

//go:embed assets/login.html assets/register.html assets/logout.html assets/auth.css
var authAssets embed.FS

var (
	authStylesheet     []byte
	authStylesheetETag string
)

func init() {
	raw, err := authAssets.ReadFile("assets/auth.css")
	if err != nil {
		panic("auth: missing embedded assets/auth.css: " + err.Error())
	}
	authStylesheet = webassets.ComposeCSS(webassets.TokensCSS, raw)
	sum := sha256.Sum256(authStylesheet)
	authStylesheetETag = `"` + hex.EncodeToString(sum[:8]) + `"`
}

// SetHTMLSecurityHeaders sets standard anti-clickjacking, MIME-sniffing, and CSP headers on control-plane HTML pages.
func SetHTMLSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; font-src 'self' data:; base-uri 'self'; form-action 'self'; object-src 'none'; frame-ancestors 'none'")
}

func (a *Authenticator) serveLoginPage(w http.ResponseWriter, status int, errMsg, username, nextURL string) {
	raw, err := authAssets.ReadFile("assets/login.html")
	if err != nil {
		http.Error(w, "login ui unavailable", http.StatusInternalServerError)
		return
	}
	errBlock := ""
	if errMsg != "" {
		errBlock = `<div class="alert alert-danger" role="alert">` + html.EscapeString(errMsg) + `</div>`
	}
	registerLink := ""
	if a.AllowSelfRegistration() {
		href := "/auth/register"
		if nextURL != "" {
			href += "?next=" + url.QueryEscape(nextURL)
		}
		registerLink = `<div class="auth-footer">还没有账号？<a href="` + html.EscapeString(href) + `">立即注册</a></div>`
	}
	r := strings.NewReplacer(
		"{{ERROR_BLOCK}}", errBlock,
		"{{USERNAME}}", html.EscapeString(username),
		"{{NEXT_URL}}", html.EscapeString(nextURL),
		"{{REGISTER_FOOTER}}", registerLink,
	)
	SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(r.Replace(string(raw))))
}

func (a *Authenticator) serveRegisterPage(w http.ResponseWriter, status int, errMsg, username, displayName, email, defaultWorkspace, nextURL string) {
	raw, err := authAssets.ReadFile("assets/register.html")
	if err != nil {
		http.Error(w, "register ui unavailable", http.StatusInternalServerError)
		return
	}
	errBlock := ""
	if errMsg != "" {
		errBlock = `<div class="alert alert-danger" role="alert">` + html.EscapeString(errMsg) + `</div>`
	}
	loginHref := "/auth/login"
	if nextURL != "" {
		loginHref += "?next=" + url.QueryEscape(nextURL)
	}

	disabledBlock := ""
	formHiddenAttr := ""
	if !a.AllowSelfRegistration() {
		disabledBlock = `<div class="alert alert-warn" role="status">当前已关闭自助注册，请联系管理员为您开通账号。</div>`
		formHiddenAttr = "hidden"
	}

	workspaceField := ""
	if a.PiEnabled() || a.SuperAgentEnabled() {
		sel := func(val string) string {
			if val == defaultWorkspace {
				return " selected"
			}
			return ""
		}
		var opts strings.Builder
		opts.WriteString(`<option value="dsh"` + sel("dsh") + `>DeepSeek Harness（DSH）</option>`)
		if a.PiEnabled() {
			opts.WriteString(`<option value="pi-web"` + sel("pi-web") + `>Pi Agent · Pi Web</option>`)
			opts.WriteString(`<option value="pi-roam"` + sel("pi-roam") + `>Pi Agent · Pi Roam</option>`)
		}
		if a.SuperAgentEnabled() {
			opts.WriteString(`<option value="superagent"` + sel("superagent") + `>DeepSeek Super-agent</option>`)
		}
		workspaceField = `<div class="field">` +
			`<label for="default_workspace">默认工作区（注册后可随时切换）</label>` +
			`<select id="default_workspace" name="default_workspace">` +
			opts.String() +
			`</select>` +
			`<p class="field-hint">所有工作区共享同一账号与配额，可随时在悬浮球或个人工作台自由切换。</p>` +
			`</div>`
	}

	r := strings.NewReplacer(
		"{{ERROR_BLOCK}}", errBlock,
		"{{DISABLED_BLOCK}}", disabledBlock,
		"{{FORM_HIDDEN}}", formHiddenAttr,
		"{{USERNAME}}", html.EscapeString(username),
		"{{DISPLAY_NAME}}", html.EscapeString(displayName),
		"{{EMAIL}}", html.EscapeString(email),
		"{{WORKSPACE_FIELD}}", workspaceField,
		"{{NEXT_URL}}", html.EscapeString(nextURL),
		"{{LOGIN_HREF}}", html.EscapeString(loginHref),
	)
	SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(r.Replace(string(raw))))
}

func (a *Authenticator) serveLogoutConfirmPage(w http.ResponseWriter) {
	raw, err := authAssets.ReadFile("assets/logout.html")
	if err != nil {
		http.Error(w, "logout ui unavailable", http.StatusInternalServerError)
		return
	}
	SetHTMLSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// HandleAsset serves static stylesheet assets for /auth/* and /account pages.
func (a *Authenticator) HandleAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := r.PathValue("name")
	if name == "" {
		name = strings.TrimPrefix(r.URL.Path, "/auth/assets/")
	}
	var (
		data        []byte
		etag        string
		contentType string
	)
	switch name {
	case "auth.css":
		data = authStylesheet
		etag = authStylesheetETag
		contentType = "text/css; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", etag)
	if match := strings.TrimSpace(r.Header.Get("If-None-Match")); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}
