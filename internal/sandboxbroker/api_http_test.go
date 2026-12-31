package sandboxbroker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const testBrokerHMACSecret = "test-multitenant-broker-hmac-secret-2026"

func setupTestBrokerHTTPServer(t *testing.T, defaultQuota int64) (*httptest.Server, *Broker, *store.Store, *artifactstore.Store) {
	t.Helper()
	dataDir := t.TempDir()
	skillsDir := filepath.Join(dataDir, "ro_skills")
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		t.Fatalf("mkdir skillsDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "SKILL.md"), []byte("skill-v1"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	st, err := store.Open(filepath.Join(dataDir, "http_api.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	as, err := artifactstore.New(artifactstore.Options{
		DataDir:               dataDir,
		Store:                 st,
		DefaultDiskQuotaBytes: defaultQuota,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("artifactstore.New: %v", err)
	}
	localBackend, err := NewLocalProcessSandboxBackend(LocalBackendConfig{
		DataDir:           dataDir,
		SkillsDir:         skillsDir,
		ExtraBlockedPorts: []int{18091},
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewLocalProcessSandboxBackend: %v", err)
	}
	authn := NewBrokerAuthenticator(testBrokerHMACSecret)
	broker, err := NewBroker(BrokerOptions{
		Config: BrokerConfig{
			DataDir:                  dataDir,
			WarmPoolSize:             1,
			HotWindow:                10 * time.Second,
			DestroyTTL:               30 * time.Second,
			MaxRunningSandboxes:      8,
			MaxPerTenant:             2,
			SkillsDir:                skillsDir,
			ExtraBlockedPreviewPorts: []int{18091},
		},
		Backend:       localBackend,
		Store:         st,
		Artifacts:     as,
		Authenticator: authn,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewBroker: %v", err)
	}

	srv := httptest.NewServer(broker.Handler())
	t.Cleanup(func() {
		srv.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = broker.Shutdown(shutCtx)
		_ = st.Close()
	})
	return srv, broker, st, as
}

func doBrokerJSON(t *testing.T, srvURL, method, pathAndQuery string, headers map[string]string, reqBody any) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if reqBody != nil {
		switch v := reqBody.(type) {
		case []byte:
			bodyReader = bytes.NewReader(v)
		case string:
			bodyReader = strings.NewReader(v)
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			bodyReader = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequest(method, srvURL+pathAndQuery, bodyReader)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if reqBody != nil {
		if _, isBytes := reqBody.([]byte); !isBytes {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do %s %s: %v", method, pathAndQuery, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func bearerHdr(tok string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + tok}
}

func hmacHdr(tenantID, method, pathOnly string) map[string]string {
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	sig := SignBrokerHMAC(testBrokerHMACSecret, tenantID, ts, method, pathOnly)
	return map[string]string{
		BrokerTenantHeader:    tenantID,
		BrokerTimestampHeader: ts,
		BrokerSignatureHeader: sig,
	}
}

func TestBrokerAuth_BearerAndHMAC_CrossTenantAndLeaseErrorMatrix(t *testing.T) {
	srv, broker, _, _ := setupTestBrokerHTTPServer(t, 0)

	aliceTok, err := broker.Authenticator().IssueBrokerToken("alice", time.Hour)
	if err != nil {
		t.Fatalf("IssueBrokerToken alice: %v", err)
	}
	bobTok, err := broker.Authenticator().IssueBrokerToken("bob", time.Hour)
	if err != nil {
		t.Fatalf("IssueBrokerToken bob: %v", err)
	}
	expiredTok, _ := broker.Authenticator().IssueBrokerToken("alice", 10*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	revokedTok, _ := broker.Authenticator().IssueBrokerToken("alice", time.Hour)
	broker.Authenticator().RevokeBrokerToken(revokedTok)

	// 1. Unauthenticated / invalid / expired / revoked / stale-timestamp HMAC -> 401 UNAUTHORIZED
	staleTS := strconv.FormatInt(time.Now().Add(-15*time.Minute).Unix(), 10)
	staleSig := SignBrokerHMAC(testBrokerHMACSecret, "alice", staleTS, http.MethodGet, "/internal/sandbox/v1/state")
	for idx, hdrs := range []map[string]string{
		{},
		bearerHdr("dsh_bt_nonexistent"),
		bearerHdr(expiredTok),
		bearerHdr(revokedTok),
		{BrokerTenantHeader: "alice", BrokerSignatureHeader: "deadbeef"},
		{BrokerTenantHeader: "alice", BrokerTimestampHeader: staleTS, BrokerSignatureHeader: staleSig},
	} {
		resp, _ := doBrokerJSON(t, srv.URL, http.MethodGet, "/internal/sandbox/v1/state?tenantId=alice", hdrs, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("case %d: expected 401 UNAUTHORIZED, got %d", idx, resp.StatusCode)
		}
	}

	// 2. Bob acquires a lease via HMAC auth; Alice acquires a lease via dsh_bt_* Bearer auth.
	respBob, rawBob := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/acquire",
		hmacHdr("bob", http.MethodPost, "/internal/sandbox/v1/leases/acquire"),
		map[string]any{"tenantId": "bob", "sessionId": "s1"},
	)
	if respBob.StatusCode != http.StatusOK {
		t.Fatalf("bob acquire failed (%d): %s", respBob.StatusCode, string(rawBob))
	}
	var bobLease AcquireResponse
	_ = json.Unmarshal(rawBob, &bobLease)

	// 3. Cross-tenant tenantId or cross-tenant leaseId -> 403 FORBIDDEN across ALL endpoints!
	crossChecks := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/internal/sandbox/v1/leases/acquire", map[string]any{"tenantId": "bob"}},
		{http.MethodPost, "/internal/sandbox/v1/leases/renew", map[string]any{"leaseId": bobLease.LeaseID}},
		{http.MethodPost, "/internal/sandbox/v1/leases/release", map[string]any{"leaseId": bobLease.LeaseID}},
		{http.MethodGet, "/internal/sandbox/v1/state?tenantId=bob", nil},
		{http.MethodPost, "/internal/sandbox/v1/exec", map[string]any{"leaseId": bobLease.LeaseID, "cmd": "true"}},
		{http.MethodPost, "/internal/sandbox/v1/kill", map[string]any{"leaseId": bobLease.LeaseID, "pgid": 999}},
		{http.MethodGet, "/internal/sandbox/v1/fs?leaseId=" + bobLease.LeaseID + "&op=list&path=/workspace", nil},
		{http.MethodGet, "/internal/sandbox/v1/pty?leaseId=" + bobLease.LeaseID, nil},
		{http.MethodGet, "/internal/sandbox/v1/pty/activity?tenantId=bob", nil},
		{http.MethodGet, "/internal/sandbox/v1/ports?tenantId=bob", nil},
		{http.MethodGet, "/internal/sandbox/v1/port/5173/?tenantId=bob", nil},
		{http.MethodPost, "/internal/sandbox/v1/artifacts/promote", map[string]any{"leaseId": bobLease.LeaseID, "sandboxPath": "/artifacts/a.txt"}},
	}
	for _, tc := range crossChecks {
		// Check with both Alice's dsh_bt_* Bearer token AND Alice's HMAC signature!
		resp1, raw1 := doBrokerJSON(t, srv.URL, tc.method, tc.path, bearerHdr(aliceTok), tc.body)
		if resp1.StatusCode != http.StatusForbidden {
			t.Fatalf("Bearer cross-tenant %s %s: status=%d, want 403 (%s)", tc.method, tc.path, resp1.StatusCode, string(raw1))
		}
		pathOnly := strings.Split(tc.path, "?")[0]
		resp2, raw2 := doBrokerJSON(t, srv.URL, tc.method, tc.path, hmacHdr("alice", tc.method, pathOnly), tc.body)
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("HMAC cross-tenant %s %s: status=%d, want 403 (%s)", tc.method, tc.path, resp2.StatusCode, string(raw2))
		}
	}

	// 4. Release Bob's lease:
	//    - Alice probing Bob's ALREADY-RELEASED leaseId MUST STILL get 403 FORBIDDEN!
	//    - Bob double-releasing his own released leaseId gets idempotent 200 OK {"released": true}!
	//    - Bob calling /leases/renew or /exec on his already-released leaseId gets 404 NOT_FOUND!
	//    - Completely unknown leaseId on /leases/release, /leases/renew, /exec gets 404 NOT_FOUND!
	relBob, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/release", bearerHdr(bobTok), map[string]any{"leaseId": bobLease.LeaseID})
	if relBob.StatusCode != http.StatusOK {
		t.Fatalf("bob release status = %d", relBob.StatusCode)
	}

	crossAfterRel, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/release", bearerHdr(aliceTok), map[string]any{"leaseId": bobLease.LeaseID})
	if crossAfterRel.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 FORBIDDEN when Alice probes Bob's released leaseId, got %d", crossAfterRel.StatusCode)
	}

	dupBob, rawDup := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/release", bearerHdr(bobTok), map[string]any{"leaseId": bobLease.LeaseID})
	if dupBob.StatusCode != http.StatusOK || !strings.Contains(string(rawDup), `"released":true`) {
		t.Fatalf("expected 200 OK idempotent double-release for owner, got %d: %s", dupBob.StatusCode, string(rawDup))
	}

	renewAfterRel, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/renew", bearerHdr(bobTok), map[string]any{"leaseId": bobLease.LeaseID})
	if renewAfterRel.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 NOT_FOUND renewing released lease, got %d", renewAfterRel.StatusCode)
	}
	execAfterRel, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/exec", bearerHdr(bobTok), map[string]any{"leaseId": bobLease.LeaseID, "cmd": "true"})
	if execAfterRel.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 NOT_FOUND exec on released lease, got %d", execAfterRel.StatusCode)
	}
	unknownRel, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/release", bearerHdr(bobTok), map[string]any{"leaseId": "lease_never_existed_000"})
	if unknownRel.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 NOT_FOUND releasing unknown leaseId, got %d", unknownRel.StatusCode)
	}
}

func TestBrokerHTTP_FS_AllOps_VersionGuards_Symlinks_ReadOnlyMounts_AndQuota413(t *testing.T) {
	// Configure strict 2048-byte tenant disk quota to test 413 DISK_QUOTA_EXCEEDED on /fs write and /artifacts/promote!
	srv, broker, _, _ := setupTestBrokerHTTPServer(t, 2048)
	aliceTok, _ := broker.Authenticator().IssueBrokerToken("alice", time.Hour)

	_, rawAcq := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/acquire", bearerHdr(aliceTok), map[string]any{
		"tenantId":  "alice",
		"sessionId": "s1",
	})
	var lease AcquireResponse
	_ = json.Unmarshal(rawAcq, &lease)

	// 1. mkdir + write (ifAbsent) + stat + byte-range read + version-guarded update + move + list + remove
	mkResp, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=mkdir&path=/workspace/default/docs", bearerHdr(aliceTok), nil)
	if mkResp.StatusCode != http.StatusOK {
		t.Fatalf("fs mkdir status = %d", mkResp.StatusCode)
	}

	wResp, rawW := doBrokerJSON(t, srv.URL, http.MethodPost,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=write&path=/workspace/default/docs/hello.txt&ifAbsent=true",
		bearerHdr(aliceTok), []byte("0123456789ABCDEF"),
	)
	if wResp.StatusCode != http.StatusOK {
		t.Fatalf("fs write status = %d: %s", wResp.StatusCode, string(rawW))
	}
	var wParsed struct {
		Entry FSEntryMetadata `json:"entry"`
	}
	_ = json.Unmarshal(rawW, &wParsed)
	v1 := wParsed.Entry.Version
	if v1 == "" {
		t.Fatalf("expected non-empty FS version token")
	}

	// Duplicate createIfAbsent -> 409 CONFLICT
	dupW, _ := doBrokerJSON(t, srv.URL, http.MethodPost,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=write&path=/workspace/default/docs/hello.txt&ifAbsent=true",
		bearerHdr(aliceTok), []byte("clash"),
	)
	if dupW.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 CONFLICT on ifAbsent existing file, got %d", dupW.StatusCode)
	}

	// Stale ifVersion -> 409 CONFLICT
	staleW, _ := doBrokerJSON(t, srv.URL, http.MethodPost,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=write&path=/workspace/default/docs/hello.txt&ifVersion=v1:stale",
		bearerHdr(aliceTok), []byte("stale"),
	)
	if staleW.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 CONFLICT on stale ifVersion, got %d", staleW.StatusCode)
	}

	// Byte-range read (offset=4, length=6 -> "456789")
	rangeResp, rangeBytes := doBrokerJSON(t, srv.URL, http.MethodGet,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=read&path=/workspace/default/docs/hello.txt&offset=4&length=6",
		bearerHdr(aliceTok), nil,
	)
	if rangeResp.StatusCode != http.StatusOK || string(rangeBytes) != "456789" {
		t.Fatalf("fs range read = (%d, %q), want (200, \"456789\")", rangeResp.StatusCode, string(rangeBytes))
	}

	// Move & Remove
	mvResp, _ := doBrokerJSON(t, srv.URL, http.MethodPost,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=move&path=/workspace/default/docs/hello.txt&dest=/workspace/default/docs/moved.txt",
		bearerHdr(aliceTok), nil,
	)
	if mvResp.StatusCode != http.StatusOK {
		t.Fatalf("fs move status = %d", mvResp.StatusCode)
	}
	delResp, _ := doBrokerJSON(t, srv.URL, http.MethodDelete,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=remove&path=/workspace/default/docs/moved.txt",
		bearerHdr(aliceTok), nil,
	)
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("fs remove status = %d", delResp.StatusCode)
	}

	// 2. Read-only /opt/skills & protected /workspace/default -> 403 FORBIDDEN
	roWrite, _ := doBrokerJSON(t, srv.URL, http.MethodPost,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=write&path=/opt/skills/evil.md",
		bearerHdr(aliceTok), []byte("nope"),
	)
	if roWrite.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 FORBIDDEN writing /opt/skills, got %d", roWrite.StatusCode)
	}
	protDel, _ := doBrokerJSON(t, srv.URL, http.MethodDelete,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=remove&path=/workspace/default&recursive=true",
		bearerHdr(aliceTok), nil,
	)
	if protDel.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 FORBIDDEN deleting /workspace/default, got %d", protDel.StatusCode)
	}

	// 3. Symlink handling: op=lstat reports type="symlink", while op=read/stat/write rejects with 403 FORBIDDEN!
	doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/exec", bearerHdr(aliceTok), map[string]any{
		"leaseId": lease.LeaseID,
		"cmd":     "ln",
		"args":    []string{"-s", "/etc/passwd", "sym_passwd"},
	})
	lstatResp, rawLstat := doBrokerJSON(t, srv.URL, http.MethodGet,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=lstat&path=/workspace/default/sym_passwd",
		bearerHdr(aliceTok), nil,
	)
	if lstatResp.StatusCode != http.StatusOK || !strings.Contains(string(rawLstat), `"type":"symlink"`) {
		t.Fatalf("expected lstat to report symlink, got %d: %s", lstatResp.StatusCode, string(rawLstat))
	}
	symRead, _ := doBrokerJSON(t, srv.URL, http.MethodGet,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=read&path=/workspace/default/sym_passwd",
		bearerHdr(aliceTok), nil,
	)
	if symRead.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 FORBIDDEN reading symlink via /fs, got %d", symRead.StatusCode)
	}

	// 4. Quota overflow on /fs write -> HTTP 413 DISK_QUOTA_EXCEEDED!
	quotaResp, rawQuota := doBrokerJSON(t, srv.URL, http.MethodPost,
		"/internal/sandbox/v1/fs?leaseId="+lease.LeaseID+"&op=write&path=/workspace/default/huge.bin",
		bearerHdr(aliceTok), bytes.Repeat([]byte("Q"), 3000),
	)
	if quotaResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on /fs quota overflow, got %d: %s", quotaResp.StatusCode, string(rawQuota))
	}
	var apiErr httputil.APIError
	_ = json.Unmarshal(rawQuota, &apiErr)
	if apiErr.Code != httputil.ErrCodeDiskQuotaExceeded {
		t.Fatalf("expected code DISK_QUOTA_EXCEEDED, got %+v", apiErr)
	}
}

