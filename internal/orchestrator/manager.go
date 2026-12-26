package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// EnsureRunning guarantees tenantID has a ready, healthy instance, deduplicating concurrent boots.
func (m *Manager) EnsureRunning(ctx context.Context, tenantID string) (*ActiveInstance, error) {
	return m.ensureRunningWithAwakeWindow(ctx, tenantID, 0)
}

func (m *Manager) ensureRunningWithAwakeWindow(ctx context.Context, tenantID string, minAwake time.Duration) (*ActiveInstance, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return nil, err
	}

	maxRunning := m.config().MaxRunningInstances

	m.mu.Lock()
	for {
		if m.shuttingDown {
			m.mu.Unlock()
			return nil, errors.New("orchestrator is shutting down")
		}
		if qEntry, isQuiesced := m.quiesced[tenantID]; isQuiesced {
			m.mu.Unlock()
			select {
			case <-qEntry.done:
				if qEntry.deleted {
					return nil, ErrTenantDeleted
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			m.mu.Lock()
			continue
		}
		// Wait for any in-flight graceful stop to finish before booting a replacement container.
		if stopCh, isStopping := m.stopping[tenantID]; isStopping {
			m.mu.Unlock()
			select {
			case <-stopCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			m.mu.Lock()
			continue
		}
		break
	}

	if inst, ok := m.active[tenantID]; ok {
		inst.LastTrafficAt = time.Now().UTC()
		if minAwake > 0 {
			until := time.Now().UTC().Add(minAwake)
			if until.After(inst.MinAwakeUntil) {
				inst.MinAwakeUntil = until
			}
		}
		m.mu.Unlock()
		return inst, nil
	}

	if flight, ok := m.booting[tenantID]; ok {
		m.mu.Unlock()
		select {
		case <-flight.done:
			return flight.inst, flight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if maxRunning > 0 && len(m.active)+len(m.booting) >= maxRunning {
		current := len(m.active) + len(m.booting)
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (%d/%d)", ErrMaxRunningInstancesReached, current, maxRunning)
	}

	delete(m.lastError, tenantID)
	flight := &bootFlight{done: make(chan struct{})}
	m.booting[tenantID] = flight
	m.mu.Unlock()

	bootCtx, cancel := context.WithTimeout(m.shutdownCtx, m.config().BootTimeout)
	defer cancel()

	inst, err := m.bootInstance(bootCtx, tenantID, minAwake)

	m.mu.Lock()
	delete(m.booting, tenantID)
	if err == nil {
		m.active[tenantID] = inst
		delete(m.lastError, tenantID)
	} else {
		m.lastError[tenantID] = err.Error()
	}
	flight.inst = inst
	flight.err = err
	close(flight.done)
	m.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return inst, nil
}

func (m *Manager) bootInstance(ctx context.Context, tenantID string, minAwake time.Duration) (*ActiveInstance, error) {
	cfg := m.config()
	volumePath, err := m.driver.EnsureVolume(ctx, tenantID, cfg.DefaultDiskQuotaBytes)
	if err != nil {
		return nil, err
	}
	if _, err := m.store.EnsureTenant(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     volumePath,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  cfg.DefaultLLMTokenQuota,
	}); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	_ = m.store.UpdateInstanceState(ctx, tenantID, store.StateStarting, "", "", now)

	bootSucceeded := false
	issuedToken := false
	defer func() {
		if bootSucceeded {
			return
		}
		if issuedToken {
			m.llmProxy.RevokeTenant(tenantID)
		}
		_ = m.store.UpdateInstanceState(context.Background(), tenantID, store.StateStopped, "", "", now)
	}()

	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, fmt.Errorf("orchestrator: generate gateway secret: %w", err)
	}
	gatewaySecret := base64.RawURLEncoding.EncodeToString(secretBytes)

	// Virtual tokens stay valid for the full lifetime of the instance and are revoked immediately on stop.
	virtualToken, err := m.llmProxy.IssueVirtualToken(tenantID, 0)
	if err != nil {
		return nil, err
	}
	issuedToken = true

	llmPort := extractPort(cfg.LLMProxyListenAddr)
	llmProxyHost := m.resolveLLMProxyHostWith(cfg)
	llmProxyURL := fmt.Sprintf("http://%s:%d/internal/llm", llmProxyHost, llmPort)

	// Wipe per-tenant runtime-secrets directory before writing fresh boot artifacts so
	// no symlink planted by a prior container run can ever be followed on the host.
	if err := removeContainedSubdir(filepath.Join(cfg.DataDir, "runtime-secrets"), tenantID); err != nil {
		return nil, fmt.Errorf("orchestrator: clean runtime-secrets dir: %w", err)
	}
	patchDir := filepath.Join(cfg.DataDir, "runtime-secrets", tenantID)
	patchPath := filepath.Join(patchDir, "cloud-llm.patch.yml")
	var llmPatchFile string
	providers, pErr := m.store.ListLLMProviders(ctx)
	if pErr != nil {
		m.logger.Warn("orchestrator: list managed LLM providers failed", "tenant", tenantID, "error", pErr)
	} else if rendered := RenderManagedLLMPatch(providers, llmProxyURL); rendered != "" {
		if mkErr := os.MkdirAll(patchDir, 0o700); mkErr != nil {
			return nil, fmt.Errorf("orchestrator: create runtime-secrets dir: %w", mkErr)
		}
		if wErr := writeFileNoFollow(patchPath, []byte(rendered), 0o600); wErr != nil {
			return nil, fmt.Errorf("orchestrator: write managed LLM patch: %w", wErr)
		}
		llmPatchFile = patchPath
	}

	handle, err := m.driver.Start(ctx, runtime.StartSpec{
		TenantID:         tenantID,
		VolumePath:       volumePath,
		PublicBaseURL:    cfg.PublicBaseURL + "/u/" + tenantID + "/",
		TrustedAuthority: cfg.PublicAuthority(),
		GatewaySecret:    gatewaySecret,
		LLMVirtualToken:  virtualToken,
		LLMProxyBaseURL:  llmProxyURL,
		LLMPatchFile:     llmPatchFile,
		Network:           runtime.DefaultNetworkPolicy(llmPort, cfg.OutboundHTTPProxy),
		ContainerImage:    cfg.ContainerImage,
		CubeTemplateID:    cfg.CubeSandboxTemplateID,
		CPUMilli:          cfg.DefaultCPUMilli,
		MemoryBytes:       cfg.DefaultMemoryBytes,
		NodeMaxOldSpaceMB: runtime.ComputeNodeMaxOldSpaceMB(cfg.DefaultMemoryBytes, cfg.NodeMaxOldSpacePercent),
		DiskQuotaBytes:    cfg.DefaultDiskQuotaBytes,
	})
	if err != nil {
		return nil, err
	}

	if err := m.waitForGuestReady(ctx, handle, gatewaySecret); err != nil {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = m.driver.Stop(stopCtx, tenantID, handle.RuntimeID, 2*time.Second)
		stopCancel()
		closeHandleTransport(handle)
		return nil, fmt.Errorf("orchestrator: tenant %s failed readiness probe: %w", tenantID, err)
	}

	bootSucceeded = true

	readyAt := time.Now().UTC()
	inst := &ActiveInstance{
		TenantID:        tenantID,
		GatewaySecret:   gatewaySecret,
		Handle:          handle,
		StartedAt:       readyAt,
		LastTrafficAt:   readyAt,
		LastPersistedAt: readyAt,
	}
	if minAwake > 0 {
		inst.MinAwakeUntil = readyAt.Add(minAwake)
	}
	_ = m.store.UpdateInstanceState(context.Background(), tenantID, store.StateRunning, handle.RuntimeID, handle.Endpoint, readyAt)
	m.logger.Info("tenant instance ready", "tenant", tenantID, "driver", m.driver.Name(), "endpoint", handle.Endpoint)
	return inst, nil
}

func (m *Manager) waitForGuestReady(ctx context.Context, handle *runtime.InstanceHandle, secret string) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		status, err := probeGuest(probeCtx, handle, secret)
		cancel()
		if err == nil && status.Ready {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("%w (last probe error: %v)", ctx.Err(), lastErr)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func probeGuest(ctx context.Context, handle *runtime.InstanceHandle, secret string) (GuestStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(handle.Endpoint, "/")+GuestStatusPath, nil)
	if err != nil {
		return GuestStatus{}, err
	}
	// When the driver specifies an explicit UpstreamHost (e.g. CubeProxy's 3080-<id>.cube.app),
	// present that Host so the proxy routes to the right sandbox and port; otherwise present a
	// loopback Host header so DSH web's Host/Origin guard accepts internal status probes.
	if handle.UpstreamHost != "" {
		req.Host = handle.UpstreamHost
	} else if port := req.URL.Port(); port != "" {
		req.Host = "127.0.0.1:" + port
	} else {
		req.Host = "127.0.0.1"
	}
	req.Header.Set(GatewaySecretHeader, secret)
	client := &http.Client{
		Transport: handle.Transport,
		Timeout:   3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return GuestStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GuestStatus{}, fmt.Errorf("status probe returned HTTP %d", resp.StatusCode)
	}
	var out GuestStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return GuestStatus{}, err
	}
	return out, nil
}

func closeHandleTransport(handle *runtime.InstanceHandle) {
	if handle == nil {
		return
	}
	if tr, ok := handle.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

func writeFileNoFollow(path string, data []byte, perm os.FileMode) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

// StopInstance gracefully stops a running tenant instance, persisting nextScheduledAt before shutdown.
func (m *Manager) StopInstance(ctx context.Context, tenantID string, force bool) error {
	return m.stopInstance(ctx, tenantID, force, 0)
}

func (m *Manager) stopInstance(ctx context.Context, tenantID string, force bool, requireIdle time.Duration) error {
	var inst *ActiveInstance
	m.mu.Lock()
	for {
		if stopCh, alreadyStopping := m.stopping[tenantID]; alreadyStopping {
			m.mu.Unlock()
			select {
			case <-stopCh:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if flight, isBooting := m.booting[tenantID]; isBooting {
			m.mu.Unlock()
			select {
			case <-flight.done:
			case <-ctx.Done():
				return ctx.Err()
			}
			m.mu.Lock()
			continue
		}
		var ok bool
		inst, ok = m.active[tenantID]
		if !ok {
			m.mu.Unlock()
			return nil
		}
		break
	}
	m.mu.Unlock()

	var nextScheduled *time.Time
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	status, probeErr := probeGuest(probeCtx, inst.Handle, inst.GatewaySecret)
	cancel()
	if probeErr == nil {
		if status.ActiveTasks && !force {
			return ErrActiveTasksBlockStop
		}
		if status.NextScheduledAt != nil && *status.NextScheduledAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, *status.NextScheduledAt); err == nil {
				nextScheduled = &t
			} else if t, err := time.Parse(time.RFC3339, *status.NextScheduledAt); err == nil {
				nextScheduled = &t
			}
		}
	}

	m.mu.Lock()
	if cur, still := m.active[tenantID]; !still || cur != inst {
		m.mu.Unlock()
		return nil
	}
	// If fresh traffic arrived while the status probe was in flight, abort idle reaping.
	if requireIdle > 0 && time.Since(inst.LastTrafficAt) < requireIdle {
		m.mu.Unlock()
		return nil
	}
	lastTrafficAt := inst.LastTrafficAt
	delete(m.active, tenantID)
	stopCh := make(chan struct{})
	m.stopping[tenantID] = stopCh
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.stopping, tenantID)
		close(stopCh)
		m.mu.Unlock()
	}()

	if probeErr == nil {
		_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
			TenantID:        tenantID,
			State:           store.StateStopping,
			RuntimeID:       inst.Handle.RuntimeID,
			Endpoint:        inst.Handle.Endpoint,
			LastTrafficAt:   lastTrafficAt,
			NextScheduledAt: nextScheduled,
		})
	} else {
		_ = m.store.UpdateInstanceState(context.Background(), tenantID, store.StateStopping, inst.Handle.RuntimeID, inst.Handle.Endpoint, lastTrafficAt)
	}

	m.llmProxy.RevokeTenant(tenantID)
	// Use a detached timeout once committed to stopping so a disconnected HTTP caller
	// cannot abort container/process teardown and leave an untracked zombie instance.
	grace := m.config().StopGracePeriod
	stopTimeout := grace + 10*time.Second
	if stopTimeout < 15*time.Second {
		stopTimeout = 15 * time.Second
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), stopTimeout)
	stopErr := m.driver.Stop(stopCtx, tenantID, inst.Handle.RuntimeID, grace)
	stopCancel()
	closeHandleTransport(inst.Handle)

	if probeErr == nil {
		_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
			TenantID:        tenantID,
			State:           store.StateStopped,
			LastTrafficAt:   lastTrafficAt,
			NextScheduledAt: nextScheduled,
		})
	} else {
		_ = m.store.UpdateInstanceState(context.Background(), tenantID, store.StateStopped, "", "", lastTrafficAt)
	}
	m.logger.Info("tenant instance stopped", "tenant", tenantID, "nextScheduledAt", nextScheduled)
	return stopErr
}

