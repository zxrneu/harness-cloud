//go:build linux

package sandboxbroker

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestListNonZombieChildPIDsFallbackWithoutProcChildren(t *testing.T) {
	procRoot := t.TempDir()

	// Create parent PID 100 with a task dir that has NO "children" file (simulating kernel without CONFIG_PROC_CHILDREN).
	if err := os.MkdirAll(filepath.Join(procRoot, "100", "task", "100"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "100", "stat"), []byte("100 (bash) S 1 100 100 0 -1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	writeProcStat := func(pid, content string) {
		dir := filepath.Join(procRoot, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Child 101: live sleeping child of 100.
	writeProcStat("101", "101 (sleep) S 100 101 100 0 -1\n")
	// Child 102: live child with spaces & parentheses in comm.
	writeProcStat("102", "102 (my (bg) worker) R 100 102 100 0 -1\n")
	// Child 103: zombie child of 100 (must be excluded).
	writeProcStat("103", "103 (defunct) Z 100 103 100 0 -1\n")
	// Process 200: unrelated process whose PPID is 1.
	writeProcStat("200", "200 (other) S 1 200 200 0 -1\n")

	got := listNonZombieChildPIDsInProcRoot(procRoot, 100)
	sort.Ints(got)
	if len(got) != 2 || got[0] != 101 || got[1] != 102 {
		t.Fatalf("expected fallback scan children [101 102], got %v", got)
	}
}

func TestPTYShellAllowlistAndTermValidation(t *testing.T) {
	srv, broker, _, _ := setupTestBrokerHTTPServer(t, 0)
	aliceTok, _ := broker.Authenticator().IssueBrokerToken("alice", time.Hour)

	_, rawAcq := doBrokerJSON(t, srv.URL, http.MethodPost, "/internal/sandbox/v1/leases/acquire", bearerHdr(aliceTok), map[string]any{
		"tenantId":  "alice",
		"sessionId": "s-pty-allowlist",
	})
	var lease AcquireResponse
	if err := json.Unmarshal(rawAcq, &lease); err != nil {
		t.Fatalf("unmarshal lease: %v", err)
	}

	for _, badShell := range []string{"/usr/bin/python3", "/bin/cat", "-i", "bash -c id", "/etc/passwd"} {
		resp, body := doBrokerJSON(t, srv.URL, http.MethodGet,
			"/internal/sandbox/v1/pty?leaseId="+lease.LeaseID+"&shell="+url.QueryEscape(badShell),
			bearerHdr(aliceTok), nil,
		)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("disallowed shell %q: expected 400 Bad Request, got %d body=%s", badShell, resp.StatusCode, string(body))
		}
	}

	resp, body := doBrokerJSON(t, srv.URL, http.MethodGet,
		"/internal/sandbox/v1/pty?leaseId="+lease.LeaseID+"&shell=/bin/sh&term="+url.QueryEscape("xterm;id"),
		bearerHdr(aliceTok), nil,
	)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid term: expected 400 Bad Request, got %d body=%s", resp.StatusCode, string(body))
	}
}

func TestMemoryEgressTokenManagerExpiryEviction(t *testing.T) {
	mgr := NewMemoryEgressTokenManager()
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	mgr.nowFn = func() time.Time { return now }

	tok1, err := mgr.IssueSandboxToken(EgressTokenIssueRequest{
		TenantID:  "alice",
		SessionID: "s1",
		SandboxID: "sbx-1",
		LeaseID:   "lease-1",
		Scopes:    []string{"git:github"},
		ExpiresAt: now.Add(30 * time.Second),
	})
	if err != nil {
		t.Fatalf("IssueSandboxToken 1: %v", err)
	}
	tok2, err := mgr.IssueSandboxToken(EgressTokenIssueRequest{
		TenantID:  "alice",
		SessionID: "s2",
		SandboxID: "sbx-2",
		LeaseID:   "lease-2",
		Scopes:    []string{"git:github"},
		ExpiresAt: now.Add(30 * time.Second),
	})
	if err != nil {
		t.Fatalf("IssueSandboxToken 2: %v", err)
	}

	// Advance past expiry.
	now = now.Add(time.Minute)

	// VerifySandboxToken must reject AND evict tok1 from internal maps.
	if _, ok := mgr.VerifySandboxToken(tok1); ok {
		t.Fatalf("expected expired tok1 to fail verification")
	}
	mgr.mu.RLock()
	remainingAfterVerify := len(mgr.byHash)
	mgr.mu.RUnlock()
	if remainingAfterVerify != 1 {
		t.Fatalf("expected expired tok1 evicted on VerifySandboxToken (remaining=1), got %d", remainingAfterVerify)
	}

	// PurgeExpired evicts remaining expired tok2 cleanly.
	if purged := mgr.PurgeExpired(); purged != 1 {
		t.Fatalf("expected PurgeExpired to evict 1 token, got %d", purged)
	}
	mgr.mu.RLock()
	hashes, leases, sandboxes := len(mgr.byHash), len(mgr.byLease), len(mgr.bySandbox)
	mgr.mu.RUnlock()
	if hashes != 0 || leases != 0 || sandboxes != 0 {
		t.Fatalf("expected all token maps empty after PurgeExpired, got hashes=%d leases=%d sandboxes=%d", hashes, leases, sandboxes)
	}
	_ = tok2
}
