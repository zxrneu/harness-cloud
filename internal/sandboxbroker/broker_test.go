package sandboxbroker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func newTestLocalBroker(t *testing.T, cfg BrokerConfig) (*Broker, *store.Store, *MemoryEgressTokenManager, string) {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "broker.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	as, err := artifactstore.New(artifactstore.Options{
		DataDir: cfg.DataDir,
		Store:   st,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("artifactstore.New: %v", err)
	}
	localBackend, err := NewLocalProcessSandboxBackend(LocalBackendConfig{
		DataDir:           cfg.DataDir,
		NodeID:            cfg.NodeID,
		SkillsDir:         cfg.SkillsDir,
		PluginStoreDir:    cfg.PluginStoreDir,
		ExtraBlockedPorts: cfg.ExtraBlockedPreviewPorts,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewLocalProcessSandboxBackend: %v", err)
	}
	egressMgr := NewMemoryEgressTokenManager()
	broker, err := NewBroker(BrokerOptions{
		Config:       cfg,
		Backend:      localBackend,
		Store:        st,
		Artifacts:    as,
		EgressTokens: egressMgr,
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewBroker: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = broker.Shutdown(shutCtx)
		_ = st.Close()
	})
	return broker, st, egressMgr, cfg.DataDir
}

func waitForWarmPoolCount(t *testing.T, b *Broker, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		snap := b.AdminSnapshot(context.Background())
		if snap.WarmPoolCount >= want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for WarmPoolCount >= %d (got %d)", want, b.AdminSnapshot(context.Background()).WarmPoolCount)
}

func waitForTenantState(t *testing.T, b *Broker, tenantID, sessionID, wantState string, timeout time.Duration) SandboxStateSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := b.GetState(tenantID, sessionID)
		if st.State == wantState {
			return st
		}
		time.Sleep(15 * time.Millisecond)
	}
	got := b.GetState(tenantID, sessionID)
	t.Fatalf("timed out waiting for (%s, %s) state=%s, last got %+v", tenantID, sessionID, wantState, got)
	return got
}

