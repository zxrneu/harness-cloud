package portal

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

type noopDriver struct{ dataDir string }

func (d *noopDriver) Name() string { return "noop" }
func (d *noopDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	dir := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	_ = os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700)
	return dir, nil
}
func (d *noopDriver) Start(_ context.Context, _ runtime.StartSpec) (*runtime.InstanceHandle, error) {
	return nil, nil
}
func (d *noopDriver) Stop(_ context.Context, _ string, _ string, _ time.Duration) error { return nil }
func (d *noopDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestDesktopDshHomeExportImportAndTraversalRejection(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	_ = cfg.Validate()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &noopDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, _ := authenticator.IssueSessionToken("alice", "alice")

	mux := http.NewServeMux()
	NewHandler(authenticator, mgr, 10*1024*1024).Register(mux)

	// Seed Desktop-format files under alice's .dsh + excluded cache/node_modules.
	vol, _ := drv.EnsureVolume(context.Background(), "alice", 0)
	_ = os.MkdirAll(filepath.Join(vol, ".dsh", "sessions", "s1"), 0o700)
	_ = os.MkdirAll(filepath.Join(vol, ".dsh", "cache"), 0o700)
	_ = os.WriteFile(filepath.Join(vol, ".dsh", "sessions", "s1", "session.v4.jsonl"), []byte("{\"type\":\"session/created\"}\n"), 0o600)
	_ = os.WriteFile(filepath.Join(vol, ".dsh", "cache", "tmp.bin"), []byte("skip-me"), 0o600)

	// Export $DSH_HOME archive.
	recExp := httptest.NewRecorder()
	reqExp := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil)
	reqExp.Header.Set("Authorization", "Bearer "+tok)
	mux.ServeHTTP(recExp, reqExp)
	if recExp.Code != http.StatusOK {
		t.Fatalf("export expected 200, got %d: %s", recExp.Code, recExp.Body.String())
	}
	exportedBytes := recExp.Body.Bytes()

	// Wipe live session file and re-import exported archive.
	_ = os.RemoveAll(filepath.Join(vol, ".dsh", "sessions"))
	recImp := httptest.NewRecorder()
	reqImp := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(exportedBytes))
	reqImp.Header.Set("Authorization", "Bearer "+tok)
	mux.ServeHTTP(recImp, reqImp)
	if recImp.Code != http.StatusOK {
		t.Fatalf("import expected 200, got %d: %s", recImp.Code, recImp.Body.String())
	}
	restored, err := os.ReadFile(filepath.Join(vol, ".dsh", "sessions", "s1", "session.v4.jsonl"))
	if err != nil || string(restored) != "{\"type\":\"session/created\"}\n" {
		t.Fatalf("expected restored session log, got %q err=%v", string(restored), err)
	}
	if _, err := os.Stat(filepath.Join(vol, ".dsh", "cache", "tmp.bin")); !os.IsNotExist(err) {
		t.Fatal("expected cache/ to be excluded from portable export")
	}

	// Malicious path-traversal archive must be rejected with 400.
	var evilBuf bytes.Buffer
	gz := gzip.NewWriter(&evilBuf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o600, Size: 4, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("evil"))
	_ = tw.Close()
	_ = gz.Close()

	recEvil := httptest.NewRecorder()
	reqEvil := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(evilBuf.Bytes()))
	reqEvil.Header.Set("Authorization", "Bearer "+tok)
	mux.ServeHTTP(recEvil, reqEvil)
	if recEvil.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal archive, got %d", recEvil.Code)
	}

	// Backup directory from successful import must be cleaned up automatically.
	entries, err := os.ReadDir(vol)
	if err != nil {
		t.Fatalf("ReadDir(vol): %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".dsh.bak.") {
			t.Fatalf("expected backup dir %q to be cleaned up after import", e.Name())
		}
	}

	// Cross-site browser requests to state-changing export/stop endpoints must be rejected with 403.
	recCSRF := httptest.NewRecorder()
	reqCSRF := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/dsh-home/export?force=1", nil)
	reqCSRF.Header.Set("Authorization", "Bearer "+tok)
	reqCSRF.Header.Set("Sec-Fetch-Site", "cross-site")
	mux.ServeHTTP(recCSRF, reqCSRF)
	if recCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-site export request, got %d", recCSRF.Code)
	}

	// Symlinked .dsh directory must be refused on export.
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "host-secret.txt"), []byte("top-secret"), 0o600)
	_ = os.RemoveAll(filepath.Join(vol, ".dsh"))
	if err := os.Symlink(outside, filepath.Join(vol, ".dsh")); err != nil {
		t.Fatalf("symlink .dsh: %v", err)
	}
	recSym := httptest.NewRecorder()
	reqSym := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil)
	reqSym.Header.Set("Authorization", "Bearer "+tok)
	mux.ServeHTTP(recSym, reqSym)
	if recSym.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 refusing symlinked .dsh export, got %d", recSym.Code)
	}
}

