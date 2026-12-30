package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type fakeDriver struct {
	dataDir         string
	mu              sync.Mutex
	startCount      atomic.Int32
	stopCount       atomic.Int32
	activeTasks     atomic.Bool
	nextSched       atomic.Value // string
	failStart       atomic.Bool
	onStart         func()
	onProbe         func()
	probeOverride   func(w http.ResponseWriter) bool
	onStop          func()
	servers         map[string]*httptest.Server
	lastVolumeQuota int64
	lastStartSpec   runtime.StartSpec
}

func (d *fakeDriver) Name() string { return "fake" }

func (d *fakeDriver) EnsureVolume(_ context.Context, tenantID string, quotaBytes int64) (string, error) {
	d.mu.Lock()
	d.lastVolumeQuota = quotaBytes
	d.mu.Unlock()
	dir := filepath.Join(d.dataDir, "tenants", tenantID, "home")
	if err := os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (d *fakeDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	d.startCount.Add(1)
	d.mu.Lock()
	d.lastStartSpec = spec
	d.mu.Unlock()
	if d.onStart != nil {
		d.onStart()
	}
	if d.failStart.Load() {
		return nil, context.DeadlineExceeded
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == GuestStatusPath {
			if r.Header.Get(GatewaySecretHeader) != spec.GatewaySecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if d.onProbe != nil {
				d.onProbe()
			}
			if d.probeOverride != nil && d.probeOverride(w) {
				return
			}
			var schedPtr *string
			if v, ok := d.nextSched.Load().(string); ok && v != "" {
				schedPtr = &v
			}
			_ = json.NewEncoder(w).Encode(GuestStatus{
				Ready:           true,
				ActiveTasks:     d.activeTasks.Load(),
				NextScheduledAt: schedPtr,
			})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	d.mu.Lock()
	if d.servers == nil {
		d.servers = make(map[string]*httptest.Server)
	}
	d.servers[spec.TenantID] = srv
	d.mu.Unlock()

	addr := srv.Listener.Addr().String()
	return &runtime.InstanceHandle{
		RuntimeID: "fake-" + spec.TenantID,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}, nil
}

func (d *fakeDriver) Stop(_ context.Context, tenantID string, _ string, _ time.Duration) error {
	if d.onStop != nil {
		d.onStop()
	}
	d.stopCount.Add(1)
	d.mu.Lock()
	srv := d.servers[tenantID]
	delete(d.servers, tenantID)
	d.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
	return nil
}

func (d *fakeDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestSingleflightIdleReapAndScheduleWake(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.IdleTimeout = 50 * time.Millisecond
	cfg.ScheduleWakeLead = 30 * time.Second
	cfg.ScheduleMinAwake = 50 * time.Millisecond
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "dsh-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	proxy, err := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}

	drv := &fakeDriver{dataDir: dir}
	drv.activeTasks.Store(true)
	dueTime := time.Now().UTC().Add(5 * time.Second).Format(time.RFC3339Nano)
	drv.nextSched.Store(dueTime)

	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	// Concurrent EnsureRunning calls coalesce into one singleflight boot.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
				t.Errorf("EnsureRunning: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := drv.startCount.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced start, got %d", got)
	}

	// While activeTasks is true, idle reaper must NOT stop the instance.
	time.Sleep(80 * time.Millisecond)
	mgr.ReapIdleOnce(context.Background())
	if _, ok := mgr.GetRunning("alice"); !ok {
		t.Fatal("reaper stopped tenant while activeTasks was true")
	}

	// Once activeTasks becomes false, idle reaper stops the instance and persists nextScheduledAt.
	drv.activeTasks.Store(false)
	mgr.ReapIdleOnce(context.Background())
	if _, ok := mgr.GetRunning("alice"); ok {
		t.Fatal("expected idle tenant to be stopped")
	}
	rec, err := st.GetInstance(context.Background(), "alice")
	if err != nil || rec.NextScheduledAt == nil {
		t.Fatalf("expected persisted nextScheduledAt, got rec=%+v err=%v", rec, err)
	}

	// ScheduleWakeLoop wakes the stopped tenant because nextScheduledAt is within ScheduleWakeLead.
	mgr.WakeDueSchedulesOnce(context.Background())
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := mgr.GetRunning("alice"); ok {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, ok := mgr.GetRunning("alice"); !ok {
		t.Fatal("expected WakeDueSchedulesOnce to wake alice")
	}
	if got := drv.startCount.Load(); got != 2 {
		t.Fatalf("expected 2 total starts (initial + schedule wake), got %d", got)
	}
}

func TestStopBarrierPreventsOverlappingStartAndMidProbeTrafficAbortsReap(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.IdleTimeout = 40 * time.Millisecond
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)

	// 1. Mid-probe traffic arrival must cancel idle reaping.
	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	var probeHookActive atomic.Bool
	drv := &fakeDriver{
		dataDir: dir,
		onProbe: func() {
			if probeHookActive.CompareAndSwap(true, false) {
				close(probeEntered)
				<-probeRelease
			}
		},
	}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	time.Sleep(60 * time.Millisecond)

	probeHookActive.Store(true)
	reapDone := make(chan struct{})
	go func() {
		mgr.ReapIdleOnce(context.Background())
		close(reapDone)
	}()
	<-probeEntered
	mgr.TouchTraffic("alice")
	close(probeRelease)
	<-reapDone

	if _, ok := mgr.GetRunning("alice"); !ok {
		t.Fatal("expected idle reap to abort when fresh traffic arrived during status probe")
	}

	// 2. Concurrent EnsureRunning must wait for in-flight StopInstance to finish before calling Start.
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var stopHookActive atomic.Bool
	stopHookActive.Store(true)
	drv.onStop = func() {
		if stopHookActive.CompareAndSwap(true, false) {
			close(stopEntered)
			<-stopRelease
		}
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- mgr.StopInstance(context.Background(), "alice", true) }()
	<-stopEntered

	startsBeforeRelease := drv.startCount.Load()
	ensureDone := make(chan error, 1)
	go func() {
		_, err := mgr.EnsureRunning(context.Background(), "alice")
		ensureDone <- err
	}()
	time.Sleep(40 * time.Millisecond)
	if drv.startCount.Load() != startsBeforeRelease {
		t.Fatal("EnsureRunning called driver.Start while driver.Stop was still in progress")
	}
	close(stopRelease)
	if err := <-stopDone; err != nil {
		t.Fatalf("StopInstance: %v", err)
	}
	if err := <-ensureDone; err != nil {
		t.Fatalf("EnsureRunning after stop: %v", err)
	}
	if drv.startCount.Load() != startsBeforeRelease+1 {
		t.Fatalf("expected exactly one replacement start after stop completed, got %d", drv.startCount.Load())
	}

	// 3. Failed boot records LastError on TenantStatus.
	drv.failStart.Store(true)
	if _, err := mgr.EnsureRunning(context.Background(), "bob"); err == nil {
		t.Fatal("expected bob boot to fail")
	}
	bobStatus, err := mgr.Status(context.Background(), "bob")
	if err != nil {
		t.Fatalf("Status(bob): %v", err)
	}
	if bobStatus.LastError == "" {
		t.Fatal("expected LastError to be populated after failed boot")
	}
}

func TestWithQuiescedTenantWaitsForInFlightBootAndStatusNoRace(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "quiesce.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)

	bootEntered := make(chan struct{})
	bootRelease := make(chan struct{})
	var hookOnce atomic.Bool
	hookOnce.Store(true)
	drv := &fakeDriver{
		dataDir: dir,
		onStart: func() {
			if hookOnce.CompareAndSwap(true, false) {
				close(bootEntered)
				<-bootRelease
			}
		},
	}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	// Launch a cold start that pauses inside driver.Start.
	bootDone := make(chan error, 1)
	go func() {
		_, err := mgr.EnsureRunning(context.Background(), "alice")
		bootDone <- err
	}()
	<-bootEntered

	// Concurrently invoke WithQuiescedTenant: fn must NOT run until boot completes AND instance is stopped.
	fnRanWhileRunning := atomic.Bool{}
	fnExecuted := make(chan struct{})
	quiesceDone := make(chan error, 1)
	go func() {
		quiesceDone <- mgr.WithQuiescedTenant(context.Background(), "alice", true, func(_ string) error {
			if _, running := mgr.GetRunning("alice"); running {
				fnRanWhileRunning.Store(true)
			}
			close(fnExecuted)
			return nil
		})
	}()

	time.Sleep(40 * time.Millisecond)
	select {
	case <-fnExecuted:
		t.Fatal("WithQuiescedTenant ran fn while cold start was still in flight")
	default:
	}

	close(bootRelease)
	if err := <-bootDone; err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if err := <-quiesceDone; err != nil {
		t.Fatalf("WithQuiescedTenant: %v", err)
	}
	if fnRanWhileRunning.Load() {
		t.Fatal("WithQuiescedTenant executed fn while tenant was still running")
	}
	if _, running := mgr.GetRunning("alice"); running {
		t.Fatal("expected tenant to be stopped after WithQuiescedTenant")
	}

	// Verify concurrent Status() and TouchTraffic() have no data race under -race.
	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				mgr.TouchTraffic("alice")
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = mgr.Status(context.Background(), "alice")
			}
		}()
	}
	wg.Wait()
}

