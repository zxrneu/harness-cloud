package gateway

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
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
	"sync/atomic"
	"time"

	"github.com/zxrneu/harness-cloud/internal/store"
	"github.com/zxrneu/harness-cloud/internal/webassets"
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
		webassets.WorkspaceFilesUIJS,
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
func composeWorkspaceShell(commonJS, filesUIJS, cssRaw, htmlRaw, shellJS []byte) ([]byte, error) {
	cssJSON, err := json.Marshal(string(cssRaw))
	if err != nil {
		return nil, err
	}
	htmlJSON, err := json.Marshal(string(htmlRaw))
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	buf.Grow(len(commonJS) + len(filesUIJS) + len(cssJSON) + len(htmlJSON) + len(shellJS) + 512)
	buf.WriteString("(function () {\n'use strict';\n")
	buf.WriteString("const __common = (function () {\n  const module = { exports: {} };\n  const exports = module.exports;\n")
	buf.Write(commonJS)
	buf.WriteString("\n  return module.exports;\n})();\n")
	buf.WriteString("const __filesUI = (function () {\n  const module = { exports: {} };\n  const exports = module.exports;\n")
	buf.Write(filesUIJS)
	buf.WriteString("\n  return module.exports;\n})();\n")
	buf.WriteString("const __styles = ")
	buf.Write(cssJSON)
	buf.WriteString(";\n")
	buf.WriteString("const __templateHTML = ")
	buf.Write(htmlJSON)
	buf.WriteString(";\n")
	buf.Write(shellJS)
	buf.WriteString("\ninitDshCloudShell(__common, __styles, __templateHTML, __filesUI);\n})();\n")
	return buf.Bytes(), nil
}

const (
	workspaceShellAssetPath = "/cloud-assets/workspace-shell.js"
	workspaceShellScriptID  = "dsh-cloud-shell-script"
	cryptoPolyfillAssetPath = "/cloud-assets/http-crypto-polyfill.js"
	cryptoPolyfillScriptID  = "dsh-cloud-crypto-polyfill"
	maxHTMLInjectBytes      = 2 << 20 // 2 MiB safety cap for HTML buffering
)

var (
	cryptoPolyfillJS = []byte(`(function () {
'use strict';
if (typeof crypto === 'undefined' || typeof crypto.randomUUID === 'function' || typeof crypto.getRandomValues !== 'function') {
  return;
}
var hex = [];
for (var i = 0; i < 256; i++) {
  hex.push((i + 256).toString(16).slice(1));
}
var randomUUID = function randomUUID() {
  var b = new Uint8Array(16);
  crypto.getRandomValues(b);
  b[6] = (b[6] & 0x0f) | 0x40;
  b[8] = (b[8] & 0x3f) | 0x80;
  return (
    hex[b[0]] + hex[b[1]] + hex[b[2]] + hex[b[3]] + '-' +
    hex[b[4]] + hex[b[5]] + '-' +
    hex[b[6]] + hex[b[7]] + '-' +
    hex[b[8]] + hex[b[9]] + '-' +
    hex[b[10]] + hex[b[11]] + hex[b[12]] + hex[b[13]] + hex[b[14]] + hex[b[15]]
  );
};
try {
  Object.defineProperty(crypto, 'randomUUID', { value: randomUUID, configurable: true, writable: true });
} catch (_) {
  crypto.randomUUID = randomUUID;
}
})();
`)
	cryptoPolyfillVersion string
	cryptoPolyfillETag    string
)

func init() {
	sum := sha256.Sum256(cryptoPolyfillJS)
	cryptoPolyfillVersion = hex.EncodeToString(sum[:6])
	cryptoPolyfillETag = `"` + cryptoPolyfillVersion + `"`
}

// RegisterAssets mounts the gateway's embedded static assets (such as the workspace shell script) on mux.
func (p *Proxy) RegisterAssets(mux *http.ServeMux) {
	mux.HandleFunc(workspaceShellAssetPath, handleWorkspaceShellAsset)
	mux.HandleFunc(cryptoPolyfillAssetPath, handleCryptoPolyfillAsset)
}

