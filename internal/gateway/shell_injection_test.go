package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type htmlStubDriver struct {
	dataDir string
	servers map[string]*httptest.Server
}

func (d *htmlStubDriver) Name() string { return "htmlstub" }

func (d *htmlStubDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	dir := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	_ = os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700)
	return dir, nil
}

func (d *htmlStubDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == orchestrator.GuestStatusPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false}`))
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'nonce-abc'")
			_, _ = w.Write([]byte("<!doctype html><html><body><div id='app'>DSH</div></body></html>"))
		case "/gzip-page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Encoding", "gzip")
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			_, _ = gz.Write([]byte("<html><body><h1>Gzipped DSH</h1></body></html>"))
			_ = gz.Close()
			_, _ = w.Write(buf.Bytes())
		case "/download.html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="export.html"`)
			_, _ = w.Write([]byte("<html><body>Downloadable</body></html>"))
		case "/api/ping":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	if d.servers == nil {
		d.servers = make(map[string]*httptest.Server)
	}
	d.servers[spec.TenantID] = srv
	addr := srv.Listener.Addr().String()
	return &runtime.InstanceHandle{
		RuntimeID: "rt-" + spec.TenantID,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}, nil
}

func (d *htmlStubDriver) Stop(_ context.Context, tenantID string, _ string, _ time.Duration) error {
	if srv := d.servers[tenantID]; srv != nil {
		srv.Close()
		delete(d.servers, tenantID)
	}
	return nil
}