type namedDriverStub struct {
	fakeDriver
	name string
}

func (d *namedDriverStub) Name() string { return d.name }

func TestLocalDriverLLMProxyHostAndSchedulePreservedOnBootFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.LLMProxyListenAddr = "127.0.0.1:18091"
	cfg.BootTimeout = 2 * time.Second
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "local.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)

	localDrv := &namedDriverStub{fakeDriver: fakeDriver{dataDir: dir}, name: "local"}
	localMgr := NewManager(cfg, st, localDrv, proxy, nil)
	if got := localMgr.resolveLLMProxyHostWith(localMgr.config()); got != "127.0.0.1" {
		t.Fatalf("expected local driver LLM proxy host 127.0.0.1, got %q", got)
	}

	podmanDrv := &namedDriverStub{fakeDriver: fakeDriver{dataDir: dir}, name: "podman"}
	podmanMgr := NewManager(cfg, st, podmanDrv, proxy, nil)
	if got := podmanMgr.resolveLLMProxyHostWith(podmanMgr.config()); got != config.DefaultLLMProxyContainerHost {
		t.Fatalf("expected podman driver LLM proxy host %q, got %q", config.DefaultLLMProxyContainerHost, got)
	}

	// Seed a tenant with next_scheduled_at and fail a boot; next_scheduled_at must NOT be wiped.
	sched := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID: "carol", NodeID: "n1", Driver: "local", VolumePath: filepath.Join(dir, "tenants", "carol", "home"),
	})
	_ = st.UpdateInstance(context.Background(), store.InstanceRecord{
		TenantID:        "carol",
		State:           store.StateStopped,
		LastTrafficAt:   time.Now().UTC(),
		NextScheduledAt: &sched,
	})
	localDrv.failStart.Store(true)
	if _, err := localMgr.EnsureRunning(context.Background(), "carol"); err == nil {
		t.Fatal("expected carol boot to fail")
	}
	rec, err := st.GetInstance(context.Background(), "carol")
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if rec.NextScheduledAt == nil || !rec.NextScheduledAt.Equal(sched) {
		t.Fatalf("expected failed boot to preserve nextScheduledAt=%v, got %v", sched, rec.NextScheduledAt)
	}
}

