package artifactstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func setupTestArtifactStore(t *testing.T, defaultQuota, maxFile int64) (*Store, *store.Store, string) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "harness-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	as, err := New(Options{
		DataDir:               dataDir,
		Store:                 st,
		DefaultDiskQuotaBytes: defaultQuota,
		MaxArtifactBytes:      maxFile,
	})
	if err != nil {
		t.Fatalf("artifactstore.New: %v", err)
	}
	return as, st, dataDir
}

func TestArtifactPromoteHappyPathIdempotencyAndSleepSafeServing(t *testing.T) {
	as, _, dataDir := setupTestArtifactStore(t, 10<<20, 4<<20)
	ctx := context.Background()

	sbxArtDir := filepath.Join(dataDir, "sandboxes", "sbx_1", "artifacts")
	if err := os.MkdirAll(filepath.Join(sbxArtDir, "nested"), 0o700); err != nil {
		t.Fatalf("mkdir sbxArtDir: %v", err)
	}
	svgPayload := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><text>report</text></svg>`)
	if err := os.WriteFile(filepath.Join(sbxArtDir, "nested", "report.svg"), svgPayload, 0o600); err != nil {
		t.Fatalf("write report.svg: %v", err)
	}

	src, err := NewHostDirSource(sbxArtDir)
	if err != nil {
		t.Fatalf("NewHostDirSource: %v", err)
	}
	defer src.Close()

	resp1, err := as.Promote(ctx, PromoteRequest{
		LeaseID:     "lease_1",
		TenantID:    "alice",
		SessionID:   "s1",
		SandboxID:   "sbx_1",
		SandboxPath: "/artifacts/nested/report.svg",
	}, src)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	wantSHA := sha256.Sum256(svgPayload)
	if !strings.HasPrefix(resp1.ArtifactID, "art_") ||
		resp1.Filename != "report.svg" ||
		resp1.MimeType != "image/svg+xml" ||
		resp1.SizeBytes != int64(len(svgPayload)) ||
		resp1.SHA256 != hex.EncodeToString(wantSHA[:]) ||
		resp1.DownloadPath != "/cloud-api/v1/me/artifacts/"+resp1.ArtifactID {
		t.Fatalf("unexpected PromoteResponse: %+v", resp1)
	}

	// Verify 0700 tenant artifact dir and 0600 immutable blob perms.
	tenantBlobDir := filepath.Join(dataDir, "artifacts", "alice")
	if fi, err := os.Stat(tenantBlobDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 tenant artifact dir, got %v err=%v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(tenantBlobDir, resp1.ArtifactID)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 artifact blob, got %v err=%v", fi, err)
	}

	// Idempotent second promote for identical (tenantId, sandboxId, sandboxPath, sha256) returns same ArtifactID.
	resp2, err := as.Promote(ctx, PromoteRequest{
		LeaseID:     "lease_1",
		TenantID:    "alice",
		SessionID:   "s1",
		SandboxID:   "sbx_1",
		SandboxPath: "/artifacts/nested/report.svg",
	}, src)
	if err != nil {
		t.Fatalf("second Promote: %v", err)
	}
	if resp2.ArtifactID != resp1.ArtifactID {
		t.Fatalf("expected idempotent dedup %s == %s", resp2.ArtifactID, resp1.ArtifactID)
	}

	// Wipe sandbox /artifacts directory completely (simulating Destroyed sandbox) and verify sleep-safe HTTP serving!
	_ = src.Close()
	if err := os.RemoveAll(filepath.Join(dataDir, "sandboxes", "sbx_1")); err != nil {
		t.Fatalf("remove sandbox dir: %v", err)
	}

	// List endpoint
	listReq := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/artifacts", nil)
	listRec := httptest.NewRecorder()
	as.ServeList(listRec, listReq, "alice")
	if listRec.Code != http.StatusOK {
		t.Fatalf("ServeList status = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listBody struct {
		Artifacts []store.ArtifactRecord `json:"artifacts"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil || len(listBody.Artifacts) != 1 {
		t.Fatalf("ServeList body: %+v err=%v", listBody, err)
	}

	// Owner download -> 200 with CSP: sandbox and X-Content-Type-Options: nosniff
	dlReq := httptest.NewRequest(http.MethodGet, resp1.DownloadPath, nil)
	dlRec := httptest.NewRecorder()
	as.ServeDownload(dlRec, dlReq, "alice", resp1.ArtifactID)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("ServeDownload owner status = %d: %s", dlRec.Code, dlRec.Body.String())
	}
	if csp := dlRec.Header().Get("Content-Security-Policy"); csp != "sandbox" {
		t.Fatalf("Content-Security-Policy = %q, want sandbox", csp)
	}
	if nosniff := dlRec.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	if !bytes.Equal(dlRec.Body.Bytes(), svgPayload) {
		t.Fatalf("downloaded bytes mismatch: got %q", dlRec.Body.String())
	}

	// Cross-tenant download -> 403 FORBIDDEN (NOT 404!)
	crossReq := httptest.NewRequest(http.MethodGet, resp1.DownloadPath, nil)
	crossRec := httptest.NewRecorder()
	as.ServeDownload(crossRec, crossReq, "bob", resp1.ArtifactID)
	if crossRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 FORBIDDEN on cross-tenant download, got %d: %s", crossRec.Code, crossRec.Body.String())
	}

	// Missing artifact -> 404 NOT_FOUND
	missReq := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/artifacts/art_0000000000000000", nil)
	missRec := httptest.NewRecorder()
	as.ServeDownload(missRec, missReq, "alice", "art_0000000000000000")
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 NOT_FOUND on missing artifact, got %d", missRec.Code)
	}
}

