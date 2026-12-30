package orchestrator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// ErrTenantAlreadyExists is returned when provisioning a tenant ID that already exists in SQLite.
var ErrTenantAlreadyExists = errors.New("tenant already exists")

// ErrTenantMaintenanceBusy is returned when another maintenance/delete operation holds the quiesce lock.
var ErrTenantMaintenanceBusy = errors.New("tenant maintenance operation already in progress")

// AdminInstanceView merges durable SQLite tenant/instance metadata with live runtime state and guest telemetry.
type AdminInstanceView struct {
	TenantID          string              `json:"tenantId"`
	AgentType         store.AgentType     `json:"agentType"`
	State             store.InstanceState `json:"state"`
	Driver            string              `json:"driver"`
	NodeID            string              `json:"nodeId"`
	RuntimeID         string              `json:"runtimeId,omitempty"`
	Endpoint          string              `json:"endpoint,omitempty"`
	VolumePath        string              `json:"volumePath"`
	DiskQuotaBytes    int64               `json:"diskQuotaBytes"`
	LLMTokenQuota     int64               `json:"llmTokenQuota"`
	LLMTokensUsed     int64               `json:"llmTokensUsed"`
	StartedAt         *time.Time          `json:"startedAt,omitempty"`
	LastTrafficAt     time.Time           `json:"lastTrafficAt"`
	MinAwakeUntil     *time.Time          `json:"minAwakeUntil,omitempty"`
	NextScheduledAt   *time.Time          `json:"nextScheduledAt,omitempty"`
	CreatedAt         time.Time           `json:"createdAt"`
	UpdatedAt         time.Time           `json:"updatedAt"`
	ActiveTasks       bool                `json:"activeTasks"`
	Activity          *GuestActivity      `json:"activity,omitempty"`
	ProbeOK           *bool               `json:"probeOk,omitempty"`
	Quiesced          bool                `json:"quiesced,omitempty"`
	KeepAlive         bool                `json:"keepAlive,omitempty"`
	WebhookEnabled    bool                `json:"webhookEnabled,omitempty"`
	LastWebhookAt     *time.Time          `json:"lastWebhookAt,omitempty"`
	CollaboratorCount int                 `json:"collaboratorCount,omitempty"`
	LastError         string              `json:"lastError,omitempty"`
}

// DiskUsageView reports on-demand disk consumption for a tenant's persistent volume.
type DiskUsageView struct {
	TenantID   string    `json:"tenantId"`
	AgentType  string    `json:"agentType,omitempty"`
	VolumePath string    `json:"volumePath"`
	UsedBytes  int64     `json:"usedBytes"`
	FileCount  int       `json:"fileCount"`
	QuotaBytes int64     `json:"quotaBytes"`
	Exists     bool      `json:"exists"`
	ComputedAt time.Time `json:"computedAt"`
}

// InstanceLogsView reports recent stdout/stderr logs fetched from a tenant's runtime driver.
type InstanceLogsView struct {
	TenantID  string              `json:"tenantId"`
	AgentType store.AgentType     `json:"agentType"`
	Driver    string              `json:"driver"`
	State     store.InstanceState `json:"state"`
	Supported bool                `json:"supported"`
	Tail      int                 `json:"tail"`
	Logs      string              `json:"logs"`
	Message   string              `json:"message,omitempty"`
}

// DriverName returns the configured runtime driver name (or config.Driver if driver is nil).
func (m *Manager) DriverName() string {
	if m.driver != nil {
		return m.driver.Name()
	}
	return m.config().Driver
}

// ConfigSnapshot returns a point-in-time copy of the manager's active configuration.
func (m *Manager) ConfigSnapshot() config.Config {
	return m.config()
}

type liveProbeTarget struct {
	index  int
	handle *runtime.InstanceHandle
	secret string
}

