package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type superAgentFakeDriver struct {
	dataDir string
	mu      sync.Mutex
	starts  []runtime.StartSpec
	stops   []string
	revoked []string
	servers []*httptest.Server
}

func (d *superAgentFakeDriver) Name() string { return "podman" }

func (d *superAgentFakeDriver) SupportsAgent(agentType string) bool {
	return agentType == "dsh" || agentType == "pi" || agentType == "superagent"
}

func (d *superAgentFakeDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	return d.EnsureAgentVolume(context.Background(), tenantID, "dsh", 0)
}

func (d *superAgentFakeDriver) EnsureAgentVolume(_ context.Context, tenantID string, agentType string, _ int64) (string, error) {
	sub := "home"
	if agentType == "pi" {
		sub = "pi-home"
	} else if agentType == "superagent" {
		sub = "superagent-home"
	}
	dir := filepath.Join(d.dataDir, "tenants", tenantID, sub)
	if err := os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700); err != nil {
		return "", err
	}
	_ = os.MkdirAll(filepath.Join(d.dataDir, "tenants", tenantID, "workspaces", "default"), 0o700)
	return dir, nil
}

func (d *superAgentFakeDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	d.mu.Lock()
	d.starts = append(d.starts, spec)
	d.mu.Unlock()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(GatewaySecretHeader) != spec.GatewaySecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == GuestStatusPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false,"nextScheduledAt":null,"activity":{}}`))
			return
		}
		if r.URL.Path == GuestPeerRevokePath && r.Method == http.MethodPost {
			var body struct {
				Actor string `json:"actor"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			d.mu.Lock()
			d.revoked = append(d.revoked, body.Actor)
			d.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"revoked":true}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	d.mu.Lock()
	d.servers = append(d.servers, srv)
	d.mu.Unlock()
	return &runtime.InstanceHandle{
		RuntimeID: "fake-" + spec.TenantID + "-" + spec.AgentType,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
	}, nil
}

func (d *superAgentFakeDriver) Stop(ctx context.Context, tenantID, runtimeID string, grace time.Duration) error {
	return d.StopForAgent(ctx, tenantID, "dsh", runtimeID, grace)
}

func (d *superAgentFakeDriver) StopForAgent(_ context.Context, tenantID, agentType, _ string, _ time.Duration) error {
	d.mu.Lock()
	d.stops = append(d.stops, tenantID+":"+agentType)
	d.mu.Unlock()
	return nil
}

func (d *superAgentFakeDriver) ReadLogsForAgent(_ context.Context, _, _, _ string, _ int) (string, error) {
	return "sa-log-line\n", nil
}

func (d *superAgentFakeDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func (d *superAgentFakeDriver) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.servers {
		s.Close()
	}
}

