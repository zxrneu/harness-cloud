package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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

// GuestStatus mirrors CloudGuestStatusSnapshot from @deepseek-ai/dsh-cloud-guest.
type GuestStatus struct {
	Ready           bool    `json:"ready"`
	ActiveTasks     bool    `json:"activeTasks"`
	NextScheduledAt *string `json:"nextScheduledAt"`
	Activity        struct {
		RunningAgents    int `json:"runningAgents"`
		QueuedAgents     int `json:"queuedAgents"`
		ActiveJobs       int `json:"activeJobs"`
		RunningTerminals int `json:"runningTerminals"`
	} `json:"activity"`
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
	TenantID        string              `json:"tenantId"`
	State           store.InstanceState `json:"state"`
	Driver          string              `json:"driver"`
	NodeID          string              `json:"nodeId"`
	LastTrafficAt   time.Time           `json:"lastTrafficAt"`
	NextScheduledAt *time.Time          `json:"nextScheduledAt,omitempty"`
	LLMTokenQuota   int64               `json:"llmTokenQuota"`
	LLMTokensUsed   int64               `json:"llmTokensUsed"`
	ActiveTasks     bool                `json:"activeTasks"`
	LastError       string              `json:"lastError,omitempty"`
}

// ErrActiveTasksBlockStop indicates a portal export/stop refused to interrupt active work without force.
var ErrActiveTasksBlockStop = errors.New("tenant instance has active tasks; pass force=1 to interrupt")

type bootFlight struct {
	done chan struct{}
	inst *ActiveInstance
	err  error
}

// Manager owns per-tenant instance lifecycles, singleflight cold starts, idle reaping, and schedule wakeups.
type Manager struct {
	cfg      config.Config
	store    *store.Store
	driver   runtime.RuntimeDriver
	llmProxy *llmproxy.Proxy
	logger   *slog.Logger

	mu        sync.Mutex
	active    map[string]*ActiveInstance
	booting   map[string]*bootFlight
	stopping  map[string]chan struct{}
	quiesced  map[string]bool
	lastError map[string]string
	cond      *sync.Cond
}

