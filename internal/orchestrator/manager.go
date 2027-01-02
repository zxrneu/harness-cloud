package orchestrator

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// GatewaySecretHeader carries the per-boot private secret to @deepseek-ai/dsh-cloud-guest and pi-cloud-shim.
const GatewaySecretHeader = "x-dsh-cloud-gateway-secret"

// GuestStatusPath is the exact status probe route served by @deepseek-ai/dsh-cloud-guest and pi-cloud-shim.
const GuestStatusPath = "/_dsh_cloud/status"

// PiRoamSSOPath is the internal shim endpoint that mints a one-time Pi Roam owner link redirect.
const PiRoamSSOPath = "/_dsh_cloud/pi-roam-sso"

// GuestPeerRevokePath is the secret-authenticated guest endpoint that immediately disposes a collaborator Peer.
const GuestPeerRevokePath = "/_dsh_cloud/peers/revoke"

// GuestActivity reports granular live workload counts from guest status probes.
type GuestActivity struct {
	RunningAgents    int `json:"runningAgents"`
	QueuedAgents     int `json:"queuedAgents"`
	ActiveJobs       int `json:"activeJobs"`
	RunningTerminals int `json:"runningTerminals"`
}

// GuestStatus mirrors CloudGuestStatusSnapshot from @deepseek-ai/dsh-cloud-guest and pi-cloud-shim.
type GuestStatus struct {
	Ready           bool          `json:"ready"`
	ActiveTasks     bool          `json:"activeTasks"`
	NextScheduledAt *string       `json:"nextScheduledAt"`
	Activity        GuestActivity `json:"activity"`
}

// ActiveInstance holds the live handle and per-boot gateway secret for one running (tenant, agent) instance.
type ActiveInstance struct {
	TenantID          string
	AgentType         store.AgentType
	GatewaySecret     string
	Handle            *runtime.InstanceHandle
	StartedAt         time.Time
	LastTrafficAt     time.Time
	LastPersistedAt   time.Time
	MinAwakeUntil     time.Time
	idleProbeFailures int
}

// TenantStatus summarizes both durable store state and live runtime state for Portal APIs.
type TenantStatus struct {
	TenantID              string              `json:"tenantId"`
	AgentType             store.AgentType     `json:"agentType"`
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
	KeepAlive             bool                `json:"keepAlive,omitempty"`
	WebhookEnabled        bool                `json:"webhookEnabled,omitempty"`
	MaxImportArchiveBytes int64               `json:"maxImportArchiveBytes"`
	LastError             string              `json:"lastError,omitempty"`
}

// ErrActiveTasksBlockStop indicates a portal export/stop refused to interrupt active work without force.
var ErrActiveTasksBlockStop = errors.New("tenant instance has active tasks; pass force=1 to interrupt")

// ErrIdleProbeFailed indicates an idle reaper status probe failed transiently and reaping was deferred.
var ErrIdleProbeFailed = errors.New("guest status probe failed during idle check; deferring stop")

// ErrTenantDeleted indicates an in-flight wake was aborted because the tenant was deleted.
var ErrTenantDeleted = errors.New("tenant was deleted")

// ErrMaxRunningInstancesReached indicates the node's configured concurrency limit prevents another boot.
var ErrMaxRunningInstancesReached = errors.New("maximum running instances limit reached; retry later")

// ErrPiDisabled indicates Pi Agent workspaces are disabled in node configuration.
var ErrPiDisabled = errors.New("pi agent is disabled by administrator configuration")

// ErrPiUnsupportedByDriver indicates the active runtime driver does not support Pi Agent containers.
var ErrPiUnsupportedByDriver = errors.New("pi agent is currently supported only by the podman/docker runtime driver")

// ErrSuperAgentDisabled indicates Super-agent workspaces are disabled in node configuration.
var ErrSuperAgentDisabled = errors.New("super-agent is disabled by administrator configuration")

// ErrSuperAgentUnsupportedByDriver indicates the active runtime driver does not support Super-agent instances.
var ErrSuperAgentUnsupportedByDriver = errors.New("super-agent is supported only by the podman/docker and local runtime drivers")