func (d *htmlStubDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestGatewayWorkspaceShellInjectionAssetsAndWakingPage(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &htmlStubDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, _ := authenticator.IssueSessionToken("alice", "alice")
	proxy := NewProxy(authenticator, mgr, true, 5*time.Second)

	mux := http.NewServeMux()
	proxy.RegisterAssets(mux)
	mux.HandleFunc("/u/", proxy.ServeTenant)

	// 1. Static asset serves workspace-shell.js with ETag / 304 support.
	reqAsset := httptest.NewRequest(http.MethodGet, workspaceShellAssetPath+"?v="+workspaceShellVersion, nil)
	recAsset := httptest.NewRecorder()
	mux.ServeHTTP(recAsset, reqAsset)
	if recAsset.Code != http.StatusOK || !strings.Contains(recAsset.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("expected 200 JS asset, got %d ct=%q", recAsset.Code, recAsset.Header().Get("Content-Type"))
	}
	if !strings.Contains(recAsset.Body.String(), "dsh-cloud-shell") {
		t.Fatal("expected workspace-shell.js body to define dsh-cloud-shell")
	}
	req304 := httptest.NewRequest(http.MethodGet, workspaceShellAssetPath, nil)
	req304.Header.Set("If-None-Match", recAsset.Header().Get("ETag"))
	rec304 := httptest.NewRecorder()
	mux.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304 for matching ETag, got %d", rec304.Code)
	}

	// 2. Stopped instance top-level HTML returns upgraded waking page with /account and /auth/logout.
	reqWake := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	reqWake.Header.Set("Accept", "text/html")
	reqWake.Header.Set("Authorization", "Bearer "+tok)
	recWake := httptest.NewRecorder()
	mux.ServeHTTP(recWake, reqWake)
	if recWake.Code != http.StatusOK {
		t.Fatalf("expected 200 waking page, got %d", recWake.Code)
	}
	wakeBody := recWake.Body.String()
	for _, want := range []string{"/account", "/auth/logout", "dsh-cloud-color-scheme", "正在唤醒"} {
		if !strings.Contains(wakeBody, want) {
			t.Fatalf("waking page missing %q", want)
		}
	}

	// Wait until async boot triggered by waking page completes.
	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}

	// 3. Running instance top-level HTML gets shell script injected and CSP script-src relaxed.
	reqHTML := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	reqHTML.Header.Set("Accept", "text/html")
	reqHTML.Header.Set("Authorization", "Bearer "+tok)
	recHTML := httptest.NewRecorder()
	mux.ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("expected 200 proxied HTML, got %d", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	if !strings.Contains(htmlBody, workspaceShellScriptID) || !strings.Contains(htmlBody, `data-tenant="alice"`) {
		t.Fatalf("expected shell script injected in HTML, got: %s", htmlBody)
	}
	if !strings.Contains(recHTML.Header().Get("Content-Security-Policy"), "'self'") {
		t.Fatalf("expected CSP script-src to include 'self', got: %q", recHTML.Header().Get("Content-Security-Policy"))
	}

	// 4. Gzipped HTML response is cleanly decompressed and injected.
	reqGz := httptest.NewRequest(http.MethodGet, "/u/alice/gzip-page", nil)
	reqGz.Header.Set("Accept", "text/html")
	reqGz.Header.Set("Authorization", "Bearer "+tok)
	recGz := httptest.NewRecorder()
	mux.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusOK || recGz.Header().Get("Content-Encoding") != "" {
		t.Fatalf("expected decompressed 200 gzip HTML, got %d enc=%q", recGz.Code, recGz.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(recGz.Body.String(), workspaceShellScriptID) || !strings.Contains(recGz.Body.String(), "Gzipped DSH") {
		t.Fatalf("expected shell injected into gzipped HTML, got: %s", recGz.Body.String())
	}

	// 5. Attachment download HTML and JSON API responses must NOT be injected.
	reqDl := httptest.NewRequest(http.MethodGet, "/u/alice/download.html", nil)
	reqDl.Header.Set("Accept", "text/html")
	reqDl.Header.Set("Authorization", "Bearer "+tok)
	recDl := httptest.NewRecorder()
	mux.ServeHTTP(recDl, reqDl)
	if strings.Contains(recDl.Body.String(), workspaceShellScriptID) {
		t.Fatal("attachment download HTML must not be injected")
	}

	reqAPI := httptest.NewRequest(http.MethodGet, "/u/alice/api/ping", nil)
	reqAPI.Header.Set("Accept", "text/html,application/json")
	reqAPI.Header.Set("Authorization", "Bearer "+tok)
	recAPI := httptest.NewRecorder()
	mux.ServeHTTP(recAPI, reqAPI)
	if strings.Contains(recAPI.Body.String(), workspaceShellScriptID) {
		t.Fatal("API JSON response must not be injected")
	}

	// 6. Disabling workspaceShellEnabled stops injection immediately.
	proxy.SetWorkspaceShellEnabled(false)
	recOff := httptest.NewRecorder()
	mux.ServeHTTP(recOff, reqHTML)
	if strings.Contains(recOff.Body.String(), workspaceShellScriptID) {
		t.Fatal("expected no injection when workspaceShellEnabled=false")
	}
}

func TestShellAssetsEdgeCases(t *testing.T) {
	// 1. Weak and multi-ETag matching.
	if !matchesETag(`"other", W/`+workspaceShellETag, workspaceShellETag) {
		t.Fatal("expected weak ETag inside comma-separated If-None-Match to match")
	}
	if matchesETag(`"different"`, workspaceShellETag) {
		t.Fatal("expected non-matching ETag to return false")
	}

	// 2. Malformed gzip response passes through without losing consumed header bytes.
	rawCorrupt := []byte("NOT-REAL-GZIP-PAYLOAD-1234567890")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":     []string{"text/html; charset=utf-8"},
			"Content-Encoding": []string{"gzip"},
		},
		Body: io.NopCloser(bytes.NewReader(rawCorrupt)),
	}
	if err := maybeInjectWorkspaceShell(resp, "alice"); err != nil {
		t.Fatalf("maybeInjectWorkspaceShell unexpected error: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll restored body: %v", err)
	}
	if !bytes.Equal(got, rawCorrupt) {
		t.Fatalf("malformed gzip body was truncated: got %q want %q", string(got), string(rawCorrupt))
	}

	// 3. CSP relaxation removes 'none' from script-src and adds script-src when default-src blocks 'self'.
	h1 := http.Header{"Content-Security-Policy": []string{"script-src 'none'"}}
	relaxCSPForSameOriginScript(h1)
	if got := h1.Get("Content-Security-Policy"); strings.Contains(got, "'none'") || !strings.Contains(got, "'self'") {
		t.Fatalf("expected 'none' replaced with 'self', got %q", got)
	}

	h2 := http.Header{"Content-Security-Policy": []string{"default-src 'none'; img-src 'self'"}}
	relaxCSPForSameOriginScript(h2)
	if got := h2.Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'self'") {
		t.Fatalf("expected script-src 'self' appended when default-src blocks self, got %q", got)
	}
}