func TestUpdateConfigHotReloadPropagatesToNewBoots(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	cfg.DefaultCPUMilli = 2000
	cfg.ContainerImage = "localhost/dsh-cloud-guest:v1"
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "hot.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	var captured runtime.StartSpec
	drv := &captureSpecDriver{fakeDriver: fakeDriver{dataDir: dir}, onCapture: func(s runtime.StartSpec) {
		captured = s
	}}
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	mgr := NewManager(cfg, st, drv, proxy, nil)

	updated := cfg
	updated.DefaultCPUMilli = 4000
	updated.DefaultMemoryBytes = 4 * 1024 * 1024 * 1024
	updated.ContainerImage = "ghcr.io/example/dsh-cloud-guest:v2"
	updated.OutboundHTTPProxy = "http://proxy.internal:3128"
	mgr.UpdateConfig(updated)

	if _, err := mgr.EnsureRunning(context.Background(), "dave"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	defer func() { _ = mgr.StopInstance(context.Background(), "dave", true) }()

	if mgr.RunningCount() != 1 {
		t.Fatalf("expected RunningCount=1, got %d", mgr.RunningCount())
	}
	if captured.CPUMilli != 4000 || captured.ContainerImage != "ghcr.io/example/dsh-cloud-guest:v2" || captured.Network.OutboundHTTPProxy != "http://proxy.internal:3128" {
		t.Fatalf("expected hot-updated StartSpec fields, got %+v", captured)
	}
}

type captureSpecDriver struct {
	fakeDriver
	onCapture func(runtime.StartSpec)
}

func (d *captureSpecDriver) Start(ctx context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	if d.onCapture != nil {
		d.onCapture(spec)
	}
	return d.fakeDriver.Start(ctx, spec)
}

type logCapableFakeDriver struct {
	fakeDriver
	logs map[string]string
}

func (d *logCapableFakeDriver) ReadLogs(_ context.Context, tenantID, _ string, _ int) (string, error) {
	return d.logs[tenantID], nil
}

func TestAdminInstanceLifecycleQuotasDiskLogsAndDelete(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	cfg.DefaultLLMTokenQuota = 10000
	cfg.DefaultDiskQuotaBytes = 10 * 1024 * 1024
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "admin-ops.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv := &logCapableFakeDriver{
		fakeDriver: fakeDriver{dataDir: dir},
		logs:       map[string]string{"alice": "2026-12-22T00:00:00Z guest ready"},
	}
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	mgr := NewManager(cfg, st, drv, proxy, nil)
	ctx := context.Background()

	// 1. Provision tenant without starting, verify duplicate rejection.
	view, err := mgr.ProvisionTenant(ctx, "alice", nil, nil, false)
	if err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	if view.State != store.StateStopped || view.LLMTokenQuota != 10000 {
		t.Fatalf("unexpected provisioned view: %+v", view)
	}
	if _, err := mgr.ProvisionTenant(ctx, "alice", nil, nil, false); !errors.Is(err, ErrTenantAlreadyExists) {
		t.Fatalf("expected ErrTenantAlreadyExists, got %v", err)
	}

	// 2. Write files into tenant volume and compute disk usage on demand.
	sampleFile := filepath.Join(view.VolumePath, ".dsh", "history.json")
	if err := os.WriteFile(sampleFile, []byte("hello world 12345"), 0o600); err != nil {
		t.Fatalf("write sample file: %v", err)
	}
	usage, err := mgr.ComputeDiskUsage(ctx, "alice")
	if err != nil {
		t.Fatalf("ComputeDiskUsage: %v", err)
	}
	if !usage.Exists || usage.UsedBytes != 17 || usage.FileCount != 1 {
		t.Fatalf("unexpected disk usage: %+v", usage)
	}

	// 3. Start, list with live probe, read logs, update quotas & reset tokens.
	started, err := mgr.StartExistingInstance(ctx, "alice")
	if err != nil {
		t.Fatalf("StartExistingInstance: %v", err)
	}
	if started.State != store.StateRunning || started.ProbeOK == nil || !*started.ProbeOK {
		t.Fatalf("expected running probed instance, got %+v", started)
	}

	list, err := mgr.ListInstances(ctx)
	if err != nil || len(list) != 1 || list[0].State != store.StateRunning {
		t.Fatalf("unexpected ListInstances: len=%d err=%v", len(list), err)
	}

	logsView, err := mgr.ReadInstanceLogs(ctx, "alice", 50)
	if err != nil || !logsView.Supported || !strings.Contains(logsView.Logs, "guest ready") {
		t.Fatalf("unexpected logsView: %+v err=%v", logsView, err)
	}

	_ = st.AddLLMTokens(ctx, "alice", 500)
	newQuota := int64(25000)
	updated, err := mgr.UpdateTenantQuotas(ctx, "alice", &newQuota, nil, true)
	if err != nil || updated.LLMTokenQuota != 25000 || updated.LLMTokensUsed != 0 {
		t.Fatalf("unexpected UpdateTenantQuotas: %+v err=%v", updated, err)
	}

	// 4. Active tasks block graceful stop/delete until force=true.
	drv.activeTasks.Store(true)
	if _, err := mgr.StopExistingInstance(ctx, "alice", false); !errors.Is(err, ErrActiveTasksBlockStop) {
		t.Fatalf("expected ErrActiveTasksBlockStop on stop, got %v", err)
	}
	if err := mgr.DeleteTenant(ctx, "alice", false, false); !errors.Is(err, ErrActiveTasksBlockStop) {
		t.Fatalf("expected ErrActiveTasksBlockStop on delete, got %v", err)
	}

	// 5. Restart with force=true succeeds.
	restarted, err := mgr.RestartInstance(ctx, "alice", true)
	if err != nil || restarted.State != store.StateRunning {
		t.Fatalf("RestartInstance(force=true): %+v err=%v", restarted, err)
	}

	// 6. Delete keeping host volume preserves files on disk.
	if err := mgr.DeleteTenant(ctx, "alice", true, false); err != nil {
		t.Fatalf("DeleteTenant(keep volume): %v", err)
	}
	if _, err := os.Stat(sampleFile); err != nil {
		t.Fatalf("expected host volume preserved when deleteVolume=false: %v", err)
	}
	if _, err := mgr.GetInstanceDetail(ctx, "alice"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows after delete, got %v", err)
	}

	// 7. Provision bob and delete with deleteVolume=true removes <DataDir>/tenants/bob.
	bobView, err := mgr.ProvisionTenant(ctx, "bob", nil, nil, false)
	if err != nil {
		t.Fatalf("ProvisionTenant bob: %v", err)
	}
	if err := mgr.DeleteTenant(ctx, "bob", false, true); err != nil {
		t.Fatalf("DeleteTenant(deleteVolume=true): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tenants", "bob")); !os.IsNotExist(err) {
		t.Fatalf("expected bob tenant dir removed, stat err=%v (vol=%s)", err, bobView.VolumePath)
	}
}

