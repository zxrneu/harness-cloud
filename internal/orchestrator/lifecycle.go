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

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

var (
	// evictProbeAttempts, evictProbeTimeout, and evictProbeRetryDelay bound health verification
	// before EvictIfUnhealthy terminates an instance, preventing false-positive kills during brief
	// Node.js GC pauses or heavy synchronous work. Overridden to shorter values in unit tests.
	evictProbeAttempts    = 3
	evictProbeTimeout     = 2500 * time.Millisecond
	evictProbeRetryDelay  = 400 * time.Millisecond
	idleReapMaxProbeFails = 3
)

// EnsureRunning guarantees tenantID has a ready, healthy DSH instance, deduplicating concurrent boots.
func (m *Manager) EnsureRunning(ctx context.Context, tenantID string) (*ActiveInstance, error) {
	return m.EnsureRunningForAgent(ctx, tenantID, store.AgentDSH)
}

// EnsureRunningForAgent guarantees (tenantID, agentType) has a ready, healthy instance, deduplicating concurrent boots.
func (m *Manager) EnsureRunningForAgent(ctx context.Context, tenantID string, agentType store.AgentType) (*ActiveInstance, error) {
	return m.ensureRunningWithAwakeWindow(ctx, tenantID, agentType, 0)
}

func (m *Manager) ensureRunningWithAwakeWindow(ctx context.Context, tenantID string, agentType store.AgentType, minAwake time.Duration) (*ActiveInstance, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return nil, err
	}
	key := instanceKey(tenantID, agentType)
	if key.AgentType == store.AgentPi {
		cfg := m.config()
		if !cfg.PiEnabled {
			return nil, ErrPiDisabled
		}
		if !m.driverSupportsAgent(store.AgentPi) {
			return nil, ErrPiUnsupportedByDriver
		}
	}
	if key.AgentType == store.AgentSuperAgent {
		cfg := m.config()
		if !cfg.SuperAgentEnabled {
			return nil, ErrSuperAgentDisabled
		}
		if !m.driverSupportsAgent(store.AgentSuperAgent) {
			return nil, ErrSuperAgentUnsupportedByDriver
		}
	}

	maxRunning := m.config().MaxRunningInstances

	m.mu.Lock()
	for {
		if m.shuttingDown {
			m.mu.Unlock()
			return nil, errors.New("orchestrator is shutting down")
		}
		if qEntry, isQuiesced := m.quiesced[key]; isQuiesced {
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
		if stopCh, isStopping := m.stopping[key]; isStopping {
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

	if inst, ok := m.active[key]; ok {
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

	if flight, ok := m.booting[key]; ok {
		if minAwake > flight.minAwake {
			flight.minAwake = minAwake
		}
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
		m.lastError[key] = capErr.Error()
		m.mu.Unlock()
		return nil, capErr
	}

	delete(m.lastError, key)
	flight := &bootFlight{done: make(chan struct{}), minAwake: minAwake}
	m.booting[key] = flight
	m.mu.Unlock()

	bootCtx, cancel := context.WithTimeout(m.shutdownCtx, m.config().BootTimeout)
	defer cancel()

	inst, err := m.bootInstance(bootCtx, key, minAwake)

	m.mu.Lock()
	delete(m.booting, key)
	if err == nil {
		if flight.minAwake > 0 {
			until := time.Now().UTC().Add(flight.minAwake)
			if until.After(inst.MinAwakeUntil) {
				inst.MinAwakeUntil = until
			}
		}
		m.active[key] = inst
		delete(m.lastError, key)
	} else {
		m.lastError[key] = err.Error()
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

// StartWakeAsync synchronously prepares an asynchronous cold start for tenantID's DSH instance.
func (m *Manager) StartWakeAsync(tenantID string) {
	m.StartWakeAsyncForAgent(tenantID, store.AgentDSH)
}

// StartWakeAsyncForAgent synchronously prepares an asynchronous cold start for (tenantID, agentType)
// before the gateway serves the waking page.
func (m *Manager) StartWakeAsyncForAgent(tenantID string, agentType store.AgentType) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return
	}
	key := instanceKey(tenantID, agentType)
	cfg := m.config()
	if key.AgentType == store.AgentPi {
		if !cfg.PiEnabled {
			m.mu.Lock()
			m.lastError[key] = ErrPiDisabled.Error()
			m.mu.Unlock()
			return
		}
		if !m.driverSupportsAgent(store.AgentPi) {
			m.mu.Lock()
			m.lastError[key] = ErrPiUnsupportedByDriver.Error()
			m.mu.Unlock()
			return
		}
	}
	if key.AgentType == store.AgentSuperAgent {
		if !cfg.SuperAgentEnabled {
			m.mu.Lock()
			m.lastError[key] = ErrSuperAgentDisabled.Error()
			m.mu.Unlock()
			return
		}
		if !m.driverSupportsAgent(store.AgentSuperAgent) {
			m.mu.Lock()
			m.lastError[key] = ErrSuperAgentUnsupportedByDriver.Error()
			m.mu.Unlock()
			return
		}
	}
	maxRunning := cfg.MaxRunningInstances

	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		return
	}
	if _, active := m.active[key]; active {
		m.mu.Unlock()
		return
	}
	if _, booting := m.booting[key]; booting {
		m.mu.Unlock()
		return
	}
	if _, pending := m.wakePending[key]; pending {
		m.mu.Unlock()
		return
	}
	_, isQuiesced := m.quiesced[key]
	_, isStopping := m.stopping[key]
	if !isQuiesced && !isStopping && maxRunning > 0 && len(m.active)+len(m.booting) >= maxRunning {
		current := len(m.active) + len(m.booting)
		capErr := fmt.Errorf("%w (%d/%d)", ErrMaxRunningInstancesReached, current, maxRunning)
		m.lastError[key] = capErr.Error()
		m.mu.Unlock()
		return
	}
	delete(m.lastError, key)
	m.wakePending[key] = struct{}{}
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.wakePending, key)
			m.mu.Unlock()
		}()
		_, _ = m.EnsureRunningForAgent(m.shutdownCtx, key.TenantID, key.AgentType)
	}()
}