// NewManager creates an orchestrator Manager over store, driver, and llmProxy.
func NewManager(cfg config.Config, st *store.Store, driver runtime.RuntimeDriver, proxy *llmproxy.Proxy, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	m := &Manager{
		cfg:       cfg,
		store:     st,
		driver:    driver,
		llmProxy:  proxy,
		logger:    logger,
		active:    make(map[string]*ActiveInstance),
		booting:   make(map[string]*bootFlight),
		stopping:  make(map[string]chan struct{}),
		quiesced:  make(map[string]bool),
		lastError: make(map[string]string),
	}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// ReconcileOnStartup stops orphaned containers from a previous dsh-cloud run and resets transient DB states.
func (m *Manager) ReconcileOnStartup(ctx context.Context) error {
	managed, err := m.driver.ListManaged(ctx)
	if err != nil {
		m.logger.Warn("reconcile: list managed instances failed; continuing with DB reset", "error", err)
	} else {
		for _, item := range managed {
			m.logger.Info("reconcile: stopping orphaned managed instance", "tenant", item.TenantID, "runtimeId", item.RuntimeID)
			if stopErr := m.driver.Stop(ctx, item.TenantID, item.RuntimeID, m.cfg.StopGracePeriod); stopErr != nil {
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

	m.mu.Lock()
	for {
		if m.quiesced[tenantID] {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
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

	delete(m.lastError, tenantID)
	flight := &bootFlight{done: make(chan struct{})}
	m.booting[tenantID] = flight
	m.mu.Unlock()

	bootCtx, cancel := context.WithTimeout(context.Background(), m.cfg.BootTimeout)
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
	volumePath, err := m.driver.EnsureVolume(ctx, tenantID, m.cfg.DefaultDiskQuotaBytes)
	if err != nil {
		return nil, err
	}
	if _, err := m.store.EnsureTenant(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         m.cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     volumePath,
		DiskQuotaBytes: m.cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  m.cfg.DefaultLLMTokenQuota,
	}); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	_ = m.store.UpdateInstance(ctx, store.InstanceRecord{
		TenantID:      tenantID,
		State:         store.StateStarting,
		LastTrafficAt: now,
	})

	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, fmt.Errorf("orchestrator: generate gateway secret: %w", err)
	}
	gatewaySecret := base64.RawURLEncoding.EncodeToString(secretBytes)

	virtualToken, err := m.llmProxy.IssueVirtualToken(tenantID, 24*time.Hour)
	if err != nil {
		return nil, err
	}

	llmPort := extractPort(m.cfg.LLMProxyListenAddr)
	llmProxyURL := fmt.Sprintf("http://%s:%d/internal/llm", m.cfg.LLMProxyContainerHost, llmPort)

	var llmPatchFile string
	if providers, pErr := m.store.ListLLMProviders(ctx); pErr == nil {
		if rendered := RenderManagedLLMPatch(providers, llmProxyURL); rendered != "" {
			patchDir := filepath.Join(m.cfg.DataDir, "runtime-secrets", tenantID)
			if mkErr := os.MkdirAll(patchDir, 0o700); mkErr == nil {
				candidate := filepath.Join(patchDir, "cloud-llm.patch.yml")
				if wErr := os.WriteFile(candidate, []byte(rendered), 0o600); wErr == nil {
					llmPatchFile = candidate
				}
			}
		}
	}

	handle, err := m.driver.Start(ctx, runtime.StartSpec{
		TenantID:         tenantID,
		VolumePath:       volumePath,
		PublicBaseURL:    m.cfg.PublicBaseURL + "/u/" + tenantID + "/",
		TrustedAuthority: m.cfg.PublicAuthority(),
		GatewaySecret:    gatewaySecret,
		LLMVirtualToken:  virtualToken,
		LLMProxyBaseURL:  llmProxyURL,
		LLMPatchFile:     llmPatchFile,
		Network:          runtime.DefaultNetworkPolicy(llmPort, m.cfg.OutboundHTTPProxy),
		CPUMilli:         m.cfg.DefaultCPUMilli,
		MemoryBytes:      m.cfg.DefaultMemoryBytes,
		DiskQuotaBytes:   m.cfg.DefaultDiskQuotaBytes,
	})
	if err != nil {
		m.llmProxy.RevokeTenant(tenantID)
		_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
			TenantID:      tenantID,
			State:         store.StateStopped,
			LastTrafficAt: now,
		})
		return nil, err
	}

	if err := m.waitForGuestReady(ctx, handle, gatewaySecret); err != nil {
		_ = m.driver.Stop(context.Background(), tenantID, handle.RuntimeID, 2*time.Second)
		m.llmProxy.RevokeTenant(tenantID)
		_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
			TenantID:      tenantID,
			State:         store.StateStopped,
			LastTrafficAt: now,
		})
		return nil, fmt.Errorf("orchestrator: tenant %s failed readiness probe: %w", tenantID, err)
	}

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
	_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
		TenantID:      tenantID,
		State:         store.StateRunning,
		RuntimeID:     handle.RuntimeID,
		Endpoint:      handle.Endpoint,
		LastTrafficAt: readyAt,
	})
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
	req.Header.Set(GatewaySecretHeader, secret)
	client := &http.Client{Transport: handle.Transport, Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return GuestStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GuestStatus{}, fmt.Errorf("status probe returned HTTP %d", resp.StatusCode)
	}
	var out GuestStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return GuestStatus{}, err
	}
	return out, nil
}

// StopInstance gracefully stops a running tenant instance, persisting nextScheduledAt before shutdown.
func (m *Manager) StopInstance(ctx context.Context, tenantID string, force bool) error {
	return m.stopInstance(ctx, tenantID, force, 0)
}

func (m *Manager) stopInstance(ctx context.Context, tenantID string, force bool, requireIdle time.Duration) error {
	m.mu.Lock()
	if stopCh, alreadyStopping := m.stopping[tenantID]; alreadyStopping {
		m.mu.Unlock()
		select {
		case <-stopCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	inst, ok := m.active[tenantID]
	if !ok {
		m.mu.Unlock()
		return nil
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

	_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
		TenantID:        tenantID,
		State:           store.StateStopping,
		RuntimeID:       inst.Handle.RuntimeID,
		Endpoint:        inst.Handle.Endpoint,
		LastTrafficAt:   inst.LastTrafficAt,
		NextScheduledAt: nextScheduled,
	})

	m.llmProxy.RevokeTenant(tenantID)
	stopErr := m.driver.Stop(ctx, tenantID, inst.Handle.RuntimeID, m.cfg.StopGracePeriod)

	_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
		TenantID:        tenantID,
		State:           store.StateStopped,
		LastTrafficAt:   inst.LastTrafficAt,
		NextScheduledAt: nextScheduled,
	})
	m.logger.Info("tenant instance stopped", "tenant", tenantID, "nextScheduledAt", nextScheduled)
	return stopErr
}