// ListInstances returns all persisted tenant instances across agent types merged with live runtime state.
func (m *Manager) ListInstances(ctx context.Context) ([]AdminInstanceView, error) {
	records, err := m.store.ListTenantInstances(ctx)
	if err != nil {
		return nil, err
	}

	views := make([]AdminInstanceView, len(records))
	targets := make([]liveProbeTarget, 0)
	saSettingsByTenant, _ := m.store.ListAllSuperAgentSettings(ctx)
	saCollabCounts, _ := m.store.CountSuperAgentCollaboratorsByTenant(ctx)

	m.mu.Lock()
	for i, rec := range records {
		view, target := m.buildAdminViewLocked(rec)
		if view.AgentType == store.AgentSuperAgent {
			if st, ok := saSettingsByTenant[view.TenantID]; ok {
				view.KeepAlive = st.KeepAlive
				view.WebhookEnabled = st.WebhookEnabled
				view.LastWebhookAt = st.LastWebhookAt
			}
			view.CollaboratorCount = saCollabCounts[view.TenantID]
		}
		views[i] = view
		if target != nil {
			target.index = i
			targets = append(targets, *target)
		}
	}
	m.mu.Unlock()

	if len(targets) > 0 {
		const maxProbeConcurrency = 8
		sem := make(chan struct{}, maxProbeConcurrency)
		var wg sync.WaitGroup
		for _, t := range targets {
			wg.Add(1)
			go func(target liveProbeTarget) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				gs, pErr := probeGuest(probeCtx, target.handle, target.secret)
				cancel()
				applyProbeToView(&views[target.index], gs, pErr)
			}(t)
		}
		wg.Wait()
	}

	return views, nil
}

// GetInstanceDetail returns one existing tenant's DSH admin view without side-effect creation.
func (m *Manager) GetInstanceDetail(ctx context.Context, tenantID string) (AdminInstanceView, error) {
	return m.GetInstanceDetailForAgent(ctx, tenantID, store.AgentDSH)
}

// GetInstanceDetailForAgent returns one existing tenant's admin view for agentType.
func (m *Manager) GetInstanceDetailForAgent(ctx context.Context, tenantID string, agentType store.AgentType) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	rec, err := m.store.GetTenantInstanceForAgent(ctx, tenantID, agent)
	if err != nil {
		return AdminInstanceView{}, err
	}

	m.mu.Lock()
	view, target := m.buildAdminViewLocked(rec)
	m.mu.Unlock()
	if agent == store.AgentSuperAgent {
		if st, sErr := m.store.GetSuperAgentSettings(ctx, tenantID); sErr == nil {
			view.KeepAlive = st.KeepAlive
			view.WebhookEnabled = st.WebhookEnabled
			view.LastWebhookAt = st.LastWebhookAt
		}
		if collabs, cErr := m.store.ListSuperAgentCollaborators(ctx, tenantID); cErr == nil {
			view.CollaboratorCount = len(collabs)
		}
	}

	if target != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		gs, pErr := probeGuest(probeCtx, target.handle, target.secret)
		cancel()
		applyProbeToView(&view, gs, pErr)
	}
	return view, nil
}