func (m *Manager) ensureAgentVolume(ctx context.Context, tenantID string, agentType store.AgentType, diskQuota int64) (string, error) {
	if ensurer, ok := m.driver.(runtime.AgentVolumeEnsurer); ok {
		return ensurer.EnsureAgentVolume(ctx, tenantID, string(agentType), diskQuota)
	}
	if agentType == store.AgentPi {
		return "", ErrPiUnsupportedByDriver
	}
	if agentType == store.AgentSuperAgent {
		return "", ErrSuperAgentUnsupportedByDriver
	}
	return m.driver.EnsureVolume(ctx, tenantID, diskQuota)
}

func (m *Manager) bootInstance(ctx context.Context, key store.InstanceKey, minAwake time.Duration) (*ActiveInstance, error) {
	tenantID := key.TenantID
	agentType := key.AgentType
	cfg := m.config()
	diskQuota := cfg.DefaultDiskQuotaBytes
	if existing, err := m.store.GetTenant(ctx, tenantID); err == nil {
		diskQuota = existing.DiskQuotaBytes
	}

	dshVolumePath, err := m.driver.EnsureVolume(ctx, tenantID, diskQuota)
	if err != nil {
		return nil, err
	}
	volumePath := dshVolumePath
	if agentType == store.AgentPi || agentType == store.AgentSuperAgent {
		volumePath, err = m.ensureAgentVolume(ctx, tenantID, agentType, diskQuota)
		if err != nil {
			return nil, err
		}
	}

	tenantRec, err := m.store.EnsureTenantForAgent(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     dshVolumePath,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  cfg.DefaultLLMTokenQuota,
	}, agentType)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	_ = m.store.UpdateInstanceStateForAgent(ctx, tenantID, agentType, store.StateStarting, "", "", now)

	bootSucceeded := false
	issuedToken := false
	defer func() {
		if bootSucceeded {
			return
		}
		if issuedToken {
			m.llmProxy.RevokeInstance(tenantID, string(agentType))
		}
		_ = m.store.UpdateInstanceStateForAgent(context.Background(), tenantID, agentType, store.StateStopped, "", "", now)
	}()

	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, fmt.Errorf("orchestrator: generate gateway secret: %w", err)
	}
	gatewaySecret := base64.RawURLEncoding.EncodeToString(secretBytes)

	// Virtual tokens stay valid for the full lifetime of the instance and are revoked immediately on stop.
	virtualToken, err := m.llmProxy.IssueVirtualTokenForAgent(tenantID, string(agentType), 0)
	if err != nil {
		return nil, err
	}
	issuedToken = true

	llmPort := extractPort(cfg.LLMProxyListenAddr)
	llmProxyHost := m.resolveLLMProxyHostWith(cfg)
	llmProxyURL := fmt.Sprintf("http://%s:%d/internal/llm", llmProxyHost, llmPort)

	var (
		llmPatchFile       string
		piModelsFile       string
		defaultLLMProvider string
		defaultLLMModel    string
	)
	if agentType == store.AgentPi {
		piModelsFile, defaultLLMProvider, defaultLLMModel, err = m.preparePiModelsFile(ctx, cfg, tenantID, llmProxyURL)
		if err != nil {
			return nil, err
		}
	} else {
		llmPatchFile, err = m.prepareLLMPatchFileForAgent(ctx, cfg.DataDir, tenantID, agentType, llmProxyURL)
		if err != nil {
			return nil, err
		}
	}

	containerImage := cfg.ContainerImage
	publicURL := cfg.PublicBaseURL + "/u/" + tenantID + "/"
	ownerDisplayName := tenantID
	piRoamPublicBase := ""
	cpuMilli := cfg.DefaultCPUMilli
	memoryBytes := cfg.DefaultMemoryBytes
	if agentType == store.AgentPi {
		containerImage = cfg.PiContainerImage
		publicURL = cfg.PublicBaseURL + "/"
		if userRec, uErr := m.store.GetUser(ctx, tenantID); uErr == nil {
			ownerDisplayName = resolveOwnerDisplayName(userRec.DisplayName, tenantID)
		}
		if cfg.PiRoamSharingEnabled && strings.TrimSpace(cfg.PublicBaseURL) != "" {
			piRoamPublicBase = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/") + "/r/" + tenantID
		}
	} else if agentType == store.AgentSuperAgent {
		containerImage = cfg.SuperAgentContainerImage
		publicURL = cfg.PublicBaseURL + "/s/" + tenantID + "/"
		if cfg.SuperAgentCPUMilli > 0 {
			cpuMilli = cfg.SuperAgentCPUMilli
		}
		if cfg.SuperAgentMemoryBytes > 0 {
			memoryBytes = cfg.SuperAgentMemoryBytes
		}
	}

	workspacePath := filepath.Join(cfg.DataDir, "tenants", tenantID, "workspaces")
	handle, err := m.driver.Start(ctx, runtime.StartSpec{
		TenantID:           tenantID,
		OwnerDisplayName:   ownerDisplayName,
		AgentType:          string(agentType),
		VolumePath:         volumePath,
		WorkspacePath:      workspacePath,
		PublicBaseURL:      publicURL,
		PiRoamPublicBase:   piRoamPublicBase,
		TrustedAuthority:   cfg.PublicAuthority(),
		GatewaySecret:      gatewaySecret,
		LLMVirtualToken:    virtualToken,
		LLMProxyBaseURL:    llmProxyURL,
		LLMPatchFile:       llmPatchFile,
		PiModelsFile:       piModelsFile,
		DefaultLLMProvider: defaultLLMProvider,
		DefaultLLMModel:    defaultLLMModel,
		Network:            runtime.DefaultNetworkPolicy(llmPort, cfg.OutboundHTTPProxy),
		ContainerImage:     containerImage,
		CubeTemplateID:     cfg.CubeSandboxTemplateID,
		CPUMilli:           cpuMilli,
		MemoryBytes:        memoryBytes,
		NodeMaxOldSpaceMB:  runtime.ComputeNodeMaxOldSpaceMB(memoryBytes, cfg.NodeMaxOldSpacePercent),
		DiskQuotaBytes:     tenantRec.DiskQuotaBytes,
	})
	if err != nil {
		return nil, err
	}

	if err := m.waitForGuestReady(ctx, handle, gatewaySecret); err != nil {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = m.stopDriverInstance(stopCtx, tenantID, agentType, handle.RuntimeID, 2*time.Second)
		stopCancel()
		closeHandleTransport(handle)
		return nil, fmt.Errorf("orchestrator: tenant %s (%s) failed readiness probe: %w", tenantID, agentType, err)
	}

	bootSucceeded = true

	readyAt := time.Now().UTC()
	inst := &ActiveInstance{
		TenantID:        tenantID,
		AgentType:       agentType,
		GatewaySecret:   gatewaySecret,
		Handle:          handle,
		StartedAt:       readyAt,
		LastTrafficAt:   readyAt,
		LastPersistedAt: readyAt,
	}
	if minAwake > 0 {
		inst.MinAwakeUntil = readyAt.Add(minAwake)
	}
	_ = m.store.UpdateInstanceStateForAgent(context.Background(), tenantID, agentType, store.StateRunning, handle.RuntimeID, handle.Endpoint, readyAt)
	m.logger.Info("tenant instance ready", "tenant", tenantID, "agent", agentType, "driver", m.driver.Name(), "endpoint", handle.Endpoint)
	return inst, nil
}