func TestComposedWorkspaceShellBundle(t *testing.T) {
	if len(workspaceShellJS) == 0 {
		t.Fatal("composed workspaceShellJS is empty")
	}
	if len(workspaceShellVersion) != 12 {
		t.Fatalf("expected 12-char hex version, got %q", workspaceShellVersion)
	}
	if workspaceShellETag != `"`+workspaceShellVersion+`"` {
		t.Fatalf("ETag %q does not match version %q", workspaceShellETag, workspaceShellVersion)
	}

	bundle := string(workspaceShellJS)
	for _, want := range []string{
		"(function () {",
		"const module = { exports: {} };",
		"initDshCloudShell(__common, __styles, __templateHTML, __filesUI);",
		":host",
		".pill-wrap",
		"dialog.drawer",
		"dialog.wake-dialog",
		".wake-icon.danger",
		"toast-stack",
		"pill-wrap",
		"wake-dialog",
		"wake-icon-error",
		"工作区实例异常停止",
		"重新启动工作区",
		"btn-copy-diag",
		"dsh-cloud-shell",
		"__dshCloudShellMounted",
		"dsh-cloud-color-scheme",
		"dsh-cloud-shell-pos-v1",
		"Firecracker MicroVM",
	} {
		if !strings.Contains(bundle, want) {
			t.Errorf("composed workspaceShellJS missing expected marker %q", want)
		}
	}
	for _, forbidden := range []string{"{{TENANT_ID}}", "{{USERNAME}}"} {
		if strings.Contains(bundle, forbidden) {
			t.Errorf("composed workspaceShellJS contains unreplaced placeholder %q", forbidden)
		}
	}

	// Mutating any of the 5 inputs individually must bust the SHA-256 cache hash.
	base, err := composeWorkspaceShell([]byte("module.exports = {};"), []byte("module.exports = {};"), []byte(":host{}"), []byte("<div/>"), []byte("function initDshCloudShell(){}"))
	if err != nil {
		t.Fatalf("composeWorkspaceShell baseline: %v", err)
	}
	baseSum := sha256.Sum256(base)
	variants := []struct {
		name                                        string
		commonJS, filesUIJS, cssRaw, htmlRaw, shell []byte
	}{
		{"commonJS", []byte("module.exports = {a:1};"), []byte("module.exports = {};"), []byte(":host{}"), []byte("<div/>"), []byte("function initDshCloudShell(){}")},
		{"filesUIJS", []byte("module.exports = {};"), []byte("module.exports = {b:2};"), []byte(":host{}"), []byte("<div/>"), []byte("function initDshCloudShell(){}")},
		{"cssRaw", []byte("module.exports = {};"), []byte("module.exports = {};"), []byte(":host{color:red}"), []byte("<div/>"), []byte("function initDshCloudShell(){}")},
		{"htmlRaw", []byte("module.exports = {};"), []byte("module.exports = {};"), []byte(":host{}"), []byte("<span></span>"), []byte("function initDshCloudShell(){}")},
		{"shellJS", []byte("module.exports = {};"), []byte("module.exports = {};"), []byte(":host{}"), []byte("<div/>"), []byte("function initDshCloudShell(){return 1;}")},
	}
	seen := map[[32]byte]string{baseSum: "base"}
	for _, tc := range variants {
		out, err := composeWorkspaceShell(tc.commonJS, tc.filesUIJS, tc.cssRaw, tc.htmlRaw, tc.shell)
		if err != nil {
			t.Fatalf("composeWorkspaceShell(%s): %v", tc.name, err)
		}
		sum := sha256.Sum256(out)
		if prev, dup := seen[sum]; dup {
			t.Fatalf("variant %s collided with %s", tc.name, prev)
		}
		seen[sum] = tc.name
	}
}

func TestWorkspaceShellAssetHeadersAndMethods(t *testing.T) {
	mux := http.NewServeMux()
	(&Proxy{}).RegisterAssets(mux)

	wantLen := strconv.Itoa(len(workspaceShellJS))

	// Versioned GET -> immutable cache-control.
	recVer := httptest.NewRecorder()
	mux.ServeHTTP(recVer, httptest.NewRequest(http.MethodGet, workspaceShellAssetPath+"?v="+workspaceShellVersion, nil))
	if recVer.Code != http.StatusOK {
		t.Fatalf("versioned GET: got %d, want 200", recVer.Code)
	}
	if got := recVer.Header().Get("Content-Type"); got != "application/javascript; charset=utf-8" {
		t.Fatalf("Content-Type=%q", got)
	}
	if got := recVer.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options=%q", got)
	}
	if got := recVer.Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Fatalf("versioned Cache-Control=%q", got)
	}
	if got := recVer.Header().Get("ETag"); got != workspaceShellETag {
		t.Fatalf("ETag=%q, want %q", got, workspaceShellETag)
	}
	if got := recVer.Header().Get("Content-Length"); got != wantLen {
		t.Fatalf("Content-Length=%q, want %q", got, wantLen)
	}

	// Unversioned or stale ?v= -> no-cache.
	for _, u := range []string{workspaceShellAssetPath, workspaceShellAssetPath + "?v=stale"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("GET %s: code=%d cc=%q", u, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}

	// HEAD -> 200 with Content-Length and empty body.
	recHead := httptest.NewRecorder()
	mux.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, workspaceShellAssetPath, nil))
	if recHead.Code != http.StatusOK || recHead.Header().Get("Content-Length") != wantLen || recHead.Body.Len() != 0 {
		t.Fatalf("HEAD: code=%d cl=%q bodyLen=%d", recHead.Code, recHead.Header().Get("Content-Length"), recHead.Body.Len())
	}

	// POST -> 405 Method Not Allowed.
	recPost := httptest.NewRecorder()
	mux.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, workspaceShellAssetPath, nil))
	if recPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: got %d, want 405", recPost.Code)
	}
}