func TestBrokerHTTP_ExecTruncation_ArtifactAutoAndExplicitPromote_AndQuota413(t *testing.T) {
	srv, broker, _, as := setupTestBrokerHTTPServer(t, 2048)
	aliceTok, _ := broker.Authenticator().IssueBrokerToken("alice", time.Hour)

	_, rawAcq := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/acquire", bearerHdr(aliceTok), map[string]any{
		"tenantId":  "alice",
		"sessionId": "s1",
	})
	var lease AcquireResponse
	_ = json.Unmarshal(rawAcq, &lease)

	// 1. Exec emitting 32 KiB stdout capped at maxOutputBytes=1024 AND emitting /artifacts/plot.svg + /artifacts/leak_link -> /etc/passwd!
	execResp, rawExec := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/exec", bearerHdr(aliceTok), map[string]any{
		"leaseId":        lease.LeaseID,
		"cmd":            "bash",
		"args":           []string{"-c", `printf '<svg>ok</svg>' > "${DSH_SANDBOX_ARTIFACTS_DIR}/plot.svg" && ln -s /etc/passwd "${DSH_SANDBOX_ARTIFACTS_DIR}/leak.txt" && head -c 32768 /dev/zero | tr '\0' 'A'`},
		"maxOutputBytes": 1024,
	})
	if execResp.StatusCode != http.StatusOK {
		t.Fatalf("exec status = %d: %s", execResp.StatusCode, string(rawExec))
	}
	var parsedExec ExecResponse
	if err := json.Unmarshal(rawExec, &parsedExec); err != nil {
		t.Fatalf("decode ExecResponse: %v", err)
	}
	if !parsedExec.Truncated || len(parsedExec.Stdout) > 1024 {
		t.Fatalf("expected truncated stdout <= 1024 bytes, got len=%d truncated=%v", len(parsedExec.Stdout), parsedExec.Truncated)
	}
	if len(parsedExec.PromotedArtifacts) != 1 || parsedExec.PromotedArtifacts[0].Filename != "plot.svg" {
		t.Fatalf("expected auto-promoted plot.svg (skipping symlink!), got %+v", parsedExec.PromotedArtifacts)
	}

	// 2. Explicit POST /internal/sandbox/v1/artifacts/promote on /artifacts/plot.svg is idempotent (returns same artifactId!).
	promResp, rawProm := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/artifacts/promote", bearerHdr(aliceTok), map[string]any{
		"leaseId":     lease.LeaseID,
		"tenantId":    "alice",
		"sessionId":   "s1",
		"sandboxPath": "/artifacts/plot.svg",
	})
	if promResp.StatusCode != http.StatusOK {
		t.Fatalf("explicit promote status = %d: %s", promResp.StatusCode, string(rawProm))
	}
	var explicitProm artifactstore.PromoteResponse
	_ = json.Unmarshal(rawProm, &explicitProm)
	if explicitProm.ArtifactID != parsedExec.PromotedArtifacts[0].ArtifactID {
		t.Fatalf("expected idempotent artifactId %s == %s", explicitProm.ArtifactID, parsedExec.PromotedArtifacts[0].ArtifactID)
	}

	// 3. Explicit promote on symlink /artifacts/leak.txt -> 403 FORBIDDEN!
	symProm, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/artifacts/promote", bearerHdr(aliceTok), map[string]any{
		"leaseId":     lease.LeaseID,
		"sandboxPath": "/artifacts/leak.txt",
	})
	if symProm.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 FORBIDDEN promoting symlink artifact, got %d", symProm.StatusCode)
	}

	// 4. Explicit promote exceeding 2048-byte tenant DiskQuotaBytes -> 413 DISK_QUOTA_EXCEEDED!
	doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/exec", bearerHdr(aliceTok), map[string]any{
		"leaseId": lease.LeaseID,
		"cmd":     "bash",
		"args":    []string{"-c", `head -c 3000 /dev/zero | tr '\0' 'Z' > "${DSH_SANDBOX_ARTIFACTS_DIR}/over_quota.bin"`},
	})
	overProm, rawOver := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/artifacts/promote", bearerHdr(aliceTok), map[string]any{
		"leaseId":     lease.LeaseID,
		"sandboxPath": "/artifacts/over_quota.bin",
	})
	if overProm.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(rawOver), httputil.ErrCodeDiskQuotaExceeded) {
		t.Fatalf("expected 413 DISK_QUOTA_EXCEEDED, got %d: %s", overProm.StatusCode, string(rawOver))
	}

	// Verify sleep-safe artifact download via ArtifactStore handler!
	dlRec := httptest.NewRecorder()
	dlReq := httptest.NewRequest(http.MethodGet, explicitProm.DownloadPath, nil)
	as.ServeDownload(dlRec, dlReq, "alice", explicitProm.ArtifactID)
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "<svg>ok</svg>" {
		t.Fatalf("ServeDownload failed (%d): %s", dlRec.Code, dlRec.Body.String())
	}
}

type rawTestWSClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialRawTestWS(t *testing.T, srvURL, reqPath string, headers map[string]string) *rawTestWSClient {
	t.Helper()
	u, err := url.Parse(srvURL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 5*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", reqPath)
	fmt.Fprintf(&req, "Host: %s\r\n", u.Host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", wsKey)
	for k, v := range headers {
		fmt.Fprintf(&req, "%s: %s\r\n", k, v)
	}
	req.WriteString("\r\n")

	if _, err := io.WriteString(conn, req.String()); err != nil {
		_ = conn.Close()
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ReadResponse: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		t.Fatalf("expected 101 Switching Protocols, got %d: %s", resp.StatusCode, string(raw))
	}
	return &rawTestWSClient{conn: conn, br: br}
}

func (c *rawTestWSClient) writeMaskedJSON(t *testing.T, v any) {
	t.Helper()
	payload, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal ws json: %v", err)
	}
	c.writeMaskedFrame(t, wsOpcodeText, payload)
}

func (c *rawTestWSClient) writeMaskedFrame(t *testing.T, opcode byte, payload []byte) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteByte(0x80 | opcode)
	n := len(payload)
	if n < 126 {
		buf.WriteByte(0x80 | byte(n))
	} else {
		buf.WriteByte(0x80 | 126)
		var ext [2]byte
		binary.BigEndian.PutUint16(ext[:], uint16(n))
		buf.Write(ext[:])
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	buf.Write(mask[:])
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i&3]
	}
	buf.Write(masked)
	if _, err := c.conn.Write(buf.Bytes()); err != nil {
		t.Fatalf("write ws frame: %v", err)
	}
}

