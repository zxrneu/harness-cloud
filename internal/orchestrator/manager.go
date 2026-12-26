package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

// GatewaySecretHeader carries the per-boot private secret to @deepseek-ai/dsh-cloud-guest.
const GatewaySecretHeader = "x-dsh-cloud-gateway-secret"

// GuestStatusPath is the exact status probe route served by @deepseek-ai/dsh-cloud-guest.
const GuestStatusPath = "/_dsh_cloud/status"

// GuestActivity reports granular live workload counts from @deepseek-ai/dsh-cloud-guest.
type GuestActivity struct {
	RunningAgents    int `json:"runningAgents"`
	QueuedAgents     int `json:"queuedAgents"`
	ActiveJobs       int `json:"activeJobs"`
	RunningTerminals int `json:"runningTerminals"`
}

// GuestStatus mirrors CloudGuestStatusSnapshot from @deepseek-ai/dsh-cloud-guest.
type GuestStatus struct {
	Ready           bool          `json:"ready"`
	ActiveTasks     bool          `json:"activeTasks"`
	NextScheduledAt *string       `json:"nextScheduledAt"`
	Activity        GuestActivity `json:"activity"`
}

// ActiveInstance holds the live handle and per-boot gateway secret for a running tenant.
type ActiveInstance struct {
	TenantID        string
	GatewaySecret   string
	Handle          *runtime.InstanceHandle
	StartedAt       time.Time
	LastTrafficAt   time.Time
	LastPersistedAt time.Time
	MinAwakeUntil   time.Time
}

// TenantStatus summarizes both durable store state and live runtime state for Portal APIs.
type TenantStatus struct {
	TenantID              string              `json:"tenantId"`
	State                 store.InstanceState `json:"state"`
	Driver                string              `json:"driver"`
	NodeID                string              `json:"nodeId"`
	StartedAt             *time.Time          `json:"startedAt,omitempty"`
	LastTrafficAt         time.Time           `json:"lastTrafficAt"`
	IdleTimeoutSeconds    int64               `json:"idleTimeoutSeconds"`
	MinAwakeUntil         *time.Time          `json:"minAwakeUntil,omitempty"`
	NextScheduledAt       *time.Time          `json:"nextScheduledAt,omitempty"`
	DiskQuotaBytes        int64               `json:"diskQuotaBytes"`
	LLMTokenQuota         int64               `json:"llmTokenQuota"`
	LLMTokensUsed         int64               `json:"llmTokensUsed"`
	ActiveTasks           bool                `json:"activeTasks"`
	Activity              *GuestActivity      `json:"activity,omitempty"`
	Quiesced              bool                `json:"quiesced,omitempty"`
	MaxImportArchiveBytes int64               `json:"maxImportArchiveBytes"`
	LastError             string              `json:"lastError,omitempty"`
}

// ErrActiveTasksBlockStop indicates a portal export/stop refused to interrupt active work without force.
var ErrActiveTasksBlockStop = errors.New("tenant instance has active tasks; pass force=1 to interrupt")

// ErrTenantDeleted indicates an in-flight wake was aborted because the tenant was deleted.
var ErrTenantDeleted = errors.New("tenant was deleted")

// ErrMaxRunningInstancesReached indicates the node's configured concurrency limit prevents another boot.
var ErrMaxRunningInstancesReached = errors.New("maximum running instances limit reached; retry later")

type bootFlight struct {
	done chan struct{}
	inst *ActiveInstance
	err  error
}

type quiesceEntry struct {
	done    chan struct{}
	deleted bool
}

// Manager owns per-tenant instance lifecycles, singleflight cold starts, idle reaping, and schedule wakeups.
type Manager struct {
	cfgMu    sync.RWMutex
	cfg      config.Config
	store    *store.Store
	driver   runtime.RuntimeDriver
	llmProxy *llmproxy.Proxy
	logger   *slog.Logger

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc

	reaperResetCh chan struct{}
	schedResetCh  chan struct{}

	mu           sync.Mutex
	active       map[string]*ActiveInstance
	booting      map[string]*bootFlight
	stopping     map[string]chan struct{}
	quiesced     map[string]*quiesceEntry
	lastError    map[string]string
	shuttingDown bool
}