func (m *Manager) prepareLLMPatchFileForAgent(ctx context.Context, dataDir, tenantID string, agentType store.AgentType, llmProxyURL string) (string, error) {
	// Keep DSH and Super-agent boot artifacts isolated so concurrent starts never clobber sibling secrets.
	tenantSecrets := filepath.Join(dataDir, "runtime-secrets", tenantID)
	if agentType == store.AgentSuperAgent {
		tenantSecrets = filepath.Join(tenantSecrets, "superagent")
	}
	_ = os.RemoveAll(filepath.Join(tenantSecrets, "secret"))
	_ = os.RemoveAll(filepath.Join(tenantSecrets, "llm"))
	_ = os.RemoveAll(filepath.Join(tenantSecrets, "cloud-llm.patch.yml"))

	providers, pErr := m.store.ListLLMProviders(ctx)
	if pErr != nil {
		return "", fmt.Errorf("orchestrator: list managed LLM providers: %w", pErr)
	}
	rendered := RenderManagedLLMPatch(providers, llmProxyURL)
	if rendered == "" {
		return "", nil
	}
	patchPath := filepath.Join(tenantSecrets, "cloud-llm.patch.yml")
	if mkErr := os.MkdirAll(tenantSecrets, 0o700); mkErr != nil {
		return "", fmt.Errorf("orchestrator: create runtime-secrets dir: %w", mkErr)
	}
	if wErr := runtime.WriteFileNoFollow(patchPath, []byte(rendered), 0o600); wErr != nil {
		return "", fmt.Errorf("orchestrator: write managed LLM patch: %w", wErr)
	}
	return patchPath, nil
}