// PrepareTenantRecord ensures the tenant volume exists and returns a populated TenantRecord
// using effective default quotas unless explicitly overridden.
func (m *Manager) PrepareTenantRecord(ctx context.Context, tenantID string, llmTokenQuota, diskQuotaBytes *int64) (store.TenantRecord, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return store.TenantRecord{}, err
	}
	if llmTokenQuota != nil && *llmTokenQuota < 0 {
		return store.TenantRecord{}, errors.New("llmTokenQuota must be >= 0")
	}
	if diskQuotaBytes != nil && *diskQuotaBytes < 0 {
		return store.TenantRecord{}, errors.New("diskQuotaBytes must be >= 0")
	}

	cfg := m.config()
	effTokenQuota := cfg.DefaultLLMTokenQuota
	if llmTokenQuota != nil {
		effTokenQuota = *llmTokenQuota
	}
	effDiskQuota := cfg.DefaultDiskQuotaBytes
	if diskQuotaBytes != nil {
		effDiskQuota = *diskQuotaBytes
	}

	var volumePath string
	driverName := m.DriverName()
	if m.driver != nil {
		var err error
		volumePath, err = m.driver.EnsureVolume(ctx, tenantID, effDiskQuota)
		if err != nil {
			return store.TenantRecord{}, err
		}
	} else {
		volumePath = filepath.Join(cfg.DataDir, "tenants", tenantID, "home")
		if err := os.MkdirAll(filepath.Join(volumePath, ".dsh"), 0o700); err != nil {
			return store.TenantRecord{}, fmt.Errorf("orchestrator: ensure tenant dir: %w", err)
		}
	}

	return store.TenantRecord{
		TenantID:       tenantID,
		NodeID:         cfg.NodeID,
		Driver:         driverName,
		VolumePath:     volumePath,
		DiskQuotaBytes: effDiskQuota,
		LLMTokenQuota:  effTokenQuota,
	}, nil
}

// ProvisionTenant pre-creates a new tenant volume and DSH SQLite record, optionally starting the instance immediately.
func (m *Manager) ProvisionTenant(ctx context.Context, tenantID string, llmTokenQuota, diskQuotaBytes *int64, startNow bool) (AdminInstanceView, error) {
	return m.ProvisionTenantForAgent(ctx, tenantID, store.AgentDSH, llmTokenQuota, diskQuotaBytes, startNow)
}

// ProvisionTenantForAgent pre-creates a tenant (or adds an agent instance row for an existing tenant when agentType == pi),
// optionally starting the instance immediately.
func (m *Manager) ProvisionTenantForAgent(ctx context.Context, tenantID string, agentType store.AgentType, llmTokenQuota, diskQuotaBytes *int64, startNow bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if agent == store.AgentPi {
		cfg := m.config()
		if !cfg.PiEnabled {
			return AdminInstanceView{}, ErrPiDisabled
		}
		if m.driver != nil && !m.driverSupportsAgent(store.AgentPi) {
			return AdminInstanceView{}, ErrPiUnsupportedByDriver
		}
	}
	if agent == store.AgentSuperAgent {
		cfg := m.config()
		if !cfg.SuperAgentEnabled {
			return AdminInstanceView{}, ErrSuperAgentDisabled
		}
		if m.driver != nil && !m.driverSupportsAgent(store.AgentSuperAgent) {
			return AdminInstanceView{}, ErrSuperAgentUnsupportedByDriver
		}
	}

	tenantExists := false
	existingTenant, err := m.store.GetTenant(ctx, tenantID)
	if err == nil {
		tenantExists = true
		if _, instErr := m.store.GetInstanceForAgent(ctx, tenantID, agent); instErr == nil {
			return AdminInstanceView{}, ErrTenantAlreadyExists
		} else if !errors.Is(instErr, sql.ErrNoRows) {
			return AdminInstanceView{}, instErr
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return AdminInstanceView{}, err
	}

	if tenantExists {
		if (agent == store.AgentPi || agent == store.AgentSuperAgent) && m.driver != nil {
			if _, err := m.ensureAgentVolume(ctx, tenantID, agent, existingTenant.DiskQuotaBytes); err != nil {
				return AdminInstanceView{}, err
			}
		}
		if err := m.store.EnsureInstance(ctx, tenantID, agent); err != nil {
			return AdminInstanceView{}, err
		}
	} else {
		tenantRec, err := m.PrepareTenantRecord(ctx, tenantID, llmTokenQuota, diskQuotaBytes)
		if err != nil {
			return AdminInstanceView{}, err
		}
		if (agent == store.AgentPi || agent == store.AgentSuperAgent) && m.driver != nil {
			if _, err := m.ensureAgentVolume(ctx, tenantID, agent, tenantRec.DiskQuotaBytes); err != nil {
				return AdminInstanceView{}, err
			}
		}

		if _, err := m.store.CreateTenantForAgent(ctx, tenantRec, agent); err != nil {
			if errors.Is(err, store.ErrTenantAlreadyExists) {
				return AdminInstanceView{}, ErrTenantAlreadyExists
			}
			return AdminInstanceView{}, err
		}
	}

	if startNow {
		if m.driver == nil {
			return AdminInstanceView{}, errors.New("tenant created, but runtime driver is not configured")
		}
		if _, err := m.EnsureRunningForAgent(ctx, tenantID, agent); err != nil {
			return AdminInstanceView{}, fmt.Errorf("tenant created, but failed to start: %w", err)
		}
	}

	return m.GetInstanceDetailForAgent(ctx, tenantID, agent)
}

// StartExistingInstance wakes an already-registered tenant's DSH instance.
func (m *Manager) StartExistingInstance(ctx context.Context, tenantID string) (AdminInstanceView, error) {
	return m.StartExistingInstanceForAgent(ctx, tenantID, store.AgentDSH)
}

// StartExistingInstanceForAgent wakes an already-registered tenant's instance for agentType.
func (m *Manager) StartExistingInstanceForAgent(ctx context.Context, tenantID string, agentType store.AgentType) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if m.driver == nil {
		return AdminInstanceView{}, errors.New("runtime driver is not configured")
	}
	if _, err := m.EnsureRunningForAgent(ctx, tenantID, agent); err != nil {
		return AdminInstanceView{}, err
	}
	return m.GetInstanceDetailForAgent(ctx, tenantID, agent)
}