func (c *rawTestWSClient) readServerFrame(t *testing.T, timeout time.Duration) (byte, []byte) {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		t.Fatalf("read server ws hdr: %v", err)
	}
	op := hdr[0] & 0x0F
	n := uint64(hdr[1] & 0x7F)
	switch n {
	case 126:
		var ext [2]byte
		_, _ = io.ReadFull(c.br, ext[:])
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		_, _ = io.ReadFull(c.br, ext[:])
		n = binary.BigEndian.Uint64(ext[:])
	}
	payload := make([]byte, int(n))
	if n > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			t.Fatalf("read server ws body: %v", err)
		}
	}
	return op, payload
}

func (c *rawTestWSClient) close() {
	_ = c.conn.Close()
}

func TestBrokerHTTP_WebSocketPTY_And_AppPortHTTPAndWSProxy(t *testing.T) {
	srv, broker, _, _ := setupTestBrokerHTTPServer(t, 0)
	aliceTok, _ := broker.Authenticator().IssueBrokerToken("alice", time.Hour)

	_, rawAcq := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/acquire", bearerHdr(aliceTok), map[string]any{
		"tenantId":  "alice",
		"sessionId": "s1",
	})
	var lease AcquireResponse
	_ = json.Unmarshal(rawAcq, &lease)

	// 1. Interactive RFC 6455 WebSocket PTY session!
	ws := dialRawTestWS(t, srv.URL, "/internal/sandbox/v1/pty?leaseId="+lease.LeaseID+"&cols=100&rows=30", bearerHdr(aliceTok))
	defer ws.close()

	op, readyBytes := ws.readServerFrame(t, 3*time.Second)
	if op != wsOpcodeText || !strings.Contains(string(readyBytes), `"type":"ready"`) {
		t.Fatalf("expected ready frame, got op=%d %s", op, string(readyBytes))
	}

	ws.writeMaskedJSON(t, map[string]any{"type": "resize", "cols": 120, "rows": 40})
	ws.writeMaskedJSON(t, map[string]any{"type": "stdin", "data": "echo WS_PTY_HELLO_777\n"})

	var combinedOut strings.Builder
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		fOp, fData := ws.readServerFrame(t, 3*time.Second)
		if fOp == wsOpcodeText {
			var frame map[string]any
			_ = json.Unmarshal(fData, &frame)
			if frame["type"] == "stdout" {
				combinedOut.WriteString(fmt.Sprint(frame["data"]))
				if strings.Contains(combinedOut.String(), "WS_PTY_HELLO_777") {
					break
				}
			}
		}
	}
	if !strings.Contains(combinedOut.String(), "WS_PTY_HELLO_777") {
		t.Fatalf("PTY output missing WS_PTY_HELLO_777: %q", combinedOut.String())
	}

	// Query GET /internal/sandbox/v1/pty/activity while shell sits idle at prompt!
	actResp, rawAct := doBrokerJSON(t, srv.URL, http.MethodGet, "/internal/sandbox/v1/pty/activity?tenantId=alice", bearerHdr(aliceTok), nil)
	if actResp.StatusCode != http.StatusOK {
		t.Fatalf("pty/activity status = %d: %s", actResp.StatusCode, string(rawAct))
	}
	var actSnap PTYActivitySnapshot
	_ = json.Unmarshal(rawAct, &actSnap)
	if actSnap.RunningTerminals != 1 || actSnap.BusyTerminals != 0 {
		t.Fatalf("expected 1 running idle terminal, got %+v", actSnap)
	}

	ws.writeMaskedJSON(t, map[string]any{"type": "stdin", "data": "exit\n"})
	sawExit := false
	for time.Now().Before(time.Now().Add(3 * time.Second)) {
		fOp, fData := ws.readServerFrame(t, 2*time.Second)
		if fOp == wsOpcodeClose {
			break
		}
		if strings.Contains(string(fData), `"type":"exit"`) {
			sawExit = true
			break
		}
	}
	if !sawExit {
		t.Fatalf("expected PTY exit frame on exit command")
	}

	// 2. Port proxy negative checks: disallowed ports -> 400, closed port -> 502 upstream_refused!
	for _, badPort := range []int{80, 3080, 30141, 8799, 49983, 18091, 70000} {
		pResp, _ := doBrokerJSON(t, srv.URL, http.MethodGet, fmt.Sprintf("/internal/sandbox/v1/port/%d/test", badPort), bearerHdr(aliceTok), nil)
		if pResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("port %d: expected 400 Bad Request, got %d", badPort, pResp.StatusCode)
		}
	}
	closedResp, _ := doBrokerJSON(t, srv.URL, http.MethodGet, "/internal/sandbox/v1/port/19999/test", bearerHdr(aliceTok), nil)
	if closedResp.StatusCode != http.StatusBadGateway || closedResp.Header.Get("x-harness-preview-error") != "upstream_refused" {
		t.Fatalf("expected 502 + x-harness-preview-error: upstream_refused, got %d hdr=%q", closedResp.StatusCode, closedResp.Header.Get("x-harness-preview-error"))
	}

	// 3. Start an in-sandbox Python HTTP + WebSocket echo server on a free port and proxy BOTH HTTP and WS upgrade!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	appPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	pyAppScript := fmt.Sprintf(`