func TestSuperAgentLifecycleKeepAliveWebhookAndCollaboratorRevoke(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	for _, u := range []string{"repo-bot", "alice", "other-bot"} {
		if _, err := st.CreateUser(ctx, store.UserRecord{
			Username:     u,
			PasswordHash: "hash",
			Status:       store.UserActive,
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", u, err)
		}
	}

	proxy, err := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}

	drv := &superAgentFakeDriver{dataDir: dataDir}
	defer drv.Close()

	cfg := config.Default()
	cfg.DataDir = dataDir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.IdleTimeout = 20 * time.Millisecond
	cfg.SuperAgentEnabled = false
	cfg.SuperAgentCPUMilli = 4000
	cfg.SuperAgentMemoryBytes = 4 * 1024 * 1024 * 1024
	cfg.SuperAgentMaxKeepAlive = 1
	cfg.SuperAgentWebhookMinAwake = 2 * time.Minute

	mgr := NewManager(cfg, st, drv, proxy, nil)
	defer mgr.Shutdown(context.Background())

	// Disabled by default.
	if mgr.SuperAgentAvailable() {
		t.Fatalf("expected SuperAgentAvailable=false when disabled")
	}
	if _, err := mgr.EnsureRunningForAgent(ctx, "repo-bot", store.AgentSuperAgent); !errors.Is(err, ErrSuperAgentDisabled) {
		t.Fatalf("expected ErrSuperAgentDisabled, got %v", err)
	}

	// Enable dynamically.
	cfg.SuperAgentEnabled = true
	mgr.UpdateConfig(cfg)
	if !mgr.SuperAgentAvailable() {
		t.Fatalf("expected SuperAgentAvailable=true after enable")
	}

	// Provision & boot: verify CPU/memory override and /s/<tenant>/ public URL.
	view, err := mgr.ProvisionTenantForAgent(ctx, "repo-bot", store.AgentSuperAgent, nil, nil, true)
	if err != nil {
		t.Fatalf("ProvisionTenantForAgent(superagent): %v", err)
	}
	if view.AgentType != store.AgentSuperAgent || view.State != store.StateRunning {
		t.Fatalf("unexpected view: %+v", view)
	}
	drv.mu.Lock()
	lastStart := drv.starts[len(drv.starts)-1]
	drv.mu.Unlock()
	if lastStart.CPUMilli != 4000 || lastStart.MemoryBytes != 4*1024*1024*1024 {
		t.Fatalf("expected superagent resource override, got cpu=%d mem=%d", lastStart.CPUMilli, lastStart.MemoryBytes)
	}
	if lastStart.PublicBaseURL != "https://cloud.example.com/s/repo-bot/" {
		t.Fatalf("PublicBaseURL = %q, want /s/repo-bot/", lastStart.PublicBaseURL)
	}

	// Enable keep_alive on repo-bot; verify max keep_alive cap blocks second tenant.
	if _, err := mgr.UpdateSuperAgentSettings(ctx, store.SuperAgentSettingsRecord{
		TenantID:       "repo-bot",
		KeepAlive:      true,
		WebhookEnabled: true,
	}, false); err != nil {
		t.Fatalf("UpdateSuperAgentSettings repo-bot: %v", err)
	}
	if _, err := mgr.ProvisionTenantForAgent(ctx, "other-bot", store.AgentSuperAgent, nil, nil, false); err != nil {
		t.Fatalf("ProvisionTenantForAgent other-bot: %v", err)
	}
	if _, err := mgr.UpdateSuperAgentSettings(ctx, store.SuperAgentSettingsRecord{
		TenantID:  "other-bot",
		KeepAlive: true,
	}, false); !errors.Is(err, ErrSuperAgentKeepAliveLimitReached) {
		t.Fatalf("expected ErrSuperAgentKeepAliveLimitReached, got %v", err)
	}

	// Idle reaper MUST skip keep-alive superagent even after IdleTimeout elapses.
	time.Sleep(40 * time.Millisecond)
	mgr.ReapIdleOnce(ctx)
	if _, running := mgr.GetRunningForAgent("repo-bot", store.AgentSuperAgent); !running {
		t.Fatalf("expected keep_alive super-agent to survive ReapIdleOnce")
	}

	// Collaborator add + remove triggers in-guest POST /_dsh_cloud/peers/revoke.
	if _, err := mgr.UpsertSuperAgentCollaborator(ctx, "repo-bot", "alice", store.SuperAgentRoleWrite, "repo-bot"); err != nil {
		t.Fatalf("UpsertSuperAgentCollaborator: %v", err)
	}
	if _, err := mgr.RemoveSuperAgentCollaborator(ctx, "repo-bot", "alice"); err != nil {
		t.Fatalf("RemoveSuperAgentCollaborator: %v", err)
	}
	drv.mu.Lock()
	revokedCount := len(drv.revoked)
	drv.mu.Unlock()
	if revokedCount < 2 {
		t.Fatalf("expected peer revoke calls on upsert and remove, got %d", revokedCount)
	}

	// Disable keep_alive -> ReapIdleOnce stops the instance cleanly.
	if _, err := mgr.UpdateSuperAgentSettings(ctx, store.SuperAgentSettingsRecord{
		TenantID:       "repo-bot",
		KeepAlive:      false,
		WebhookEnabled: true,
	}, false); err != nil {
		t.Fatalf("disable keep_alive: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	mgr.ReapIdleOnce(ctx)
	if _, running := mgr.GetRunningForAgent("repo-bot", store.AgentSuperAgent); running {
		t.Fatalf("expected non-keep_alive super-agent to be reaped when idle")
	}

	// Webhook wake restarts stopped instance asynchronously and sets MinAwakeUntil.
	state, err := mgr.WakeSuperAgentFromWebhook(ctx, "repo-bot", "github", "issues")
	if err != nil || state != "waking" {
		t.Fatalf("WakeSuperAgentFromWebhook = %q, %v; want waking", state, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if inst, running := mgr.GetRunningForAgent("repo-bot", store.AgentSuperAgent); running {
			if inst.MinAwakeUntil.Before(time.Now().UTC().Add(1 * time.Minute)) {
				t.Fatalf("expected MinAwakeUntil >= 1m in future, got %v", inst.MinAwakeUntil)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, running := mgr.GetRunningForAgent("repo-bot", store.AgentSuperAgent); !running {
		t.Fatalf("expected webhook wake to boot super-agent instance")
	}
}