func TestBrokerWarmPoolSub200msClaimAndIrreversibleSingleTenantTaint(t *testing.T) {
	skillsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(skillsDir, "SKILL.md"), []byte("# demo skill"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	b, st, egressMgr, _ := newTestLocalBroker(t, BrokerConfig{
		WarmPoolSize:        2,
		HotWindow:           60 * time.Millisecond,
		DestroyTTL:          120 * time.Millisecond,
		MaxRunningSandboxes: 8,
		MaxPerTenant:        2,
		SkillsDir:           skillsDir,
	})
	ctx := context.Background()

	waitForWarmPoolCount(t, b, 2, 3*time.Second)

	// Measure Warm Pool claim latency (<200ms SLA) for Alice.
	t0 := time.Now()
	acqAlice, err := b.AcquireLease(ctx, AcquireRequest{
		TenantID:   "alice",
		SessionID:  "s1",
		Scopes:     []string{"git:read"},
		TTLSeconds: 120,
	})
	claimDur := time.Since(t0)
	if err != nil {
		t.Fatalf("AcquireLease alice: %v", err)
	}
	if !acqAlice.FromWarmPool {
		t.Fatalf("expected FromWarmPool=true, got %+v", acqAlice)
	}
	if claimDur >= 200*time.Millisecond {
		t.Fatalf("expected Warm Pool claim < 200ms, took %v", claimDur)
	}
	if _, ok := egressMgr.VerifySandboxToken(acqAlice.EgressToken); !ok {
		t.Fatalf("expected active dsh_st_* egress token valid")
	}

	// Write a sensitive file inside Alice's /workspace/default.
	execRes, err := b.Exec(ctx, "alice", ExecRequest{
		LeaseID: acqAlice.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", `echo ALICE_SECRET_DATA > "${DSH_SANDBOX_WORKSPACE_DIR}/alice.txt" && cat "${DSH_SANDBOX_SKILLS_DIR}/SKILL.md"`},
	})
	if err != nil || execRes.ExitCode != 0 || !strings.Contains(execRes.Stdout, "demo skill") {
		t.Fatalf("Exec alice failed: %+v err=%v", execRes, err)
	}

	// Release Alice's lease -> auto-Pause -> auto-Destroy!
	relResp, err := b.ReleaseLease(ctx, "alice", acqAlice.LeaseID)
	if err != nil || !relResp.Released {
		t.Fatalf("ReleaseLease alice: %+v err=%v", relResp, err)
	}
	if _, ok := egressMgr.VerifySandboxToken(acqAlice.EgressToken); ok {
		t.Fatalf("expected dsh_st_* token synchronously revoked on ReleaseLease")
	}

	waitForTenantState(t, b, "alice", "s1", "paused", 2*time.Second)
	waitForTenantState(t, b, "alice", "s1", "destroyed", 2*time.Second)

	// Verify SQLite persisted irreversible taint="alice" even in destroyed state.
	dbRec, err := st.GetSandbox(ctx, acqAlice.SandboxID)
	if err != nil {
		t.Fatalf("st.GetSandbox: %v", err)
	}
	if dbRec.TaintedTenantID != "alice" || dbRec.State != store.SandboxStateDestroyed {
		t.Fatalf("expected permanent taint=alice in destroyed row, got %+v", dbRec)
	}

	// Bob acquires a lease: MUST NEVER receive Alice's sandbox ID or see Alice's files!
	acqBob, err := b.AcquireLease(ctx, AcquireRequest{
		TenantID:  "bob",
		SessionID: "s1",
	})
	if err != nil {
		t.Fatalf("AcquireLease bob: %v", err)
	}
	if acqBob.SandboxID == acqAlice.SandboxID {
		t.Fatalf("TAINT VIOLATION: Bob received Alice's sandbox ID %s!", acqBob.SandboxID)
	}
	bobCheck, err := b.Exec(ctx, "bob", ExecRequest{
		LeaseID: acqBob.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", `ls -la "${DSH_SANDBOX_WORKSPACE_DIR}"`},
	})
	if err != nil || strings.Contains(bobCheck.Stdout, "alice.txt") {
		t.Fatalf("Bob saw Alice's workspace file: %+v err=%v", bobCheck, err)
	}
}

func TestBrokerSingleflightCoalescingIndependentScopedLeasesAndDoubleRelease(t *testing.T) {
	b, _, egressMgr, _ := newTestLocalBroker(t, BrokerConfig{
		WarmPoolSize:        1,
		HotWindow:           5 * time.Second,
		DestroyTTL:          30 * time.Second,
		MaxRunningSandboxes: 8,
		MaxPerTenant:        2,
	})
	ctx := context.Background()

	const callers = 12
	var wg sync.WaitGroup
	resps := make([]AcquireResponse, callers)
	errs := make([]error, callers)

	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resps[idx], errs[idx] = b.AcquireLease(ctx, AcquireRequest{
				TenantID:   "alice",
				SessionID:  "s1",
				Scopes:     []string{"connector_" + string(rune('a'+idx))},
				TTLSeconds: 60,
			})
		}(i)
	}
	wg.Wait()

	var sharedSandboxID string
	seenLeases := make(map[string]bool)
	seenTokens := make(map[string]bool)
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d error: %v", i, errs[i])
		}
		if sharedSandboxID == "" {
			sharedSandboxID = resps[i].SandboxID
		} else if resps[i].SandboxID != sharedSandboxID {
			t.Fatalf("singleflight failed: caller %d got sandbox %s != %s", i, resps[i].SandboxID, sharedSandboxID)
		}
		if seenLeases[resps[i].LeaseID] || seenTokens[resps[i].EgressToken] {
			t.Fatalf("duplicate leaseId or egressToken minted at %d", i)
		}
		seenLeases[resps[i].LeaseID] = true
		seenTokens[resps[i].EgressToken] = true
	}

	st := b.GetState("alice", "s1")
	if st.ActiveLeases != callers || st.State != "active" || st.CanUseHostWorkspaceFastPath {
		t.Fatalf("expected ActiveLeases=%d & CanUseHostWorkspaceFastPath=false, got %+v", callers, st)
	}

	// Release 11 of 12 leases: sandbox remains active with 1 remaining lease, and only the 12th token stays valid.
	for i := 0; i < callers-1; i++ {
		if _, err := b.ReleaseLease(ctx, "alice", resps[i].LeaseID); err != nil {
			t.Fatalf("ReleaseLease %d: %v", i, err)
		}
		if _, ok := egressMgr.VerifySandboxToken(resps[i].EgressToken); ok {
			t.Fatalf("token %d should have been revoked", i)
		}
	}
	if _, ok := egressMgr.VerifySandboxToken(resps[callers-1].EgressToken); !ok {
		t.Fatalf("remaining 12th token should still be valid")
	}
	if cur := b.GetState("alice", "s1"); cur.ActiveLeases != 1 || cur.State != "active" {
		t.Fatalf("expected 1 active lease left, got %+v", cur)
	}

	// Release the final lease AND test idempotent double-release!
	relFinal, err := b.ReleaseLease(ctx, "alice", resps[callers-1].LeaseID)
	if err != nil || !relFinal.Released || relFinal.ActiveLeases != 0 {
		t.Fatalf("final ReleaseLease: %+v err=%v", relFinal, err)
	}
	dupRel, err := b.ReleaseLease(ctx, "alice", resps[callers-1].LeaseID)
	if err != nil || !dupRel.Released || dupRel.ActiveLeases != 0 {
		t.Fatalf("expected double-release idempotency, got %+v err=%v", dupRel, err)
	}
}