func TestAccountProfilePasswordRotationAndSessions(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	_ = cfg.Validate()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &noopDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
		SessionTTL:    time.Hour,
	})

	hash, _ := auth.HashPassword("initial-pass-123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:           "alice",
		DisplayName:        "Alice",
		Email:              "alice@example.com",
		PasswordHash:       hash,
		Status:             store.UserActive,
		MustChangePassword: true,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok1, _, err := authenticator.CreateUserSession(context.Background(), "alice", "Device1", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession 1: %v", err)
	}
	tok2, _, err := authenticator.CreateUserSession(context.Background(), "alice", "Device2", "127.0.0.2", true)
	if err != nil {
		t.Fatalf("CreateUserSession 2: %v", err)
	}

	mux := http.NewServeMux()
	NewHandler(authenticator, mgr, 10*1024*1024).Register(mux)

	// MustChangePassword blocks /cloud-api/v1/me/start with 403, but allows /account and /password.
	reqStart := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/start", nil)
	reqStart.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok1})
	recStart := httptest.NewRecorder()
	mux.ServeHTTP(recStart, reqStart)
	if recStart.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for start while mustChangePassword=true, got %d", recStart.Code)
	}

	reqAcct := httptest.NewRequest(http.MethodGet, "/account", nil)
	reqAcct.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok1})
	recAcct := httptest.NewRecorder()
	mux.ServeHTTP(recAcct, reqAcct)
	if recAcct.Code != http.StatusOK || !strings.Contains(recAcct.Body.String(), "alice") {
		t.Fatalf("expected 200 /account page, got %d", recAcct.Code)
	}

	// Change password rotates tok1 into a new cookie and revokes tok2 (and old tok1).
	reqPw := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/password", strings.NewReader(`{"currentPassword":"initial-pass-123","newPassword":"new-strong-password-456","confirmPassword":"new-strong-password-456"}`))
	reqPw.Header.Set("Content-Type", "application/json")
	reqPw.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok1})
	recPw := httptest.NewRecorder()
	mux.ServeHTTP(recPw, reqPw)
	if recPw.Code != http.StatusOK {
		t.Fatalf("change password expected 200, got %d body=%s", recPw.Code, recPw.Body.String())
	}

	var rotatedCookie *http.Cookie
	for _, c := range recPw.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			rotatedCookie = c
		}
	}
	if rotatedCookie == nil || rotatedCookie.Value == "" || rotatedCookie.Value == tok1 {
		t.Fatal("expected a rotated session cookie after password change")
	}

	// Old device 2 session must be revoked.
	reqOld2 := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/sessions", nil)
	reqOld2.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok2})
	recOld2 := httptest.NewRecorder()
	mux.ServeHTTP(recOld2, reqOld2)
	if recOld2.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked device 2 session, got %d", recOld2.Code)
	}

	// Rotated session works and mustChangePassword is now false.
	reqNew := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/profile", nil)
	reqNew.AddCookie(rotatedCookie)
	recNew := httptest.NewRecorder()
	mux.ServeHTTP(recNew, reqNew)
	if recNew.Code != http.StatusOK || !strings.Contains(recNew.Body.String(), `"mustChangePassword":false`) {
		t.Fatalf("expected 200 profile with mustChangePassword=false, got %d body=%s", recNew.Code, recNew.Body.String())
	}
}

type logStubDriver struct {
	noopDriver
	rawLogs string
}

func (d *logStubDriver) ReadLogs(_ context.Context, _ string, _ string, _ int) (string, error) {
	return d.rawLogs, nil
}

func TestPortalDiskUsageRedactedLogsAndEnrichedStatus(t *testing.T) {
	dir := t.TempDir()
	hostDir := "/srv/host-dsh-cloud-data"
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.HostDataDir = hostDir
	_ = cfg.Validate()
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &logStubDriver{
		noopDriver: noopDriver{dataDir: dir},
		rawLogs: strings.Join([]string{
			"booting dsh from " + dir + "/tenants/alice/home",
			"host mount: " + hostDir + "/tenants/alice/home",
			"auth header: Bearer eyJhbGciOiJIUzI1NiJ9.supersecretpayload",
			"cookie: dsh_cloud_session=mysessionsecret123; other=ok",
			"virtual token: dsh_vt_abc123XYZ_999",
			"x-dsh-cloud-gateway-secret: topsecretgatewayvalue1234567890",
			"upstream key sk-ant-secretvalue1234567890",
			"normal log line ok",
		}, "\n"),
	}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret, Store: st, SessionTTL: time.Hour})
	tok, _, _ := authenticator.IssueSessionToken("alice", "alice")

	handler := NewHandler(authenticator, mgr, 64*1024*1024)
	mux := http.NewServeMux()
	handler.Register(mux)

	// Seed a workspace file for disk usage calculation.
	vol, _ := drv.EnsureVolume(context.Background(), "alice", 0)
	_ = os.WriteFile(filepath.Join(vol, ".dsh", "hello.txt"), []byte("hello world"), 0o600)

	// 1. Enriched status response.
	reqSt := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/status", nil)
	reqSt.Header.Set("Authorization", "Bearer "+tok)
	recSt := httptest.NewRecorder()
	mux.ServeHTTP(recSt, reqSt)
	if recSt.Code != http.StatusOK {
		t.Fatalf("status expected 200, got %d: %s", recSt.Code, recSt.Body.String())
	}
	stBody := recSt.Body.String()
	for _, want := range []string{`"allowUserLogs":true`, `"idleTimeoutSeconds":`, `"diskQuotaBytes":`, `"maxImportArchiveBytes":67108864`} {
		if !strings.Contains(stBody, want) {
			t.Fatalf("status response missing %s: %s", want, stBody)
		}
	}

	// 2. Disk usage returns counts and strictly omits host volumePath.
	reqDisk := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/disk-usage", nil)
	reqDisk.Header.Set("Authorization", "Bearer "+tok)
	recDisk := httptest.NewRecorder()
	mux.ServeHTTP(recDisk, reqDisk)
	if recDisk.Code != http.StatusOK {
		t.Fatalf("disk-usage expected 200, got %d: %s", recDisk.Code, recDisk.Body.String())
	}
	diskBody := recDisk.Body.String()
	if strings.Contains(diskBody, dir) || strings.Contains(diskBody, "volumePath") {
		t.Fatalf("disk-usage leaked host volumePath: %s", diskBody)
	}
	if !strings.Contains(diskBody, `"usedBytes":11`) || !strings.Contains(diskBody, `"fileCount":1`) {
		t.Fatalf("unexpected disk-usage payload: %s", diskBody)
	}

	// 3. Self-service logs redact secrets, session cookies, DataDir, and HostDataDir.
	reqLogs := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/logs?tail=100", nil)
	reqLogs.Header.Set("Authorization", "Bearer "+tok)
	recLogs := httptest.NewRecorder()
	mux.ServeHTTP(recLogs, reqLogs)
	if recLogs.Code != http.StatusOK {
		t.Fatalf("logs expected 200, got %d: %s", recLogs.Code, recLogs.Body.String())
	}
	logsBody := recLogs.Body.String()
	for _, leaked := range []string{"dsh_vt_abc123XYZ_999", "supersecretpayload", "mysessionsecret123", "topsecretgatewayvalue1234567890", "sk-ant-secretvalue1234567890", dir, hostDir} {
		if strings.Contains(logsBody, leaked) {
			t.Fatalf("logs endpoint leaked sensitive string %q in %s", leaked, logsBody)
		}
	}
	if !strings.Contains(logsBody, "dsh_vt_[REDACTED]") || !strings.Contains(logsBody, "dsh_cloud_session=[REDACTED]") || !strings.Contains(logsBody, "normal log line ok") {
		t.Fatalf("logs endpoint missing expected redacted/normal output: %s", logsBody)
	}

	// 4. MustChangePassword accounts are blocked from reading logs with 403.
	pwHash, _ := auth.HashPassword("temp-password-123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:           "bob",
		PasswordHash:       pwHash,
		Status:             store.UserActive,
		MustChangePassword: true,
	}); err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	bobCookie, _, err := authenticator.CreateUserSession(context.Background(), "bob", "UA", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession bob: %v", err)
	}
	reqBobLogs := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/logs", nil)
	reqBobLogs.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: bobCookie})
	recBobLogs := httptest.NewRecorder()
	mux.ServeHTTP(recBobLogs, reqBobLogs)
	if recBobLogs.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for logs while mustChangePassword=true, got %d", recBobLogs.Code)
	}

	// 5. Disabling allowUserLogs blocks /logs with 403 and updates /status.
	handler.SetAllowUserLogs(false)
	recLogsOff := httptest.NewRecorder()
	mux.ServeHTTP(recLogsOff, reqLogs)
	if recLogsOff.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allowUserLogs=false, got %d: %s", recLogsOff.Code, recLogsOff.Body.String())
	}
	recStOff := httptest.NewRecorder()
	mux.ServeHTTP(recStOff, reqSt)
	if !strings.Contains(recStOff.Body.String(), `"allowUserLogs":false`) {
		t.Fatalf("expected allowUserLogs=false in status, got %s", recStOff.Body.String())
	}
}