// EvictIfUnhealthy probes inst once and, if unreachable, cleans up and evicts it from active tracking
// so crashed tenant containers/processes automatically recover on the next request instead of looping 502s.
func (m *Manager) EvictIfUnhealthy(tenantID string, inst *ActiveInstance) {
	if inst == nil {
		return
	}
	m.mu.Lock()
	if cur, ok := m.active[tenantID]; !ok || cur != inst {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	status, probeErr := probeGuest(probeCtx, inst.Handle, inst.GatewaySecret)
	cancel()
	if probeErr == nil && status.Ready {
		return
	}

	m.mu.Lock()
	if cur, ok := m.active[tenantID]; !ok || cur != inst {
		m.mu.Unlock()
		return
	}
	lastTrafficAt := inst.LastTrafficAt
	delete(m.active, tenantID)
	stopCh := make(chan struct{})
	m.stopping[tenantID] = stopCh
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.stopping, tenantID)
		close(stopCh)
		m.mu.Unlock()
	}()

	m.llmProxy.RevokeTenant(tenantID)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = m.driver.Stop(stopCtx, tenantID, inst.Handle.RuntimeID, 2*time.Second)
	stopCancel()
	closeHandleTransport(inst.Handle)
	_ = m.store.UpdateInstanceState(context.Background(), tenantID, store.StateStopped, "", "", lastTrafficAt)
	m.logger.Warn("evicted unreachable tenant instance", "tenant", tenantID, "runtimeId", inst.Handle.RuntimeID, "probeError", probeErr)
}