// StopExistingInstance stops an already-registered tenant's DSH instance.
func (m *Manager) StopExistingInstance(ctx context.Context, tenantID string, force bool) (AdminInstanceView, error) {
	return m.StopExistingInstanceForAgent(ctx, tenantID, store.AgentDSH, force)
}

// StopExistingInstanceForAgent stops an already-registered tenant's instance for agentType.
func (m *Manager) StopExistingInstanceForAgent(ctx context.Context, tenantID string, agentType store.AgentType, force bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if err := m.StopInstanceForAgent(ctx, tenantID, agent, force); err != nil {
		return AdminInstanceView{}, err
	}
	return m.GetInstanceDetailForAgent(ctx, tenantID, agent)
}

// RestartInstance gracefully (or forcibly) restarts an existing tenant's DSH instance.
func (m *Manager) RestartInstance(ctx context.Context, tenantID string, force bool) (AdminInstanceView, error) {
	return m.RestartInstanceForAgent(ctx, tenantID, store.AgentDSH, force)
}

// RestartInstanceForAgent gracefully (or forcibly) restarts an existing tenant's instance for agentType.
func (m *Manager) RestartInstanceForAgent(ctx context.Context, tenantID string, agentType store.AgentType, force bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if m.driver == nil {
		return AdminInstanceView{}, errors.New("runtime driver is not configured")
	}
	if err := m.StopInstanceForAgent(ctx, tenantID, agent, force); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.EnsureRunningForAgent(ctx, tenantID, agent); err != nil {
		return AdminInstanceView{}, err
	}
	return m.GetInstanceDetailForAgent(ctx, tenantID, agent)
}

// UpdateTenantQuotas updates per-tenant LLM token/disk quotas and optionally resets cumulative token usage.
func (m *Manager) UpdateTenantQuotas(ctx context.Context, tenantID string, llmTokenQuota, diskQuotaBytes *int64, resetUsedTokens bool) (AdminInstanceView, error) {
	return m.UpdateTenantQuotasForAgent(ctx, tenantID, store.AgentDSH, llmTokenQuota, diskQuotaBytes, resetUsedTokens)
}