// ErrSuperAgentKeepAliveLimitReached indicates the configured global cap on keep-alive Super-agent instances has been reached.
var ErrSuperAgentKeepAliveLimitReached = errors.New("maximum keep-alive super-agent instances limit reached")

type bootFlight struct {
	done     chan struct{}
	inst     *ActiveInstance
	err      error
	minAwake time.Duration
}

type quiesceEntry struct {
	done    chan struct{}
	deleted bool
}

type schedBackoffState struct {
	failures    int
	nextRetryAt time.Time
}

// Manager owns per-tenant multi-agent instance lifecycles, singleflight cold starts, idle reaping, and schedule wakeups.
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
	schedSem      chan struct{}

	mu           sync.Mutex
	active       map[store.InstanceKey]*ActiveInstance
	booting      map[store.InstanceKey]*bootFlight
	stopping     map[store.InstanceKey]chan struct{}
	quiesced     map[store.InstanceKey]*quiesceEntry
	evicting     map[store.InstanceKey]struct{}
	wakePending  map[store.InstanceKey]struct{}
	schedBackoff map[store.InstanceKey]schedBackoffState
	lastError    map[store.InstanceKey]string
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
		schedSem:       make(chan struct{}, 4),
		active:         make(map[store.InstanceKey]*ActiveInstance),
		booting:        make(map[store.InstanceKey]*bootFlight),
		stopping:       make(map[store.InstanceKey]chan struct{}),
		quiesced:       make(map[store.InstanceKey]*quiesceEntry),
		evicting:       make(map[store.InstanceKey]struct{}),
		wakePending:    make(map[store.InstanceKey]struct{}),
		schedBackoff:   make(map[store.InstanceKey]schedBackoffState),
		lastError:      make(map[store.InstanceKey]string),
	}
}

func instanceKey(tenantID string, agentType store.AgentType) store.InstanceKey {
	return store.InstanceKey{
		TenantID:  tenantID,
		AgentType: store.NormalizeAgentTypeOrDefault(string(agentType)),
	}
}

func (m *Manager) config() config.Config {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	return m.cfg
}

// PiAvailable reports whether Pi Agent is both enabled in config and supported by the active runtime driver.
func (m *Manager) PiAvailable() bool {
	cfg := m.config()
	if !cfg.PiEnabled {
		return false
	}
	return m.driverSupportsAgent(store.AgentPi)
}

// SuperAgentAvailable reports whether Super-agent is both enabled in config and supported by the active runtime driver.
func (m *Manager) SuperAgentAvailable() bool {
	cfg := m.config()
	if !cfg.SuperAgentEnabled {
		return false
	}
	return m.driverSupportsAgent(store.AgentSuperAgent)
}

// Store returns the underlying SQLite control-plane store.
func (m *Manager) Store() *store.Store {
	return m.store
}

// PiRoamSharingAllowed reports whether tenantID currently permits external/cross-tenant Pi Roam collaboration.
func (m *Manager) PiRoamSharingAllowed(ctx context.Context, tenantID string) (bool, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return false, nil
	}
	if !m.PiAvailable() {
		return false, nil
	}
	cfg := m.config()
	if !cfg.PiRoamSharingEnabled {
		return false, nil
	}
	userRec, err := m.store.GetUser(ctx, tenantID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if userRec.Status != store.UserActive || !userRec.PiRoamSharingEnabled {
		return false, nil
	}
	return true, nil
}

// HasInitializedPiRoam reports whether tenantID already has an initialized Pi Roam store on disk
// (or a live Pi container), preventing unauthenticated scanners from cold-starting unused accounts.
func (m *Manager) HasInitializedPiRoam(_ context.Context, tenantID string) bool {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return false
	}
	key := instanceKey(tenantID, store.AgentPi)
	m.mu.Lock()
	_, isRunning := m.active[key]
	_, isBooting := m.booting[key]
	m.mu.Unlock()
	if isRunning || isBooting {
		return true
	}
	cfg := m.config()
	if cfg.DataDir == "" {
		return false
	}
	storePath := filepath.Join(cfg.DataDir, "tenants", tenantID, "pi-home", ".local", "share", "pi", "pis", "default", "server", "store.sqlite")
	fi, err := os.Stat(storePath)
	return err == nil && !fi.IsDir()
}