func serveStaticJSAsset(w http.ResponseWriter, r *http.Request, body []byte, version, etag string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", etag)
	if r.URL.Query().Get("v") == version {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if matchesETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func handleWorkspaceShellAsset(w http.ResponseWriter, r *http.Request) {
	serveStaticJSAsset(w, r, workspaceShellJS, workspaceShellVersion, workspaceShellETag)
}

func handleCryptoPolyfillAsset(w http.ResponseWriter, r *http.Request) {
	serveStaticJSAsset(w, r, cryptoPolyfillJS, cryptoPolyfillVersion, cryptoPolyfillETag)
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
	if !shouldAttemptCryptoPolyfill(r, strippedPath) {
		return false
	}
	cleanPath := path.Clean("/" + strippedPath)
	// Skip Pi Roam ephemeral SSO/invite bounce pages for the floating shell pill.
	if strings.HasPrefix(cleanPath, "/_p4/") ||
		strings.HasPrefix(cleanPath, "/_pi-roam/sign-in/") ||
		strings.HasPrefix(cleanPath, "/_pi-roam/invite/") ||
		cleanPath == "/_pi-roam/invite" {
		return false
	}
	return true
}

// shouldAttemptCryptoPolyfill determines whether a proxied Pi Roam HTML navigation over non-HTTPS
// should receive the synchronous crypto.randomUUID polyfill in <head> (including ephemeral
// /_pi-roam/sign-in/ and /_pi-roam/invite/ HTML pages where browsers omit crypto.randomUUID).
func shouldAttemptCryptoPolyfill(r *http.Request, strippedPath string) bool {
	if r.Method != http.MethodGet || !wantsHTML(r) {
		return false
	}
	cleanPath := path.Clean("/" + strippedPath)
	if strings.HasPrefix(cleanPath, "/api/") ||
		cleanPath == "/_dsh_cloud" ||
		strings.HasPrefix(cleanPath, "/_dsh_cloud/") ||
		strings.HasPrefix(cleanPath, "/_next/") ||
		strings.HasPrefix(cleanPath, "/_chord/") ||
		strings.HasPrefix(cleanPath, "/assets/") ||
		strings.HasPrefix(cleanPath, "/static/") {
		return false
	}
	ext := strings.ToLower(path.Ext(cleanPath))
	if ext != "" && ext != ".html" && ext != ".htm" {
		return false
	}
	return true
}

// rewindReader records bytes read from r only while recording is true so malformed gzip
// streams can be replayed untouched without retaining the full response body in RAM once
// gzip header parsing succeeds.
type rewindReader struct {
	r         io.Reader
	recording bool
	buf       bytes.Buffer
}

func (rr *rewindReader) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if rr.recording && n > 0 {
		rr.buf.Write(p[:n])
	}
	return n, err
}

func (rr *rewindReader) stopRecording() {
	rr.recording = false
	rr.buf = bytes.Buffer{}
}

// maybeInjectWorkspaceShell appends the deferred Shadow DOM workspace shell script to 200 OK HTML
// documents for DSH workspaces without modifying upstream code.
func maybeInjectWorkspaceShell(resp *http.Response, tenantID string) error {
	return maybeInjectWorkspaceShellForWorkspace(resp, tenantID, store.WorkspaceDSH)
}

// maybeInjectWorkspaceShellForWorkspace appends the deferred Shadow DOM workspace shell script to 200 OK HTML
// documents with tenant, workspace, and agent metadata attributes.
func maybeInjectWorkspaceShellForWorkspace(resp *http.Response, tenantID string, ws store.WorkspaceKind) error {
	return maybeInjectWorkspaceHTML(resp, tenantID, ws, true, false)
}

// maybeInjectWorkspaceHTML injects optional same-origin gateway scripts into 200 OK HTML documents
// in a single pass: the synchronous HTTP crypto.randomUUID polyfill in <head> (for non-HTTPS Pi Roam
// origins where browsers omit crypto.randomUUID) and/or the deferred Shadow DOM workspace shell before </body>.
func maybeInjectWorkspaceHTML(resp *http.Response, tenantID string, ws store.WorkspaceKind, injectShell, injectCryptoPolyfill bool) error {
	return maybeInjectWorkspaceHTMLWithCollab(resp, tenantID, ws, injectShell, injectCryptoPolyfill, "")
}

func maybeInjectWorkspaceHTMLWithCollab(resp *http.Response, tenantID string, ws store.WorkspaceKind, injectShell, injectCryptoPolyfill bool, collabTarget string) error {
	if (!injectShell && !injectCryptoPolyfill) || resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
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
		origBody := resp.Body
		rr := &rewindReader{r: origBody, recording: true}
		gzReader, err = gzip.NewReader(rr)
		if err != nil {
			// Restore consumed bytes so malformed gzip passes through untouched without truncation.
			resp.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(rr.buf.Bytes()), origBody),
				Closer: origBody,
			}
			return nil
		}
		rr.stopRecording()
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

	ws = store.NormalizeWorkspaceKindOrDefault(string(ws))
	agent := store.AgentForWorkspace(ws)

	needPolyfill := injectCryptoPolyfill && !bytes.Contains(buf, []byte(cryptoPolyfillScriptID))
	needShell := injectShell && !bytes.Contains(buf, []byte(workspaceShellScriptID))

	out := buf
	if needPolyfill || needShell {
		scriptNonce := relaxCSPForSameOriginScript(resp.Header)
		nonceAttr := ""
		if scriptNonce != "" {
			nonceAttr = fmt.Sprintf(` nonce="%s"`, html.EscapeString(scriptNonce))
		}
		if needPolyfill {
			polyfillTag := []byte(fmt.Sprintf(
				`<script id="%s"%s src="%s?v=%s"></script>`,
				cryptoPolyfillScriptID,
				nonceAttr,
				cryptoPolyfillAssetPath,
				cryptoPolyfillVersion,
			))
			out = injectAtHeadStart(out, polyfillTag)
		}
		if needShell {
			collabAttr := ""
			if strings.TrimSpace(collabTarget) != "" {
				collabAttr = fmt.Sprintf(` data-collab-target="%s"`, html.EscapeString(strings.TrimSpace(collabTarget)))
			}
			shellTag := []byte(fmt.Sprintf(
				`<script id="%s"%s src="%s?v=%s" data-tenant="%s" data-workspace="%s" data-agent="%s"%s defer></script>`,
				workspaceShellScriptID,
				nonceAttr,
				workspaceShellAssetPath,
				workspaceShellVersion,
				html.EscapeString(tenantID),
				html.EscapeString(string(ws)),
				html.EscapeString(string(agent)),
				collabAttr,
			))
			out = injectBeforeClosingTag(out, shellTag)
		}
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

// lastIndexFoldASCII searches backwards for an all-lowercase ASCII target inside b using
// ASCII-only case folding so byte offsets remain exact even when b contains Unicode runes
// whose lowercase forms change UTF-8 byte length (e.g. 'Ⱥ', 'K', 'İ').
func lastIndexFoldASCII(b []byte, lowerASCII string) int {
	n := len(lowerASCII)
	if n == 0 || len(b) < n {
		return -1
	}
	for i := len(b) - n; i >= 0; i-- {
		match := true
		for j := 0; j < n; j++ {
			c := b[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerASCII[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func indexFoldASCII(b []byte, lowerASCII string) int {
	n := len(lowerASCII)
	if n == 0 || len(b) < n {
		return -1
	}
	for i := 0; i <= len(b)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			c := b[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerASCII[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// indexHeadOpenTag finds an opening <head> or <head ...> tag without matching <header>.
func indexHeadOpenTag(doc []byte) int {
	offset := 0
	for offset < len(doc) {
		rel := indexFoldASCII(doc[offset:], "<head")
		if rel < 0 {
			return -1
		}
		idx := offset + rel
		after := idx + len("<head")
		if after < len(doc) {
			c := doc[after]
			if c == '>' || c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '/' {
				return idx
			}
		}
		offset = idx + 1
	}
	return -1
}

// injectAtHeadStart inserts snippet right after <head...> (or before the first <script> / start of doc)
// so synchronous polyfills execute before any inline or module scripts.
func injectAtHeadStart(doc, snippet []byte) []byte {
	if idx := indexHeadOpenTag(doc); idx >= 0 {
		if closeIdx := bytes.IndexByte(doc[idx:], '>'); closeIdx >= 0 {
			insertAt := idx + closeIdx + 1
			out := make([]byte, 0, len(doc)+len(snippet)+2)
			out = append(out, doc[:insertAt]...)
			out = append(out, '\n')
			out = append(out, snippet...)
			out = append(out, doc[insertAt:]...)
			return out
		}
	}
	if idx := indexFoldASCII(doc, "<script"); idx >= 0 {
		out := make([]byte, 0, len(doc)+len(snippet)+1)
		out = append(out, doc[:idx]...)
		out = append(out, snippet...)
		out = append(out, '\n')
		out = append(out, doc[idx:]...)
		return out
	}
	out := make([]byte, 0, len(doc)+len(snippet)+1)
	out = append(out, snippet...)
	out = append(out, '\n')
	out = append(out, doc...)
	return out
}

func injectBeforeClosingTag(doc, snippet []byte) []byte {
	idx := lastIndexFoldASCII(doc, "</body>")
	if idx < 0 {
		idx = lastIndexFoldASCII(doc, "</html>")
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

// relaxCSPForSameOriginScript ensures upstream CSP header(s) — including comma-separated multi-policy
// headers, restrictive default-src/connect-src policies, and CSP3 'strict-dynamic' policies — allow
// loading the same-origin /cloud-assets/workspace-shell.js script and fetching /cloud-api/v1/me/*.
// When any policy's script directive uses 'strict-dynamic', it returns the nonce value that must be
// attached to the injected <script nonce="..."> tag.
func relaxCSPForSameOriginScript(h http.Header) string {
	vals := h.Values("Content-Security-Policy")
	if len(vals) == 0 {
		return ""
	}

	// First pass: check whether any policy uses 'strict-dynamic' on its effective script directive,
	// and reuse an existing valid nonce if present (otherwise generate one fresh per-response nonce).
	scriptNonce := ""
	needsNonce := false
	for _, headerVal := range vals {
		for _, rawPolicy := range strings.Split(headerVal, ",") {
			hasSD, existingNonce := inspectCSPPolicyStrictDynamic(rawPolicy)
			if hasSD {
				needsNonce = true
				if scriptNonce == "" && existingNonce != "" {
					scriptNonce = existingNonce
				}
			}
		}
	}
	if needsNonce && scriptNonce == "" {
		scriptNonce = generateCSPNonce()
	}

	updated := make([]string, 0, len(vals))
	changed := false
	for _, headerVal := range vals {
		rawPolicies := strings.Split(headerVal, ",")
		relaxedPolicies := make([]string, 0, len(rawPolicies))
		headerChanged := false
		for _, rawPolicy := range rawPolicies {
			relaxed, didChange := relaxSingleCSPPolicy(rawPolicy, scriptNonce)
			if didChange {
				headerChanged = true
			}
			relaxedPolicies = append(relaxedPolicies, relaxed)
		}
		if headerChanged {
			changed = true
			updated = append(updated, strings.Join(relaxedPolicies, ", "))
		} else {
			updated = append(updated, headerVal)
		}
	}
	if changed {
		h.Del("Content-Security-Policy")
		for _, v := range updated {
			h.Add("Content-Security-Policy", v)
		}
	}
	return scriptNonce
}

func inspectCSPPolicyStrictDynamic(policy string) (hasStrictDynamic bool, existingNonce string) {
	var scriptElemTokens, scriptSrcTokens, defaultSrcTokens []string
	var hasScriptElem, hasScriptSrc bool
	for _, rawDir := range strings.Split(policy, ";") {
		tokens := strings.Fields(strings.TrimSpace(rawDir))
		if len(tokens) == 0 {
			continue
		}
		switch strings.ToLower(tokens[0]) {
		case "script-src-elem":
			if !hasScriptElem {
				hasScriptElem = true
				scriptElemTokens = tokens[1:]
			}
		case "script-src":
			if !hasScriptSrc {
				hasScriptSrc = true
				scriptSrcTokens = tokens[1:]
			}
		case "default-src":
			if defaultSrcTokens == nil {
				defaultSrcTokens = tokens[1:]
			}
		}
	}
	check := func(toks []string) {
		if cspTokensHaveStrictDynamic(toks) {
			hasStrictDynamic = true
			if existingNonce == "" {
				existingNonce = extractCSPNonce(toks)
			}
		}
	}
	if hasScriptElem {
		check(scriptElemTokens)
	}
	if hasScriptSrc {
		check(scriptSrcTokens)
	}
	if !hasScriptElem && !hasScriptSrc && defaultSrcTokens != nil {
		check(defaultSrcTokens)
	}
	return hasStrictDynamic, existingNonce
}

func relaxSingleCSPPolicy(policy string, scriptNonce string) (string, bool) {
	trimmedPolicy := strings.TrimSpace(policy)
	if trimmedPolicy == "" {
		return trimmedPolicy, false
	}
	parts := strings.Split(trimmedPolicy, ";")
	policyChanged := false
	hasScriptDir := false
	hasConnectDir := false
	hasDefaultDir := false
	defaultBlocksSelf := false
	var defaultTokens []string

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
			if cspTokensHaveStrictDynamic(tokens[1:]) && scriptNonce != "" {
				if relaxed, didChange := addNonceToCSPDirective(tokens, scriptNonce); didChange {
					parts[i] = strings.Join(relaxed, " ")
					policyChanged = true
				}
			} else if relaxed, didChange := addSelfToCSPDirective(tokens); didChange {
				parts[i] = strings.Join(relaxed, " ")
				policyChanged = true
			}
		case "connect-src":
			hasConnectDir = true
			if relaxed, didChange := addSelfToCSPDirective(tokens); didChange {
				parts[i] = strings.Join(relaxed, " ")
				policyChanged = true
			}
		case "default-src":
			// CSP3 first-directive-wins: ignore duplicate default-src directives in the same policy.
			if !hasDefaultDir {
				hasDefaultDir = true
				defaultTokens = tokens[1:]
				if !cspTokensAllowSelf(defaultTokens) {
					defaultBlocksSelf = true
				}
			}
		}
	}

	if !hasScriptDir {
		if cspTokensHaveStrictDynamic(defaultTokens) && scriptNonce != "" {
			synth := buildInheritedDirective("script-src", defaultTokens, "'nonce-"+scriptNonce+"'", false)
			parts = append(parts, strings.Join(synth, " "))
			policyChanged = true
		} else if defaultBlocksSelf {
			synth := buildInheritedDirective("script-src", defaultTokens, "'self'", false)
			parts = append(parts, strings.Join(synth, " "))
			policyChanged = true
		}
	}
	if !hasConnectDir && defaultBlocksSelf {
		synth := buildInheritedDirective("connect-src", defaultTokens, "'self'", true)
		parts = append(parts, strings.Join(synth, " "))
		policyChanged = true
	}

	if !policyChanged {
		return trimmedPolicy, false
	}
	cleanParts := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			cleanParts = append(cleanParts, t)
		}
	}
	return strings.Join(cleanParts, "; "), true
}

func buildInheritedDirective(name string, defaultTokens []string, extraToken string, stripScriptKeywords bool) []string {
	out := make([]string, 0, len(defaultTokens)+2)
	out = append(out, name)
	hasExtra := false
	isNonceExtra := strings.HasPrefix(extraToken, "'nonce-")
	for _, tok := range defaultTokens {
		lower := strings.ToLower(tok)
		if lower == "'none'" {
			continue
		}
		if stripScriptKeywords && isScriptOnlyCSPToken(lower) {
			continue
		}
		if (isNonceExtra && tok == extraToken) || (!isNonceExtra && strings.EqualFold(tok, extraToken)) {
			hasExtra = true
		}
		out = append(out, tok)
	}
	if !hasExtra && extraToken != "" {
		out = append(out, extraToken)
	}
	return out
}

func isScriptOnlyCSPToken(lower string) bool {
	if lower == "'strict-dynamic'" || lower == "'unsafe-inline'" || lower == "'unsafe-eval'" || lower == "'wasm-unsafe-eval'" {
		return true
	}
	return strings.HasPrefix(lower, "'nonce-") ||
		strings.HasPrefix(lower, "'sha256-") ||
		strings.HasPrefix(lower, "'sha384-") ||
		strings.HasPrefix(lower, "'sha512-")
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

func cspTokensHaveStrictDynamic(sources []string) bool {
	for _, tok := range sources {
		if strings.EqualFold(tok, "'strict-dynamic'") {
			return true
		}
	}
	return false
}

func extractCSPNonce(sources []string) string {
	for _, tok := range sources {
		if len(tok) > len("'nonce-'") && strings.HasPrefix(strings.ToLower(tok), "'nonce-") && strings.HasSuffix(tok, "'") {
			val := tok[len("'nonce-") : len(tok)-1]
			if isValidCSPNonceValue(val) {
				return val
			}
		}
	}
	return ""
}

func isValidCSPNonceValue(val string) bool {
	if val == "" || len(val) > 128 {
		return false
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '+' && c != '/' && c != '=' && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

var fallbackNonceCounter atomic.Uint64

func generateCSPNonce() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		seq := fallbackNonceCounter.Add(1)
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", time.Now().UnixNano(), seq, workspaceShellVersion)))
		return base64.RawStdEncoding.EncodeToString(sum[:16])
	}
	return base64.RawStdEncoding.EncodeToString(raw[:])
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

func addNonceToCSPDirective(tokens []string, nonce string) ([]string, bool) {
	wantTok := "'nonce-" + nonce + "'"
	hasNonce := false
	hasNone := false
	for _, tok := range tokens[1:] {
		if tok == wantTok {
			hasNonce = true
		}
		if strings.EqualFold(tok, "'none'") {
			hasNone = true
		}
	}
	if hasNonce && !hasNone {
		return tokens, false
	}
	out := make([]string, 0, len(tokens)+1)
	out = append(out, tokens[0])
	for _, tok := range tokens[1:] {
		if strings.EqualFold(tok, "'none'") {
			continue
		}
		out = append(out, tok)
	}
	if !hasNonce {
		out = append(out, wantTok)
	}
	return out, true
}
