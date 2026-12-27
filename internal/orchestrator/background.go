package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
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

	for _, inst := range candidates {
		err := m.stopInstance(ctx, inst.TenantID, inst.AgentType, false, idleTimeout)
		if errors.Is(err, ErrActiveTasksBlockStop) {
			m.logger.Debug("reaper: deferring stop because guest reports activeTasks", "tenant", inst.TenantID, "agent", inst.AgentType)
		} else if err != nil {
			m.logger.Warn("reaper: stop idle instance failed", "tenant", inst.TenantID, "agent", inst.AgentType, "error", err)
		}
	}
}

// WakeDueSchedulesOnce checks SQLite for stopped instances whose nextScheduledAt is within ScheduleWakeLead.
func (m *Manager) WakeDueSchedulesOnce(ctx context.Context) {
	cfg := m.config()
	cutoff := time.Now().UTC().Add(cfg.ScheduleWakeLead)
	due, err := m.store.ListDueScheduledInstances(ctx, cutoff)
	if err != nil {
		m.logger.Warn("schedule-wake: query due instances failed", "error", err)
		return
	}
	for _, k := range due {
		m.logger.Info("schedule-wake: waking instance for due schedule", "tenant", k.TenantID, "agent", k.AgentType)
		go func(key store.InstanceKey) {
			wakeCtx, cancel := context.WithTimeout(ctx, cfg.BootTimeout)
			defer cancel()
			if _, err := m.ensureRunningWithAwakeWindow(wakeCtx, key.TenantID, key.AgentType, cfg.ScheduleMinAwake); err != nil {
				m.logger.Warn("schedule-wake: failed to wake instance", "tenant", key.TenantID, "agent", key.AgentType, "error", err)
			}
		}(k)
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