// GuestInstanceState returns the sanitized lifecycle state of tenantID's Pi container without
// exposing driver, node, error, or quota internals to unauthenticated guest callers.
func (m *Manager) GuestInstanceState(tenantID string) store.InstanceState {
	key := instanceKey(tenantID, store.AgentPi)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, stopping := m.stopping[key]; stopping {
		return store.StateStopping
	}
	if _, booting := m.booting[key]; booting {
		return store.StateStarting
	}
	if _, running := m.active[key]; running {
		return store.StateRunning
	}
	return store.StateStopped
}

func (m *Manager) driverSupportsAgent(agentType store.AgentType) bool {
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if agent == store.AgentDSH {
		return true
	}
	if m.driver == nil {
		return false
	}
	if ensurer, ok := m.driver.(runtime.AgentVolumeEnsurer); ok {
		return ensurer.SupportsAgent(string(agent))
	}
	// Built-in non-podman drivers only support DSH in this iteration; allow custom/mock drivers in tests
	// only if they explicitly implement AgentVolumeEnsurer.
	return false
}

// UpdateConfig hot-reloads the orchestrator's runtime configuration and resets background tickers when intervals change.
func (m *Manager) UpdateConfig(next config.Config) {
	m.cfgMu.Lock()
	prev := m.cfg
	m.cfg = next
	m.cfgMu.Unlock()

	// Clear any schedule-wake backoff so config fixes (e.g. image, quota, LLM settings) take effect promptly.
	m.mu.Lock()
	clear(m.schedBackoff)
	m.mu.Unlock()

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

// RunningCount returns the number of currently running tenant instances across all agent types.
func (m *Manager) RunningCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

func (m *Manager) stopDriverInstance(ctx context.Context, tenantID string, agentType store.AgentType, runtimeID string, grace time.Duration) error {
	if m.driver == nil {
		return nil
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if multi, ok := m.driver.(runtime.MultiAgentDriver); ok {
		return multi.StopForAgent(ctx, tenantID, string(agent), runtimeID, grace)
	}
	return m.driver.Stop(ctx, tenantID, runtimeID, grace)
}

// ReconcileOnStartup stops orphaned containers from a previous dsh-cloud run, sweeps stale
// per-boot runtime-secrets directories, and resets transient DB states.
func (m *Manager) ReconcileOnStartup(ctx context.Context) error {
	managed, err := m.driver.ListManaged(ctx)
	if err != nil {
		m.logger.Warn("reconcile: list managed instances failed; continuing with DB reset", "error", err)
	} else {
		for _, item := range managed {
			agent := store.NormalizeAgentTypeOrDefault(item.AgentType)
			m.logger.Info("reconcile: stopping orphaned managed instance", "tenant", item.TenantID, "agent", agent, "runtimeId", item.RuntimeID)
			if stopErr := m.stopDriverInstance(ctx, item.TenantID, agent, item.RuntimeID, m.config().StopGracePeriod); stopErr != nil {
				m.logger.Warn("reconcile: stop orphaned instance failed", "tenant", item.TenantID, "agent", agent, "error", stopErr)
			}
		}
	}
	if dataDir := m.config().DataDir; dataDir != "" {
		secretsDir := filepath.Join(dataDir, "runtime-secrets")
		if entries, readErr := os.ReadDir(secretsDir); readErr == nil {
			for _, ent := range entries {
				if rmErr := removeContainedSubdir(secretsDir, ent.Name()); rmErr != nil {
					m.logger.Warn("reconcile: cleanup stale runtime-secrets failed", "entry", ent.Name(), "error", rmErr)
				}
			}
		}
	}
	return m.store.ResetTransientStates(ctx)
}

// StartBackgroundLoops launches the idle reaper, schedule wakeup tickers, and keep-alive recovery until ctx is cancelled.
func (m *Manager) StartBackgroundLoops(ctx context.Context) {
	go m.reaperLoop(ctx)
	go m.scheduleWakeLoop(ctx)
	go m.RestoreKeepAliveSuperAgents(ctx)
}

// GetRunning returns the live DSH ActiveInstance without triggering a cold start.
func (m *Manager) GetRunning(tenantID string) (*ActiveInstance, bool) {
	return m.GetRunningForAgent(tenantID, store.AgentDSH)
}

// GetRunningForAgent returns the live ActiveInstance for (tenantID, agentType) without triggering a cold start.
func (m *Manager) GetRunningForAgent(tenantID string, agentType store.AgentType) (*ActiveInstance, bool) {
	key := instanceKey(tenantID, agentType)
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.active[key]
	return inst, ok
}

// TouchTraffic updates the tenant's DSH in-memory timestamp immediately and debounces SQLite writes.
func (m *Manager) TouchTraffic(tenantID string) {
	m.TouchTrafficForAgent(tenantID, store.AgentDSH)
}

// TouchTrafficForAgent updates (tenantID, agentType)'s in-memory timestamp and debounces SQLite writes.
func (m *Manager) TouchTrafficForAgent(tenantID string, agentType store.AgentType) {
	key := instanceKey(tenantID, agentType)
	now := time.Now().UTC()
	shouldPersist := false
	m.mu.Lock()
	if inst, ok := m.active[key]; ok {
		inst.LastTrafficAt = now
		inst.idleProbeFailures = 0
		if now.Sub(inst.LastPersistedAt) >= 10*time.Second {
			inst.LastPersistedAt = now
			shouldPersist = true
		}
	}
	m.mu.Unlock()
	if shouldPersist {
		_ = m.store.TouchTrafficForAgent(context.Background(), key.TenantID, key.AgentType, now)
	}
}

// EnsureTenantRecord guarantees the tenant's volume and SQLite control-plane row exist without
// waking the instance or probing the live guest over HTTP.
func (m *Manager) EnsureTenantRecord(ctx context.Context, tenantID string) (store.TenantRecord, error) {
	return m.EnsureTenantRecordForAgent(ctx, tenantID, store.AgentDSH)
}

// EnsureTenantRecordForAgent guarantees the tenant's control-plane row and agent instance row exist.
func (m *Manager) EnsureTenantRecordForAgent(ctx context.Context, tenantID string, agentType store.AgentType) (store.TenantRecord, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return store.TenantRecord{}, err
	}
	key := instanceKey(tenantID, agentType)
	m.mu.Lock()
	if qEntry, isQuiesced := m.quiesced[key]; isQuiesced {
		deleted := qEntry.deleted
		m.mu.Unlock()
		if deleted {
			return store.TenantRecord{}, ErrTenantDeleted
		}
		return m.store.GetTenant(ctx, tenantID)
	}
	m.mu.Unlock()

	cfg := m.config()
	vol, volErr := m.driver.EnsureVolume(ctx, tenantID, cfg.DefaultDiskQuotaBytes)
	if volErr != nil {
		return store.TenantRecord{}, volErr
	}
	if key.AgentType == store.AgentPi || key.AgentType == store.AgentSuperAgent {
		if _, agentVolErr := m.ensureAgentVolume(ctx, tenantID, key.AgentType, cfg.DefaultDiskQuotaBytes); agentVolErr != nil {
			return store.TenantRecord{}, agentVolErr
		}
	}

	// Re-check quiesce before touching SQLite so a concurrent DeleteTenant cannot be resurrected.
	m.mu.Lock()
	if qEntry, isQuiesced := m.quiesced[key]; isQuiesced {
		deleted := qEntry.deleted
		m.mu.Unlock()
		if deleted {
			return store.TenantRecord{}, ErrTenantDeleted
		}
		return m.store.GetTenant(ctx, tenantID)
	}
	m.mu.Unlock()

	return m.store.EnsureTenantForAgent(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     vol,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  cfg.DefaultLLMTokenQuota,
	}, key.AgentType)
}