func TestServeWakingPageEmbeddedHTML(t *testing.T) {
	rec := httptest.NewRecorder()
	serveWakingPage(rec, "alice")
	if rec.Code != http.StatusOK {
		t.Fatalf("serveWakingPage status=%d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type=%q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control=%q", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"/account",
		"/auth/logout",
		"dsh-cloud-color-scheme",
		"正在唤醒",
		"正在唤醒你的 DeepSeek Harness 工作区",
		"<code>alice</code>",
		`var tenant = "alice";`,
		`var target = "/u/alice/";`,
		"min(480px, 100%)",
		"border-radius: 50%",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("waking page missing %q", want)
		}
	}
	for _, forbidden := range []string{"{{TENANT_ID}}", "%%"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("waking page contains unexpected sequence %q", forbidden)
		}
	}

	// Special characters in tenant ID must be HTML-escaped.
	recEsc := httptest.NewRecorder()
	serveWakingPage(recEsc, `a<b>"c'`)
	if !strings.Contains(recEsc.Body.String(), `a&lt;b&gt;&#34;c&#39;`) {
		t.Fatalf("expected escaped tenant ID in waking page, got: %s", recEsc.Body.String())
	}
}

func TestInjectBeforeClosingTagUnicodeCaseFoldSafety(t *testing.T) {
	snippet := []byte(`<script id="dsh-cloud-shell-script" src="/cloud-assets/workspace-shell.js" defer></script>`)
	cases := []struct {
		name string
		doc  string
		want string
	}{
		{
			name: "expanding_latin_capital_A_stroke_no_panic",
			doc:  "<html><body>" + strings.Repeat("Ⱥ", 15) + "</body></html>",
			want: "<html><body>" + strings.Repeat("Ⱥ", 15) + string(snippet) + "\n</body></html>",
		},
		{
			name: "expanding_turkish_dotted_I_no_panic",
			doc:  "<html><body>" + strings.Repeat("İ", 15) + "</body></html>",
			want: "<html><body>" + strings.Repeat("İ", 15) + string(snippet) + "\n</body></html>",
		},
		{
			name: "shrinking_kelvin_sign_no_corruption",
			doc:  "<html><body>KKhello</body></html>",
			want: "<html><body>KKhello" + string(snippet) + "\n</body></html>",
		},
		{
			name: "uppercase_closing_body_with_unicode",
			doc:  "<HTML><BODY>İstanbul 300K</BODY></HTML>",
			want: "<HTML><BODY>İstanbul 300K" + string(snippet) + "\n</BODY></HTML>",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := string(injectBeforeClosingTag([]byte(tc.doc), snippet))
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRewindReaderAndOversizedGzipHTML(t *testing.T) {
	// 1. rewindReader stops recording and releases its buffer once stopRecording is called.
	src := bytes.NewReader([]byte("header-payload-body-data"))
	rr := &rewindReader{r: src, recording: true}
	head := make([]byte, 6)
	if _, err := io.ReadFull(rr, head); err != nil {
		t.Fatalf("ReadFull head: %v", err)
	}
	if rr.buf.String() != "header" {
		t.Fatalf("expected recorded header, got %q", rr.buf.String())
	}
	rr.stopRecording()
	if rr.buf.Len() != 0 {
		t.Fatalf("expected buffer cleared after stopRecording, got %d bytes", rr.buf.Len())
	}
	rest, err := io.ReadAll(rr)
	if err != nil {
		t.Fatalf("ReadAll rest: %v", err)
	}
	if string(rest) != "-payload-body-data" || rr.buf.Len() != 0 {
		t.Fatalf("unexpected rest=%q bufLen=%d", string(rest), rr.buf.Len())
	}

	// 2. Oversized gzipped HTML passes through intact without shell injection.
	largeHTML := "<html><body>" + strings.Repeat("A", maxHTMLInjectBytes+1024) + "</body></html>"
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte(largeHTML))
	_ = gzw.Close()

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":     []string{"text/html; charset=utf-8"},
			"Content-Encoding": []string{"gzip"},
		},
		Body: io.NopCloser(bytes.NewReader(gzBuf.Bytes())),
	}
	if err := maybeInjectWorkspaceShell(resp, "alice"); err != nil {
		t.Fatalf("maybeInjectWorkspaceShell oversized gzip: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll oversized gzip: %v", err)
	}
	_ = resp.Body.Close()
	if string(got) != largeHTML {
		t.Fatalf("oversized gzipped HTML mismatch: got len=%d want len=%d", len(got), len(largeHTML))
	}
	if strings.Contains(string(got), workspaceShellScriptID) {
		t.Fatal("oversized gzipped HTML must not be injected")
	}
}