func TestArtifactPromoteSecuritySymlinkTraversalOversizeAndQuota413(t *testing.T) {
	as, _, dataDir := setupTestArtifactStore(t, 1024, 512)
	ctx := context.Background()

	sbxArtDir := filepath.Join(dataDir, "sandboxes", "sbx_sec", "artifacts")
	outsideTarget := filepath.Join(dataDir, "host_secret.txt")
	if err := os.MkdirAll(filepath.Join(sbxArtDir, "realdir"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(outsideTarget, []byte("TOP_SECRET_HOST_FILE"), 0o600); err != nil {
		t.Fatalf("write outsideTarget: %v", err)
	}
	// Leaf symlink -> outside file
	if err := os.Symlink(outsideTarget, filepath.Join(sbxArtDir, "leak.txt")); err != nil {
		t.Fatalf("symlink leaf: %v", err)
	}
	// Parent dir symlink -> outside dir
	if err := os.Symlink(dataDir, filepath.Join(sbxArtDir, "symdir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	// Oversized file (600 > maxFile 512)
	if err := os.WriteFile(filepath.Join(sbxArtDir, "too_big.bin"), bytes.Repeat([]byte("A"), 600), 0o600); err != nil {
		t.Fatalf("write too_big: %v", err)
	}

	src, err := NewHostDirSource(sbxArtDir)
	if err != nil {
		t.Fatalf("NewHostDirSource: %v", err)
	}
	defer src.Close()

	// 1. Leaf symlink -> ErrArtifactSymlink -> HTTP 403 FORBIDDEN
	_, err = as.Promote(ctx, PromoteRequest{TenantID: "alice", SandboxPath: "/artifacts/leak.txt"}, src)
	if !errors.Is(err, ErrArtifactSymlink) {
		t.Fatalf("expected ErrArtifactSymlink on leaf symlink, got %v", err)
	}
	rec := httptest.NewRecorder()
	WritePromoteError(rec, err)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on symlink error, got %d", rec.Code)
	}

	// 2. Symlinked intermediate directory -> ErrArtifactSymlink -> HTTP 403 FORBIDDEN
	_, err = as.Promote(ctx, PromoteRequest{TenantID: "alice", SandboxPath: "/artifacts/symdir/host_secret.txt"}, src)
	if !errors.Is(err, ErrArtifactSymlink) {
		t.Fatalf("expected ErrArtifactSymlink on symlinked parent dir, got %v", err)
	}

	// 3. Traversal and outside-/artifacts paths -> ErrInvalidArtifactPath -> HTTP 400
	for _, badPath := range []string{
		"/artifacts/../workspace/a.txt",
		"/workspace/default/a.txt",
		"/artifacts/",
		"/artifacts",
		"artifacts/out.png",
		"/artifacts/a\\b.png",
	} {
		if _, err := as.Promote(ctx, PromoteRequest{TenantID: "alice", SandboxPath: badPath}, src); !errors.Is(err, ErrInvalidArtifactPath) {
			t.Fatalf("path %q: expected ErrInvalidArtifactPath, got %v", badPath, err)
		}
	}

	// 4. Directory target -> ErrArtifactNotRegular -> HTTP 400
	if _, err := as.Promote(ctx, PromoteRequest{TenantID: "alice", SandboxPath: "/artifacts/realdir"}, src); !errors.Is(err, ErrArtifactNotRegular) {
		t.Fatalf("expected ErrArtifactNotRegular on directory, got %v", err)
	}

	// 5. Oversize file -> ErrArtifactTooLarge -> HTTP 413
	if _, err := as.Promote(ctx, PromoteRequest{TenantID: "alice", SandboxPath: "/artifacts/too_big.bin"}, src); !errors.Is(err, ErrArtifactTooLarge) {
		t.Fatalf("expected ErrArtifactTooLarge, got %v", err)
	}

	// 6. Concurrent tenant DiskQuotaBytes (1024 B) enforcement + growing-stream TOCTOU protection -> HTTP 413 DISK_QUOTA_EXCEEDED
	for i := 0; i < 4; i++ {
		name := filepath.Join(sbxArtDir, "chunk_"+string(rune('a'+i))+".bin")
		if err := os.WriteFile(name, bytes.Repeat([]byte("Q"), 400), 0o600); err != nil {
			t.Fatalf("write chunk: %v", err)
		}
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	quotaErrs := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		p := "/artifacts/chunk_" + string(rune('a'+i)) + ".bin"
		go func(sandboxPath string) {
			defer wg.Done()
			_, pErr := as.Promote(ctx, PromoteRequest{
				TenantID:    "alice",
				SessionID:   "s1",
				SandboxPath: sandboxPath,
			}, src)
			mu.Lock()
			defer mu.Unlock()
			if pErr == nil {
				successes++
			} else if errors.Is(pErr, ErrArtifactQuotaExceeded) {
				quotaErrs++
			} else {
				t.Errorf("unexpected concurrent promote error: %v", pErr)
			}
		}(p)
	}
	wg.Wait()
	// 400 * 2 = 800 <= 1024 (2 succeed), 3rd & 4th exceed 1024 (2 fail with ErrArtifactQuotaExceeded)!
	if successes != 2 || quotaErrs != 2 {
		t.Fatalf("concurrent quota race: successes=%d quotaErrs=%d, want 2 and 2", successes, quotaErrs)
	}

	// Verify WritePromoteError maps ErrArtifactQuotaExceeded to HTTP 413 + DISK_QUOTA_EXCEEDED!
	qRec := httptest.NewRecorder()
	WritePromoteError(qRec, ErrArtifactQuotaExceeded)
	if qRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("quota overflow status = %d, want 413", qRec.Code)
	}
	var apiErr httputil.APIError
	_ = json.Unmarshal(qRec.Body.Bytes(), &apiErr)
	if apiErr.Code != httputil.ErrCodeDiskQuotaExceeded {
		t.Fatalf("quota overflow code = %q, want %q", apiErr.Code, httputil.ErrCodeDiskQuotaExceeded)
	}

	// Growing-stream TOCTOU test: Stat reports 100 bytes (fits remaining 224 B), but Open streams 300 bytes (> 224 B).
	toctouSrc := FuncArtifactSource{
		StatFn: func(_ context.Context, _ string) (ArtifactSourceInfo, error) {
			return ArtifactSourceInfo{Size: 100, IsRegular: true}, nil
		},
		OpenFn: func(_ context.Context, _ string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("Z"), 300))), nil
		},
	}
	if _, err := as.Promote(ctx, PromoteRequest{TenantID: "alice", SandboxPath: "/artifacts/race.bin"}, toctouSrc); !errors.Is(err, ErrArtifactQuotaExceeded) {
		t.Fatalf("expected streaming TOCTOU quota check to catch growing reader with ErrArtifactQuotaExceeded, got %v", err)
	}

	// Verify zero leaked .tmp-* files in <DataDir>/artifacts/alice.
	entries, err := os.ReadDir(filepath.Join(dataDir, "artifacts", "alice"))
	if err != nil {
		t.Fatalf("readdir alice artifacts: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("leaked temp artifact file %q", e.Name())
		}
	}
}
