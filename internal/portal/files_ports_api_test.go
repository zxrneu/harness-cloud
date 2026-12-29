package portal

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func setupPortalFilesAndPortsEnv(t *testing.T) (*http.ServeMux, *orchestrator.Manager, *auth.Authenticator, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "portal.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Driver = "local"
	cfg.PublicBaseURL = "http://localhost:8090"
	cfg.PreviewSharingEnabled = true
	cfg.DefaultDiskQuotaBytes = 1024 * 1024 // 1 MiB
	cfg.AuthSigningSecret = "0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	lp, err := llmproxy.New("https://api.deepseek.com", "", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	drv := runtime.NewLocalProcessDriver(runtime.LocalConfig{DataDir: dir})
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	a := auth.New(auth.Options{SigningSecret: cfg.AuthSigningSecret, Store: st})
	h := NewHandler(a, mgr, cfg.MaxImportArchiveBytes)
	h.SetMaxWorkspaceUploadBytes(cfg.MaxWorkspaceUploadBytes)

	mux := http.NewServeMux()
	h.Register(mux)

	ctx := context.Background()
	passHash, _ := auth.HashPassword("StrongPass123!")
	_, err = st.CreateUserWithTenant(ctx, store.UserRecord{
		Username:     "alice",
		PasswordHash: passHash,
		Status:       store.UserActive,
	}, store.TenantRecord{
		TenantID:       "alice",
		NodeID:         cfg.NodeID,
		Driver:         cfg.Driver,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
	}, false)
	if err != nil {
		t.Fatalf("CreateUserWithTenant: %v", err)
	}
	rawSess, _, err := a.CreateUserSession(ctx, "alice", "test", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	return mux, mgr, a, st, rawSess
}

func TestPortalWorkspaceFiles_SleepSafeEndToEnd(t *testing.T) {
	mux, _, _, _, rawSess := setupPortalFilesAndPortsEnv(t)
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: rawSess}

	// 1. Standalone /files page & shared asset serve cleanly without waking any container.
	pageReq := httptest.NewRequest(http.MethodGet, "http://localhost:8090/files", nil)
	pageReq.AddCookie(cookie)
	pageRec := httptest.NewRecorder()
	mux.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "工作区文件管理") {
		t.Fatalf("GET /files = (%d, len=%d)", pageRec.Code, pageRec.Body.Len())
	}

	assetReq := httptest.NewRequest(http.MethodGet, "http://localhost:8090/files/assets/workspace-files-ui.js", nil)
	assetRec := httptest.NewRecorder()
	mux.ServeHTTP(assetRec, assetReq)
	if assetRec.Code != http.StatusOK || !strings.Contains(assetRec.Body.String(), "HarnessWorkspaceFilesUI") {
		t.Fatalf("GET workspace-files-ui.js = %d", assetRec.Code)
	}

	// 2. Upload nested file via multipart/form-data.
	makeUpload := func(relPath, content, conflict string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if relPath != "" {
			_ = mw.WriteField("relativePath", relPath)
		}
		fw, _ := mw.CreateFormFile("file", filepath.Base(relPath))
		_, _ = io.WriteString(fw, content)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/files/upload?path=/default&conflict="+conflict, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", "http://localhost:8090")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	up1 := makeUpload("app/index.html", "<h1>hello</h1>", "fail")
	if up1.Code != http.StatusOK {
		t.Fatalf("upload1 = (%d, %s)", up1.Code, up1.Body.String())
	}
	// Duplicate with conflict=fail returns 409.
	upDup := makeUpload("app/index.html", "<h1>v2</h1>", "fail")
	if upDup.Code != http.StatusConflict {
		t.Fatalf("upload duplicate = %d, want 409", upDup.Code)
	}
	// Duplicate with conflict=rename succeeds.
	upRename := makeUpload("app/index.html", "<h1>v2</h1>", "rename")
	if upRename.Code != http.StatusOK || !strings.Contains(upRename.Body.String(), "index (1).html") {
		t.Fatalf("upload rename = (%d, %s)", upRename.Code, upRename.Body.String())
	}

	// 3. Download HTML forces attachment + application/octet-stream + nosniff (prevents stored XSS).
	dlReq := httptest.NewRequest(http.MethodGet, "http://localhost:8090/cloud-api/v1/me/files/download?path=/default/app/index.html", nil)
	dlReq.AddCookie(cookie)
	dlRec := httptest.NewRecorder()
	mux.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download = %d", dlRec.Code)
	}
	if !strings.HasPrefix(dlRec.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("Content-Disposition = %q, want attachment", dlRec.Header().Get("Content-Disposition"))
	}
	if dlRec.Header().Get("Content-Type") != "application/octet-stream" || dlRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unsafe download headers: ct=%q nosniff=%q", dlRec.Header().Get("Content-Type"), dlRec.Header().Get("X-Content-Type-Options"))
	}

	// 4. Zip download of /default/app streams valid zip containing both files.
	zipReq := httptest.NewRequest(http.MethodGet, "http://localhost:8090/cloud-api/v1/me/files/download-zip?path=/default/app", nil)
	zipReq.AddCookie(cookie)
	zipRec := httptest.NewRecorder()
	mux.ServeHTTP(zipRec, zipReq)
	if zipRec.Code != http.StatusOK {
		t.Fatalf("download-zip = %d", zipRec.Code)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipRec.Body.Bytes()), int64(zipRec.Body.Len()))
	if err != nil || len(zr.File) < 2 {
		t.Fatalf("invalid zip response: err=%v files=%d", err, len(zr.File))
	}

	// 5. Upload zip and extract via /extract.
	var zUpBody bytes.Buffer
	zmw := multipart.NewWriter(&zUpBody)
	zfw, _ := zmw.CreateFormFile("file", "bundle.zip")
	_, _ = zfw.Write(zipRec.Body.Bytes())
	_ = zmw.Close()
	zUpReq := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/files/upload?path=/default&conflict=overwrite", &zUpBody)
	zUpReq.Header.Set("Content-Type", zmw.FormDataContentType())
	zUpReq.Header.Set("Origin", "http://localhost:8090")
	zUpReq.AddCookie(cookie)
	zUpRec := httptest.NewRecorder()
	mux.ServeHTTP(zUpRec, zUpReq)
	if zUpRec.Code != http.StatusOK {
		t.Fatalf("upload zip = %d %s", zUpRec.Code, zUpRec.Body.String())
	}

	extReq := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/files/extract", strings.NewReader(`{"path":"/default/bundle.zip","targetDir":"/default/extracted"}`))
	extReq.Header.Set("Content-Type", "application/json")
	extReq.Header.Set("Origin", "http://localhost:8090")
	extReq.AddCookie(cookie)
	extRec := httptest.NewRecorder()
	mux.ServeHTTP(extRec, extReq)
	if extRec.Code != http.StatusOK || !strings.Contains(extRec.Body.String(), `"filesExtracted":2`) {
		t.Fatalf("extract = (%d, %s)", extRec.Code, extRec.Body.String())
	}

	// 6. Cross-site POST rejected by CSRF guard.
	csrfReq := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/files/mkdir", strings.NewReader(`{"path":"/default/evil"}`))
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Origin", "https://evil.example")
	csrfReq.AddCookie(cookie)
	csrfRec := httptest.NewRecorder()
	mux.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-site mkdir = %d, want 403", csrfRec.Code)
	}
}