func TestSecurityHardeningSymlinkProbeSSRFAndDeleteNoResurrect(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "sec.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID: "corp-openai", DisplayName: "OpenAI", Protocol: "openai-completions",
		BaseURL: "https://api.openai.com/v1", APIKey: "sk-secret", Enabled: true,
		Models: []store.LLMModelSpec{{ID: "gpt-4o"}},
	})

	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)

	// 1. Symlink planted in runtime-secrets/<tenant>/cloud-llm.patch.yml MUST NOT overwrite host target file.
	hostVictim := filepath.Join(dir, "host-victim.txt")
	if err := os.WriteFile(hostVictim, []byte("do-not-overwrite"), 0o600); err != nil {
		t.Fatalf("write host victim: %v", err)
	}
	secretDir := filepath.Join(dir, "runtime-secrets", "alice")
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatalf("mkdir secretDir: %v", err)
	}
	if err := os.Symlink(hostVictim, filepath.Join(secretDir, "cloud-llm.patch.yml")); err != nil {
		t.Fatalf("symlink patch: %v", err)
	}

	drv := &fakeDriver{dataDir: dir}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}
	gotVictim, _ := os.ReadFile(hostVictim)
	if string(gotVictim) != "do-not-overwrite" {
		t.Fatalf("host file was overwritten through symlink in runtime-secrets! got %q", string(gotVictim))
	}

	// 2. probeGuest MUST NOT follow HTTP redirects (blocks host SSRF + gateway secret leak)
	//    and MUST bound body size (blocks OOM DoS).
	var ssrfHits atomic.Int32
	ssrfTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ssrfHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ready":true}`))
	}))
	defer ssrfTarget.Close()

	redirectGuest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Redirect(w, httptest.NewRequest(http.MethodGet, GuestStatusPath, nil), ssrfTarget.URL, http.StatusFound)
	}))
	defer redirectGuest.Close()

	if _, err := probeGuest(context.Background(), &runtime.InstanceHandle{
		Endpoint:  redirectGuest.URL,
		Transport: redirectGuest.Client().Transport,
	}, "secret-value"); err == nil {
		t.Fatal("expected probeGuest to reject 302 redirect")
	}
	if ssrfHits.Load() != 0 {
		t.Fatalf("probeGuest followed redirect to SSRF target (%d hits)", ssrfHits.Load())
	}

	hugeGuest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ready":true,"pad":"` + strings.Repeat("A", 128*1024) + `"}`))
	}))
	defer hugeGuest.Close()
	if _, err := probeGuest(context.Background(), &runtime.InstanceHandle{
		Endpoint:  hugeGuest.URL,
		Transport: hugeGuest.Client().Transport,
	}, "secret-value"); err == nil {
		t.Fatal("expected probeGuest to reject oversized (>64 KiB) status payload")
	}

	// 2b. probeGuest MUST send a loopback Host header even when dialing a container DNS endpoint.
	var seenProbeHost string
	hostCheckGuest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenProbeHost = r.Host
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false}`))
	}))
	defer hostCheckGuest.Close()
	hostCheckDialer := &net.Dialer{Timeout: 2 * time.Second}
	hostCheckAddr := strings.TrimPrefix(hostCheckGuest.URL, "http://")
	gs, err := probeGuest(context.Background(), &runtime.InstanceHandle{
		Endpoint: "http://dsh-cloud-alice:3080",
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return hostCheckDialer.DialContext(ctx, network, hostCheckAddr)
			},
		},
	}, "secret-value")
	if err != nil || !gs.Ready {
		t.Fatalf("expected shared-network probeGuest to succeed, got gs=%+v err=%v", gs, err)
	}
	if seenProbeHost != "127.0.0.1:3080" {
		t.Fatalf("expected loopback Host header 127.0.0.1:3080, got %q", seenProbeHost)
	}

	// 3. Concurrent EnsureRunning waiting during DeleteTenant MUST fail with ErrTenantDeleted instead of resurrecting.
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var stopOnce atomic.Bool
	stopOnce.Store(true)
	drv.onStop = func() {
		if stopOnce.CompareAndSwap(true, false) {
			close(stopEntered)
			<-stopRelease
		}
	}

	delDone := make(chan error, 1)
	go func() {
		delDone <- mgr.DeleteTenant(context.Background(), "alice", true, true)
	}()
	<-stopEntered

	wakeErrCh := make(chan error, 1)
	go func() {
		_, err := mgr.EnsureRunning(context.Background(), "alice")
		wakeErrCh <- err
	}()
	time.Sleep(40 * time.Millisecond)
	close(stopRelease)

	if err := <-delDone; err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	if err := <-wakeErrCh; !errors.Is(err, ErrTenantDeleted) {
		t.Fatalf("expected concurrent EnsureRunning to fail with ErrTenantDeleted, got %v", err)
	}
	if _, err := st.GetTenant(context.Background(), "alice"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected deleted tenant alice to remain deleted, got err=%v", err)
	}
}

func TestMaxRunningInstancesAndProbeUpstreamHost(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.MaxRunningInstances = 1
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "db.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	llm, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &fakeDriver{dataDir: dir}
	mgr := NewManager(cfg, st, drv, llm, nil)
	defer mgr.Shutdown(context.Background())

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}
	if _, err := mgr.EnsureRunning(context.Background(), "bob"); !errors.Is(err, ErrMaxRunningInstancesReached) {
		t.Fatalf("expected ErrMaxRunningInstancesReached for bob, got %v", err)
	}

	// probeGuest MUST forward handle.UpstreamHost when set (e.g. CubeProxy 3080-<id>.cube.app).
	var seenHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost = r.Host
		_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false}`))
	}))
	defer srv.Close()
	gs, err := probeGuest(context.Background(), &runtime.InstanceHandle{
		Endpoint:     srv.URL,
		UpstreamHost: "3080-sb999.cube.app",
		Transport:    srv.Client().Transport,
	}, "secret-value")
	if err != nil || !gs.Ready {
		t.Fatalf("probeGuest with UpstreamHost failed: gs=%+v err=%v", gs, err)
	}
	if seenHost != "3080-sb999.cube.app" {
		t.Fatalf("expected Host 3080-sb999.cube.app, got %q", seenHost)
	}
}

