package orchestrator

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// isTenantOwnerActive returns false only when a persisted user record exists for tenantID and is not active.
// Tenants without a matching user row (e.g. legacy or test tenants) are treated as active.
func (m *Manager) isTenantOwnerActive(ctx context.Context, tenantID string) bool {
	if m.store == nil {
		return true
	}
	userRec, err := m.store.GetUser(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil {
		return false
	}
	return userRec.Status == store.UserActive
}

// RestoreKeepAliveSuperAgents boots all Super-agent instances marked keep_alive=true after control-plane startup.
func (m *Manager) RestoreKeepAliveSuperAgents(ctx context.Context) {
	if !m.SuperAgentAvailable() || m.store == nil || m.driver == nil {
		return
	}
	tenants, err := m.store.ListKeepAliveSuperAgentTenants(ctx)
	if err != nil {
		m.logger.Warn("superagent-restore: list keep-alive tenants failed", "error", err)
		return
	}
	cfg := m.config()
	for _, tid := range tenants {
		if !m.isTenantOwnerActive(ctx, tid) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case m.schedSem <- struct{}{}:
		}
		go func(tenantID string) {
			defer func() { <-m.schedSem }()
			bootCtx, cancel := context.WithTimeout(ctx, cfg.BootTimeout)
			defer cancel()
			m.logger.Info("superagent-restore: starting keep-alive super-agent instance", "tenant", tenantID)
			if _, err := m.EnsureRunningForAgent(bootCtx, tenantID, store.AgentSuperAgent); err != nil {
				m.logger.Warn("superagent-restore: failed to restore keep-alive super-agent", "tenant", tenantID, "error", err)
			}
		}(tid)
	}
}

// WakeSuperAgentFromWebhook records an accepted webhook event and ensures the tenant's Super-agent
// instance is awake (or waking asynchronously) for at least SuperAgentWebhookMinAwake.
// Returns the current coarse state ("running" or "waking") immediately so webhook handlers never hit caller timeouts.
func (m *Manager) WakeSuperAgentFromWebhook(ctx context.Context, tenantID, source, eventType string) (string, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return "", err
	}
	if !m.SuperAgentAvailable() {
		return "", ErrSuperAgentDisabled
	}
	if !m.isTenantOwnerActive(ctx, tenantID) {
		return "", errors.New("tenant owner account is disabled")
	}
	cfg := m.config()
	minAwake := cfg.SuperAgentWebhookMinAwake
	if minAwake <= 0 {
		minAwake = 5 * time.Minute
	}
	now := time.Now().UTC()

	key := instanceKey(tenantID, store.AgentSuperAgent)
	m.mu.Lock()
	if m.shuttingDown {
		m.mu.Unlock()
		return "", errors.New("orchestrator is shutting down")
	}
	if qEntry, isQuiesced := m.quiesced[key]; isQuiesced && qEntry.deleted {
		m.mu.Unlock()
		return "", ErrTenantDeleted
	}
	if inst, ok := m.active[key]; ok {
		inst.LastTrafficAt = now
		until := now.Add(minAwake)
		if until.After(inst.MinAwakeUntil) {
			inst.MinAwakeUntil = until
		}
		m.mu.Unlock()
		if m.store != nil {
			_ = m.store.TouchSuperAgentWebhook(ctx, tenantID, source, eventType, now)
		}
		return "running", nil
	}
	if flight, booting := m.booting[key]; booting {
		if minAwake > flight.minAwake {
			flight.minAwake = minAwake
		}
		m.mu.Unlock()
		if m.store != nil {
			_ = m.store.TouchSuperAgentWebhook(ctx, tenantID, source, eventType, now)
		}
		return "waking", nil
	}
	if _, pending := m.wakePending[key]; pending {
		m.mu.Unlock()
		if m.store != nil {
			_ = m.store.TouchSuperAgentWebhook(ctx, tenantID, source, eventType, now)
		}
		return "waking", nil
	}
	maxRunning := cfg.MaxRunningInstances
	if maxRunning > 0 && len(m.active)+len(m.booting)+len(m.wakePending) >= maxRunning {
		m.mu.Unlock()
		return "", ErrMaxRunningInstancesReached
	}
	delete(m.lastError, key)
	m.wakePending[key] = struct{}{}
	m.mu.Unlock()

	if m.store != nil {
		_ = m.store.TouchSuperAgentWebhook(ctx, tenantID, source, eventType, now)
	}

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.wakePending, key)
			m.mu.Unlock()
		}()
		wakeCtx, cancel := context.WithTimeout(m.shutdownCtx, cfg.BootTimeout)
		defer cancel()
		if _, err := m.ensureRunningWithAwakeWindow(wakeCtx, tenantID, store.AgentSuperAgent, minAwake); err != nil {
			m.logger.Warn("superagent-webhook: async wake failed", "tenant", tenantID, "source", source, "event", eventType, "error", err)
		}
	}()
	return "waking", nil
}