func (m *Manager) preparePiModelsFile(ctx context.Context, cfg config.Config, tenantID, llmProxyURL string) (string, string, string, error) {
	piSecrets := filepath.Join(cfg.DataDir, "runtime-secrets", tenantID, "pi")
	if err := removeContainedSubdir(filepath.Join(cfg.DataDir, "runtime-secrets", tenantID), "pi"); err != nil {
		return "", "", "", fmt.Errorf("orchestrator: clean pi runtime-secrets dir: %w", err)
	}
	providers, pErr := m.store.ListLLMProviders(ctx)
	if pErr != nil {
		return "", "", "", fmt.Errorf("orchestrator: list managed LLM providers for pi: %w", pErr)
	}
	hasLegacy := strings.TrimSpace(cfg.MasterDeepSeekAPIKey) != ""
	rendered, err := RenderPiModelsJSON(providers, llmProxyURL, hasLegacy)
	if err != nil {
		return "", "", "", fmt.Errorf("orchestrator: render pi models.json: %w", err)
	}
	defProv, defModel := RenderPiDefaultModel(providers, hasLegacy)
	if len(rendered) == 0 {
		return "", defProv, defModel, nil
	}
	if mkErr := os.MkdirAll(piSecrets, 0o700); mkErr != nil {
		return "", "", "", fmt.Errorf("orchestrator: create pi runtime-secrets dir: %w", mkErr)
	}
	modelsPath := filepath.Join(piSecrets, "models.json")
	if wErr := runtime.WriteFileNoFollow(modelsPath, rendered, 0o600); wErr != nil {
		return "", "", "", fmt.Errorf("orchestrator: write pi models.json: %w", wErr)
	}
	return modelsPath, defProv, defModel, nil
}