func TestRelaxCSPMultiPolicyInheritanceConnectSrcAndStrictDynamic(t *testing.T) {
	t.Run("comma_separated_multi_policy", func(t *testing.T) {
		h := http.Header{
			"Content-Security-Policy": []string{"default-src 'none', script-src 'none'"},
		}
		nonce := relaxCSPForSameOriginScript(h)
		if nonce != "" {
			t.Fatalf("expected empty nonce without strict-dynamic, got %q", nonce)
		}
		got := h.Get("Content-Security-Policy")
		policies := strings.Split(got, ",")
		if len(policies) != 2 {
			t.Fatalf("expected 2 comma-separated policies, got %q", got)
		}
		if !strings.Contains(policies[0], "script-src 'self'") || !strings.Contains(policies[0], "connect-src 'self'") {
			t.Fatalf("first policy not properly relaxed: %q", policies[0])
		}
		if strings.Contains(policies[1], "'none'") || !strings.Contains(policies[1], "script-src 'self'") {
			t.Fatalf("second policy not properly relaxed: %q", policies[1])
		}
	})

	t.Run("default_src_preserves_origins_for_script_and_connect", func(t *testing.T) {
		h := http.Header{
			"Content-Security-Policy": []string{"default-src https://cdn.example.com"},
		}
		relaxCSPForSameOriginScript(h)
		got := h.Get("Content-Security-Policy")
		if !strings.Contains(got, "script-src https://cdn.example.com 'self'") {
			t.Fatalf("expected script-src to inherit https://cdn.example.com, got %q", got)
		}
		if !strings.Contains(got, "connect-src https://cdn.example.com 'self'") {
			t.Fatalf("expected connect-src to inherit https://cdn.example.com, got %q", got)
		}
	})

	t.Run("default_src_none_relaxes_connect_src", func(t *testing.T) {
		h := http.Header{
			"Content-Security-Policy": []string{"default-src 'none'; script-src 'none'; style-src 'none'"},
		}
		relaxCSPForSameOriginScript(h)
		got := h.Get("Content-Security-Policy")
		if !strings.Contains(got, "script-src 'self'") || !strings.Contains(got, "connect-src 'self'") {
			t.Fatalf("expected script-src 'self' and connect-src 'self', got %q", got)
		}
	})

	t.Run("strict_dynamic_reuses_existing_nonce_on_script_tag", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":            []string{"text/html; charset=utf-8"},
				"Content-Security-Policy": []string{"default-src 'self'; script-src 'nonce-testnonce123' 'strict-dynamic'"},
			},
			Body: io.NopCloser(strings.NewReader("<html><body><p>App</p></body></html>")),
		}
		if err := maybeInjectWorkspaceShell(resp, "alice"); err != nil {
			t.Fatalf("maybeInjectWorkspaceShell: %v", err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		body := string(bodyBytes)
		if !strings.Contains(body, `nonce="testnonce123"`) {
			t.Fatalf("expected injected script tag to carry nonce=\"testnonce123\", got: %s", body)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if strings.Contains(csp, "script-src 'nonce-testnonce123' 'strict-dynamic' 'self'") {
			t.Fatalf("strict-dynamic directive should not append futile 'self': %q", csp)
		}
	})

	t.Run("strict_dynamic_without_nonce_generates_and_injects_nonce", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":            []string{"text/html; charset=utf-8"},
				"Content-Security-Policy": []string{"default-src 'none'; script-src 'strict-dynamic'"},
			},
			Body: io.NopCloser(strings.NewReader("<html><body><p>App</p></body></html>")),
		}
		if err := maybeInjectWorkspaceShell(resp, "alice"); err != nil {
			t.Fatalf("maybeInjectWorkspaceShell: %v", err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		body := string(bodyBytes)
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "connect-src 'self'") {
			t.Fatalf("expected connect-src 'self' under default-src 'none', got %q", csp)
		}
		marker := `'nonce-`
		idx := strings.Index(csp, marker)
		if idx < 0 {
			t.Fatalf("expected generated nonce in CSP, got %q", csp)
		}
		rest := csp[idx+len(marker):]
		end := strings.IndexByte(rest, '\'')
		if end <= 0 {
			t.Fatalf("malformed nonce token in CSP %q", csp)
		}
		genNonce := rest[:end]
		if !strings.Contains(body, `nonce="`+genNonce+`"`) {
			t.Fatalf("expected injected script tag to carry generated nonce %q, got: %s", genNonce, body)
		}
	})

	t.Run("duplicate_default_src_first_directive_wins", func(t *testing.T) {
		h := http.Header{
			"Content-Security-Policy": []string{"default-src 'none'; default-src https://ignored.example"},
		}
		relaxCSPForSameOriginScript(h)
		got := h.Get("Content-Security-Policy")
		if strings.Contains(got, "script-src https://ignored.example") || strings.Contains(got, "connect-src https://ignored.example") {
			t.Fatalf("duplicate default-src must not override first default-src: %q", got)
		}
		if !strings.Contains(got, "script-src 'self'") || !strings.Contains(got, "connect-src 'self'") {
			t.Fatalf("expected script-src 'self' and connect-src 'self' from first default-src 'none', got %q", got)
		}

		h2 := http.Header{
			"Content-Security-Policy": []string{"default-src https://first.example; default-src 'self'"},
		}
		relaxCSPForSameOriginScript(h2)
		got2 := h2.Get("Content-Security-Policy")
		if !strings.Contains(got2, "script-src https://first.example 'self'") || !strings.Contains(got2, "connect-src https://first.example 'self'") {
			t.Fatalf("expected first default-src https://first.example to win over second default-src 'self', got %q", got2)
		}
	})

	t.Run("case_sensitive_nonce_match_in_inherited_default_src", func(t *testing.T) {
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":            []string{"text/html; charset=utf-8"},
				"Content-Security-Policy": []string{"script-src 'strict-dynamic' 'nonce-AbC123', default-src 'strict-dynamic' 'nonce-abc123'"},
			},
			Body: io.NopCloser(strings.NewReader("<html><body><p>App</p></body></html>")),
		}
		if err := maybeInjectWorkspaceShell(resp, "alice"); err != nil {
			t.Fatalf("maybeInjectWorkspaceShell: %v", err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		if !strings.Contains(string(bodyBytes), `nonce="AbC123"`) {
			t.Fatalf("expected script tag to carry nonce=\"AbC123\", got: %s", string(bodyBytes))
		}
		policies := strings.Split(resp.Header.Get("Content-Security-Policy"), ",")
		if len(policies) != 2 {
			t.Fatalf("expected 2 policies, got %q", resp.Header.Get("Content-Security-Policy"))
		}
		if !strings.Contains(policies[1], "'nonce-AbC123'") {
			t.Fatalf("second policy must case-sensitively append 'nonce-AbC123' despite existing 'nonce-abc123': %q", policies[1])
		}
	})
}

