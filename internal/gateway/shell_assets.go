package gateway

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/deepseek-ai/dsh-cloud/internal/webassets"
)

//go:embed assets/workspace-shell.css
var workspaceShellCSSRaw []byte

//go:embed assets/workspace-shell.html
var workspaceShellHTMLRaw []byte

//go:embed assets/workspace-shell.js
var workspaceShellJSRaw []byte

var (
	workspaceShellJS      []byte
	workspaceShellVersion string
	workspaceShellETag    string
)

func init() {
	composed, err := composeWorkspaceShell(
		webassets.CloudCommonJS,
		workspaceShellCSSRaw,
		workspaceShellHTMLRaw,
		workspaceShellJSRaw,
	)
	if err != nil {
		panic("gateway: compose workspace shell: " + err.Error())
	}
	workspaceShellJS = composed
	sum := sha256.Sum256(composed)
	workspaceShellVersion = hex.EncodeToString(sum[:6])
	workspaceShellETag = `"` + workspaceShellVersion + `"`
}

// composeWorkspaceShell wraps shared helpers, Shadow DOM CSS/HTML, and shell logic
// into a single classic IIFE so the host page receives one CSP-safe script with zero
// global leaks onto window/globalThis.
func composeWorkspaceShell(commonJS, cssRaw, htmlRaw, shellJS []byte) ([]byte, error) {
	cssJSON, err := json.Marshal(string(cssRaw))
	if err != nil {
		return nil, err
	}
	htmlJSON, err := json.Marshal(string(htmlRaw))
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	buf.Grow(len(commonJS) + len(cssJSON) + len(htmlJSON) + len(shellJS) + 256)
	buf.WriteString("(function () {\n'use strict';\n")
	buf.WriteString("const __common = (function () {\n  const module = { exports: {} };\n  const exports = module.exports;\n")
	buf.Write(commonJS)
	buf.WriteString("\n  return module.exports;\n})();\n")
	buf.WriteString("const __styles = ")
	buf.Write(cssJSON)
	buf.WriteString(";\n")
	buf.WriteString("const __templateHTML = ")
	buf.Write(htmlJSON)
	buf.WriteString(";\n")
	buf.Write(shellJS)
	buf.WriteString("\ninitDshCloudShell(__common, __styles, __templateHTML);\n})();\n")
	return buf.Bytes(), nil
}

const (
	workspaceShellAssetPath = "/cloud-assets/workspace-shell.js"
	workspaceShellScriptID  = "dsh-cloud-shell-script"
	maxHTMLInjectBytes      = 2 << 20 // 2 MiB safety cap for HTML buffering
)

// RegisterAssets mounts the gateway's embedded static assets (such as the workspace shell script) on mux.
func (p *Proxy) RegisterAssets(mux *http.ServeMux) {
	mux.HandleFunc(workspaceShellAssetPath, handleWorkspaceShellAsset)
}

func handleWorkspaceShellAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", workspaceShellETag)
	if r.URL.Query().Get("v") == workspaceShellVersion {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if matchesETag(r.Header.Get("If-None-Match"), workspaceShellETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(workspaceShellJS)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(workspaceShellJS)
}

func matchesETag(ifNoneMatch, etag string) bool {
	if strings.TrimSpace(ifNoneMatch) == "" {
		return false
	}
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}
	target := strings.TrimPrefix(etag, "W/")
	for _, part := range strings.Split(ifNoneMatch, ",") {
		cand := strings.TrimSpace(part)
		cand = strings.TrimPrefix(cand, "W/")
		if cand == target {
			return true
		}
	}
	return false
}

// shouldAttemptShellInjection determines whether a proxied request is a top-level browser HTML navigation
// eligible for unobtrusive workspace shell script injection.
func shouldAttemptShellInjection(r *http.Request, strippedPath string) bool {
	if r.Method != http.MethodGet || !wantsHTML(r) {
		return false
	}
	// Skip JSON/RPC API routes, internal probes, and obvious static asset paths.
	if strings.HasPrefix(strippedPath, "/api/") ||
		strings.HasPrefix(strippedPath, "/_dsh_cloud/") ||
		strings.HasPrefix(strippedPath, "/assets/") ||
		strings.HasPrefix(strippedPath, "/static/") {
		return false
	}
	ext := strings.ToLower(path.Ext(strippedPath))
	if ext != "" && ext != ".html" && ext != ".htm" {
		return false
	}
	return true
}