func setupPortalTestEnv(t *testing.T, sessionTTL time.Duration) (*http.ServeMux, *Handler, *auth.Authenticator, *store.Store, *noopDriver) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	if sessionTTL > 0 {
		cfg.SessionTTL = sessionTTL
		cfg.RememberSessionTTL = sessionTTL * 2
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "portal-test.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &noopDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret:      cfg.AuthSigningSecret,
		Store:              st,
		SessionTTL:         cfg.SessionTTL,
		RememberSessionTTL: cfg.RememberSessionTTL,
	})
	h := NewHandler(authenticator, mgr, 10*1024*1024)
	mux := http.NewServeMux()
	h.Register(mux)
	return mux, h, authenticator, st, drv
}

func createPortalUserSession(t *testing.T, st *store.Store, a *auth.Authenticator, username string, mustChange bool) (*http.Cookie, string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.GetUser(ctx, username); err != nil {
		pwHash, err := auth.HashPassword("portal-password-123")
		if err != nil {
			t.Fatalf("HashPassword: %v", err)
		}
		if _, err := st.CreateUser(ctx, store.UserRecord{
			Username:           username,
			DisplayName:        username,
			PasswordHash:       pwHash,
			Status:             store.UserActive,
			MustChangePassword: mustChange,
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", username, err)
		}
	}
	rawTok, sess, err := a.CreateUserSession(ctx, username, "test-ua", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession(%s): %v", username, err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: rawTok}, sess.SessionID
}

func TestPortalRoutingMethodMatrixAndReservedSessionPath(t *testing.T) {
	mux, _, authenticator, st, _ := setupPortalTestEnv(t, 0)
	cookie1, sessID1 := createPortalUserSession(t, st, authenticator, "alice", false)
	cookie2, _ := createPortalUserSession(t, st, authenticator, "alice", false)

	// 1. Wrong methods return 405 Method Not Allowed across every portal route.
	wrongMethods := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/account"},
		{http.MethodPost, "/account/assets/account.js"},
		{http.MethodDelete, "/cloud-api/v1/me/profile"},
		{http.MethodGet, "/cloud-api/v1/me/password"},
		{http.MethodPost, "/cloud-api/v1/me/sessions"},
		{http.MethodGet, "/cloud-api/v1/me/sessions/revoke-others"},
		{http.MethodPost, "/cloud-api/v1/me/sessions/sess_abc"},
		{http.MethodGet, "/cloud-api/v1/me/sessions/sess_abc"},
		{http.MethodGet, "/cloud-api/v1/me/logout-all"},
		{http.MethodPost, "/cloud-api/v1/me/status"},
		{http.MethodPost, "/cloud-api/v1/me/disk-usage"},
		{http.MethodPost, "/cloud-api/v1/me/logs"},
		{http.MethodGet, "/cloud-api/v1/me/start"},
		{http.MethodGet, "/cloud-api/v1/me/stop"},
		{http.MethodGet, "/cloud-api/v1/me/restart"},
		{http.MethodPost, "/cloud-api/v1/me/dsh-home/export"},
		{http.MethodHead, "/cloud-api/v1/me/dsh-home/export"},
		{http.MethodGet, "/cloud-api/v1/me/dsh-home/import"},
	}
	for _, tc := range wrongMethods {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.AddCookie(cookie1)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: got %d, want 405", tc.method, tc.path, rec.Code)
		}
	}

	// 2. Trap 4a: DELETE /cloud-api/v1/me/sessions/revoke-others returns 405 + Allow: POST
	// both when authenticated and when unauthenticated.
	for _, tc := range []struct {
		name   string
		cookie *http.Cookie
	}{
		{"unauthenticated", nil},
		{"authenticated", cookie1},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/cloud-api/v1/me/sessions/revoke-others", nil)
		if tc.cookie != nil {
			req.AddCookie(tc.cookie)
		}
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
			t.Fatalf("DELETE .../revoke-others (%s): got %d Allow=%q, want 405 POST", tc.name, rec.Code, rec.Header().Get("Allow"))
		}
	}

	// 3. HEAD /account: 302 unauthenticated, 200 authenticated.
	recHeadUnauth := httptest.NewRecorder()
	mux.ServeHTTP(recHeadUnauth, httptest.NewRequest(http.MethodHead, "/account", nil))
	if recHeadUnauth.Code != http.StatusFound {
		t.Fatalf("HEAD /account unauthed: got %d, want 302", recHeadUnauth.Code)
	}
	recHeadAuth := httptest.NewRecorder()
	reqHeadAuth := httptest.NewRequest(http.MethodHead, "/account", nil)
	reqHeadAuth.AddCookie(cookie1)
	mux.ServeHTTP(recHeadAuth, reqHeadAuth)
	if recHeadAuth.Code != http.StatusOK {
		t.Fatalf("HEAD /account authed: got %d, want 200", recHeadAuth.Code)
	}

	// 4. Empty or multi-segment session paths return 404.
	for _, path := range []string{"/cloud-api/v1/me/sessions/", "/cloud-api/v1/me/sessions/a/b", "/cloud-api/v1/me/sessions/a%2Fb"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, path, nil)
		req.AddCookie(cookie1)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("DELETE %s: got %d, want 404", path, rec.Code)
		}
	}

	// 5. POST revoke-others revokes cookie2, keeps cookie1; DELETE unknown -> 404; DELETE current clears cookie.
	recRevoke := httptest.NewRecorder()
	reqRevoke := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/sessions/revoke-others", nil)
	reqRevoke.AddCookie(cookie1)
	mux.ServeHTTP(recRevoke, reqRevoke)
	if recRevoke.Code != http.StatusOK || !strings.Contains(recRevoke.Body.String(), `"revoked":1`) {
		t.Fatalf("POST revoke-others: got %d %s", recRevoke.Code, recRevoke.Body.String())
	}
	// Verify cookie2 was revoked.
	recCheck2 := httptest.NewRecorder()
	reqCheck2 := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/profile", nil)
	reqCheck2.AddCookie(cookie2)
	mux.ServeHTTP(recCheck2, reqCheck2)
	if recCheck2.Code != http.StatusUnauthorized {
		t.Fatalf("revoked cookie2 expected 401, got %d", recCheck2.Code)
	}

	recMissing := httptest.NewRecorder()
	reqMissing := httptest.NewRequest(http.MethodDelete, "/cloud-api/v1/me/sessions/does-not-exist", nil)
	reqMissing.AddCookie(cookie1)
	mux.ServeHTTP(recMissing, reqMissing)
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("DELETE unknown session: got %d, want 404", recMissing.Code)
	}

	recDelSelf := httptest.NewRecorder()
	reqDelSelf := httptest.NewRequest(http.MethodDelete, "/cloud-api/v1/me/sessions/"+sessID1, nil)
	reqDelSelf.AddCookie(cookie1)
	mux.ServeHTTP(recDelSelf, reqDelSelf)
	if recDelSelf.Code != http.StatusOK || !strings.Contains(recDelSelf.Body.String(), `"deleted":true`) {
		t.Fatalf("DELETE current session: got %d %s", recDelSelf.Code, recDelSelf.Body.String())
	}
	cleared := false
	for _, c := range recDelSelf.Result().Cookies() {
		if c.Name == auth.SessionCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("deleting current session must clear session cookie")
	}
}