func TestWorkspaceShellNoInlineStylesAndBundleContracts(t *testing.T) {
	htmlText := string(workspaceShellHTMLRaw)
	cssText := string(workspaceShellCSSRaw)

	// 1. workspace-shell.html must contain zero inline style="..." attributes so strict
	//    `style-src 'self'` CSPs never log inline-style violations.
	inlineStyleRe := regexp.MustCompile(`(?i)\bstyle\s*=`)
	if loc := inlineStyleRe.FindStringIndex(htmlText); loc != nil {
		snippetEnd := loc[1] + 40
		if snippetEnd > len(htmlText) {
			snippetEnd = len(htmlText)
		}
		t.Fatalf("workspace-shell.html must not contain inline style attributes; found %q", htmlText[loc[0]:snippetEnd])
	}

	// 2. Semantic layout classes replacing inline styles must exist in both HTML and CSS.
	for _, cls := range []string{
		"drawer-title-meta",
		"meter-row-spaced",
		"force-actions",
		"note-flush",
		"log-controls",
		"drawer-footer-primary",
	} {
		if !strings.Contains(htmlText, cls) {
			t.Errorf("workspace-shell.html missing expected class %q", cls)
		}
		if !strings.Contains(cssText, "."+cls) {
			t.Errorf("workspace-shell.css missing rule for .%s", cls)
		}
	}

	// 3. When node is installed, verify composed workspace-shell.js parses cleanly and leaks
	//    zero unexpected globals onto the host page's window/globalThis.
	t.Run("composed_bundle_syntax_and_zero_global_leaks", func(t *testing.T) {
		nodePath, err := exec.LookPath("node")
		if err != nil {
			t.Skip("node not available on PATH")
		}
		const probeScript = `
const fs = require('node:fs');
const vm = require('node:vm');
const code = fs.readFileSync(0, 'utf8');
new vm.Script(code, { filename: 'workspace-shell.js' });

const defined = new Map();
const appended = [];
const fakeEl = () => ({ innerHTML: '', setAttribute() {}, getAttribute() { return ''; } });
const fakeDoc = {
  readyState: 'loading',
  currentScript: null,
  getElementById() { return null; },
  createElement() { return fakeEl(); },
  querySelector() { return null; },
  addEventListener() {},
  body: { appendChild(el) { appended.push(el); } },
};
const fakeWin = {
  location: { pathname: '/u/alice/', href: 'http://127.0.0.1/u/alice/' },
  addEventListener() {},
  removeEventListener() {},
};
const sandbox = {
  window: fakeWin,
  document: fakeDoc,
  HTMLElement: class HTMLElement {},
  customElements: {
    get(name) { return defined.get(name); },
    define(name, ctor) { defined.set(name, ctor); },
  },
  console,
  setTimeout,
  clearTimeout,
  setInterval,
  clearInterval,
};
sandbox.globalThis = sandbox;
const beforeKeys = new Set(Object.keys(sandbox));
const beforeWinKeys = new Set(Object.keys(fakeWin));
vm.runInNewContext(code, sandbox, { filename: 'workspace-shell.js' });
const leakedSandbox = Object.keys(sandbox).filter((k) => !beforeKeys.has(k));
const leakedWin = Object.keys(fakeWin).filter((k) => !beforeWinKeys.has(k));
if (leakedSandbox.length > 0) {
  throw new Error('leaked globalThis keys: ' + leakedSandbox.join(', '));
}
if (leakedWin.length !== 1 || leakedWin[0] !== '__dshCloudShellMounted') {
  throw new Error('unexpected window keys: ' + leakedWin.join(', '));
}
if (fakeWin.__dshCloudShellMounted !== true) {
  throw new Error('expected window.__dshCloudShellMounted === true');
}
`
		cmd := exec.Command(nodePath, "-e", probeScript)
		cmd.Stdin = bytes.NewReader(workspaceShellJS)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node bundle probe failed: %v\noutput: %s", err, string(out))
		}
	})
}