// StopInstance gracefully stops a running DSH tenant instance, persisting nextScheduledAt before shutdown.
func (m *Manager) StopInstance(ctx context.Context, tenantID string, force bool) error {
	return m.StopInstanceForAgent(ctx, tenantID, store.AgentDSH, force)
}

// StopInstanceForAgent gracefully stops a running (tenantID, agentType) instance.
func (m *Manager) StopInstanceForAgent(ctx context.Context, tenantID string, agentType store.AgentType, force bool) error {
	return m.stopInstance(ctx, tenantID, agentType, force, 0, false)
}

func (m *Manager) stopInstance(ctx context.Context, tenantID string, agentType store.AgentType, force bool, requireIdle time.Duration, respectCtxDeadline bool) error {
	key := instanceKey(tenantID, agentType)
	for {
		var inst *ActiveInstance
		m.mu.Lock()
		for {
			if stopCh, alreadyStopping := m.stopping[key]; alreadyStopping {
				m.mu.Unlock()
				select {
				case <-stopCh:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if flight, isBooting := m.booting[key]; isBooting {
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
			inst, ok = m.active[key]
			if !ok {
				m.mu.Unlock()
				return nil
			}
			break
		}
		m.mu.Unlock()

		var nextScheduled *time.Time
		probeTimeout := 3 * time.Second
		if respectCtxDeadline {
			if dl, hasDL := ctx.Deadline(); hasDL {
				rem := time.Until(dl)
				if rem <= 0 {
					return ctx.Err()
				}
				if rem/3 < probeTimeout {
					probeTimeout = rem / 3
					if probeTimeout < 200*time.Millisecond {
						probeTimeout = 200 * time.Millisecond
					}
				}
			}
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		status, probeErr := probeGuest(probeCtx, inst.Handle, inst.GatewaySecret)
		cancel()
		if probeErr == nil {
			if status.ActiveTasks && !force {
				m.mu.Lock()
				if cur, still := m.active[key]; still && cur == inst {
					cur.idleProbeFailures = 0
				}
				m.mu.Unlock()
				return ErrActiveTasksBlockStop
			}
			nextScheduled = parseGuestScheduledAt(status.NextScheduledAt)
		}

		m.mu.Lock()
		cur, still := m.active[key]
		if !still {
			if stopCh, isStopping := m.stopping[key]; isStopping {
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
		if cur != inst {
			// Another instance replaced inst while we were probing. For idle reaping, the replacement
			// is newly started so abort; for explicit stop/shutdown, retry against the current instance.
			m.mu.Unlock()
			if requireIdle > 0 {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			continue
		}
		// If fresh traffic or a webhook/schedule awake window arrived while the status probe was in flight, abort idle reaping.
		if requireIdle > 0 && (time.Since(inst.LastTrafficAt) < requireIdle || time.Now().UTC().Before(inst.MinAwakeUntil)) {
			inst.idleProbeFailures = 0
			m.mu.Unlock()
			return nil
		}
		if probeErr != nil && requireIdle > 0 && !force {
			maxFails := idleReapMaxProbeFails
			if maxFails < 1 {
				maxFails = 1
			}
			inst.idleProbeFailures++
			if inst.idleProbeFailures < maxFails {
				fails := inst.idleProbeFailures
				m.mu.Unlock()
				return fmt.Errorf("%w (%d/%d): %v", ErrIdleProbeFailed, fails, maxFails, probeErr)
			}
			m.lastError[key] = fmt.Sprintf("instance failed %d consecutive idle health probes and was stopped (%s)", inst.idleProbeFailures, summarizeProbeError(probeErr))
		} else {
			inst.idleProbeFailures = 0
		}
		lastTrafficAt := inst.LastTrafficAt
		delete(m.active, key)
		stopCh := make(chan struct{})
		m.stopping[key] = stopCh
		m.mu.Unlock()

		defer func() {
			m.mu.Lock()
			delete(m.stopping, key)
			close(stopCh)
			m.mu.Unlock()
		}()

		if probeErr == nil {
			_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
				TenantID:        tenantID,
				AgentType:       key.AgentType,
				State:           store.StateStopping,
				RuntimeID:       inst.Handle.RuntimeID,
				Endpoint:        inst.Handle.Endpoint,
				LastTrafficAt:   lastTrafficAt,
				NextScheduledAt: nextScheduled,
			})
		} else {
			_ = m.store.UpdateInstanceStateForAgent(context.Background(), tenantID, key.AgentType, store.StateStopping, inst.Handle.RuntimeID, inst.Handle.Endpoint, lastTrafficAt)
		}

		m.llmProxy.RevokeInstance(tenantID, string(key.AgentType))
		// During normal HTTP requests, use a detached timeout once committed to stopping so a
		// disconnected caller cannot abort teardown and leave a zombie instance. During server
		// Shutdown(), respect the caller's remaining deadline budget so shutdown finishes on time.
		grace := m.config().StopGracePeriod
		stopTimeout := grace + 10*time.Second
		if stopTimeout < 15*time.Second {
			stopTimeout = 15 * time.Second
		}
		var stopCtx context.Context
		var stopCancel context.CancelFunc
		if respectCtxDeadline {
			if dl, hasDL := ctx.Deadline(); hasDL {
				rem := time.Until(dl)
				if rem <= 0 {
					rem = time.Second
				}
				if rem < stopTimeout {
					stopTimeout = rem
				}
				if grace > stopTimeout/2 {
					grace = stopTimeout / 2
					if grace < time.Second {
						grace = time.Second
					}
				}
			}
			stopCtx, stopCancel = context.WithTimeout(ctx, stopTimeout)
		} else {
			stopCtx, stopCancel = context.WithTimeout(context.Background(), stopTimeout)
		}
		stopErr := m.stopDriverInstance(stopCtx, tenantID, key.AgentType, inst.Handle.RuntimeID, grace)
		stopCancel()
		closeHandleTransport(inst.Handle)

		if probeErr == nil {
			_ = m.store.UpdateInstance(context.Background(), store.InstanceRecord{
				TenantID:        tenantID,
				AgentType:       key.AgentType,
				State:           store.StateStopped,
				LastTrafficAt:   lastTrafficAt,
				NextScheduledAt: nextScheduled,
			})
		} else {
			_ = m.store.UpdateInstanceStateForAgent(context.Background(), tenantID, key.AgentType, store.StateStopped, "", "", lastTrafficAt)
		}
		m.logger.Info("tenant instance stopped", "tenant", tenantID, "agent", key.AgentType, "nextScheduledAt", nextScheduled)
		return stopErr
	}
}

// EvictIfUnhealthy probes inst across multiple bounded retries and, if persistently unreachable,
// cleans up and evicts it from active tracking with a recorded lastError so crashed tenant
// containers/processes recover cleanly without being misreported as idle sleep or killed on a brief stall.
func (m *Manager) EvictIfUnhealthy(tenantID string, inst *ActiveInstance) {
	if inst == nil {
		return
	}
	key := instanceKey(tenantID, inst.AgentType)
	m.mu.Lock()
	if cur, ok := m.active[key]; !ok || cur != inst {
		m.mu.Unlock()
		return
	}
	if _, alreadyProbing := m.evicting[key]; alreadyProbing {
		m.mu.Unlock()
		return
	}
	m.evicting[key] = struct{}{}
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.evicting, key)
		m.mu.Unlock()
	}()

	attempts := evictProbeAttempts
	if attempts < 1 {
		attempts = 1
	}
	timeout := evictProbeTimeout
	if timeout <= 0 {
		timeout = 2500 * time.Millisecond
	}
	var probeErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 && evictProbeRetryDelay > 0 {
			timer := time.NewTimer(evictProbeRetryDelay)
			select {
			case <-timer.C:
			case <-m.shutdownCtx.Done():
				timer.Stop()
				return
			}
		}
		m.mu.Lock()
		cur, still := m.active[key]
		shuttingDown := m.shuttingDown
		m.mu.Unlock()
		if !still || cur != inst || shuttingDown {
			return
		}
		probeCtx, cancel := context.WithTimeout(m.shutdownCtx, timeout)
		status, err := probeGuest(probeCtx, inst.Handle, inst.GatewaySecret)
		cancel()
		if err == nil && status.Ready {
			return
		}
		if m.shutdownCtx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("guest status probe reported ready=false")
		}
		probeErr = err
	}

	m.mu.Lock()
	if cur, ok := m.active[key]; !ok || cur != inst || m.shuttingDown {
		m.mu.Unlock()
		return
	}
	lastTrafficAt := inst.LastTrafficAt
	delete(m.active, key)
	m.lastError[key] = fmt.Sprintf("instance became unreachable and was stopped (%s)", summarizeProbeError(probeErr))
	stopCh := make(chan struct{})
	m.stopping[key] = stopCh
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.stopping, key)
		close(stopCh)
		m.mu.Unlock()
	}()

	m.llmProxy.RevokeInstance(tenantID, string(key.AgentType))
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = m.stopDriverInstance(stopCtx, tenantID, key.AgentType, inst.Handle.RuntimeID, 2*time.Second)
	stopCancel()
	closeHandleTransport(inst.Handle)
	_ = m.store.UpdateInstanceStateForAgent(context.Background(), tenantID, key.AgentType, store.StateStopped, "", "", lastTrafficAt)
	m.logger.Warn("evicted unreachable tenant instance", "tenant", tenantID, "agent", key.AgentType, "runtimeId", inst.Handle.RuntimeID, "probeError", probeErr)
}

