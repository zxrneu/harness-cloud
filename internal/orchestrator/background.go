package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// ReapIdleOnce checks all running instances across all agent types and stops any that are idle with no active tasks.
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

	if len(candidates) == 0 {
		return
	}
	// Filter out Super-agent instances configured with keep_alive=true while Super-agent is available.
	// On transient DB errors, fail closed (skip reaping) so keep-alive instances are never accidentally stopped.
	filtered := candidates[:0]
	saAvailable := m.SuperAgentAvailable()
	for _, inst := range candidates {
		if inst.AgentType == store.AgentSuperAgent && saAvailable && m.store != nil {
			saSettings, err := m.store.GetSuperAgentSettings(ctx, inst.TenantID)
			if err != nil {
				m.logger.Warn("reaper: failed to read superagent settings; deferring stop", "tenant", inst.TenantID, "error", err)
				continue
			}
			if saSettings.KeepAlive {
				continue
			}
		}
		filtered = append(filtered, inst)
	}
	candidates = filtered
	if len(candidates) == 0 {
		return
	}
	const maxReapConcurrency = 4
	sem := make(chan struct{}, maxReapConcurrency)
	var wg sync.WaitGroup
	for _, inst := range candidates {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(target *ActiveInstance) {
			defer wg.Done()
			defer func() { <-sem }()
			err := m.stopInstance(ctx, target.TenantID, target.AgentType, false, idleTimeout, false)
			if errors.Is(err, ErrActiveTasksBlockStop) {
				m.logger.Debug("reaper: deferring stop because guest reports activeTasks", "tenant", target.TenantID, "agent", target.AgentType)
			} else if errors.Is(err, ErrIdleProbeFailed) {
				m.logger.Warn("reaper: deferring stop because guest status probe failed", "tenant", target.TenantID, "agent", target.AgentType, "error", err)
			} else if err != nil {
				m.logger.Warn("reaper: stop idle instance failed", "tenant", target.TenantID, "agent", target.AgentType, "error", err)
			}
		}(inst)
	}
	wg.Wait()
}

func scheduleBackoffDuration(failures int) time.Duration {
	switch failures {
	case 1:
		return 30 * time.Second
	case 2:
		return 1 * time.Minute
	case 3:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

// WakeDueSchedulesOnce checks SQLite for stopped instances whose nextScheduledAt is within ScheduleWakeLead.
func (m *Manager) WakeDueSchedulesOnce(ctx context.Context) {
	cfg := m.config()
	now := time.Now().UTC()
	cutoff := now.Add(cfg.ScheduleWakeLead)
	due, err := m.store.ListDueScheduledInstances(ctx, cutoff)
	if err != nil {
		m.logger.Warn("schedule-wake: query due instances failed", "error", err)
		return
	}
	for _, k := range due {
		key := instanceKey(k.TenantID, k.AgentType)
		m.mu.Lock()
		if m.shuttingDown {
			m.mu.Unlock()
			return
		}
		if _, active := m.active[key]; active {
			m.mu.Unlock()
			continue
		}
		if _, booting := m.booting[key]; booting {
			m.mu.Unlock()
			continue
		}
		if _, stopping := m.stopping[key]; stopping {
			m.mu.Unlock()
			continue
		}
		if _, quiesced := m.quiesced[key]; quiesced {
			m.mu.Unlock()
			continue
		}
		if bo, hasBackoff := m.schedBackoff[key]; hasBackoff && now.Before(bo.nextRetryAt) {
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()

		select {
		case m.schedSem <- struct{}{}:
		default:
			// Concurrency budget full; remaining due tenants will be picked up on the next tick.
			return
		}

		m.logger.Info("schedule-wake: waking instance for due schedule", "tenant", key.TenantID, "agent", key.AgentType)
		go func(target store.InstanceKey) {
			defer func() { <-m.schedSem }()
			wakeCtx, cancel := context.WithTimeout(ctx, cfg.BootTimeout)
			defer cancel()
			if _, err := m.ensureRunningWithAwakeWindow(wakeCtx, target.TenantID, target.AgentType, cfg.ScheduleMinAwake); err != nil {
				m.mu.Lock()
				st := m.schedBackoff[target]
				st.failures++
				delay := scheduleBackoffDuration(st.failures)
				st.nextRetryAt = time.Now().UTC().Add(delay)
				m.schedBackoff[target] = st
				m.mu.Unlock()
				m.logger.Warn("schedule-wake: failed to wake instance", "tenant", target.TenantID, "agent", target.AgentType, "failures", st.failures, "backoff", delay, "error", err)
				return
			}
			m.mu.Lock()
			delete(m.schedBackoff, target)
			m.mu.Unlock()
		}(key)
	}
}

// ReconcileKeepAliveSuperAgentsOnce ensures stopped keep_alive=true Super-agents are restarted with backoff.
func (m *Manager) ReconcileKeepAliveSuperAgentsOnce(ctx context.Context) {
	if !m.SuperAgentAvailable() || m.store == nil || m.driver == nil {
		return
	}
	tenants, err := m.store.ListKeepAliveSuperAgentTenants(ctx)
	if err != nil {
		m.logger.Warn("superagent-keepalive: list keep-alive tenants failed", "error", err)
		return
	}
	cfg := m.config()
	now := time.Now().UTC()
	for _, tid := range tenants {
		if !m.isTenantOwnerActive(ctx, tid) {
			continue
		}
		key := instanceKey(tid, store.AgentSuperAgent)
		m.mu.Lock()
		if m.shuttingDown {
			m.mu.Unlock()
			return
		}
		if _, active := m.active[key]; active {
			m.mu.Unlock()
			continue
		}
		if _, booting := m.booting[key]; booting {
			m.mu.Unlock()
			continue
		}
		if _, stopping := m.stopping[key]; stopping {
			m.mu.Unlock()
			continue
		}
		if _, quiesced := m.quiesced[key]; quiesced {
			m.mu.Unlock()
			continue
		}
		if _, pending := m.wakePending[key]; pending {
			m.mu.Unlock()
			continue
		}
		if bo, hasBackoff := m.schedBackoff[key]; hasBackoff && now.Before(bo.nextRetryAt) {
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()

		select {
		case m.schedSem <- struct{}{}:
		default:
			return
		}
		go func(target store.InstanceKey) {
			defer func() { <-m.schedSem }()
			bootCtx, cancel := context.WithTimeout(ctx, cfg.BootTimeout)
			defer cancel()
			if _, err := m.EnsureRunningForAgent(bootCtx, target.TenantID, target.AgentType); err != nil {
				m.mu.Lock()
				st := m.schedBackoff[target]
				st.failures++
				delay := scheduleBackoffDuration(st.failures)
				st.nextRetryAt = time.Now().UTC().Add(delay)
				m.schedBackoff[target] = st
				m.mu.Unlock()
				m.logger.Warn("superagent-keepalive: reconcile start failed", "tenant", target.TenantID, "failures", st.failures, "backoff", delay, "error", err)
				return
			}
			m.mu.Lock()
			delete(m.schedBackoff, target)
			m.mu.Unlock()
		}(key)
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
			m.ReconcileKeepAliveSuperAgentsOnce(ctx)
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

func parseGuestScheduledAt(raw *string) *time.Time {
	if raw == nil || *raw == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339Nano, *raw); err == nil {
		return &t
	}
	if t, err := time.Parse(time.RFC3339, *raw); err == nil {
		return &t
	}
	return nil
}