// WithQuiescedTenant stops tenantID (respecting force) and blocks concurrent wakes while fn runs.
func (m *Manager) WithQuiescedTenant(ctx context.Context, tenantID string, force bool, fn func(volumePath string) error) error {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return err
	}

	m.mu.Lock()
	if _, busy := m.quiesced[tenantID]; busy {
		m.mu.Unlock()
		return ErrTenantMaintenanceBusy
	}
	qEntry := &quiesceEntry{done: make(chan struct{})}
	m.quiesced[tenantID] = qEntry
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.quiesced, tenantID)
		close(qEntry.done)
		m.mu.Unlock()
	}()

	cfg := m.config()
	volumePath, err := m.driver.EnsureVolume(ctx, tenantID, cfg.DefaultDiskQuotaBytes)
	if err != nil {
		return err
	}
	if _, err := m.store.EnsureTenant(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     volumePath,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  cfg.DefaultLLMTokenQuota,
	}); err != nil {
		return err
	}

	if err := m.StopInstance(ctx, tenantID, force); err != nil {
		return err
	}
	return fn(volumePath)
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
			if gs.NextScheduledAt != nil && *gs.NextScheduledAt != "" {
				if t, parseErr := time.Parse(time.RFC3339Nano, *gs.NextScheduledAt); parseErr == nil {
					out.NextScheduledAt = &t
				} else if t, parseErr := time.Parse(time.RFC3339, *gs.NextScheduledAt); parseErr == nil {
					out.NextScheduledAt = &t
				}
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

// ReapIdleOnce checks all running instances once and stops any that are idle with no active tasks.
func (m *Manager) ReapIdleOnce(ctx context.Context) {
	idleTimeout := m.config().IdleTimeout
	now := time.Now().UTC()
	m.mu.Lock()
	candidates := make([]*ActiveInstance, 0, len(m.active))
	for _, inst := range m.active {
		if now.Before(inst.MinAwakeUntil) {
			continue
		}
		if now.Sub(inst.LastTrafficAt) >= idleTimeout {
			candidates = append(candidates, inst)
		}
	}
	m.mu.Unlock()

	for _, inst := range candidates {
		err := m.stopInstance(ctx, inst.TenantID, false, idleTimeout)
		if errors.Is(err, ErrActiveTasksBlockStop) {
			m.logger.Debug("reaper: deferring stop because guest reports activeTasks", "tenant", inst.TenantID)
		} else if err != nil {
			m.logger.Warn("reaper: stop idle instance failed", "tenant", inst.TenantID, "error", err)
		}
	}
}

// WakeDueSchedulesOnce checks SQLite for stopped tenants whose nextScheduledAt is within ScheduleWakeLead.
func (m *Manager) WakeDueSchedulesOnce(ctx context.Context) {
	cfg := m.config()
	cutoff := time.Now().UTC().Add(cfg.ScheduleWakeLead)
	due, err := m.store.ListDueScheduledTenants(ctx, cutoff)
	if err != nil {
		m.logger.Warn("schedule-wake: query due tenants failed", "error", err)
		return
	}
	for _, tenantID := range due {
		m.logger.Info("schedule-wake: waking tenant for due dsh-schedule task", "tenant", tenantID)
		go func(tid string) {
			wakeCtx, cancel := context.WithTimeout(ctx, cfg.BootTimeout)
			defer cancel()
			if _, err := m.ensureRunningWithAwakeWindow(wakeCtx, tid, cfg.ScheduleMinAwake); err != nil {
				m.logger.Warn("schedule-wake: failed to wake tenant", "tenant", tid, "error", err)
			}
		}(tenantID)
	}
}

func (m *Manager) reaperLoop(ctx context.Context) {
	interval := m.reaperInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.reaperResetCh:
			ticker.Reset(m.reaperInterval())
		case <-ticker.C:
			m.ReapIdleOnce(ctx)
		}
	}
}