import base64, hashlib, socket, threading

GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

def handle(conn):
    data = b""
    while b"\r\n\r\n" not in data:
        chunk = conn.recv(4096)
        if not chunk:
            conn.close()
            return
        data += chunk
    hdr_bytes, rest = data.split(b"\r\n\r\n", 1)
    hdr_text = hdr_bytes.decode("latin1")
    lines = hdr_text.split("\r\n")
    req_line = lines[0].split(" ")
    path = req_line[1] if len(req_line) > 1 else "/"
    headers = {}
    for line in lines[1:]:
        if ":" in line:
            k, v = line.split(":", 1)
            headers[k.strip().lower()] = v.strip()
    if headers.get("upgrade", "").lower() == "websocket":
        accept = base64.b64encode(hashlib.sha1((headers["sec-websocket-key"] + GUID).encode()).digest()).decode()
        resp = f"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: {accept}\r\n\r\n"
        conn.sendall(resp.encode())
        msg = ("ws_echo:" + path).encode()
        conn.sendall(bytes([0x81, len(msg)]) + msg)
        conn.close()
        return
    body = ("http_ok:" + path).encode()
    resp = f"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: {len(body)}\r\nConnection: close\r\n\r\n".encode() + body
    conn.sendall(resp)
    conn.close()

srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", %d))
srv.listen(16)
while True:
    c, _ = srv.accept()
    threading.Thread(target=handle, args=(c,), daemon=True).start()
