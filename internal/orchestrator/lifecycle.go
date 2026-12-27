package orchestrator

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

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
		capErr := fmt.Errorf("%w (%d/%d)", ErrMaxRunningInstancesReached, current, maxRunning)
		m.lastError[tenantID] = capErr.Error()
		m.mu.Unlock()
		return nil, capErr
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

// StartWakeAsync synchronously prepares an asynchronous cold start for tenantID before the gateway
// serves the waking page. Under m.mu it clears any stale lastError from a prior boot or immediately
// records ErrMaxRunningInstancesReached if the node is already at capacity, then spawns EnsureRunning
// in the background only when a wake is still needed.
func (m *Manager) StartWakeAsync(tenantID string) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return
	}
	maxRunning := m.config().MaxRunningInstances

	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		return
	}
	if _, active := m.active[tenantID]; active {
		m.mu.Unlock()
		return
	}
	if _, booting := m.booting[tenantID]; booting {
		m.mu.Unlock()
		return
	}
	_, isQuiesced := m.quiesced[tenantID]
	_, isStopping := m.stopping[tenantID]
	if !isQuiesced && !isStopping && maxRunning > 0 && len(m.active)+len(m.booting) >= maxRunning {
		current := len(m.active) + len(m.booting)
		capErr := fmt.Errorf("%w (%d/%d)", ErrMaxRunningInstancesReached, current, maxRunning)
		m.lastError[tenantID] = capErr.Error()
		m.mu.Unlock()
		return
	}
	delete(m.lastError, tenantID)
	m.mu.Unlock()

	go func() {
		_, _ = m.EnsureRunning(context.Background(), tenantID)
	}()
}

func (m *Manager) bootInstance(ctx context.Context, tenantID string, minAwake time.Duration) (*ActiveInstance, error) {
	cfg := m.config()
	diskQuota := cfg.DefaultDiskQuotaBytes
	if existing, err := m.store.GetTenant(ctx, tenantID); err == nil {
		diskQuota = existing.DiskQuotaBytes
	}
	volumePath, err := m.driver.EnsureVolume(ctx, tenantID, diskQuota)
	if err != nil {
		return nil, err
	}
	tenantRec, err := m.store.EnsureTenant(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     volumePath,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  cfg.DefaultLLMTokenQuota,
	})
	if err != nil {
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

	llmPatchFile, err := m.prepareLLMPatchFile(ctx, cfg.DataDir, tenantID, llmProxyURL)
	if err != nil {
		return nil, err
	}

	handle, err := m.driver.Start(ctx, runtime.StartSpec{
		TenantID:          tenantID,
		VolumePath:        volumePath,
		PublicBaseURL:     cfg.PublicBaseURL + "/u/" + tenantID + "/",
		TrustedAuthority:  cfg.PublicAuthority(),
		GatewaySecret:     gatewaySecret,
		LLMVirtualToken:   virtualToken,
		LLMProxyBaseURL:   llmProxyURL,
		LLMPatchFile:      llmPatchFile,
		Network:           runtime.DefaultNetworkPolicy(llmPort, cfg.OutboundHTTPProxy),
		ContainerImage:    cfg.ContainerImage,
		CubeTemplateID:    cfg.CubeSandboxTemplateID,
		CPUMilli:          cfg.DefaultCPUMilli,
		MemoryBytes:       cfg.DefaultMemoryBytes,
		NodeMaxOldSpaceMB: runtime.ComputeNodeMaxOldSpaceMB(cfg.DefaultMemoryBytes, cfg.NodeMaxOldSpacePercent),
		DiskQuotaBytes:    tenantRec.DiskQuotaBytes,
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

func (m *Manager) prepareLLMPatchFile(ctx context.Context, dataDir, tenantID, llmProxyURL string) (string, error) {
	// Wipe per-tenant runtime-secrets directory before writing fresh boot artifacts so
	// no symlink planted by a prior container run can ever be followed on the host.
	if err := removeContainedSubdir(filepath.Join(dataDir, "runtime-secrets"), tenantID); err != nil {
		return "", fmt.Errorf("orchestrator: clean runtime-secrets dir: %w", err)
	}
	providers, pErr := m.store.ListLLMProviders(ctx)
	if pErr != nil {
		m.logger.Warn("orchestrator: list managed LLM providers failed", "tenant", tenantID, "error", pErr)
		return "", nil
	}
	rendered := RenderManagedLLMPatch(providers, llmProxyURL)
	if rendered == "" {
		return "", nil
	}
	patchDir := filepath.Join(dataDir, "runtime-secrets", tenantID)
	patchPath := filepath.Join(patchDir, "cloud-llm.patch.yml")
	if mkErr := os.MkdirAll(patchDir, 0o700); mkErr != nil {
		return "", fmt.Errorf("orchestrator: create runtime-secrets dir: %w", mkErr)
	}
	if wErr := runtime.WriteFileNoFollow(patchPath, []byte(rendered), 0o600); wErr != nil {
		return "", fmt.Errorf("orchestrator: write managed LLM patch: %w", wErr)
	}
	return patchPath, nil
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
		nextScheduled = parseGuestScheduledAt(status.NextScheduledAt)
	}

	m.mu.Lock()
	if cur, still := m.active[tenantID]; !still || cur != inst {
		if stopCh, isStopping := m.stopping[tenantID]; isStopping {
			m.mu.Unlock()
			select {
			case <-stopCh:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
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

	_, releaseQuiesce, err := m.acquireQuiesce(tenantID)
	if err != nil {
		return err
	}
	defer releaseQuiesce()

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

func (m *Manager) acquireQuiesce(tenantID string) (*quiesceEntry, func(), error) {
	m.mu.Lock()
	if _, busy := m.quiesced[tenantID]; busy {
		m.mu.Unlock()
		return nil, nil, ErrTenantMaintenanceBusy
	}
	qEntry := &quiesceEntry{done: make(chan struct{})}
	m.quiesced[tenantID] = qEntry
	m.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.quiesced, tenantID)
			close(qEntry.done)
			m.mu.Unlock()
		})
	}
	return qEntry, release, nil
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
