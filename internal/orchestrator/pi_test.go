package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type piFakeDriver struct {
	dataDir string
	mu      sync.Mutex
	servers map[string]*httptest.Server
	specs   map[string]runtime.StartSpec
	stopped []string
	logReqs []string
}

func (d *piFakeDriver) Name() string { return "podman" }

func (d *piFakeDriver) SupportsAgent(agentType string) bool {
	return agentType == "dsh" || agentType == "pi"
}

func (d *piFakeDriver) EnsureVolume(ctx context.Context, tenantID string, quota int64) (string, error) {
	return d.EnsureAgentVolume(ctx, tenantID, "dsh", quota)
}

func (d *piFakeDriver) EnsureAgentVolume(_ context.Context, tenantID, agentType string, _ int64) (string, error) {
	sub := "home"
	if agentType == "pi" {
		sub = "pi-home"
	}
	p := filepath.Join(d.dataDir, "tenants", tenantID, sub)
	if err := os.MkdirAll(p, 0o700); err != nil {
		return "", err
	}
	return p, nil
}

func (d *piFakeDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	key := spec.TenantID + ":" + spec.AgentType
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == GuestStatusPath {
			if r.Header.Get(GatewaySecretHeader) != spec.GatewaySecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(GuestStatus{Ready: true})
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	d.mu.Lock()
	if d.servers == nil {
		d.servers = make(map[string]*httptest.Server)
		d.specs = make(map[string]runtime.StartSpec)
	}
	d.servers[key] = srv
	d.specs[key] = spec
	d.mu.Unlock()
	addr := srv.Listener.Addr().String()
	return &runtime.InstanceHandle{
		RuntimeID: "cid-" + spec.TenantID + "-" + spec.AgentType,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}, nil
}

func (d *piFakeDriver) Stop(ctx context.Context, tenantID, runtimeID string, grace time.Duration) error {
	return d.StopForAgent(ctx, tenantID, "dsh", runtimeID, grace)
}

func (d *piFakeDriver) StopForAgent(_ context.Context, tenantID, agentType, _ string, _ time.Duration) error {
	key := tenantID + ":" + agentType
	d.mu.Lock()
	d.stopped = append(d.stopped, key)
	if srv := d.servers[key]; srv != nil {
		srv.Close()
		delete(d.servers, key)
	}
	d.mu.Unlock()
	return nil
}

func (d *piFakeDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func (d *piFakeDriver) ReadLogs(ctx context.Context, tenantID, runtimeID string, tail int) (string, error) {
	return d.ReadLogsForAgent(ctx, tenantID, "dsh", runtimeID, tail)
}

func (d *piFakeDriver) ReadLogsForAgent(_ context.Context, tenantID, agentType, _ string, _ int) (string, error) {
	key := tenantID + ":" + agentType
	d.mu.Lock()
	d.logReqs = append(d.logReqs, key)
	d.mu.Unlock()
	return "logs for " + key, nil
}

func TestMultiAgentPiLifecycleProvisionQuotasAndDelete(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	cfg.PiEnabled = false
	cfg.MasterDeepSeekAPIKey = "sk-master"
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "pi-orch.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	lp, _ := llmproxy.New("https://api.deepseek.com", "sk-master", st)
	ctx := context.Background()

	// 1. Plain fakeDriver does not implement AgentVolumeEnsurer -> ErrPiUnsupportedByDriver when PiEnabled=true.
	cfgEnabled := cfg
	cfgEnabled.PiEnabled = true
	plainMgr := NewManager(cfgEnabled, st, &fakeDriver{dataDir: dir}, lp, nil)
	if plainMgr.PiAvailable() {
		t.Fatal("expected PiAvailable=false for driver without AgentVolumeEnsurer")
	}
	if _, err := plainMgr.EnsureRunningForAgent(ctx, "alice", store.AgentPi); !errors.Is(err, ErrPiUnsupportedByDriver) {
		t.Fatalf("expected ErrPiUnsupportedByDriver, got %v", err)
	}

	// 2. Multi-agent driver with PiEnabled=false -> ErrPiDisabled.
	drv := &piFakeDriver{dataDir: dir}
	mgr := NewManager(cfg, st, drv, lp, nil)
	defer mgr.Shutdown(ctx)
	if mgr.PiAvailable() {
		t.Fatal("expected PiAvailable=false when PiEnabled=false")
	}
	if _, err := mgr.EnsureRunningForAgent(ctx, "alice", store.AgentPi); !errors.Is(err, ErrPiDisabled) {
		t.Fatalf("expected ErrPiDisabled, got %v", err)
	}

	// 3. Hot-enable Pi -> both DSH and Pi can run concurrently for alice.
	mgr.UpdateConfig(cfgEnabled)
	if !mgr.PiAvailable() {
		t.Fatal("expected PiAvailable=true after hot-enabling PiEnabled")
	}

	dshView, err := mgr.ProvisionTenantForAgent(ctx, "alice", store.AgentDSH, nil, nil, true)
	if err != nil || dshView.AgentType != store.AgentDSH || dshView.State != store.StateRunning {
		t.Fatalf("ProvisionTenantForAgent dsh: view=%+v err=%v", dshView, err)
	}
	// Adding Pi row for existing tenant alice must succeed; adding duplicate Pi must fail with ErrTenantAlreadyExists.
	piView, err := mgr.ProvisionTenantForAgent(ctx, "alice", store.AgentPi, nil, nil, true)
	if err != nil || piView.AgentType != store.AgentPi || piView.State != store.StateRunning {
		t.Fatalf("ProvisionTenantForAgent pi on existing tenant: view=%+v err=%v", piView, err)
	}
	if _, err := mgr.ProvisionTenantForAgent(ctx, "alice", store.AgentPi, nil, nil, false); !errors.Is(err, ErrTenantAlreadyExists) {
		t.Fatalf("expected ErrTenantAlreadyExists for duplicate (alice, pi), got %v", err)
	}
	if mgr.RunningCount() != 2 {
		t.Fatalf("expected RunningCount=2 (dsh + pi), got %d", mgr.RunningCount())
	}

	// Verify both DSH and Pi StartSpecs share the same tenant workspaces directory, and Pi got models.json.
	drv.mu.Lock()
	dshSpec := drv.specs["alice:dsh"]
	piSpec := drv.specs["alice:pi"]
	drv.mu.Unlock()
	wantSharedWS := filepath.Join(dir, "tenants", "alice", "workspaces")
	if dshSpec.WorkspacePath != wantSharedWS || piSpec.WorkspacePath != wantSharedWS {
		t.Fatalf("expected shared WorkspacePath=%q for both agents, got dsh=%q pi=%q", wantSharedWS, dshSpec.WorkspacePath, piSpec.WorkspacePath)
	}
	if piSpec.PiModelsFile == "" || piSpec.DefaultLLMProvider != "deepseek" || piSpec.DefaultLLMModel != "deepseek-chat" {
		t.Fatalf("unexpected Pi StartSpec: models=%q defProv=%q defModel=%q", piSpec.PiModelsFile, piSpec.DefaultLLMProvider, piSpec.DefaultLLMModel)
	}

	// Verify shared workspace files count toward dsh, pi, and all (without double-counting in all).
	if err := os.MkdirAll(filepath.Join(wantSharedWS, "default"), 0o700); err != nil {
		t.Fatalf("mkdir shared workspaces/default: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wantSharedWS, "default", "shared.txt"), []byte("1234567890"), 0o600); err != nil {
		t.Fatalf("write shared workspace file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tenants", "alice", "home", "dsh.txt"), []byte("12345"), 0o600); err != nil {
		t.Fatalf("write dsh file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tenants", "alice", "pi-home", "pi.txt"), []byte("123"), 0o600); err != nil {
		t.Fatalf("write pi file: %v", err)
	}
	if uDSH, err := mgr.ComputeDiskUsageForAgent(ctx, "alice", "dsh"); err != nil || uDSH.UsedBytes != 15 || uDSH.FileCount != 2 {
		t.Fatalf("dsh disk usage (home + shared workspaces): got %+v err=%v", uDSH, err)
	}
	if uPi, err := mgr.ComputeDiskUsageForAgent(ctx, "alice", "pi"); err != nil || uPi.UsedBytes != 13 || uPi.FileCount != 2 {
		t.Fatalf("pi disk usage (pi-home + shared workspaces): got %+v err=%v", uPi, err)
	}
	if uAll, err := mgr.ComputeDiskUsageForAgent(ctx, "alice", "all"); err != nil || uAll.UsedBytes != 18 || uAll.FileCount != 3 {
		t.Fatalf("all disk usage (home + pi-home + shared workspaces, no double count): got %+v err=%v", uAll, err)
	}

	// ReadInstanceLogsForAgent routes through MultiAgentDriver.ReadLogsForAgent.
	logsView, err := mgr.ReadInstanceLogsForAgent(ctx, "alice", store.AgentPi, 50)
	if err != nil || !strings.Contains(logsView.Logs, "logs for alice:pi") {
		t.Fatalf("unexpected Pi logsView: %+v err=%v", logsView, err)
	}

	// 4. Pi-only tenant bob: UpdateTenantQuotas must succeed without failing on missing DSH row.
	if _, err := mgr.ProvisionTenantForAgent(ctx, "bob", store.AgentPi, nil, nil, false); err != nil {
		t.Fatalf("ProvisionTenantForAgent bob pi-only: %v", err)
	}
	newQuota := int64(99999)
	qView, err := mgr.UpdateTenantQuotas(ctx, "bob", &newQuota, nil, false)
	if err != nil || qView.AgentType != store.AgentPi || qView.LLMTokenQuota != 99999 {
		t.Fatalf("UpdateTenantQuotas on pi-only tenant bob: view=%+v err=%v", qView, err)
	}

	// 5. Stop Pi leaves DSH running and calls StopForAgent("alice", "pi", ...).
	if err := mgr.StopInstanceForAgent(ctx, "alice", store.AgentPi, true); err != nil {
		t.Fatalf("StopInstanceForAgent pi: %v", err)
	}
	if _, running := mgr.GetRunningForAgent("alice", store.AgentDSH); !running {
		t.Fatal("stopping Pi must not stop DSH")
	}
	if _, running := mgr.GetRunningForAgent("alice", store.AgentPi); running {
		t.Fatal("expected Pi to be stopped")
	}

	// 6. DeleteTenant stops remaining DSH and removes both volumes when deleteVolume=true.
	if err := mgr.DeleteTenant(ctx, "alice", true, true); err != nil {
		t.Fatalf("DeleteTenant alice: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tenants", "alice")); !os.IsNotExist(err) {
		t.Fatalf("expected alice tenant dir removed, stat err=%v", err)
	}
}

func TestComputeDiskUsageTranslatesHostDataDir(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.HostDataDir = "/host/data/dsh-cloud"
	cfg.MasterDeepSeekAPIKey = "sk-master"
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "host-map.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	// Seed a tenant whose persisted VolumePath reflects the host-side mount path rather than container DataDir.
	hostVolPath := filepath.Join(cfg.HostDataDir, "tenants", "zxr", "home")
	if _, err := st.CreateTenant(ctx, store.TenantRecord{
		TenantID:       "zxr",
		NodeID:         cfg.NodeID,
		Driver:         "podman",
		VolumePath:     hostVolPath,
		DiskQuotaBytes: 1024 * 1024,
	}); err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	localHome := filepath.Join(dir, "tenants", "zxr", "home")
	if err := os.MkdirAll(localHome, 0o700); err != nil {
		t.Fatalf("mkdir localHome: %v", err)
	}
	if err := os.WriteFile(filepath.Join(localHome, "session.json"), []byte("1234567890"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	mgr := NewManager(cfg, st, &piFakeDriver{dataDir: dir}, nil, nil)
	usage, err := mgr.ComputeDiskUsageForAgent(ctx, "zxr", "dsh")
	if err != nil {
		t.Fatalf("ComputeDiskUsageForAgent: %v", err)
	}
	if !usage.Exists || usage.UsedBytes != 10 || usage.FileCount != 1 {
		t.Fatalf("expected translated container disk usage (10 bytes, 1 file), got %+v", usage)
	}
	if usage.VolumePath != localHome {
		t.Fatalf("expected translated VolumePath %q, got %q", localHome, usage.VolumePath)
	}
}

func TestPiOwnerIdentityAndSharingGuards(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.PiEnabled = true
	cfg.PiRoamSharingEnabled = true
	cfg.MasterDeepSeekAPIKey = "sk-master"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, "pi-identity.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	if _, err := st.CreateUser(ctx, store.UserRecord{
		Username:             "alice",
		DisplayName:          "  Alice\nChen  ",
		PasswordHash:         "hash",
		Status:               store.UserActive,
		PiRoamSharingEnabled: true,
	}); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	if _, err := st.CreateUser(ctx, store.UserRecord{
		Username:     "bob",
		DisplayName:  "",
		PasswordHash: "hash",
		Status:       store.UserActive,
	}); err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	drv := &piFakeDriver{dataDir: dir}
	proxy, err := llmproxy.New(cfg.UpstreamLLMBaseURL, cfg.MasterDeepSeekAPIKey, st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(ctx)

	// 1. Alice gets sanitized DisplayName + PiRoamPublicBase.
	if _, err := mgr.EnsureRunningForAgent(ctx, "alice", store.AgentPi); err != nil {
		t.Fatalf("EnsureRunning alice pi: %v", err)
	}
	if _, err := mgr.EnsureRunningForAgent(ctx, "bob", store.AgentPi); err != nil {
		t.Fatalf("EnsureRunning bob pi: %v", err)
	}
	// Legacy unbound tenant falls back to tenantID.
	if _, err := mgr.EnsureRunningForAgent(ctx, "legacy", store.AgentPi); err != nil {
		t.Fatalf("EnsureRunning legacy pi: %v", err)
	}

	drv.mu.Lock()
	byTenant := map[string]runtime.StartSpec{
		"alice":  drv.specs["alice:pi"],
		"bob":    drv.specs["bob:pi"],
		"legacy": drv.specs["legacy:pi"],
	}
	drv.mu.Unlock()
	if byTenant["alice"].OwnerDisplayName != "Alice Chen" {
		t.Fatalf("alice OwnerDisplayName = %q, want %q", byTenant["alice"].OwnerDisplayName, "Alice Chen")
	}
	if byTenant["alice"].PiRoamPublicBase != "https://cloud.example.com/r/alice" {
		t.Fatalf("alice PiRoamPublicBase = %q", byTenant["alice"].PiRoamPublicBase)
	}
	if byTenant["bob"].OwnerDisplayName != "bob" {
		t.Fatalf("bob fallback OwnerDisplayName = %q, want bob", byTenant["bob"].OwnerDisplayName)
	}
	if byTenant["legacy"].OwnerDisplayName != "legacy" {
		t.Fatalf("legacy fallback OwnerDisplayName = %q, want legacy", byTenant["legacy"].OwnerDisplayName)
	}

	// 2. Sharing guards: opted-in user allowed, default new user denied, unbound denied, per-user & global toggles respected.
	if ok, err := mgr.PiRoamSharingAllowed(ctx, "alice"); err != nil || !ok {
		t.Fatalf("expected opted-in alice sharing allowed, got ok=%v err=%v", ok, err)
	}
	if ok, err := mgr.PiRoamSharingAllowed(ctx, "bob"); err != nil || ok {
		t.Fatalf("expected default new user bob sharing denied, got ok=%v err=%v", ok, err)
	}
	if ok, err := mgr.PiRoamSharingAllowed(ctx, "legacy"); err != nil || ok {
		t.Fatalf("expected unbound legacy tenant sharing denied, got ok=%v err=%v", ok, err)
	}
	if _, err := st.UpdateUserPiRoamSharing(ctx, "alice", false); err != nil {
		t.Fatalf("disable alice sharing: %v", err)
	}
	if ok, err := mgr.PiRoamSharingAllowed(ctx, "alice"); err != nil || ok {
		t.Fatalf("expected disabled alice sharing denied, got ok=%v err=%v", ok, err)
	}
	if _, err := st.UpdateUserPiRoamSharing(ctx, "alice", true); err != nil {
		t.Fatalf("re-enable alice sharing: %v", err)
	}
	cfgOff := cfg
	cfgOff.PiRoamSharingEnabled = false
	mgr.UpdateConfig(cfgOff)
	if ok, err := mgr.PiRoamSharingAllowed(ctx, "alice"); err != nil || ok {
		t.Fatalf("expected global off to deny alice sharing, got ok=%v err=%v", ok, err)
	}

	// 3. HasInitializedPiRoam checks running instance or on-disk store.sqlite.
	if err := mgr.StopInstanceForAgent(ctx, "bob", store.AgentPi, true); err != nil {
		t.Fatalf("stop bob pi: %v", err)
	}
	if mgr.HasInitializedPiRoam(ctx, "bob") {
		t.Fatal("stopped bob without store.sqlite must report HasInitializedPiRoam=false")
	}
	storeFile := filepath.Join(dir, "tenants", "bob", "pi-home", ".local", "share", "pi", "pis", "default", "server", "store.sqlite")
	if err := os.MkdirAll(filepath.Dir(storeFile), 0o700); err != nil {
		t.Fatalf("mkdir store dir: %v", err)
	}
	if err := os.WriteFile(storeFile, []byte("sqlite"), 0o600); err != nil {
		t.Fatalf("write fake store.sqlite: %v", err)
	}
	if !mgr.HasInitializedPiRoam(ctx, "bob") {
		t.Fatal("stopped bob with store.sqlite must report HasInitializedPiRoam=true")
	}
}