// UpdateTenantQuotasForAgent updates shared per-tenant quotas and returns the refreshed instance view
// for agentType (falling back to the other agent if the requested instance row does not exist).
func (m *Manager) UpdateTenantQuotasForAgent(ctx context.Context, tenantID string, agentType store.AgentType, llmTokenQuota, diskQuotaBytes *int64, resetUsedTokens bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.store.UpdateTenantQuotas(ctx, tenantID, llmTokenQuota, diskQuotaBytes, resetUsedTokens); err != nil {
		return AdminInstanceView{}, err
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if _, instErr := m.store.GetInstanceForAgent(ctx, tenantID, agent); errors.Is(instErr, sql.ErrNoRows) {
		for _, alt := range []store.AgentType{store.AgentDSH, store.AgentPi, store.AgentSuperAgent} {
			if alt == agent {
				continue
			}
			if _, altErr := m.store.GetInstanceForAgent(ctx, tenantID, alt); altErr == nil {
				agent = alt
				break
			}
		}
	}
	return m.GetInstanceDetailForAgent(ctx, tenantID, agent)
}

// DeleteTenant stops/quiesces all agent instances for a tenant, deletes its control-plane DB records
// and runtime secrets, and optionally removes the host volumes strictly confined to <DataDir>/tenants/<tenantID>.
func (m *Manager) DeleteTenant(ctx context.Context, tenantID string, force bool, deleteVolume bool) error {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return err
	}
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return err
	}

	qDSH, releaseDSH, err := m.acquireQuiesce(instanceKey(tenantID, store.AgentDSH))
	if err != nil {
		return err
	}
	defer releaseDSH()
	qPi, releasePi, err := m.acquireQuiesce(instanceKey(tenantID, store.AgentPi))
	if err != nil {
		return err
	}
	defer releasePi()
	qSA, releaseSA, err := m.acquireQuiesce(instanceKey(tenantID, store.AgentSuperAgent))
	if err != nil {
		return err
	}
	defer releaseSA()

	if err := m.StopInstanceForAgent(ctx, tenantID, store.AgentDSH, force); err != nil {
		return err
	}
	if err := m.StopInstanceForAgent(ctx, tenantID, store.AgentPi, force); err != nil {
		return err
	}
	if err := m.StopInstanceForAgent(ctx, tenantID, store.AgentSuperAgent, force); err != nil {
		return err
	}
	if m.llmProxy != nil {
		m.llmProxy.RevokeTenant(tenantID)
	}
	if err := m.store.DeleteTenant(ctx, tenantID); err != nil {
		return err
	}
	qDSH.deleted = true
	qPi.deleted = true
	qSA.deleted = true

	m.mu.Lock()
	delete(m.lastError, instanceKey(tenantID, store.AgentDSH))
	delete(m.lastError, instanceKey(tenantID, store.AgentPi))
	delete(m.lastError, instanceKey(tenantID, store.AgentSuperAgent))
	m.mu.Unlock()

	if cleaner, ok := m.driver.(interface{ ClearLogs(string) }); ok {
		cleaner.ClearLogs(tenantID)
	}

	cfg := m.config()
	if err := removeContainedSubdir(filepath.Join(cfg.DataDir, "runtime-secrets"), tenantID); err != nil {
		m.logger.Warn("delete-tenant: cleanup runtime-secrets failed", "tenant", tenantID, "error", err)
	}
	if deleteVolume {
		if deleter, ok := m.driver.(runtime.VolumeDeleter); ok {
			if err := deleter.DeleteVolume(ctx, tenantID); err != nil {
				return fmt.Errorf("orchestrator: delete driver volume %s: %w", tenantID, err)
			}
		} else if err := removeContainedSubdir(filepath.Join(cfg.DataDir, "tenants"), tenantID); err != nil {
			return fmt.Errorf("orchestrator: remove tenant volume %s: %w", tenantID, err)
		}
	}
	m.logger.Info("tenant deleted by admin", "tenant", tenantID, "deleteVolume", deleteVolume)
	return nil
}