// GetSuperAgentSettings returns a tenant's persisted Super-agent lifecycle and webhook settings.
func (m *Manager) GetSuperAgentSettings(ctx context.Context, tenantID string) (store.SuperAgentSettingsRecord, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return store.SuperAgentSettingsRecord{}, err
	}
	return m.store.GetSuperAgentSettings(ctx, tenantID)
}

// UpdateSuperAgentSettings validates keep-alive limits atomically, persists settings, and optionally starts the instance when keep_alive is enabled.
func (m *Manager) UpdateSuperAgentSettings(ctx context.Context, rec store.SuperAgentSettingsRecord, startIfKeepAlive bool) (store.SuperAgentSettingsRecord, error) {
	if err := auth.ValidateTenantID(rec.TenantID); err != nil {
		return store.SuperAgentSettingsRecord{}, err
	}
	if _, err := m.store.GetTenant(ctx, rec.TenantID); err != nil {
		return store.SuperAgentSettingsRecord{}, err
	}
	cfg := m.config()
	saved, err := m.store.UpsertSuperAgentSettingsWithKeepAliveLimit(ctx, rec, cfg.SuperAgentMaxKeepAlive)
	if err != nil {
		if errors.Is(err, store.ErrKeepAliveLimitReached) {
			return store.SuperAgentSettingsRecord{}, fmt.Errorf("%w: %v", ErrSuperAgentKeepAliveLimitReached, err)
		}
		return store.SuperAgentSettingsRecord{}, err
	}
	if saved.KeepAlive && startIfKeepAlive && m.SuperAgentAvailable() && m.isTenantOwnerActive(ctx, saved.TenantID) {
		m.StartWakeAsyncForAgent(saved.TenantID, store.AgentSuperAgent)
	}
	return saved, nil
}

// ListSuperAgentCollaborators returns all collaborators configured for tenantID's Super-agent panel.
func (m *Manager) ListSuperAgentCollaborators(ctx context.Context, tenantID string) ([]store.SuperAgentCollaboratorRecord, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return nil, err
	}
	return m.store.ListSuperAgentCollaborators(ctx, tenantID)
}

// UpsertSuperAgentCollaborator validates target username, saves the role grant, and revokes any stale in-guest Peer
// so role upgrades/downgrades take effect immediately on live sessions.
func (m *Manager) UpsertSuperAgentCollaborator(ctx context.Context, tenantID, username string, role store.SuperAgentCollaboratorRole, addedBy string) (store.SuperAgentCollaboratorRecord, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return store.SuperAgentCollaboratorRecord{}, err
	}
	username = strings.ToLower(strings.TrimSpace(username))
	if err := auth.ValidateTenantID(username); err != nil {
		return store.SuperAgentCollaboratorRecord{}, fmt.Errorf("invalid collaborator username: %w", err)
	}
	if username == tenantID {
		return store.SuperAgentCollaboratorRecord{}, errors.New("tenant owner cannot be added as a collaborator")
	}
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return store.SuperAgentCollaboratorRecord{}, err
	}
	userRec, err := m.store.GetUser(ctx, username)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.SuperAgentCollaboratorRecord{}, fmt.Errorf("user %q does not exist", username)
		}
		return store.SuperAgentCollaboratorRecord{}, err
	}
	if userRec.Status != store.UserActive {
		return store.SuperAgentCollaboratorRecord{}, fmt.Errorf("user %q is disabled", username)
	}
	saved, err := m.store.UpsertSuperAgentCollaborator(ctx, tenantID, username, role, addedBy)
	if err != nil {
		return store.SuperAgentCollaboratorRecord{}, err
	}
	m.RevokeCollaboratorPeer(ctx, tenantID, username)
	return saved, nil
}