func TestPortalCSRFProtectionMatrix(t *testing.T) {
	mux, _, authenticator, st, _ := setupPortalTestEnv(t, 0)
	cookie, _ := createPortalUserSession(t, st, authenticator, "alice", false)

	csrfRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodPatch, "/cloud-api/v1/me/profile"},
		{http.MethodPost, "/cloud-api/v1/me/password"},
		{http.MethodPost, "/cloud-api/v1/me/sessions/revoke-others"},
		{http.MethodDelete, "/cloud-api/v1/me/sessions/sess_123"},
		{http.MethodPost, "/cloud-api/v1/me/logout-all"},
		{http.MethodPost, "/cloud-api/v1/me/start"},
		{http.MethodPost, "/cloud-api/v1/me/stop"},
		{http.MethodPost, "/cloud-api/v1/me/restart"},
		{http.MethodGet, "/cloud-api/v1/me/dsh-home/export"},
		{http.MethodPost, "/cloud-api/v1/me/dsh-home/import"},
	}

	for _, tc := range csrfRoutes {
		recFetch := httptest.NewRecorder()
		reqFetch := httptest.NewRequest(tc.method, "https://dsh.example.com"+tc.path, nil)
		reqFetch.AddCookie(cookie)
		reqFetch.Header.Set("Sec-Fetch-Site", "cross-site")
		mux.ServeHTTP(recFetch, reqFetch)
		if recFetch.Code != http.StatusForbidden || !strings.Contains(recFetch.Body.String(), "cross-site request rejected") {
			t.Fatalf("Sec-Fetch-Site cross-site %s %s: got %d %q, want 403", tc.method, tc.path, recFetch.Code, recFetch.Body.String())
		}

		recOrigin := httptest.NewRecorder()
		reqOrigin := httptest.NewRequest(tc.method, "https://dsh.example.com"+tc.path, nil)
		reqOrigin.AddCookie(cookie)
		reqOrigin.Header.Set("Origin", "https://evil.example.com")
		mux.ServeHTTP(recOrigin, reqOrigin)
		if recOrigin.Code != http.StatusForbidden {
			t.Fatalf("cross-origin Origin %s %s: got %d, want 403", tc.method, tc.path, recOrigin.Code)
		}
	}
}