func TestParseGuestScheduledAt(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	wantNano := time.Date(2026, 12, 26, 15, 4, 5, 123456789, time.UTC)
	wantSec := time.Date(2026, 12, 26, 15, 4, 5, 0, time.UTC)

	tests := []struct {
		name      string
		raw       *string
		wantNil   bool
		wantTime  time.Time
		wantNanos int
	}{
		{name: "nil pointer", raw: nil, wantNil: true},
		{name: "empty string", raw: strPtr(""), wantNil: true},
		{name: "whitespace only", raw: strPtr("   "), wantNil: true},
		{name: "invalid timestamp", raw: strPtr("not-a-date"), wantNil: true},
		{name: "padded RFC3339 rejected without trim", raw: strPtr(" 2026-12-26T15:04:05Z "), wantNil: true},
		{
			name:      "RFC3339Nano UTC",
			raw:       strPtr("2026-12-26T15:04:05.123456789Z"),
			wantTime:  wantNano,
			wantNanos: 123456789,
		},
		{
			name:     "RFC3339 whole-second UTC",
			raw:      strPtr("2026-12-26T15:04:05Z"),
			wantTime: wantSec,
		},
		{
			name:     "RFC3339 with timezone offset",
			raw:      strPtr("2026-12-26T23:04:05+08:00"),
			wantTime: wantSec,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseGuestScheduledAt(tc.raw)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected non-nil time %v, got nil", tc.wantTime)
			}
			if !got.Equal(tc.wantTime) {
				t.Fatalf("got %v, want %v", *got, tc.wantTime)
			}
			if tc.wantNanos != 0 && got.Nanosecond() != tc.wantNanos {
				t.Fatalf("got nanosecond %d, want %d", got.Nanosecond(), tc.wantNanos)
			}
		})
	}
}