// WithQuiescedTenant stops tenantID (respecting force) and blocks concurrent wakes while fn runs.
func (m *Manager) WithQuiescedTenant(ctx context.Context, tenantID string, force bool, fn func(volumePath string) error) error {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return err
	}
	volumePath, err := m.driver.EnsureVolume(ctx, tenantID, m.cfg.DefaultDiskQuotaBytes)
	if err != nil {
		return err
	}
	if _, err := m.store.EnsureTenant(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         m.cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     volumePath,
		DiskQuotaBytes: m.cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  m.cfg.DefaultLLMTokenQuota,
	}); err != nil {
		return err
	}

	m.mu.Lock()
	if m.quiesced[tenantID] {
		m.mu.Unlock()
		return errors.New("tenant maintenance operation already in progress")
	}
	m.quiesced[tenantID] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.quiesced, tenantID)
		m.mu.Unlock()
	}()

	if err := m.StopInstance(ctx, tenantID, force); err != nil {
		return err
	}
	return fn(volumePath)
}

// Status returns the current TenantStatus for Portal endpoints.
func (m *Manager) Status(ctx context.Context, tenantID string) (TenantStatus, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return TenantStatus{}, err
	}
	vol, err := m.driver.EnsureVolume(ctx, tenantID, m.cfg.DefaultDiskQuotaBytes)
	if err != nil {
		return TenantStatus{}, err
	}
	tenant, err := m.store.EnsureTenant(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         m.cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     vol,
		DiskQuotaBytes: m.cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  m.cfg.DefaultLLMTokenQuota,
	})
	if err != nil {
		return TenantStatus{}, err
	}
	instRec, err := m.store.GetInstance(ctx, tenantID)
	if err != nil {
		return TenantStatus{}, err
	}

	out := TenantStatus{
		TenantID:        tenant.TenantID,
		State:           instRec.State,
		Driver:          tenant.Driver,
		NodeID:          tenant.NodeID,
		LastTrafficAt:   instRec.LastTrafficAt,
		NextScheduledAt: instRec.NextScheduledAt,
		LLMTokenQuota:   tenant.LLMTokenQuota,
		LLMTokensUsed:   tenant.LLMTokensUsed,
	}

	m.mu.Lock()
	live, isRunning := m.active[tenantID]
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
		out.LastTrafficAt = live.LastTrafficAt
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if gs, pErr := probeGuest(probeCtx, live.Handle, live.GatewaySecret); pErr == nil {
			out.ActiveTasks = gs.ActiveTasks
			if gs.NextScheduledAt != nil && *gs.NextScheduledAt != "" {
				if t, parseErr := time.Parse(time.RFC3339Nano, *gs.NextScheduledAt); parseErr == nil {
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

// Shutdown gracefully stops all active tenant instances.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	ids := make([]string, 0, len(m.active))
	for id := range m.active {
		ids = append(ids, id)
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, id := range ids {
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
	now := time.Now().UTC()
	m.mu.Lock()
	candidates := make([]*ActiveInstance, 0, len(m.active))
	for _, inst := range m.active {
		if now.Before(inst.MinAwakeUntil) {
			continue
		}
		if now.Sub(inst.LastTrafficAt) >= m.cfg.IdleTimeout {
			candidates = append(candidates, inst)
		}
	}
	m.mu.Unlock()

	for _, inst := range candidates {
		err := m.stopInstance(ctx, inst.TenantID, false, m.cfg.IdleTimeout)
		if errors.Is(err, ErrActiveTasksBlockStop) {
			m.logger.Debug("reaper: deferring stop because guest reports activeTasks", "tenant", inst.TenantID)
		} else if err != nil {
			m.logger.Warn("reaper: stop idle instance failed", "tenant", inst.TenantID, "error", err)
		}
	}
}

// WakeDueSchedulesOnce checks SQLite for stopped tenants whose nextScheduledAt is within ScheduleWakeLead.
func (m *Manager) WakeDueSchedulesOnce(ctx context.Context) {
	cutoff := time.Now().UTC().Add(m.cfg.ScheduleWakeLead)
	due, err := m.store.ListDueScheduledTenants(ctx, cutoff)
	if err != nil {
		m.logger.Warn("schedule-wake: query due tenants failed", "error", err)
		return
	}
	for _, tenantID := range due {
		m.logger.Info("schedule-wake: waking tenant for due dsh-schedule task", "tenant", tenantID)
		go func(tid string) {
			wakeCtx, cancel := context.WithTimeout(ctx, m.cfg.BootTimeout)
			defer cancel()
			if _, err := m.ensureRunningWithAwakeWindow(wakeCtx, tid, m.cfg.ScheduleMinAwake); err != nil {
				m.logger.Warn("schedule-wake: failed to wake tenant", "tenant", tid, "error", err)
			}
		}(tenantID)
	}
}

func (m *Manager) reaperLoop(ctx context.Context) {
	interval := m.cfg.IdleCheckInterval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.ReapIdleOnce(ctx)
		}
	}
}

func (m *Manager) scheduleWakeLoop(ctx context.Context) {
	interval := m.cfg.ScheduleWakeLead / 2
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.WakeDueSchedulesOnce(ctx)
		}
	}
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