func TestPortalSlidingVsNonSlidingSessionRenewal(t *testing.T) {
	ttl := 10 * time.Minute
	mux, _, authenticator, st, _ := setupPortalTestEnv(t, ttl)
	ctx := context.Background()

	ageSession := func(cookie *http.Cookie) (string, time.Time) {
		hash := auth.HashSessionToken(cookie.Value)
		view, err := st.LookupSessionByTokenHash(ctx, hash)
		if err != nil {
			t.Fatalf("LookupSessionByTokenHash: %v", err)
		}
		nearExpiry := time.Now().UTC().Add(3 * time.Minute)
		if err := st.TouchSession(ctx, view.Session.SessionID, time.Now().UTC().Add(-7*time.Minute), &nearExpiry); err != nil {
			t.Fatalf("TouchSession: %v", err)
		}
		return hash, nearExpiry
	}

	// Non-sliding routes (/status, /disk-usage, /logs) must NOT emit Set-Cookie or extend DB ExpiresAt.
	cookie1, _ := createPortalUserSession(t, st, authenticator, "alice", false)
	hash1, nearExpiry1 := ageSession(cookie1)

	for _, path := range []string{"/cloud-api/v1/me/status", "/cloud-api/v1/me/disk-usage", "/cloud-api/v1/me/logs"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie1)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d %s", path, rec.Code, rec.Body.String())
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatalf("GET %s emitted Set-Cookie on non-sliding route: %+v", path, rec.Result().Cookies())
		}
		view, err := st.LookupSessionByTokenHash(ctx, hash1)
		if err != nil {
			t.Fatalf("LookupSessionByTokenHash after %s: %v", path, err)
		}
		if diff := view.Session.ExpiresAt.Sub(nearExpiry1); diff > time.Second || diff < -time.Second {
			t.Fatalf("GET %s unexpectedly extended ExpiresAt by %v", path, diff)
		}
	}

	// Sliding routes (/profile, /sessions, /account) MUST emit Set-Cookie and extend DB ExpiresAt.
	for _, path := range []string{"/cloud-api/v1/me/profile", "/cloud-api/v1/me/sessions", "/account"} {
		c, _ := createPortalUserSession(t, st, authenticator, "alice", false)
		hash, _ := ageSession(c)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(c)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d %s", path, rec.Code, rec.Body.String())
		}
		renewedCookie := false
		for _, sc := range rec.Result().Cookies() {
			if sc.Name == auth.SessionCookieName {
				renewedCookie = true
			}
		}
		if !renewedCookie {
			t.Fatalf("GET %s expected refreshed %s Set-Cookie", path, auth.SessionCookieName)
		}
		view, err := st.LookupSessionByTokenHash(ctx, hash)
		if err != nil {
			t.Fatalf("LookupSessionByTokenHash after %s: %v", path, err)
		}
		if time.Until(view.Session.ExpiresAt) < 8*time.Minute {
			t.Fatalf("GET %s did not extend ExpiresAt: remaining=%v", path, time.Until(view.Session.ExpiresAt))
		}
	}
}