// maybeInjectWorkspaceShell appends the deferred Shadow DOM workspace shell script to 200 OK HTML
// documents without modifying upstream deepseek-harness code. Non-HTML, download, oversized, or
// unsupported-encoding responses are passed through completely untouched.
func maybeInjectWorkspaceShell(resp *http.Response, tenantID string) error {
	if resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
		return nil
	}
	ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if ct == "" {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "text/html") {
		return nil
	}
	if cd := strings.ToLower(resp.Header.Get("Content-Disposition")); strings.Contains(cd, "attachment") {
		return nil
	}

	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	var reader io.Reader = resp.Body
	decompressed := false
	var gzReader *gzip.Reader
	switch enc {
	case "", "identity":
	case "gzip":
		var headerPeek bytes.Buffer
		origBody := resp.Body
		gzReader, err = gzip.NewReader(io.TeeReader(origBody, &headerPeek))
		if err != nil {
			// Restore consumed bytes so malformed gzip passes through untouched without truncation.
			resp.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(headerPeek.Bytes()), origBody),
				Closer: origBody,
			}
			return nil
		}
		reader = gzReader
		decompressed = true
	default:
		// Unsupported content encoding (e.g. br/zstd); leave untouched.
		return nil
	}

	limited := io.LimitReader(reader, maxHTMLInjectBytes+1)
	buf, readErr := io.ReadAll(limited)
	if readErr != nil {
		if gzReader != nil {
			_ = gzReader.Close()
		}
		return readErr
	}
	if len(buf) > maxHTMLInjectBytes {
		// Oversized HTML document: re-stitch stream and skip injection cleanly.
		origBody := resp.Body
		if decompressed {
			resp.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(buf), gzReader),
				Closer: multiCloser{gzReader, origBody},
			}
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("Content-Length")
			resp.ContentLength = -1
		} else {
			resp.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(buf), origBody),
				Closer: origBody,
			}
		}
		return nil
	}
	if gzReader != nil {
		_ = gzReader.Close()
	}
	_ = resp.Body.Close()

	var out []byte
	if bytes.Contains(buf, []byte(workspaceShellScriptID)) {
		out = buf
	} else {
		tag := []byte(fmt.Sprintf(
			`<script id="%s" src="%s?v=%s" data-tenant="%s" defer></script>`,
			workspaceShellScriptID,
			workspaceShellAssetPath,
			workspaceShellVersion,
			html.EscapeString(tenantID),
		))
		out = injectBeforeClosingTag(buf, tag)
		relaxCSPForSameOriginScript(resp.Header)
	}

	resp.Body = io.NopCloser(bytes.NewReader(out))
	resp.ContentLength = int64(len(out))
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	resp.Header.Del("ETag")
	if decompressed {
		resp.Header.Del("Content-Encoding")
	}
	return nil
}

type multiCloser []io.Closer

func (mc multiCloser) Close() error {
	var first error
	for _, c := range mc {
		if c == nil {
			continue
		}
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func injectBeforeClosingTag(doc, snippet []byte) []byte {
	lower := bytes.ToLower(doc)
	idx := bytes.LastIndex(lower, []byte("</body>"))
	if idx < 0 {
		idx = bytes.LastIndex(lower, []byte("</html>"))
	}
	if idx < 0 {
		out := make([]byte, 0, len(doc)+len(snippet)+1)
		out = append(out, doc...)
		out = append(out, '\n')
		out = append(out, snippet...)
		return out
	}
	out := make([]byte, 0, len(doc)+len(snippet)+1)
	out = append(out, doc[:idx]...)
	out = append(out, snippet...)
	out = append(out, '\n')
	out = append(out, doc[idx:]...)
	return out
}

// relaxCSPForSameOriginScript ensures an upstream CSP with a restrictive script-src or default-src
// still allows loading the same-origin /cloud-assets/workspace-shell.js script.
func relaxCSPForSameOriginScript(h http.Header) {
	vals := h.Values("Content-Security-Policy")
	if len(vals) == 0 {
		return
	}
	updated := make([]string, 0, len(vals))
	changed := false
	for _, policy := range vals {
		parts := strings.Split(policy, ";")
		policyChanged := false
		hasScriptDir := false
		defaultBlocksSelf := false
		for i, rawDir := range parts {
			dir := strings.TrimSpace(rawDir)
			if dir == "" {
				continue
			}
			tokens := strings.Fields(dir)
			name := strings.ToLower(tokens[0])
			switch name {
			case "script-src", "script-src-elem":
				hasScriptDir = true
				if relaxed, didChange := addSelfToCSPDirective(tokens); didChange {
					parts[i] = strings.Join(relaxed, " ")
					policyChanged = true
				}
			case "default-src":
				if !cspTokensAllowSelf(tokens[1:]) {
					defaultBlocksSelf = true
				}
			}
		}
		if !hasScriptDir && defaultBlocksSelf {
			parts = append(parts, "script-src 'self'")
			policyChanged = true
		}
		if policyChanged {
			changed = true
			cleanParts := make([]string, 0, len(parts))
			for _, p := range parts {
				if t := strings.TrimSpace(p); t != "" {
					cleanParts = append(cleanParts, t)
				}
			}
			updated = append(updated, strings.Join(cleanParts, "; "))
		} else {
			updated = append(updated, policy)
		}
	}
	if changed {
		h.Del("Content-Security-Policy")
		for _, v := range updated {
			h.Add("Content-Security-Policy", v)
		}
	}
}

func cspTokensAllowSelf(sources []string) bool {
	for _, tok := range sources {
		lower := strings.ToLower(tok)
		if lower == "'self'" || lower == "*" {
			return true
		}
	}
	return false
}

func addSelfToCSPDirective(tokens []string) ([]string, bool) {
	if cspTokensAllowSelf(tokens[1:]) {
		return tokens, false
	}
	out := make([]string, 0, len(tokens)+1)
	out = append(out, tokens[0])
	for _, tok := range tokens[1:] {
		if strings.EqualFold(tok, "'none'") {
			// 'none' cannot coexist with 'self' in a valid CSP directive.
			continue
		}
		out = append(out, tok)
	}
	out = append(out, "'self'")
	return out, true
}