// Status returns the current DSH TenantStatus for Portal endpoints.
func (m *Manager) Status(ctx context.Context, tenantID string) (TenantStatus, error) {
	return m.StatusForAgent(ctx, tenantID, store.AgentDSH)
}

// StatusForAgent returns the current TenantStatus for (tenantID, agentType).
func (m *Manager) StatusForAgent(ctx context.Context, tenantID string, agentType store.AgentType) (TenantStatus, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return TenantStatus{}, err
	}
	key := instanceKey(tenantID, agentType)

	m.mu.Lock()
	_, isQuiesced := m.quiesced[key]
	m.mu.Unlock()

	tenant, err := m.EnsureTenantRecordForAgent(ctx, tenantID, key.AgentType)
	if err != nil {
		return TenantStatus{}, err
	}
	instRec, err := m.store.GetInstanceForAgent(ctx, tenantID, key.AgentType)
	if err != nil {
		return TenantStatus{}, err
	}

	cfg := m.config()
	out := TenantStatus{
		TenantID:              tenant.TenantID,
		AgentType:             key.AgentType,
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
	if key.AgentType == store.AgentSuperAgent {
		if saCfg, sErr := m.store.GetSuperAgentSettings(ctx, tenantID); sErr == nil {
			out.KeepAlive = saCfg.KeepAlive
			out.WebhookEnabled = saCfg.WebhookEnabled
		}
	}

	m.mu.Lock()
	live, isRunning := m.active[key]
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
	_, isBooting := m.booting[key]
	_, isStopping := m.stopping[key]
	lastErr := m.lastError[key]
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

// RefreshRunningInstances gracefully restarts all currently running tenant instances across all agent types
// so they pick up newly generated LLM overlays (cloud-llm.patch.yml / models.json).
func (m *Manager) RefreshRunningInstances(ctx context.Context, force bool) RefreshSummary {
	m.mu.Lock()
	keys := make([]store.InstanceKey, 0, len(m.active))
	for k := range m.active {
		keys = append(keys, k)
	}
	m.mu.Unlock()

	summary := RefreshSummary{
		TotalRunning:  len(keys),
		Restarted:     []string{},
		SkippedActive: []string{},
		Failed:        []string{},
	}
	if len(keys) == 0 {
		return summary
	}

	const maxRefreshConcurrency = 4
	sem := make(chan struct{}, maxRefreshConcurrency)
	var sumMu sync.Mutex
	var wg sync.WaitGroup
	for _, k := range keys {
		label := k.TenantID
		if k.AgentType != store.AgentDSH {
			label = k.TenantID + ":" + string(k.AgentType)
		}
		select {
		case <-ctx.Done():
			sumMu.Lock()
			summary.Failed = append(summary.Failed, label+": "+ctx.Err().Error())
			sumMu.Unlock()
			continue
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(target store.InstanceKey, lbl string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := m.StopInstanceForAgent(ctx, target.TenantID, target.AgentType, force); err != nil {
				sumMu.Lock()
				if errors.Is(err, ErrActiveTasksBlockStop) {
					summary.SkippedActive = append(summary.SkippedActive, lbl)
				} else {
					summary.Failed = append(summary.Failed, lbl+": "+err.Error())
				}
				sumMu.Unlock()
				return
			}
			if _, err := m.EnsureRunningForAgent(ctx, target.TenantID, target.AgentType); err != nil {
				sumMu.Lock()
				summary.Failed = append(summary.Failed, lbl+": "+err.Error())
				sumMu.Unlock()
				return
			}
			sumMu.Lock()
			summary.Restarted = append(summary.Restarted, lbl)
			sumMu.Unlock()
		}(k, label)
	}
	wg.Wait()
	return summary
}

// Shutdown gracefully stops all active and in-flight booting tenant instances across all agent types.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	m.shuttingDown = true
	seen := make(map[store.InstanceKey]struct{}, len(m.active)+len(m.booting))
	for k := range m.active {
		seen[k] = struct{}{}
	}
	for k := range m.booting {
		seen[k] = struct{}{}
	}
	m.mu.Unlock()
	m.shutdownCancel()

	var wg sync.WaitGroup
	for k := range seen {
		wg.Add(1)
		go func(key store.InstanceKey) {
			defer wg.Done()
			_ = m.stopInstance(ctx, key.TenantID, key.AgentType, true, 0, true)
		}(k)
	}
	wg.Wait()
}