// ComputeDiskUsage calculates total on-demand disk consumption across a tenant's persistent volumes.
func (m *Manager) ComputeDiskUsage(ctx context.Context, tenantID string) (DiskUsageView, error) {
	return m.ComputeDiskUsageForAgent(ctx, tenantID, "all")
}

// ComputeDiskUsageForAgent calculates disk consumption for "dsh" (home + shared workspaces),
// "pi" (pi-home + shared workspaces), "superagent" (superagent-home + shared workspaces),
// or "all" (home + pi-home + superagent-home + shared workspaces).
func (m *Manager) ComputeDiskUsageForAgent(ctx context.Context, tenantID string, agentScope string) (DiskUsageView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return DiskUsageView{}, err
	}
	rec, err := m.store.GetTenant(ctx, tenantID)
	if err != nil {
		return DiskUsageView{}, err
	}

	scope := strings.ToLower(strings.TrimSpace(agentScope))
	if scope == "" {
		scope = "all"
	}

	out := DiskUsageView{
		TenantID:   rec.TenantID,
		AgentType:  scope,
		VolumePath: rec.VolumePath,
		QuotaBytes: rec.DiskQuotaBytes,
		ComputedAt: time.Now().UTC(),
	}

	if reader, ok := m.driver.(runtime.DiskUsageReader); ok && scope != "pi" && scope != "superagent" {
		usage, uErr := reader.ComputeDiskUsage(ctx, tenantID)
		if uErr != nil {
			return DiskUsageView{}, fmt.Errorf("orchestrator: compute driver disk usage: %w", uErr)
		}
		out.Exists = usage.Exists
		out.UsedBytes = usage.UsedBytes
		out.FileCount = usage.FileCount
		out.ComputedAt = time.Now().UTC()
		return out, nil
	}

	cfg := m.config()
	dshHomePath := resolveLocalTenantHomePath(cfg, tenantID, rec.VolumePath)
	piPath := filepath.Join(cfg.DataDir, "tenants", tenantID, "pi-home")
	saPath := filepath.Join(cfg.DataDir, "tenants", tenantID, "superagent-home")
	wsPath := filepath.Join(cfg.DataDir, "tenants", tenantID, "workspaces")
	var roots []string
	appendUnique := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		clean := filepath.Clean(p)
		for _, existing := range roots {
			if filepath.Clean(existing) == clean {
				return
			}
		}
		roots = append(roots, p)
	}
	switch scope {
	case "pi":
		out.VolumePath = piPath
		appendUnique(piPath)
		appendUnique(wsPath)
	case "superagent":
		out.VolumePath = saPath
		appendUnique(saPath)
		appendUnique(wsPath)
	case "dsh":
		out.VolumePath = dshHomePath
		appendUnique(dshHomePath)
		appendUnique(wsPath)
	default:
		out.VolumePath = dshHomePath
		appendUnique(dshHomePath)
		appendUnique(piPath)
		appendUnique(saPath)
		appendUnique(wsPath)
	}

	for _, root := range roots {
		exists, used, files, walkErr := walkVolumeUsage(ctx, root)
		if walkErr != nil {
			return DiskUsageView{}, walkErr
		}
		if exists {
			out.Exists = true
			out.UsedBytes += used
			out.FileCount += files
		}
	}
	out.ComputedAt = time.Now().UTC()
	return out, nil
}

func walkVolumeUsage(ctx context.Context, root string) (exists bool, usedBytes int64, fileCount int, err error) {
	info, statErr := os.Lstat(root)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return false, 0, 0, nil
		}
		return false, 0, 0, fmt.Errorf("orchestrator: stat tenant volume: %w", statErr)
	}
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			return true, info.Size(), 1, nil
		}
		return true, 0, 0, nil
	}

	walkErr := filepath.WalkDir(root, func(_ string, d fs.DirEntry, wErr error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if wErr != nil {
			if errors.Is(wErr, os.ErrNotExist) {
				return nil
			}
			return wErr
		}
		if d.Type()&os.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		fi, infoErr := d.Info()
		if infoErr != nil {
			if errors.Is(infoErr, os.ErrNotExist) {
				return nil
			}
			return infoErr
		}
		if fi.Mode().IsRegular() {
			usedBytes += fi.Size()
			fileCount++
		}
		return nil
	})
	if walkErr != nil {
		return false, 0, 0, fmt.Errorf("orchestrator: walk tenant volume: %w", walkErr)
	}
	return true, usedBytes, fileCount, nil
}