// NewManager creates an orchestrator Manager over store, driver, and llmProxy.
func NewManager(cfg config.Config, st *store.Store, driver runtime.RuntimeDriver, proxy *llmproxy.Proxy, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	return &Manager{
		cfg:            cfg,
		store:          st,
		driver:         driver,
		llmProxy:       proxy,
		logger:         logger,
		shutdownCtx:    shutdownCtx,
		shutdownCancel: shutdownCancel,
		reaperResetCh:  make(chan struct{}, 1),
		schedResetCh:   make(chan struct{}, 1),
		active:         make(map[string]*ActiveInstance),
		booting:        make(map[string]*bootFlight),
		stopping:       make(map[string]chan struct{}),
		quiesced:       make(map[string]*quiesceEntry),
		lastError:      make(map[string]string),
	}
}

func (m *Manager) config() config.Config {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	return m.cfg
}

// UpdateConfig hot-reloads the orchestrator's runtime configuration and resets background tickers when intervals change.
func (m *Manager) UpdateConfig(next config.Config) {
	m.cfgMu.Lock()
	prev := m.cfg
	m.cfg = next
	m.cfgMu.Unlock()

	if prev.IdleCheckInterval != next.IdleCheckInterval {
		select {
		case m.reaperResetCh <- struct{}{}:
		default:
		}
	}
	if prev.ScheduleWakeLead != next.ScheduleWakeLead {
		select {
		case m.schedResetCh <- struct{}{}:
		default:
		}
	}
}

// Driver returns the active runtime driver (may be nil in unit tests).
func (m *Manager) Driver() runtime.RuntimeDriver {
	return m.driver
}

// RunningCount returns the number of currently running tenant instances.
func (m *Manager) RunningCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

// ReconcileOnStartup stops orphaned containers from a previous dsh-cloud run and resets transient DB states.
func (m *Manager) ReconcileOnStartup(ctx context.Context) error {
	managed, err := m.driver.ListManaged(ctx)
	if err != nil {
		m.logger.Warn("reconcile: list managed instances failed; continuing with DB reset", "error", err)
	} else {
		for _, item := range managed {
			m.logger.Info("reconcile: stopping orphaned managed instance", "tenant", item.TenantID, "runtimeId", item.RuntimeID)
			if stopErr := m.driver.Stop(ctx, item.TenantID, item.RuntimeID, m.config().StopGracePeriod); stopErr != nil {
				m.logger.Warn("reconcile: stop orphaned instance failed", "tenant", item.TenantID, "error", stopErr)
			}
		}
	}
	return m.store.ResetTransientStates(ctx)
}

// StartBackgroundLoops launches the idle reaper and schedule wakeup tickers until ctx is cancelled.
func (m *Manager) StartBackgroundLoops(ctx context.Context) {
	go m.reaperLoop(ctx)
	go m.scheduleWakeLoop(ctx)
}

// GetRunning returns the live ActiveInstance without triggering a cold start.
func (m *Manager) GetRunning(tenantID string) (*ActiveInstance, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.active[tenantID]
	return inst, ok
}

// TouchTraffic updates the tenant's in-memory timestamp immediately and debounces SQLite writes.
func (m *Manager) TouchTraffic(tenantID string) {
	now := time.Now().UTC()
	shouldPersist := false
	m.mu.Lock()
	if inst, ok := m.active[tenantID]; ok {
		inst.LastTrafficAt = now
		if now.Sub(inst.LastPersistedAt) >= 10*time.Second {
			inst.LastPersistedAt = now
			shouldPersist = true
		}
	}
	m.mu.Unlock()
	if shouldPersist {
		_ = m.store.TouchTraffic(context.Background(), tenantID, now)
	}
}

// EnsureTenantRecord guarantees the tenant's volume and SQLite control-plane row exist without
// waking the instance or probing the live guest over HTTP.
func (m *Manager) EnsureTenantRecord(ctx context.Context, tenantID string) (store.TenantRecord, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return store.TenantRecord{}, err
	}
	m.mu.Lock()
	_, isQuiesced := m.quiesced[tenantID]
	m.mu.Unlock()
	if isQuiesced {
		return m.store.GetTenant(ctx, tenantID)
	}
	cfg := m.config()
	vol, volErr := m.driver.EnsureVolume(ctx, tenantID, cfg.DefaultDiskQuotaBytes)
	if volErr != nil {
		return store.TenantRecord{}, volErr
	}
	return m.store.EnsureTenant(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     vol,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  cfg.DefaultLLMTokenQuota,
	})
}