func (m *Manager) reaperInterval() time.Duration {
	interval := m.config().IdleCheckInterval
	if interval <= 0 {
		return 15 * time.Second
	}
	return interval
}

func (m *Manager) scheduleWakeLoop(ctx context.Context) {
	ticker := time.NewTicker(m.scheduleWakeInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.schedResetCh:
			ticker.Reset(m.scheduleWakeInterval())
		case <-ticker.C:
			m.WakeDueSchedulesOnce(ctx)
		}
	}
}

func (m *Manager) scheduleWakeInterval() time.Duration {
	interval := m.config().ScheduleWakeLead / 2
	if interval < 2*time.Second {
		return 2 * time.Second
	}
	return interval
}

func (m *Manager) resolveLLMProxyHost() string {
	return m.resolveLLMProxyHostWith(m.config())
}

func (m *Manager) resolveLLMProxyHostWith(cfg config.Config) string {
	host := strings.TrimSpace(cfg.LLMProxyContainerHost)
	if m.driver != nil && (m.driver.Name() == "local" || m.driver.Name() == "cubesandbox") && (host == "" || host == config.DefaultLLMProxyContainerHost) {
		if listenHost, _, err := net.SplitHostPort(cfg.LLMProxyListenAddr); err == nil {
			if listenHost != "" && listenHost != "0.0.0.0" && listenHost != "::" {
				if m.driver.Name() == "local" || (listenHost != "127.0.0.1" && listenHost != "localhost") {
					return listenHost
				}
			}
		}
		if m.driver.Name() == "local" {
			return "127.0.0.1"
		}
	}
	if host == "" {
		return config.DefaultLLMProxyContainerHost
	}
	return host
}

func extractPort(listenAddr string) int {
	_, portStr, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return 18091
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 {
		return 18091
	}
	return p
}