func TestWakingPageFallbackGuard(t *testing.T) {
	rec := httptest.NewRecorder()
	serveWakingPage(rec, "alice")
	body := rec.Body.String()
	for _, want := range []string{
		"stoppedWithoutErrorCount",
		"stoppedWithoutErrorCount >= 4",
		"showError(data.lastError)",
		"showError('')",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("waking page missing fallback guard marker %q", want)
		}
	}
}

func TestWorkspaceShellPiRoamOwnerAutoSSORecovery(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available on PATH")
	}
	const probeScript = `
const fs = require('node:fs');
const vm = require('node:vm');
const assert = require('node:assert/strict');
const code = fs.readFileSync(0, 'utf8');

function makeStorage(initial = {}) {
  const map = new Map(Object.entries(initial));
  return {
    get length() { return map.size; },
    key(i) { return Array.from(map.keys())[i] ?? null; },
    getItem(k) { return map.has(k) ? map.get(k) : null; },
    setItem(k, v) { map.set(String(k), String(v)); },
    removeItem(k) { map.delete(String(k)); },
    _dump() { return Object.fromEntries(map.entries()); },
  };
}

function runShell({ tenant = 'alice', workspace = 'pi-roam', collabTarget = '', lsInit = {}, ssInit = {}, bodyText = '', hidden = false }) {
  const ls = makeStorage(lsInit);
  const ss = makeStorage(ssInit);
  const redirects = [];
  let reloaded = false;
  const winListeners = {};
  const docListeners = {};
  const fakeScript = {
    getAttribute(name) {
      if (name === 'data-tenant') return tenant;
      if (name === 'data-workspace') return workspace;
      if (name === 'data-agent') return 'pi';
      if (name === 'data-collab-target') return collabTarget;
      return '';
    },
  };
  const fakeEl = () => ({ innerHTML: '', setAttribute() {}, getAttribute() { return ''; } });
  const fakeDoc = {
    readyState: 'complete',
    hidden,
    currentScript: fakeScript,
    getElementById(id) { return id === 'dsh-cloud-shell-script' ? fakeScript : null; },
    createElement() { return fakeEl(); },
    querySelector() { return null; },
    addEventListener(ev, fn) { (docListeners[ev] ||= []).push(fn); },
    removeEventListener(ev, fn) {
      if (docListeners[ev]) docListeners[ev] = docListeners[ev].filter((f) => f !== fn);
    },
    body: { textContent: bodyText, innerText: bodyText, appendChild() {} },
  };
  const fakeWin = {
    location: {
      pathname: '/',
      search: '',
      href: 'http://192.168.110.40:8090/',
      replace(u) { redirects.push(u); },
      assign(u) { redirects.push(u); },
      reload() { reloaded = true; },
    },
    addEventListener(ev, fn) { (winListeners[ev] ||= []).push(fn); },
    removeEventListener(ev, fn) {
      if (winListeners[ev]) winListeners[ev] = winListeners[ev].filter((f) => f !== fn);
    },
  };
  const defined = new Map();
  const sandbox = {
    window: fakeWin,
    document: fakeDoc,
    localStorage: ls,
    sessionStorage: ss,
    HTMLElement: class HTMLElement {},
    customElements: {
      get(name) { return defined.get(name); },
      define(name, ctor) { defined.set(name, ctor); },
    },
    console,
    setTimeout(fn, ms) {
      const t = setTimeout(fn, ms);
      if (t && typeof t.unref === 'function') t.unref();
      return t;
    },
    clearTimeout,
    setInterval,
    clearInterval,
  };
  sandbox.globalThis = sandbox;
  vm.runInNewContext(code, sandbox, { filename: 'workspace-shell.js' });
  return {
    ls,
    ss,
    dumpLS: () => ls._dump(),
    dumpSS: () => ss._dump(),
    redirects,
    reloaded,
    doc: fakeDoc,
    emitWin(ev, arg) { (winListeners[ev] || []).forEach((fn) => fn(arg)); },
    emitDoc(ev, arg) { (docListeners[ev] || []).forEach((fn) => fn(arg)); },
  };
}

// 1. Missing pi.sign-in on owner Pi Roam immediately redirects to /w/pi-roam and sets cooldown.
{
  const res = runShell({ tenant: 'alice' });
  assert.deepEqual(res.redirects, ['/w/pi-roam']);
  assert.equal(res.dumpLS()['dsh_cloud_roam_active_target'], 'alice');
  assert.ok(Number(res.dumpSS()['dsh_cloud_roam_auto_sso_ts']) > 0);
}

// 2. Within cooldown window, loop guard suppresses automatic redirect.
{
  const res = runShell({ tenant: 'alice', ssInit: { dsh_cloud_roam_auto_sso_ts: String(Date.now()) } });
  assert.deepEqual(res.redirects, []);
}

// 3. Cross-tenant mismatch stashes previous tenant token and restores owner token using its own
//    restore cooldown (so a subsequent stale-token Signed-out screen can still auto-SSO once).
{
  const resRestore = runShell({
    tenant: 'alice',
    lsInit: {
      dsh_cloud_roam_active_target: 'bob',
      'pi.sign-in': 'bob-tok',
      'dsh_cloud_roam_token:alice': 'alice-tok',
    },
  });
  assert.equal(resRestore.dumpLS()['dsh_cloud_roam_token:bob'], 'bob-tok');
  assert.equal(resRestore.dumpLS()['pi.sign-in'], 'alice-tok');
  assert.equal(resRestore.dumpLS()['dsh_cloud_roam_active_target'], 'alice');
  assert.equal(resRestore.reloaded, true);
  assert.ok(Number(resRestore.dumpSS()['dsh_cloud_roam_restore_ts']) > 0);
  assert.equal(resRestore.dumpSS()['dsh_cloud_roam_auto_sso_ts'], undefined);

  const resSSO = runShell({
    tenant: 'alice',
    lsInit: {
      dsh_cloud_roam_active_target: 'bob',
      'pi.sign-in': 'bob-tok',
    },
  });
  assert.equal(resSSO.dumpLS()['dsh_cloud_roam_token:bob'], 'bob-tok');
  assert.equal(resSSO.dumpLS()['pi.sign-in'], undefined);
  assert.deepEqual(resSSO.redirects, ['/w/pi-roam']);
}

// 4. Stale token that renders Pi Roam's "Signed out" page clears stale token and triggers /w/pi-roam SSO,
//    even when the tab initially loaded in the background and later becomes visible.
{
  const res = runShell({
    tenant: 'alice',
    hidden: true,
    lsInit: { 'pi.sign-in': 'stale-tok', dsh_cloud_roam_active_target: 'alice', 'dsh_cloud_roam_token:alice': 'stale-tok' },
    bodyText: 'Signed out\nOpen a sign-in link to use Pi here.\nOn the computer Pi runs on, the command pi-roam login makes a new sign-in link.',
  });
  assert.deepEqual(res.redirects, []);
  res.doc.hidden = false;
  res.emitDoc('visibilitychange');
  assert.deepEqual(res.redirects, ['/w/pi-roam']);
  assert.equal(res.dumpLS()['pi.sign-in'], undefined);
  assert.equal(res.dumpLS()['dsh_cloud_roam_token:alice'], undefined);
}

// 5. Multi-tab safety: when Tab 2 switches ACTIVE_KEY to bob and updates pi.sign-in, Tab 1 (alice)
//    receiving storage/pagehide events must NOT overwrite ACTIVE_KEY or steal bob's token under alice.
{
  const tab1 = runShell({
    tenant: 'alice',
    lsInit: { 'pi.sign-in': 'alice-tok', dsh_cloud_roam_active_target: 'alice' },
    bodyText: 'Active Pi Roam workspace UI '.repeat(30),
  });
  tab1.ls.setItem('dsh_cloud_roam_active_target', 'bob');
  tab1.ls.setItem('pi.sign-in', 'bob-tok');
  tab1.emitWin('storage', { key: 'pi.sign-in' });
  tab1.emitWin('pagehide');
  assert.equal(tab1.dumpLS()['dsh_cloud_roam_active_target'], 'bob');
  assert.equal(tab1.dumpLS()['dsh_cloud_roam_token:alice'], 'alice-tok');
}

// 6. Collaborator mode NEVER auto-redirects to owner /w/pi-roam even when pi.sign-in is absent.
{
  const res = runShell({ tenant: 'alice', collabTarget: 'bob' });
  assert.deepEqual(res.redirects, []);
  assert.equal(res.dumpLS()['dsh_cloud_roam_active_target'], 'bob');
}
`
	cmd := exec.Command(nodePath, "-e", probeScript)
	cmd.Stdin = bytes.NewReader(workspaceShellJS)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Pi Roam auto-SSO node probe failed: %v\noutput: %s", err, string(out))
	}
}