// Status returns the current TenantStatus for Portal endpoints.
func (m *Manager) Status(ctx context.Context, tenantID string) (TenantStatus, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return TenantStatus{}, err
	}

	m.mu.Lock()
	_, isQuiesced := m.quiesced[tenantID]
	m.mu.Unlock()

	tenant, err := m.EnsureTenantRecord(ctx, tenantID)
	if err != nil {
		return TenantStatus{}, err
	}
	instRec, err := m.store.GetInstance(ctx, tenantID)
	if err != nil {
		return TenantStatus{}, err
	}

	cfg := m.config()
	out := TenantStatus{
		TenantID:              tenant.TenantID,
		State:                 instRec.State,
		Driver:                tenant.Driver,
		NodeID:                tenant.NodeID,
		LastTrafficAt:         instRec.LastTrafficAt,
		IdleTimeoutSeconds:    int64(cfg.IdleTimeout / time.Second),
		NextScheduledAt:       instRec.NextScheduledAt,
		DiskQuotaBytes:        tenant.DiskQuotaBytes,
		LLMTokenQuota:         tenant.LLMTokenQuota,
		LLMTokensUsed:         tenant.LLMTokensUsed,
		Quiesced:              isQuiesced,
		MaxImportArchiveBytes: cfg.MaxImportArchiveBytes,
	}

	m.mu.Lock()
	live, isRunning := m.active[tenantID]
	var liveTrafficAt time.Time
	var liveStartedAt time.Time
	var liveMinAwake time.Time
	var liveHandle *runtime.InstanceHandle
	var liveSecret string
	if isRunning {
		liveTrafficAt = live.LastTrafficAt
		liveStartedAt = live.StartedAt
		liveMinAwake = live.MinAwakeUntil
		liveHandle = live.Handle
		liveSecret = live.GatewaySecret
	}
	_, isBooting := m.booting[tenantID]
	_, isStopping := m.stopping[tenantID]
	lastErr := m.lastError[tenantID]
	m.mu.Unlock()

	out.LastError = lastErr
	if isStopping {
		out.State = store.StateStopping
	} else if isBooting {
		out.State = store.StateStarting
	} else if isRunning {
		out.State = store.StateRunning
		out.LastTrafficAt = liveTrafficAt
		if !liveStartedAt.IsZero() {
			s := liveStartedAt
			out.StartedAt = &s
		}
		if !liveMinAwake.IsZero() && liveMinAwake.After(time.Now().UTC()) {
			until := liveMinAwake
			out.MinAwakeUntil = &until
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if gs, pErr := probeGuest(probeCtx, liveHandle, liveSecret); pErr == nil {
			out.ActiveTasks = gs.ActiveTasks
			act := gs.Activity
			out.Activity = &act
			if parsed := parseGuestScheduledAt(gs.NextScheduledAt); parsed != nil {
				out.NextScheduledAt = parsed
			}
		}
		cancel()
	}
	return out, nil
}

// RefreshSummary reports the outcome of rolling-restarting active tenant instances after LLM catalog changes.
type RefreshSummary struct {
	TotalRunning  int      `json:"totalRunning"`
	Restarted     []string `json:"restarted"`
	SkippedActive []string `json:"skippedActive"`
	Failed        []string `json:"failed"`
}

// RefreshRunningInstances gracefully restarts all currently running tenant instances so they pick up
// newly generated cloud-llm.patch.yml overlays. Instances with active tasks are skipped unless force is true.
func (m *Manager) RefreshRunningInstances(ctx context.Context, force bool) RefreshSummary {
	m.mu.Lock()
	ids := make([]string, 0, len(m.active))
	for id := range m.active {
		ids = append(ids, id)
	}
	m.mu.Unlock()

	summary := RefreshSummary{
		TotalRunning:  len(ids),
		Restarted:     []string{},
		SkippedActive: []string{},
		Failed:        []string{},
	}
	for _, id := range ids {
		if err := m.StopInstance(ctx, id, force); err != nil {
			if errors.Is(err, ErrActiveTasksBlockStop) {
				summary.SkippedActive = append(summary.SkippedActive, id)
				continue
			}
			summary.Failed = append(summary.Failed, id+": "+err.Error())
			continue
		}
		if _, err := m.EnsureRunning(ctx, id); err != nil {
			summary.Failed = append(summary.Failed, id+": "+err.Error())
			continue
		}
		summary.Restarted = append(summary.Restarted, id)
	}
	return summary
}

// Shutdown gracefully stops all active and in-flight booting tenant instances.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	m.shuttingDown = true
	seen := make(map[string]struct{}, len(m.active)+len(m.booting))
	for id := range m.active {
		seen[id] = struct{}{}
	}
	for id := range m.booting {
		seen[id] = struct{}{}
	}
	m.mu.Unlock()
	m.shutdownCancel()

	var wg sync.WaitGroup
	for id := range seen {
		wg.Add(1)
		go func(tid string) {
			defer wg.Done()
			_ = m.StopInstance(ctx, tid, true)
		}(id)
	}
	wg.Wait()
}