func TestBrokerCapsWarmStandbyEvictionOnResumeAnd429Vs503(t *testing.T) {
	b, _, _, _ := newTestLocalBroker(t, BrokerConfig{
		WarmPoolSize:        1,
		HotWindow:           50 * time.Millisecond,
		DestroyTTL:          10 * time.Second,
		MaxRunningSandboxes: 2,
		MaxPerTenant:        2,
	})
	ctx := context.Background()

	// 1. Alice claims session s1 and lets it auto-Pause.
	acqA, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s1"})
	if err != nil {
		t.Fatalf("AcquireLease alice: %v", err)
	}
	_, _ = b.ReleaseLease(ctx, "alice", acqA.LeaseID)
	waitForTenantState(t, b, "alice", "s1", "paused", 2*time.Second)

	// 2. Bob claims session s1 (stays active) and wait for WarmPool to replenish 1 standby => 2/2 running!
	acqB, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "bob", SessionID: "s1"})
	if err != nil {
		t.Fatalf("AcquireLease bob: %v", err)
	}
	waitForWarmPoolCount(t, b, 1, 3*time.Second)

	// 3. Alice resumes her Paused sandbox when running == 2/2 (1 Bob Active + 1 Warm standby):
	// Broker MUST evict the untainted Warm standby and resume Alice cleanly!
	resumedA, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s1"})
	if err != nil {
		t.Fatalf("expected Warm standby eviction to allow Alice resume, got err=%v", err)
	}
	if !resumedA.ResumedFromPaused || resumedA.SandboxID != acqA.SandboxID {
		t.Fatalf("expected ResumedFromPaused=true on same sandbox, got %+v (want %s)", resumedA, acqA.SandboxID)
	}

	// 4. Now 2/2 running slots are occupied by Active tenants (Alice + Bob) and 0 Warm standbys exist:
	// Charlie requesting a sandbox MUST receive ErrMaxRunningSandboxesReached (503 SERVICE_UNAVAILABLE)!
	if _, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "charlie", SessionID: "s1"}); !errors.Is(err, ErrMaxRunningSandboxesReached) {
		t.Fatalf("expected ErrMaxRunningSandboxesReached (503), got %v", err)
	}

	// 5. Release Bob & raise MaxRunningSandboxes to test MaxPerTenant=2 -> ErrMaxPerTenantReached (429 RATE_LIMITED)!
	_, _ = b.ReleaseLease(ctx, "bob", acqB.LeaseID)
	_ = b.UpdateConfig(BrokerConfig{
		DataDir:             b.Config().DataDir,
		WarmPoolSize:        0,
		HotWindow:           5 * time.Second,
		DestroyTTL:          30 * time.Second,
		MaxRunningSandboxes: 8,
		MaxPerTenant:        2,
	})
	if _, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s2"}); err != nil {
		t.Fatalf("AcquireLease alice s2: %v", err)
	}
	if _, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s3"}); !errors.Is(err, ErrMaxPerTenantReached) {
		t.Fatalf("expected ErrMaxPerTenantReached (429) on 3rd active session for alice, got %v", err)
	}
}