func TestEvictIfUnhealthy(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "dsh-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	proxy, err := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}

	drv := &fakeDriver{dataDir: dir}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	ctx := context.Background()
	inst, err := mgr.EnsureRunning(ctx, "alice")
	if err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}
	if cur, ok := mgr.GetRunning("alice"); !ok || cur != inst {
		t.Fatalf("expected alice to be running")
	}
	if got := drv.stopCount.Load(); got != 0 {
		t.Fatalf("expected stopCount=0, got %d", got)
	}

	// Case A: reachable instance stays alive.
	mgr.EvictIfUnhealthy("alice", inst)
	if cur, ok := mgr.GetRunning("alice"); !ok || cur != inst {
		t.Fatalf("expected healthy instance to remain active")
	}
	if got := drv.stopCount.Load(); got != 0 {
		t.Fatalf("expected healthy instance not to be stopped, stopCount=%d", got)
	}
	rec, err := st.GetInstance(ctx, "alice")
	if err != nil || rec.State != store.StateRunning {
		t.Fatalf("expected DB state running, got state=%q err=%v", rec.State, err)
	}

	// Case B: nil, unknown tenant, or stale pointer guards are no-ops.
	mgr.EvictIfUnhealthy("alice", nil)
	mgr.EvictIfUnhealthy("alice", &ActiveInstance{TenantID: "alice"})
	mgr.EvictIfUnhealthy("missing", inst)
	if cur, ok := mgr.GetRunning("alice"); !ok || cur != inst {
		t.Fatalf("expected guard calls to leave alice running")
	}
	if got := drv.stopCount.Load(); got != 0 {
		t.Fatalf("expected guard calls not to invoke Stop, stopCount=%d", got)
	}

	// Case C: crashed/unreachable instance is evicted exactly once even under concurrent callers.
	drv.mu.Lock()
	srv := drv.servers["alice"]
	drv.mu.Unlock()
	srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mgr.EvictIfUnhealthy("alice", inst)
		}()
	}
	wg.Wait()

	if _, ok := mgr.GetRunning("alice"); ok {
		t.Fatalf("expected unreachable alice instance to be evicted")
	}
	if got := drv.stopCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 Stop call across concurrent evictions, got %d", got)
	}
	rec, err = st.GetInstance(ctx, "alice")
	if err != nil {
		t.Fatalf("GetInstance after eviction: %v", err)
	}
	if rec.State != store.StateStopped || rec.RuntimeID != "" || rec.Endpoint != "" {
		t.Fatalf("expected stopped/cleared DB record after eviction, got %+v", rec)
	}
	stAfterEvict, err := mgr.Status(ctx, "alice")
	if err != nil {
		t.Fatalf("Status after eviction: %v", err)
	}
	if stAfterEvict.State != store.StateStopped || !strings.Contains(stAfterEvict.LastError, "unreachable") {
		t.Fatalf("expected stopped status with unreachable lastError after eviction, got state=%q lastError=%q", stAfterEvict.State, stAfterEvict.LastError)
	}
	if strings.Contains(stAfterEvict.LastError, "127.0.0.1") || strings.Contains(stAfterEvict.LastError, GuestStatusPath) {
		t.Fatalf("expected sanitized lastError without internal endpoints, got %q", stAfterEvict.LastError)
	}

	// Case D: next EnsureRunning recovers cleanly, clears LastError, and stale pointer eviction does not disturb new instance.
	newInst, err := mgr.EnsureRunning(ctx, "alice")
	if err != nil {
		t.Fatalf("EnsureRunning recovery: %v", err)
	}
	if newInst == inst || drv.startCount.Load() != 2 {
		t.Fatalf("expected fresh replacement instance (startCount=%d)", drv.startCount.Load())
	}
	stRecovered, err := mgr.Status(ctx, "alice")
	if err != nil {
		t.Fatalf("Status after recovery: %v", err)
	}
	if stRecovered.LastError != "" {
		t.Fatalf("expected EnsureRunning recovery to clear LastError, got %q", stRecovered.LastError)
	}
	mgr.EvictIfUnhealthy("alice", inst)
	if cur, ok := mgr.GetRunning("alice"); !ok || cur != newInst {
		t.Fatalf("expected stale pointer eviction to leave newInst active")
	}
	if got := drv.stopCount.Load(); got != 1 {
		t.Fatalf("expected stopCount to stay 1, got %d", got)
	}
}