// ReadInstanceLogs fetches recent stdout/stderr logs for a tenant's DSH instance.
func (m *Manager) ReadInstanceLogs(ctx context.Context, tenantID string, tail int) (InstanceLogsView, error) {
	return m.ReadInstanceLogsForAgent(ctx, tenantID, store.AgentDSH, tail)
}

// ReadInstanceLogsForAgent fetches recent stdout/stderr logs for (tenantID, agentType).
func (m *Manager) ReadInstanceLogsForAgent(ctx context.Context, tenantID string, agentType store.AgentType, tail int) (InstanceLogsView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return InstanceLogsView{}, err
	}
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	rec, err := m.store.GetTenantInstanceForAgent(ctx, tenantID, agent)
	if err != nil {
		return InstanceLogsView{}, err
	}

	m.mu.Lock()
	view, _ := m.buildAdminViewLocked(rec)
	m.mu.Unlock()

	driverName := m.DriverName()
	out := InstanceLogsView{
		TenantID:  tenantID,
		AgentType: agent,
		Driver:    driverName,
		State:     view.State,
		Tail:      tail,
	}

	multi, hasMulti := m.driver.(runtime.MultiAgentDriver)
	reader, hasReader := m.driver.(runtime.LogReader)
	if !hasMulti && !hasReader {
		out.Supported = false
		out.Message = fmt.Sprintf("当前 %s 运行时驱动暂不支持在线查看实例日志。", driverName)
		return out, nil
	}
	out.Supported = true

	if driverName == "podman" && view.State != store.StateRunning {
		out.Message = "实例当前未运行（Podman 容器停止后会自动移除），启动实例后可查看实时日志。"
		return out, nil
	}
	if driverName == "cubesandbox" && view.State != store.StateRunning {
		out.Message = "实例当前已休眠（CubeSandbox 暂停状态），启动实例后可查看实时日志。"
		return out, nil
	}

	var logs string
	if hasMulti {
		logs, err = multi.ReadLogsForAgent(ctx, tenantID, string(agent), view.RuntimeID, tail)
	} else {
		logs, err = reader.ReadLogs(ctx, tenantID, view.RuntimeID, tail)
	}
	if err != nil {
		if errors.Is(err, runtime.ErrLogsUnsupported) {
			out.Supported = false
			out.Message = fmt.Sprintf("当前 %s 运行时驱动暂不支持在线查看实例日志。", driverName)
			return out, nil
		}
		return InstanceLogsView{}, err
	}
	out.Logs = logs
	if strings.TrimSpace(logs) == "" {
		if view.State == store.StateRunning {
			out.Message = "当前暂无输出日志。"
		} else {
			out.Message = "实例未运行，暂无缓存日志。"
		}
	}
	return out, nil
}