func TestBrokerFourStateLifecycleBusyPTYGateDestroyTTLColdRebuildAndReconcile(t *testing.T) {
	b, st, egressMgr, dataDir := newTestLocalBroker(t, BrokerConfig{
		WarmPoolSize:        1,
		HotWindow:           70 * time.Millisecond,
		DestroyTTL:          130 * time.Millisecond,
		MaxRunningSandboxes: 6,
		MaxPerTenant:        2,
	})
	ctx := context.Background()

	acq, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s1"})
	if err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	// Persist /workspace/default/keep.txt and ephemeral /tmp/gone.txt.
	if res, err := b.Exec(ctx, "alice", ExecRequest{
		LeaseID: acq.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", `echo PERSIST_ME > "${DSH_SANDBOX_WORKSPACE_DIR}/keep.txt" && echo EPHEMERAL > "${DSH_SANDBOX_TMP_DIR}/gone.txt"`},
	}); err != nil || res.ExitCode != 0 {
		t.Fatalf("seed files: %+v err=%v", res, err)
	}

	// Open real /dev/ptmx PTY and run a busy foreground command (`sleep 5`).
	ptyH, err := b.OpenPTY(ctx, "alice", acq.LeaseID, PTYOpenSpec{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	defer ptyH.Close()

	// Drain PTY output in background so buffer never blocks.
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, rErr := ptyH.Read(buf); rErr != nil {
				return
			}
		}
	}()

	// Wait briefly for bash prompt, then start `sleep 10`.
	time.Sleep(80 * time.Millisecond)
	_, _ = ptyH.Write([]byte("sleep 10\n"))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		act, _ := b.InspectPTYActivity(ctx, "alice")
		if act.BusyTerminals == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if act, _ := b.InspectPTYActivity(ctx, "alice"); act.BusyTerminals != 1 {
		t.Fatalf("expected busy PTY while sleep 10 runs, got %+v", act)
	}

	// Release Lease while PTY is busy: HotWindow (70ms) MUST NOT prematurely pause the sandbox!
	_, _ = b.ReleaseLease(ctx, "alice", acq.LeaseID)
	time.Sleep(180 * time.Millisecond)
	b.ReapOnce(ctx)
	if cur := b.GetState("alice", "s1"); cur.State != "active" {
		t.Fatalf("busy foreground PTY failed to block HotWindow auto-Pause: state=%s", cur.State)
	}

	// Send SIGINT to foreground job returning PTY to idle bash$ prompt (runningTerminals=1, busyTerminals=0).
	if _, err := ptyH.SignalForeground(syscall.SIGINT); err != nil {
		t.Fatalf("SignalForeground SIGINT: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		act, _ := b.InspectPTYActivity(ctx, "alice")
		if act.BusyTerminals == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Now idle PTY unblocks HotWindow auto-Pause -> DestroyTTL auto-Destroy!
	waitForTenantState(t, b, "alice", "s1", "paused", 2*time.Second)
	waitForTenantState(t, b, "alice", "s1", "destroyed", 2*time.Second)

	// Next AcquireLease cold-rebuilds: coldRebuilt=true, stateDriftNotice non-empty, /workspace preserved, /tmp reset!
	rebuilt, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s1"})
	if err != nil {
		t.Fatalf("AcquireLease after Destroyed: %v", err)
	}
	if !rebuilt.ColdRebuilt || strings.TrimSpace(rebuilt.StateDriftNotice) == "" {
		t.Fatalf("expected ColdRebuilt=true and non-empty StateDriftNotice, got %+v", rebuilt)
	}
	if rebuilt.SandboxID == acq.SandboxID {
		t.Fatalf("expected fresh sandbox ID after Destroyed, got same %s", rebuilt.SandboxID)
	}
	verifyRes, err := b.Exec(ctx, "alice", ExecRequest{
		LeaseID: rebuilt.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", `cat "${DSH_SANDBOX_WORKSPACE_DIR}/keep.txt" && test ! -e "${DSH_SANDBOX_TMP_DIR}/gone.txt"`},
	})
	if err != nil || verifyRes.ExitCode != 0 || strings.TrimSpace(verifyRes.Stdout) != "PERSIST_ME" {
		t.Fatalf("expected /workspace preserved and /tmp reset after ColdRebuilt: %+v err=%v", verifyRes, err)
	}

	// Test startup Reconcile: shut down broker while row in SQLite looks active, boot a fresh Broker, run Reconcile,
	// and verify /workspace/default/keep.txt is NEVER deleted and next AcquireLease sets ColdRebuilt=true!
	_ = b.Shutdown(context.Background())
	_, _ = st.UpsertSandbox(ctx, store.SandboxRecord{
		SandboxID:       "sbx_crashed_orphan",
		Backend:         "local",
		State:           store.SandboxStateActive,
		TaintedTenantID: "alice",
		SessionID:       "s1",
		CreatedAt:       time.Now().UTC(),
		LastActiveAt:    time.Now().UTC(),
	})

	localBackend2, err := NewLocalProcessSandboxBackend(LocalBackendConfig{DataDir: dataDir})
	if err != nil {
		t.Fatalf("NewLocalProcessSandboxBackend 2: %v", err)
	}
	b2, err := NewBroker(BrokerOptions{
		Config: BrokerConfig{
			DataDir:      dataDir,
			WarmPoolSize: 0,
			HotWindow:    time.Minute,
			DestroyTTL:   time.Hour,
		},
		Backend:      localBackend2,
		Store:        st,
		EgressTokens: egressMgr,
	})
	if err != nil {
		t.Fatalf("NewBroker 2: %v", err)
	}
	defer func() { _ = b2.Shutdown(context.Background()) }()

	if err := b2.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "tenants", "alice", "workspaces", "default", "keep.txt")); err != nil {
		t.Fatalf("Reconcile must NEVER delete tenant /workspace data: %v", err)
	}
	afterReconcile, err := b2.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s1"})
	if err != nil || !afterReconcile.ColdRebuilt {
		t.Fatalf("expected ColdRebuilt=true after reconciling vanished crash-orphan sandbox, got %+v err=%v", afterReconcile, err)
	}
}