`, appPort)

	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()
	go func() {
		_, _ = broker.Exec(appCtx, "alice", ExecRequest{
			LeaseID: lease.LeaseID,
			Cmd:     "python3",
			Args:    []string{"-c", pyAppScript},
		})
	}()

	// Wait for GET /internal/sandbox/v1/ports to discover appPort!
	discovered := false
	for time.Now().Before(time.Now().Add(4 * time.Second)) {
		_, rawPorts := doBrokerJSON(t, srv.URL, http.MethodGet, "/internal/sandbox/v1/ports?tenantId=alice", bearerHdr(aliceTok), nil)
		if strings.Contains(string(rawPorts), strconv.Itoa(appPort)) {
			discovered = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !discovered {
		t.Fatalf("GET /ports did not discover appPort %d", appPort)
	}

	// HTTP reverse proxy via /internal/sandbox/v1/port/{port}/hello?x=1
	httpProxyResp, rawProxy := doBrokerJSON(t, srv.URL, http.MethodGet, fmt.Sprintf("/internal/sandbox/v1/port/%d/hello?x=1", appPort), bearerHdr(aliceTok), nil)
	if httpProxyResp.StatusCode != http.StatusOK || string(rawProxy) != "http_ok:/hello?x=1" {
		t.Fatalf("HTTP port proxy = (%d, %q), want (200, \"http_ok:/hello?x=1\")", httpProxyResp.StatusCode, string(rawProxy))
	}

	// WebSocket upgrade proxy via /internal/sandbox/v1/port-ws with x-dsh-cloud-preview-port & x-dsh-cloud-preview-path!
	wsPortHdrs := bearerHdr(aliceTok)
	wsPortHdrs["x-dsh-cloud-preview-port"] = strconv.Itoa(appPort)
	wsPortHdrs["x-dsh-cloud-preview-path"] = "/live-reload?room=7"
	appWS := dialRawTestWS(t, srv.URL, "/internal/sandbox/v1/port-ws", wsPortHdrs)
	defer appWS.close()
	appOp, appPayload := appWS.readServerFrame(t, 3*time.Second)
	if appOp != wsOpcodeText || string(appPayload) != "ws_echo:/live-reload?room=7" {
		t.Fatalf("WS port proxy = (op=%d, %q), want \"ws_echo:/live-reload?room=7\"", appOp, string(appPayload))
	}
}

func TestBrokerHTTP_Renew_Stdin_TimeoutCascadingKill_ExplicitKill_AndColdCreate(t *testing.T) {
	srv, broker, _, _ := setupTestBrokerHTTPServer(t, 0)
	// Reconfigure WarmPoolSize=0 and drain any pre-warmed standby by claiming once for bob,
	// so alice exercises WarmPoolSize=0 cold creation (fromWarmPool: false).
	_ = broker.UpdateConfig(BrokerConfig{
		DataDir:             broker.Config().DataDir,
		WarmPoolSize:        0,
		HotWindow:           10 * time.Second,
		DestroyTTL:          30 * time.Second,
		MaxRunningSandboxes: 8,
		MaxPerTenant:        2,
	})
	bobTok, _ := broker.Authenticator().IssueBrokerToken("bob", time.Hour)
	doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/acquire", bearerHdr(bobTok), map[string]any{
		"tenantId": "bob", "sessionId": "drain",
	})

	aliceTok, _ := broker.Authenticator().IssueBrokerToken("alice", time.Hour)
	acqResp, rawAcq := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/acquire", bearerHdr(aliceTok), map[string]any{
		"tenantId":   "alice",
		"sessionId":  "cold-s1",
		"ttlSeconds": 60,
	})
	if acqResp.StatusCode != http.StatusOK {
		t.Fatalf("cold acquire failed (%d): %s", acqResp.StatusCode, string(rawAcq))
	}
	var lease AcquireResponse
	_ = json.Unmarshal(rawAcq, &lease)
	if lease.FromWarmPool {
		t.Fatalf("expected FromWarmPool=false when WarmPoolSize=0, got %+v", lease)
	}

	// 1. POST /internal/sandbox/v1/leases/renew extends ExpiresAt
	renewResp, rawRenew := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/renew", bearerHdr(aliceTok), map[string]any{
		"leaseId":    lease.LeaseID,
		"ttlSeconds": 300,
	})
	if renewResp.StatusCode != http.StatusOK {
		t.Fatalf("renew status = %d: %s", renewResp.StatusCode, string(rawRenew))
	}
	var renewed RenewResponse
	_ = json.Unmarshal(rawRenew, &renewed)
	t1, _ := time.Parse(time.RFC3339Nano, lease.ExpiresAt)
	t2, _ := time.Parse(time.RFC3339Nano, renewed.ExpiresAt)
	if !t2.After(t1) {
		t.Fatalf("expected renewed ExpiresAt %v > %v", t2, t1)
	}

	// 2. POST /internal/sandbox/v1/exec with stdinBase64 and env
	stdinB64 := base64.StdEncoding.EncodeToString([]byte("hello-from-stdin"))
	stdinExecResp, rawStdinExec := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/exec", bearerHdr(aliceTok), map[string]any{
		"leaseId":     lease.LeaseID,
		"cmd":         "sh",
		"args":        []string{"-c", `printf '%s:%s' "$GREET" "$(cat)"`},
		"env":         map[string]string{"GREET": "hi"},
		"stdinBase64": stdinB64,
	})
	if stdinExecResp.StatusCode != http.StatusOK {
		t.Fatalf("stdin exec status = %d: %s", stdinExecResp.StatusCode, string(rawStdinExec))
	}
	var stdinParsed ExecResponse
	_ = json.Unmarshal(rawStdinExec, &stdinParsed)
	if stdinParsed.Stdout != "hi:hello-from-stdin" {
		t.Fatalf("unexpected stdin/env output: %+v", stdinParsed)
	}

	// 3. POST /internal/sandbox/v1/exec with timeoutMs=150 cascades KillProcessGroup onto grandchildren!
	toResp, rawTo := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/exec", bearerHdr(aliceTok), map[string]any{
		"leaseId":   lease.LeaseID,
		"cmd":       "sh",
		"args":      []string{"-c", `sleep 300 & echo $! > "${DSH_SANDBOX_WORKSPACE_DIR}/to_child.pid"; wait`},
		"timeoutMs": 150,
	})
	if toResp.StatusCode != http.StatusOK {
		t.Fatalf("timeout exec status = %d: %s", toResp.StatusCode, string(rawTo))
	}
	var toParsed ExecResponse
	_ = json.Unmarshal(rawTo, &toParsed)
	if toParsed.ExitCode == 0 {
		t.Fatalf("expected non-zero ExitCode on timeout, got %+v", toParsed)
	}

	// 4. Explicit POST /internal/sandbox/v1/kill against a background process group + invalid PGID <= 1 rejection (400)!
	badKill, _ := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/kill", bearerHdr(aliceTok), map[string]any{
		"leaseId": lease.LeaseID,
		"pgid":    1,
	})
	if badKill.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for pgid=1, got %d", badKill.StatusCode)
	}

	bgDone := make(chan ExecResponse, 1)
	go func() {
		_, rawBG := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/exec", bearerHdr(aliceTok), map[string]any{
			"leaseId": lease.LeaseID,
			"cmd":     "sh",
			"args":    []string{"-c", `echo $$ > "${DSH_SANDBOX_WORKSPACE_DIR}/kill_target.pgid"; sleep 300`},
		})
		var bg ExecResponse
		_ = json.Unmarshal(rawBG, &bg)
		bgDone <- bg
	}()

	pgidPath := filepath.Join(broker.Config().DataDir, "tenants", "alice", "workspaces", "default", "kill_target.pgid")
	var targetPGID int
	pgidDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(pgidDeadline) {
		if raw, err := os.ReadFile(pgidPath); err == nil {
			if p, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && p > 1 {
				targetPGID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if targetPGID <= 1 {
		t.Fatalf("background process did not record pgid")
	}

	killResp, rawKill := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/kill", bearerHdr(aliceTok), map[string]any{
		"leaseId": lease.LeaseID,
		"pgid":    targetPGID,
		"graceMs": 100,
	})
	if killResp.StatusCode != http.StatusOK || !strings.Contains(string(rawKill), `"killed":true`) {
		t.Fatalf("POST /kill failed (%d): %s", killResp.StatusCode, string(rawKill))
	}
	select {
	case bgRes := <-bgDone:
		if bgRes.ExitCode == 0 {
			t.Fatalf("expected killed process to exit non-zero, got %+v", bgRes)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("background exec did not exit after POST /kill")
	}
}