func TestPortalMustChangePasswordMatrix(t *testing.T) {
	mux, handler, authenticator, st, _ := setupPortalTestEnv(t, 0)
	mustCookie, _ := createPortalUserSession(t, st, authenticator, "bob", true)
	normalCookie, _ := createPortalUserSession(t, st, authenticator, "carol", false)

	// 1. Blocked routes while MustChangePassword=true -> 403 plain text "password change required"
	// (including /logs even when allowUserLogs=false, proving MustChangePassword is checked first).
	handler.SetAllowUserLogs(false)
	blocked := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/cloud-api/v1/me/logs"},
		{http.MethodPost, "/cloud-api/v1/me/start"},
		{http.MethodPost, "/cloud-api/v1/me/stop"},
		{http.MethodPost, "/cloud-api/v1/me/restart"},
		{http.MethodGet, "/cloud-api/v1/me/dsh-home/export"},
		{http.MethodPost, "/cloud-api/v1/me/dsh-home/import"},
	}
	for _, tc := range blocked {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.AddCookie(mustCookie)
		mux.ServeHTTP(rec, req)
		var ae struct {
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		if rec.Code != http.StatusForbidden || json.Unmarshal(rec.Body.Bytes(), &ae) != nil || ae.Code != "PASSWORD_CHANGE_REQUIRED" || ae.Error != "password change required" {
			t.Fatalf("MustChangePassword %s %s: got %d %q, want 403 JSON PASSWORD_CHANGE_REQUIRED", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 2. Trap 6: GET /logs with MustChangePassword=false and allowUserLogs=false returns structured JSON 403.
	recDisabled := httptest.NewRecorder()
	reqDisabled := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/logs", nil)
	reqDisabled.AddCookie(normalCookie)
	mux.ServeHTTP(recDisabled, reqDisabled)
	if recDisabled.Code != http.StatusForbidden || !strings.HasPrefix(recDisabled.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("allowUserLogs=false GET /logs: got %d ct=%q body=%s", recDisabled.Code, recDisabled.Header().Get("Content-Type"), recDisabled.Body.String())
	}
	var logErr struct {
		Error    string `json:"error"`
		Disabled bool   `json:"disabled"`
	}
	if err := json.Unmarshal(recDisabled.Body.Bytes(), &logErr); err != nil || !logErr.Disabled || logErr.Error != "管理员已关闭用户自助日志查看功能" {
		t.Fatalf("unexpected disabled logs JSON: %s (err=%v)", recDisabled.Body.String(), err)
	}

	// 3. Allowed routes while MustChangePassword=true.
	allowed := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/account", ""},
		{http.MethodGet, "/cloud-api/v1/me/profile", ""},
		{http.MethodPatch, "/cloud-api/v1/me/profile", `{"displayName":"Bob Updated","email":"bob@example.com"}`},
		{http.MethodGet, "/cloud-api/v1/me/sessions", ""},
		{http.MethodPost, "/cloud-api/v1/me/sessions/revoke-others", ""},
		{http.MethodGet, "/cloud-api/v1/me/status", ""},
		{http.MethodGet, "/cloud-api/v1/me/disk-usage", ""},
		{http.MethodPost, "/cloud-api/v1/me/logout-all", ""},
	}
	for _, tc := range allowed {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.AddCookie(mustCookie)
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("allowed MustChangePassword %s %s: got %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestAccountPageAndStaticAssets(t *testing.T) {
	mux, h, authenticator, st, _ := setupPortalTestEnv(t, 0)
	cookie, _ := createPortalUserSession(t, st, authenticator, "alice", false)

	// 1. Authenticated GET /account renders semantic HTML referencing external assets and data-username.
	recPage := httptest.NewRecorder()
	reqPage := httptest.NewRequest(http.MethodGet, "/account", nil)
	reqPage.AddCookie(cookie)
	mux.ServeHTTP(recPage, reqPage)
	if recPage.Code != http.StatusOK {
		t.Fatalf("GET /account: got %d, want 200", recPage.Code)
	}
	if got := recPage.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("GET /account Content-Type=%q", got)
	}
	if got := recPage.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("GET /account Cache-Control=%q", got)
	}
	pageBody := recPage.Body.String()
	for _, want := range []string{
		`data-username="alice"`,
		"dsh-cloud-color-scheme",
		"/auth/assets/auth.css",
		"/account/assets/account.css",
		"/account/assets/cloud-common.js",
		"/account/assets/account-backup.js",
		"/account/assets/account.js",
	} {
		if !strings.Contains(pageBody, want) {
			t.Fatalf("GET /account missing %q", want)
		}
	}
	for _, forbidden := range []string{"{{USERNAME}}", "function exportDshHome"} {
		if strings.Contains(pageBody, forbidden) {
			t.Fatalf("GET /account unexpectedly contains %q", forbidden)
		}
	}

	// 2. All 4 allowlisted assets are publicly served (GET + HEAD) without auth cookie.
	expectedAssets := []struct {
		name      string
		wantCT    string
		mustMatch []string
	}{
		{"account.css", "text/css; charset=utf-8", []string{".acct-shell", ".backup-file-chip"}},
		{"cloud-common.js", "text/javascript; charset=utf-8", []string{"DshCloudCommon", "Firecracker MicroVM"}},
		{"account.js", "text/javascript; charset=utf-8", []string{"DshAccountBackup", "DshCloudCommon"}},
		{"account-backup.js", "text/javascript; charset=utf-8", []string{"initBackupSection", "DshAccountBackup"}},
	}
	for _, tc := range expectedAssets {
		urlPath := "/account/assets/" + tc.name

		recGet := httptest.NewRecorder()
		mux.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, urlPath, nil))
		if recGet.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200", urlPath, recGet.Code)
		}
		if got := recGet.Header().Get("Content-Type"); got != tc.wantCT {
			t.Fatalf("GET %s Content-Type=%q, want %q", urlPath, got, tc.wantCT)
		}
		if got := recGet.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("GET %s Cache-Control=%q, want no-cache", urlPath, got)
		}
		if got := recGet.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("GET %s X-Content-Type-Options=%q, want nosniff", urlPath, got)
		}
		if recGet.Body.Len() == 0 {
			t.Fatalf("GET %s: expected non-empty body", urlPath)
		}
		for _, marker := range tc.mustMatch {
			if !strings.Contains(recGet.Body.String(), marker) {
				t.Fatalf("GET %s missing marker %q", urlPath, marker)
			}
		}

		recHead := httptest.NewRecorder()
		mux.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, urlPath, nil))
		if recHead.Code != http.StatusOK {
			t.Fatalf("HEAD %s: got %d, want 200", urlPath, recHead.Code)
		}
		if got := recHead.Header().Get("Content-Type"); got != tc.wantCT {
			t.Fatalf("HEAD %s Content-Type=%q, want %q", urlPath, got, tc.wantCT)
		}
		if got := recHead.Header().Get("Cache-Control"); got != "no-cache" {
			t.Fatalf("HEAD %s Cache-Control=%q, want no-cache", urlPath, got)
		}
		if got := recHead.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("HEAD %s X-Content-Type-Options=%q, want nosniff", urlPath, got)
		}
		if recHead.Body.Len() != 0 {
			t.Fatalf("HEAD %s: expected empty body, got %d bytes", urlPath, recHead.Body.Len())
		}
	}

	// 3. 1-to-1 embedded asset completeness check.
	if err := fs.WalkDir(accountAssets, "assets", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".css") && !strings.HasSuffix(path, ".js") {
			return nil
		}
		rel := strings.TrimPrefix(path, "assets/")
		if _, ok := accountStaticAssets[rel]; !ok {
			t.Errorf("embedded asset %q is missing from accountStaticAssets allowlist", rel)
		}
		return nil
	}); err != nil {
		t.Fatalf("fs.WalkDir(accountAssets): %v", err)
	}
	for name, spec := range accountStaticAssets {
		if len(spec.bytes) > 0 {
			continue
		}
		raw, err := accountAssets.ReadFile(spec.embedPath)
		if err != nil || len(raw) == 0 {
			t.Errorf("allowlisted asset %q unreadable or empty: err=%v len=%d", name, err, len(raw))
		}
	}

	// 4. Disallowed HTTP methods return 405 (via mux and direct handler invocation).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/account/assets/account.js"},
		{http.MethodPut, "/account/assets/account.css"},
		{http.MethodDelete, "/account/assets/cloud-common.js"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s via mux: got %d, want 405", tc.method, tc.path, rec.Code)
		}
	}
	recDirectPost := httptest.NewRecorder()
	h.handleAccountAsset(recDirectPost, httptest.NewRequest(http.MethodPost, "/account/assets/account.js", nil))
	if recDirectPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct POST handleAccountAsset: got %d, want 405", recDirectPost.Code)
	}

	// 5. Unknown, HTML, multi-segment, and encoded traversal paths return 404.
	for _, badPath := range []string{
		"/account/assets/",
		"/account/assets/account.html",
		"/account/assets/secret.txt",
		"/account/assets/unknown.js",
		"/account/assets/a/b",
		"/account/assets/%2e%2e",
		"/account/assets/%2e%2e/account_ui.go",
		"/account/assets/..%2Faccount_ui.go",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, badPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s via mux: got %d, want 404", badPath, rec.Code)
		}
	}

	// 6. Unencoded .. triggers Go ServeMux 307 clean-path redirect, while direct handler returns 404.
	recMuxTraversal := httptest.NewRecorder()
	mux.ServeHTTP(recMuxTraversal, httptest.NewRequest(http.MethodGet, "/account/assets/../account_ui.go", nil))
	if recMuxTraversal.Code != http.StatusTemporaryRedirect {
		t.Fatalf("GET /account/assets/../account_ui.go via mux: got %d, want 307", recMuxTraversal.Code)
	}
	recDirectTraversal := httptest.NewRecorder()
	h.handleAccountAsset(recDirectTraversal, httptest.NewRequest(http.MethodGet, "/account/assets/../account_ui.go", nil))
	if recDirectTraversal.Code != http.StatusNotFound {
		t.Fatalf("direct handleAccountAsset(/account/assets/../account_ui.go): got %d, want 404", recDirectTraversal.Code)
	}
}

