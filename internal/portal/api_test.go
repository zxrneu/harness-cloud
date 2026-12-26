package portal

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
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