// RemoveSuperAgentCollaborator deletes a collaborator grant and immediately revokes any active in-guest Peer.
func (m *Manager) RemoveSuperAgentCollaborator(ctx context.Context, tenantID, username string) (bool, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return false, err
	}
	username = strings.ToLower(strings.TrimSpace(username))
	if err := auth.ValidateTenantID(username); err != nil {
		return false, fmt.Errorf("invalid collaborator username: %w", err)
	}
	removed, err := m.store.RemoveSuperAgentCollaborator(ctx, tenantID, username)
	if err != nil {
		return false, err
	}
	if removed {
		m.RevokeCollaboratorPeer(ctx, tenantID, username)
	}
	return removed, nil
}

// GetSuperAgentCollaboratorRole resolves whether username has collaborator access to tenantID's Super-agent.
func (m *Manager) GetSuperAgentCollaboratorRole(ctx context.Context, tenantID, username string) (store.SuperAgentCollaboratorRole, bool, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return "", false, nil
	}
	if !m.isTenantOwnerActive(ctx, tenantID) {
		return "", false, nil
	}
	return m.store.GetSuperAgentCollaboratorRole(ctx, tenantID, username)
}

// ListSharedSuperAgentsForUser lists all Super-agent instances shared with username.
func (m *Manager) ListSharedSuperAgentsForUser(ctx context.Context, username string) ([]store.SharedSuperAgentSummary, error) {
	items, err := m.store.ListSharedSuperAgentsForUser(ctx, username)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	for i := range items {
		key := instanceKey(items[i].TenantID, store.AgentSuperAgent)
		if _, stopping := m.stopping[key]; stopping {
			items[i].State = store.StateStopping
		} else if _, booting := m.booting[key]; booting {
			items[i].State = store.StateStarting
		} else if _, active := m.active[key]; active {
			items[i].State = store.StateRunning
		}
	}
	m.mu.Unlock()
	return items, nil
}

// RevokeCollaboratorEverywhere revokes live collaborator peers for actor across all running Super-agents
// where actor is listed as a collaborator (e.g., when an admin disables the user).
func (m *Manager) RevokeCollaboratorEverywhere(ctx context.Context, actor string) {
	if m.store == nil || strings.TrimSpace(actor) == "" {
		return
	}
	tenants, err := m.store.ListTenantsForSuperAgentCollaborator(ctx, strings.ToLower(strings.TrimSpace(actor)))
	if err != nil {
		m.logger.Warn("superagent: list tenants for collaborator revocation failed", "actor", actor, "error", err)
		return
	}
	for _, tid := range tenants {
		m.RevokeCollaboratorPeer(ctx, tid, actor)
	}
}

// RevokeCollaboratorPeer sends a best-effort secret-authenticated POST /_dsh_cloud/peers/revoke
// to a running Super-agent container so removed/downgraded collaborators lose live Peer access immediately.
func (m *Manager) RevokeCollaboratorPeer(ctx context.Context, tenantID, actor string) {
	inst, ok := m.GetRunningForAgent(tenantID, store.AgentSuperAgent)
	if !ok || inst == nil || inst.Handle == nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	payload, _ := json.Marshal(map[string]string{"actor": actor})
	targetURL := strings.TrimRight(inst.Handle.Endpoint, "/") + GuestPeerRevokePath
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(GatewaySecretHeader, inst.GatewaySecret)
	if inst.Handle.UpstreamHost != "" {
		req.Host = inst.Handle.UpstreamHost
	}
	client := &http.Client{Transport: inst.Handle.Transport, Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		m.logger.Warn("superagent: revoke collaborator peer request failed", "tenant", tenantID, "actor", actor, "error", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		m.logger.Warn("superagent: revoke collaborator peer returned error", "tenant", tenantID, "actor", actor, "status", resp.StatusCode)
	}
}