type fakeHomeArchiverDriver struct {
	noopDriver
	exportCalls int
	exportData  []byte
	exportErr   error
	importErr   error
	lastImport  []byte
}

func (d *fakeHomeArchiverDriver) ExportDshHome(_ context.Context, _ string, dst io.Writer) error {
	d.exportCalls++
	if d.exportErr != nil {
		return d.exportErr
	}
	_, err := dst.Write(d.exportData)
	return err
}

func (d *fakeHomeArchiverDriver) ImportDshHome(_ context.Context, _ string, src io.Reader, maxUncompressedBytes int64) error {
	if d.importErr != nil {
		return d.importErr
	}
	buf, err := runtime.ValidateAndBufferTarGz(src, maxUncompressedBytes)
	if err != nil {
		return err
	}
	d.lastImport = buf
	return nil
}

func makeTestTarGz(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("tar WriteHeader: %v", err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatalf("tar Write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip Close: %v", err)
	}
	return buf.Bytes()
}

func TestPortalHomeArchiverExportImportDispatch(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "archiver.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	validTarGz := makeTestTarGz(t, "config.yml", []byte("theme: dark\n"))
	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &fakeHomeArchiverDriver{
		noopDriver: noopDriver{dataDir: dir},
		exportData: validTarGz,
	}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, err := authenticator.IssueSessionToken("alice", "alice")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}

	const importLimit = 64 * 1024
	mux := http.NewServeMux()
	NewHandler(authenticator, mgr, importLimit).Register(mux)

	do := func(method, path string, body io.Reader) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Authorization", "Bearer "+tok)
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. HEAD /export must return 405 without invoking HomeArchiver.ExportDshHome.
	if rec := do(http.MethodHead, "/cloud-api/v1/me/dsh-home/export", nil); rec.Code != http.StatusMethodNotAllowed || drv.exportCalls != 0 {
		t.Fatalf("HEAD export: got code=%d exportCalls=%d, want 405 and 0", rec.Code, drv.exportCalls)
	}

	// 2. GET /export streams via HomeArchiver with gzip, attachment, and no-store headers.
	recExp := do(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil)
	if recExp.Code != http.StatusOK ||
		recExp.Header().Get("Content-Type") != "application/gzip" ||
		recExp.Header().Get("Content-Disposition") != `attachment; filename="dsh-home-alice.tar.gz"` ||
		recExp.Header().Get("Cache-Control") != "no-store" ||
		!bytes.Equal(recExp.Body.Bytes(), validTarGz) || drv.exportCalls != 1 {
		t.Fatalf("GET export mismatch: code=%d ct=%q disp=%q cc=%q len=%d calls=%d",
			recExp.Code, recExp.Header().Get("Content-Type"), recExp.Header().Get("Content-Disposition"),
			recExp.Header().Get("Cache-Control"), recExp.Body.Len(), drv.exportCalls)
	}

	// 3. POST /import accepts a valid tar.gz archive via HomeArchiver.
	if rec := do(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(validTarGz)); rec.Code != http.StatusOK || !bytes.Equal(drv.lastImport, validTarGz) {
		t.Fatalf("valid import: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. POST /import returns 400 Bad Request on corrupt archive (runtime.ErrInvalidArchive).
	if rec := do(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", strings.NewReader("not-a-valid-tar-gz")); rec.Code != http.StatusBadRequest {
		t.Fatalf("corrupt import: got %d, want 400", rec.Code)
	}

	// 5. POST /import returns 413 when an incompressible archive exceeds maxImportBytes.
	incompressible := make([]byte, importLimit+16*1024)
	if _, err := rand.Read(incompressible); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	oversizedTarGz := makeTestTarGz(t, "blob.bin", incompressible)
	if rec := do(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(oversizedTarGz)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized import: got %d body=%s, want 413", rec.Code, rec.Body.String())
	}
}

func TestPortalImportCollisionsDanglingSymlinkAndSanitized500(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &noopDriver{dataDir: dir}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, err := authenticator.IssueSessionToken("alice", "alice")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	mux := http.NewServeMux()
	NewHandler(authenticator, mgr, 1<<20).Register(mux)

	doImport := func(body []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Archive with file/dir path collision returns 400 Bad Request without leaking host dir.
	var collBuf bytes.Buffer
	gzw := gzip.NewWriter(&collBuf)
	tw := tar.NewWriter(gzw)
	_ = tw.WriteHeader(&tar.Header{Name: "foo", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("x"))
	_ = tw.WriteHeader(&tar.Header{Name: "foo/bar", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("y"))
	_ = tw.Close()
	_ = gzw.Close()

	recColl := doImport(collBuf.Bytes())
	if recColl.Code != http.StatusBadRequest {
		t.Fatalf("collision import: got %d body=%q, want 400", recColl.Code, recColl.Body.String())
	}
	if strings.Contains(recColl.Body.String(), dir) {
		t.Fatalf("collision import leaked host path %q in %q", dir, recColl.Body.String())
	}

	// 2. Dangling .dsh symlink in tenant volume must be backed up via os.Lstat and replaced cleanly.
	volPath, err := drv.EnsureVolume(context.Background(), "alice", 0)
	if err != nil {
		t.Fatalf("EnsureVolume: %v", err)
	}
	liveDsh := filepath.Join(volPath, ".dsh")
	_ = os.RemoveAll(liveDsh)
	if err := os.Symlink("/nonexistent/dangling/target", liveDsh); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	validTarGz := makeTestTarGz(t, "settings.yml", []byte("ok: true\n"))
	recDangling := doImport(validTarGz)
	if recDangling.Code != http.StatusOK {
		t.Fatalf("import over dangling .dsh symlink: got %d body=%q, want 200", recDangling.Code, recDangling.Body.String())
	}
	fi, err := os.Lstat(liveDsh)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected real .dsh directory after import, got fi=%v err=%v", fi, err)
	}

	// 3. Unexpected 500 error during import must NOT echo host filesystem paths to the client.
	badVolDriver := &fakeHomeArchiverDriver{
		noopDriver: noopDriver{dataDir: dir},
		importErr:  errors.New("open " + dir + "/secret/host/path: permission denied"),
	}
	mgr2 := orchestrator.NewManager(cfg, st, badVolDriver, llm, nil)
	mux2 := http.NewServeMux()
	NewHandler(authenticator, mgr2, 1<<20).Register(mux2)
	rec500 := httptest.NewRecorder()
	req500 := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/dsh-home/import", bytes.NewReader(validTarGz))
	req500.Header.Set("Authorization", "Bearer "+tok)
	mux2.ServeHTTP(rec500, req500)
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on unexpected import error, got %d", rec500.Code)
	}
	if strings.Contains(rec500.Body.String(), dir) {
		t.Fatalf("500 import response leaked host path %q in %q", dir, rec500.Body.String())
	}
}

func TestPortalExportPreWriteErrorReturns500Not200EmptyGzip(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "export-err.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &fakeHomeArchiverDriver{
		noopDriver: noopDriver{dataDir: dir},
		exportErr:  errors.New("cubesandbox: envd unavailable"),
	}
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, err := authenticator.IssueSessionToken("alice", "alice")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	mux := http.NewServeMux()
	NewHandler(authenticator, mgr, 1<<20).Register(mux)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when ExportDshHome fails before writing, got %d ct=%q bodyLen=%d",
			rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	if strings.Contains(rec.Header().Get("Content-Type"), "application/gzip") {
		t.Fatalf("error response must not have application/gzip Content-Type: %q", rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Disposition") != "" {
		t.Fatalf("error response must not have Content-Disposition: %q", rec.Header().Get("Content-Disposition"))
	}

	// Verify runtime.ArchiveDir writes 0 bytes on walk error (nonexistent directory).
	var buf bytes.Buffer
	if err := runtime.ArchiveDir(filepath.Join(dir, "does-not-exist"), &buf, nil); err == nil {
		t.Fatal("expected ArchiveDir to error on nonexistent directory")
	}
	if buf.Len() != 0 {
		t.Fatalf("expected ArchiveDir to write 0 bytes on pre-write walk error, got %d bytes", buf.Len())
	}
}

func TestPortalImportOverDanglingDshSymlinkWithRealLocalProcessDriver(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "local-dangling.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "", st)

	// Exercise the real LocalProcessDriver (not noopDriver) so EnsureVolume runs inside WithQuiescedTenant.
	drv := runtime.NewLocalProcessDriver(runtime.LocalConfig{DataDir: dir})
	mgr := orchestrator.NewManager(cfg, st, drv, llm, nil)
	authenticator := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret})
	tok, _, err := authenticator.IssueSessionToken("alice", "alice")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	mux := http.NewServeMux()
	NewHandler(authenticator, mgr, 1<<20).Register(mux)

	volPath, err := drv.EnsureVolume(context.Background(), "alice", 0)
	if err != nil {
		t.Fatalf("EnsureVolume: %v", err)
	}
	liveDsh := filepath.Join(volPath, ".dsh")
	if err := os.RemoveAll(liveDsh); err != nil {
		t.Fatalf("remove .dsh: %v", err)
	}
	if err := os.Symlink("/nonexistent/dangling/target", liveDsh); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}

	// Export must still refuse the symlinked .dsh directory with 500 (not 200 gzip).
	recExport := httptest.NewRecorder()
	reqExport := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", nil)
	reqExport.Header.Set("Authorization", "Bearer "+tok)
	mux.ServeHTTP(recExport, reqExport)
	if recExport.Code != http.StatusInternalServerError {
		t.Fatalf("export with dangling .dsh symlink: got %d ct=%q, want 500", recExport.Code, recExport.Header().Get("Content-Type"))
	}
	if strings.Contains(recExport.Header().Get("Content-Type"), "application/gzip") {
		t.Fatalf("failed export must not emit application/gzip header: %q", recExport.Header().Get("Content-Type"))
	}

	// Import must succeed with 200 OK and atomically replace the dangling symlink with a real directory.
	validTarGz := makeTestTarGz(t, "settings.yml", []byte("recovered: true\n"))
	recImport := httptest.NewRecorder()
	reqImport := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/dsh-home/import?force=1", bytes.NewReader(validTarGz))
	reqImport.Header.Set("Authorization", "Bearer "+tok)
	mux.ServeHTTP(recImport, reqImport)
	if recImport.Code != http.StatusOK {
		t.Fatalf("import over dangling .dsh symlink with real LocalProcessDriver: got %d body=%q, want 200", recImport.Code, recImport.Body.String())
	}
	fi, err := os.Lstat(liveDsh)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected real .dsh directory after import, got fi=%v err=%v", fi, err)
	}
	gotSettings, err := os.ReadFile(filepath.Join(liveDsh, "settings.yml"))
	if err != nil || string(gotSettings) != "recovered: true\n" {
		t.Fatalf("expected imported settings.yml, got %q err=%v", string(gotSettings), err)
	}
}

func TestLazyArchiveWriterIgnoresZeroLengthWrites(t *testing.T) {
	rec := httptest.NewRecorder()
	lw := &lazyArchiveWriter{w: rec, filename: "test.tar.gz"}

	for _, empty := range [][]byte{nil, {}} {
		n, err := lw.Write(empty)
		if err != nil || n != 0 {
			t.Fatalf("zero-length Write(%v) = (%d, %v), want (0, nil)", empty, n, err)
		}
		if lw.wrote {
			t.Fatal("zero-length Write must not mark lazyArchiveWriter as written")
		}
		if rec.Header().Get("Content-Type") != "" || rec.Header().Get("Content-Disposition") != "" {
			t.Fatalf("zero-length Write must not set download headers: %v", rec.Header())
		}
	}

	n, err := lw.Write([]byte("payload"))
	if err != nil || n != 7 || !lw.wrote {
		t.Fatalf("non-empty Write = (%d, %v) wrote=%v, want (7, nil) wrote=true", n, err, lw.wrote)
	}
	if rec.Header().Get("Content-Type") != "application/gzip" {
		t.Fatalf("Content-Type = %q, want application/gzip", rec.Header().Get("Content-Type"))
	}
}