// summarizeProbeError produces a sanitized, user-safe failure reason for TenantStatus.LastError
// without leaking internal loopback/container/proxy URLs, IP addresses, or status probe paths.
func summarizeProbeError(err error) string {
	if err == nil {
		return "guest health probe failed"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "health probe timed out"
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "connection refused"):
		return "guest process exited or refused connections"
	case strings.Contains(lower, "connection reset"), strings.Contains(lower, "eof"):
		return "guest connection closed unexpectedly"
	case strings.Contains(lower, "ready=false"):
		return "guest reported not ready"
	case strings.HasPrefix(msg, "status probe returned HTTP "):
		return msg
	default:
		return "guest health probe failed"
	}
}

// WithQuiescedTenant stops tenantID's DSH instance (respecting force) and blocks concurrent wakes while fn runs.
func (m *Manager) WithQuiescedTenant(ctx context.Context, tenantID string, force bool, fn func(volumePath string) error) error {
	return m.WithQuiescedTenantForAgent(ctx, tenantID, store.AgentDSH, force, fn)
}

// WithQuiescedTenantForAgent stops (tenantID, agentType) and blocks concurrent wakes for that engine while fn runs.
func (m *Manager) WithQuiescedTenantForAgent(ctx context.Context, tenantID string, agentType store.AgentType, force bool, fn func(volumePath string) error) error {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return err
	}
	key := instanceKey(tenantID, agentType)

	_, releaseQuiesce, err := m.acquireQuiesce(key)
	if err != nil {
		return err
	}
	defer releaseQuiesce()

	cfg := m.config()
	dshVol, err := m.driver.EnsureVolume(ctx, tenantID, cfg.DefaultDiskQuotaBytes)
	if err != nil {
		return err
	}
	volumePath := dshVol
	if key.AgentType == store.AgentPi || key.AgentType == store.AgentSuperAgent {
		volumePath, err = m.ensureAgentVolume(ctx, tenantID, key.AgentType, cfg.DefaultDiskQuotaBytes)
		if err != nil {
			return err
		}
	}
	if _, err := m.store.EnsureTenantForAgent(ctx, store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         m.driver.Name(),
		VolumePath:     dshVol,
		DiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
		LLMTokenQuota:  cfg.DefaultLLMTokenQuota,
	}, key.AgentType); err != nil {
		return err
	}

	if err := m.StopInstanceForAgent(ctx, tenantID, key.AgentType, force); err != nil {
		return err
	}
	return fn(volumePath)
}

func (m *Manager) acquireQuiesce(key store.InstanceKey) (*quiesceEntry, func(), error) {
	m.mu.Lock()
	if _, busy := m.quiesced[key]; busy {
		m.mu.Unlock()
		return nil, nil, ErrTenantMaintenanceBusy
	}
	qEntry := &quiesceEntry{done: make(chan struct{})}
	m.quiesced[key] = qEntry
	m.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.quiesced, key)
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

// resolveOwnerDisplayName sanitizes a user's optional display name for Pi Roam's owner profile,
// falling back to tenantID when empty or composed solely of control/whitespace characters.
func resolveOwnerDisplayName(displayName, tenantID string) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range strings.TrimSpace(displayName) {
		if r < 0x20 || r == 0x7f {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r == ' ' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return tenantID
	}
	return cleaned
}