func TestStopInstanceWaitsForConcurrentInFlightStopAfterProbe(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "dsh-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)

	// Synchronize two StopInstance calls so BOTH pass probeGuest before either enters driver.Stop.
	probeBarrier := make(chan struct{})
	var probeHits atomic.Int32
	stopEntered := make(chan struct{})
	stopRelease := make(chan struct{})
	var stopFinished atomic.Bool

	drv := &fakeDriver{
		dataDir: dir,
		onProbe: func() {
			// Skip the initial boot readiness probe (hit #1); synchronize hits #2 and #3.
			hit := probeHits.Add(1)
			if hit == 2 {
				<-probeBarrier
			} else if hit == 3 {
				close(probeBarrier)
			}
		},
		onStop: func() {
			close(stopEntered)
			<-stopRelease
			stopFinished.Store(true)
		},
	}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}

	errCh := make(chan error, 2)
	done1 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		errCh <- mgr.StopInstance(context.Background(), "alice", true)
		close(done1)
	}()
	go func() {
		errCh <- mgr.StopInstance(context.Background(), "alice", true)
		close(done2)
	}()

	// Wait until the winner enters driver.Stop.
	select {
	case <-stopEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for driver.Stop to begin")
	}

	// Neither StopInstance caller may return while driver.Stop is still running!
	select {
	case <-done1:
		t.Fatal("first StopInstance returned before driver.Stop completed")
	case <-done2:
		t.Fatal("second StopInstance returned before driver.Stop completed")
	case <-time.After(150 * time.Millisecond):
	}

	close(stopRelease)
	<-done1
	<-done2
	if !stopFinished.Load() {
		t.Fatal("expected driver.Stop to finish before callers returned")
	}
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("StopInstance err: %v", err)
		}
	}
}

func TestMaxRunningInstancesRecordsLastErrorAndStartWakeAsyncClearsStale(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	cfg.MaxRunningInstances = 1
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "dsh-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &fakeDriver{dataDir: dir}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	if _, err := mgr.EnsureRunning(context.Background(), "alice"); err != nil {
		t.Fatalf("EnsureRunning alice: %v", err)
	}
	if _, err := mgr.EnsureRunning(context.Background(), "bob"); !errors.Is(err, ErrMaxRunningInstancesReached) {
		t.Fatalf("expected ErrMaxRunningInstancesReached for bob, got %v", err)
	}
	stBob, err := mgr.Status(context.Background(), "bob")
	if err != nil {
		t.Fatalf("Status bob: %v", err)
	}
	if !strings.Contains(stBob.LastError, "maximum running instances") {
		t.Fatalf("expected bob LastError to record capacity limit, got %q", stBob.LastError)
	}

	// Free slot by raising cap and verify StartWakeAsync clears stale LastError synchronously.
	cfg.MaxRunningInstances = 2
	mgr.UpdateConfig(cfg)
	startGate := make(chan struct{})
	drv.onStart = func() { <-startGate }

	mgr.StartWakeAsync("bob")
	stAfterWake, err := mgr.Status(context.Background(), "bob")
	if err != nil {
		t.Fatalf("Status bob after StartWakeAsync: %v", err)
	}
	if stAfterWake.LastError != "" {
		t.Fatalf("expected StartWakeAsync to clear stale LastError synchronously, got %q", stAfterWake.LastError)
	}
	close(startGate)
	if _, err := mgr.EnsureRunning(context.Background(), "bob"); err != nil {
		t.Fatalf("EnsureRunning bob after slot opened: %v", err)
	}
}