func (m *Manager) buildAdminViewLocked(rec store.TenantInstanceRecord) (AdminInstanceView, *liveProbeTarget) {
	tenantID := rec.Tenant.TenantID
	agent := store.NormalizeAgentTypeOrDefault(string(rec.Instance.AgentType))
	key := instanceKey(tenantID, agent)
	cfg := m.config()
	volumePath := resolveLocalTenantHomePath(cfg, tenantID, rec.Tenant.VolumePath)
	if agent == store.AgentPi {
		volumePath = filepath.Join(cfg.DataDir, "tenants", tenantID, "pi-home")
	} else if agent == store.AgentSuperAgent {
		volumePath = filepath.Join(cfg.DataDir, "tenants", tenantID, "superagent-home")
	}

	view := AdminInstanceView{
		TenantID:        tenantID,
		AgentType:       agent,
		State:           rec.Instance.State,
		Driver:          rec.Tenant.Driver,
		NodeID:          rec.Tenant.NodeID,
		RuntimeID:       rec.Instance.RuntimeID,
		Endpoint:        rec.Instance.Endpoint,
		VolumePath:      volumePath,
		DiskQuotaBytes:  rec.Tenant.DiskQuotaBytes,
		LLMTokenQuota:   rec.Tenant.LLMTokenQuota,
		LLMTokensUsed:   rec.Tenant.LLMTokensUsed,
		LastTrafficAt:   rec.Instance.LastTrafficAt,
		NextScheduledAt: rec.Instance.NextScheduledAt,
		CreatedAt:       rec.Tenant.CreatedAt,
		UpdatedAt:       rec.Tenant.UpdatedAt,
		LastError:       m.lastError[key],
	}
	if _, isQuiesced := m.quiesced[key]; isQuiesced {
		view.Quiesced = true
	}

	live, isRunning := m.active[key]
	_, isBooting := m.booting[key]
	_, isStopping := m.stopping[key]

	var target *liveProbeTarget
	if isStopping {
		view.State = store.StateStopping
	} else if isBooting {
		view.State = store.StateStarting
	} else if isRunning {
		view.State = store.StateRunning
		view.RuntimeID = live.Handle.RuntimeID
		view.Endpoint = live.Handle.Endpoint
		view.LastTrafficAt = live.LastTrafficAt
		started := live.StartedAt
		view.StartedAt = &started
		if !live.MinAwakeUntil.IsZero() && live.MinAwakeUntil.After(time.Now().UTC()) {
			until := live.MinAwakeUntil
			view.MinAwakeUntil = &until
		}
		target = &liveProbeTarget{
			handle: live.Handle,
			secret: live.GatewaySecret,
		}
	}
	return view, target
}

func applyProbeToView(view *AdminInstanceView, gs GuestStatus, pErr error) {
	ok := pErr == nil && gs.Ready
	view.ProbeOK = &ok
	if pErr != nil {
		return
	}
	view.ActiveTasks = gs.ActiveTasks
	act := gs.Activity
	view.Activity = &act
	if parsed := parseGuestScheduledAt(gs.NextScheduledAt); parsed != nil {
		view.NextScheduledAt = parsed
	}
}

func resolveLocalTenantHomePath(cfg config.Config, tenantID, storedVolumePath string) string {
	stored := strings.TrimSpace(storedVolumePath)
	hostRoot := strings.TrimSpace(cfg.HostDataDir)
	dataRoot := strings.TrimSpace(cfg.DataDir)
	if stored != "" && hostRoot != "" && dataRoot != "" {
		cleanStored := filepath.Clean(stored)
		cleanHost := filepath.Clean(hostRoot)
		if rel, err := filepath.Rel(cleanHost, cleanStored); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.Join(dataRoot, rel)
		}
	}
	if stored != "" {
		if _, err := os.Lstat(stored); err == nil {
			return stored
		}
	}
	if dataRoot != "" && strings.TrimSpace(tenantID) != "" {
		candidate := filepath.Join(dataRoot, "tenants", tenantID, "home")
		if _, err := os.Lstat(candidate); err == nil {
			return candidate
		}
		if stored == "" {
			return candidate
		}
	}
	return stored
}

func removeContainedSubdir(parentDir, childName string) error {
	if strings.TrimSpace(parentDir) == "" || strings.TrimSpace(childName) == "" {
		return nil
	}
	root := filepath.Clean(parentDir)
	target := filepath.Clean(filepath.Join(root, childName))
	if target == root || !strings.HasPrefix(target, root+string(filepath.Separator)) {
		return fmt.Errorf("refusing to delete path outside %s", root)
	}
	return os.RemoveAll(target)
}