func TestPortalPortsAndPreviewSharesAPI(t *testing.T) {
	mux, mgr, _, _, rawSess := setupPortalFilesAndPortsEnv(t)
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: rawSess}

	// 1. GET /cloud-api/v1/me/ports works while stopped (running=false, local_subdomain mode).
	portsReq := httptest.NewRequest(http.MethodGet, "http://localhost:8090/cloud-api/v1/me/ports?agent=dsh", nil)
	portsReq.AddCookie(cookie)
	portsRec := httptest.NewRecorder()
	mux.ServeHTTP(portsRec, portsReq)
	if portsRec.Code != http.StatusOK {
		t.Fatalf("GET /me/ports = (%d, %s)", portsRec.Code, portsRec.Body.String())
	}
	var portsResp mePortsResponse
	if err := json.Unmarshal(portsRec.Body.Bytes(), &portsResp); err != nil {
		t.Fatalf("decode mePortsResponse: %v", err)
	}
	if portsResp.Running || portsResp.Mode != orchestrator.PreviewModeLocalSubdomain || !portsResp.SharingEnabled {
		t.Fatalf("unexpected portsResp: %+v", portsResp)
	}

	// 2. Resolve manual port (valid vs blocked 3080).
	resBad := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/ports/resolve", strings.NewReader(`{"agent":"dsh","port":3080}`))
	resBad.Header.Set("Content-Type", "application/json")
	resBad.Header.Set("Origin", "http://localhost:8090")
	resBad.AddCookie(cookie)
	resBadRec := httptest.NewRecorder()
	mux.ServeHTTP(resBadRec, resBad)
	if resBadRec.Code != http.StatusBadRequest {
		t.Fatalf("resolve blocked port 3080 = %d, want 400", resBadRec.Code)
	}

	resOK := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/ports/resolve", strings.NewReader(`{"agent":"dsh","port":5173}`))
	resOK.Header.Set("Content-Type", "application/json")
	resOK.Header.Set("Origin", "http://localhost:8090")
	resOK.AddCookie(cookie)
	resOKRec := httptest.NewRecorder()
	mux.ServeHTTP(resOKRec, resOK)
	if resOKRec.Code != http.StatusOK || !strings.Contains(resOKRec.Body.String(), ".localhost:8090/") {
		t.Fatalf("resolve 5173 = (%d, %s)", resOKRec.Code, resOKRec.Body.String())
	}

	// 3. Create & Revoke share link.
	createReq := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/preview-shares", strings.NewReader(`{"agent":"dsh","port":5173,"ttl":"24h","label":"QA"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Origin", "http://localhost:8090")
	createReq.AddCookie(cookie)
	createRec := httptest.NewRecorder()
	mux.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create share = (%d, %s)", createRec.Code, createRec.Body.String())
	}
	var created createPreviewShareResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create share: %v", err)
	}
	if !strings.Contains(created.ShareURL, "/_harness_preview_share?token=hcps_") {
		t.Fatalf("unexpected shareUrl: %q", created.ShareURL)
	}

	delReq := httptest.NewRequest(http.MethodDelete, "http://localhost:8090/cloud-api/v1/me/preview-shares/"+created.Share.ShareID, nil)
	delReq.Header.Set("Origin", "http://localhost:8090")
	delReq.AddCookie(cookie)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("revoke share = (%d, %s)", delRec.Code, delRec.Body.String())
	}

	// 4. Disabling PreviewSharingEnabled blocks new shares with 403.
	cfgOff := mgr.ConfigSnapshot()
	cfgOff.PreviewSharingEnabled = false
	mgr.UpdateConfig(cfgOff)
	createOffReq := httptest.NewRequest(http.MethodPost, "http://localhost:8090/cloud-api/v1/me/preview-shares", strings.NewReader(`{"agent":"dsh","port":5173,"ttl":"1h"}`))
	createOffReq.Header.Set("Content-Type", "application/json")
	createOffReq.Header.Set("Origin", "http://localhost:8090")
	createOffReq.AddCookie(cookie)
	createOffRec := httptest.NewRecorder()
	mux.ServeHTTP(createOffRec, createOffReq)
	if createOffRec.Code != http.StatusForbidden {
		t.Fatalf("disabled sharing create = %d, want 403", createOffRec.Code)
	}

	// 5. Missing path on download-zip returns 404 JSON (not a broken HTTP 200 empty zip).
	missZipReq := httptest.NewRequest(http.MethodGet, "http://localhost:8090/cloud-api/v1/me/files/download-zip?path=/default/does-not-exist", nil)
	missZipReq.AddCookie(cookie)
	missZipRec := httptest.NewRecorder()
	mux.ServeHTTP(missZipRec, missZipReq)
	if missZipRec.Code != http.StatusNotFound {
		t.Fatalf("missing download-zip status = %d, want 404", missZipRec.Code)
	}
}