func TestBootInstanceHonorsPersistedPerTenantDiskQuota(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	cfg.DefaultDiskQuotaBytes = 20 << 30
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "dsh-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	drv := &fakeDriver{dataDir: dir}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	const customQuota = int64(5 << 30)
	quotaVal := customQuota
	if _, err := mgr.ProvisionTenant(context.Background(), "custom-disk", nil, &quotaVal, false); err != nil {
		t.Fatalf("ProvisionTenant: %v", err)
	}
	if _, err := mgr.EnsureRunning(context.Background(), "custom-disk"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	drv.mu.Lock()
	volQuota := drv.lastVolumeQuota
	startQuota := drv.lastStartSpec.DiskQuotaBytes
	drv.mu.Unlock()
	if volQuota != customQuota {
		t.Fatalf("EnsureVolume received diskQuota=%d, want %d", volQuota, customQuota)
	}
	if startQuota != customQuota {
		t.Fatalf("Start received DiskQuotaBytes=%d, want %d", startQuota, customQuota)
	}
}

func TestEvictIfUnhealthySurvivesTransientProbeFailures(t *testing.T) {
	origDelay := evictProbeRetryDelay
	evictProbeRetryDelay = 10 * time.Millisecond
	defer func() { evictProbeRetryDelay = origDelay }()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "dsh-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)

	var probeCalls atomic.Int32
	var failNext atomic.Int32
	drv := &fakeDriver{
		dataDir: dir,
		probeOverride: func(w http.ResponseWriter) bool {
			probeCalls.Add(1)
			if failNext.Add(-1) >= 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			return false
		},
	}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	ctx := context.Background()
	inst, err := mgr.EnsureRunning(ctx, "alice")
	if err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}

	// Fail the first 2 eviction probes, then recover on attempt #3 -> must NOT evict.
	failNext.Store(2)
	callsBefore := probeCalls.Load()
	mgr.EvictIfUnhealthy("alice", inst)

	if cur, ok := mgr.GetRunning("alice"); !ok || cur != inst {
		t.Fatalf("expected instance to survive 2 transient probe failures")
	}
	if got := drv.stopCount.Load(); got != 0 {
		t.Fatalf("expected stopCount=0 after transient recovery, got %d", got)
	}
	if delta := probeCalls.Load() - callsBefore; delta != 3 {
		t.Fatalf("expected 3 probe calls (2 fails + 1 recovery), got %d", delta)
	}
	status, err := mgr.Status(ctx, "alice")
	if err != nil || status.LastError != "" {
		t.Fatalf("expected clean status after transient recovery, got err=%v lastError=%q", err, status.LastError)
	}
}

func TestReapIdleDefersTransientProbeFailureAndReapsPersistentFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.IdleTimeout = 30 * time.Millisecond
	cfg.BootTimeout = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "dsh-cloud.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	proxy, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)

	var failProbe atomic.Bool
	drv := &fakeDriver{
		dataDir: dir,
		probeOverride: func(w http.ResponseWriter) bool {
			if failProbe.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			return false
		},
	}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	ctx := context.Background()
	if _, err := mgr.EnsureRunning(ctx, "alice"); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	// First 2 failed idle probes must defer reaping rather than killing a busy guest.
	failProbe.Store(true)
	mgr.ReapIdleOnce(ctx)
	mgr.ReapIdleOnce(ctx)
	if _, ok := mgr.GetRunning("alice"); !ok {
		t.Fatalf("expected reaper to defer stop on first 2 probe failures")
	}

	// Fresh traffic resets consecutive probe failure counter.
	mgr.TouchTraffic("alice")
	time.Sleep(50 * time.Millisecond)
	mgr.ReapIdleOnce(ctx)
	mgr.ReapIdleOnce(ctx)
	if _, ok := mgr.GetRunning("alice"); !ok {
		t.Fatalf("expected TouchTraffic to reset idle probe failure counter")
	}

	// 3rd consecutive probe failure finally reaps the unreachable idle instance and records LastError.
	mgr.ReapIdleOnce(ctx)
	if _, ok := mgr.GetRunning("alice"); ok {
		t.Fatalf("expected 3rd consecutive idle probe failure to stop unreachable instance")
	}
	status, err := mgr.Status(ctx, "alice")
	if err != nil {
		t.Fatalf("Status after idle probe reap: %v", err)
	}
	if status.State != store.StateStopped || !strings.Contains(status.LastError, "idle health probes") {
		t.Fatalf("expected stopped status with idle health probe lastError, got state=%q lastError=%q", status.State, status.LastError)
	}
}
