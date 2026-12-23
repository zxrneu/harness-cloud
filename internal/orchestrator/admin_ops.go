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

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

// ErrTenantAlreadyExists is returned when provisioning a tenant ID that already exists in SQLite.
var ErrTenantAlreadyExists = errors.New("tenant already exists")

// ErrTenantMaintenanceBusy is returned when another maintenance/delete operation holds the quiesce lock.
var ErrTenantMaintenanceBusy = errors.New("tenant maintenance operation already in progress")

// AdminInstanceView merges durable SQLite tenant/instance metadata with live runtime state and guest telemetry.
type AdminInstanceView struct {
	TenantID        string              `json:"tenantId"`
	State           store.InstanceState `json:"state"`
	Driver          string              `json:"driver"`
	NodeID          string              `json:"nodeId"`
	RuntimeID       string              `json:"runtimeId,omitempty"`
	Endpoint        string              `json:"endpoint,omitempty"`
	VolumePath      string              `json:"volumePath"`
	DiskQuotaBytes  int64               `json:"diskQuotaBytes"`
	LLMTokenQuota   int64               `json:"llmTokenQuota"`
	LLMTokensUsed   int64               `json:"llmTokensUsed"`
	StartedAt       *time.Time          `json:"startedAt,omitempty"`
	LastTrafficAt   time.Time           `json:"lastTrafficAt"`
	MinAwakeUntil   *time.Time          `json:"minAwakeUntil,omitempty"`
	NextScheduledAt *time.Time          `json:"nextScheduledAt,omitempty"`
	CreatedAt       time.Time           `json:"createdAt"`
	UpdatedAt       time.Time           `json:"updatedAt"`
	ActiveTasks     bool                `json:"activeTasks"`
	Activity        *GuestActivity      `json:"activity,omitempty"`
	ProbeOK         *bool               `json:"probeOk,omitempty"`
	Quiesced        bool                `json:"quiesced,omitempty"`
	LastError       string              `json:"lastError,omitempty"`
}

// DiskUsageView reports on-demand disk consumption for a tenant's persistent volume.
type DiskUsageView struct {
	TenantID   string    `json:"tenantId"`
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

// ListInstances returns all persisted tenants merged with live runtime state and bounded concurrent guest probes.
func (m *Manager) ListInstances(ctx context.Context) ([]AdminInstanceView, error) {
	records, err := m.store.ListTenantInstances(ctx)
	if err != nil {
		return nil, err
	}

	views := make([]AdminInstanceView, len(records))
	targets := make([]liveProbeTarget, 0)

	m.mu.Lock()
	for i, rec := range records {
		view, target := m.buildAdminViewLocked(rec)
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

// GetInstanceDetail returns one existing tenant's full admin view without side-effect creation.
func (m *Manager) GetInstanceDetail(ctx context.Context, tenantID string) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	rec, err := m.store.GetTenantInstance(ctx, tenantID)
	if err != nil {
		return AdminInstanceView{}, err
	}

	m.mu.Lock()
	view, target := m.buildAdminViewLocked(rec)
	m.mu.Unlock()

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

// ProvisionTenant pre-creates a new tenant volume and SQLite record, optionally starting the instance immediately.
func (m *Manager) ProvisionTenant(ctx context.Context, tenantID string, llmTokenQuota, diskQuotaBytes *int64, startNow bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.store.GetTenant(ctx, tenantID); err == nil {
		return AdminInstanceView{}, ErrTenantAlreadyExists
	} else if !errors.Is(err, sql.ErrNoRows) {
		return AdminInstanceView{}, err
	}

	tenantRec, err := m.PrepareTenantRecord(ctx, tenantID, llmTokenQuota, diskQuotaBytes)
	if err != nil {
		return AdminInstanceView{}, err
	}

	if _, err := m.store.CreateTenant(ctx, tenantRec); err != nil {
		if errors.Is(err, store.ErrTenantAlreadyExists) {
			return AdminInstanceView{}, ErrTenantAlreadyExists
		}
		return AdminInstanceView{}, err
	}

	if startNow {
		if m.driver == nil {
			return AdminInstanceView{}, errors.New("tenant created, but runtime driver is not configured")
		}
		if _, err := m.EnsureRunning(ctx, tenantID); err != nil {
			return AdminInstanceView{}, fmt.Errorf("tenant created, but failed to start: %w", err)
		}
	}

	return m.GetInstanceDetail(ctx, tenantID)
}

// StartExistingInstance wakes an already-registered tenant without auto-creating unknown tenant IDs.
func (m *Manager) StartExistingInstance(ctx context.Context, tenantID string) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if m.driver == nil {
		return AdminInstanceView{}, errors.New("runtime driver is not configured")
	}
	if _, err := m.EnsureRunning(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	return m.GetInstanceDetail(ctx, tenantID)
}

// StopExistingInstance stops an already-registered tenant instance.
func (m *Manager) StopExistingInstance(ctx context.Context, tenantID string, force bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if err := m.StopInstance(ctx, tenantID, force); err != nil {
		return AdminInstanceView{}, err
	}
	return m.GetInstanceDetail(ctx, tenantID)
}

// RestartInstance gracefully (or forcibly) restarts an existing tenant instance.
func (m *Manager) RestartInstance(ctx context.Context, tenantID string, force bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if m.driver == nil {
		return AdminInstanceView{}, errors.New("runtime driver is not configured")
	}
	if err := m.StopInstance(ctx, tenantID, force); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.EnsureRunning(ctx, tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	return m.GetInstanceDetail(ctx, tenantID)
}

// UpdateTenantQuotas updates per-tenant LLM token/disk quotas and optionally resets cumulative token usage.
func (m *Manager) UpdateTenantQuotas(ctx context.Context, tenantID string, llmTokenQuota, diskQuotaBytes *int64, resetUsedTokens bool) (AdminInstanceView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return AdminInstanceView{}, err
	}
	if _, err := m.store.UpdateTenantQuotas(ctx, tenantID, llmTokenQuota, diskQuotaBytes, resetUsedTokens); err != nil {
		return AdminInstanceView{}, err
	}
	return m.GetInstanceDetail(ctx, tenantID)
}

// DeleteTenant stops/quiesces a tenant, deletes its control-plane DB records and runtime secrets,
// and optionally removes the host volume strictly confined to <DataDir>/tenants/<tenantID>.
func (m *Manager) DeleteTenant(ctx context.Context, tenantID string, force bool, deleteVolume bool) error {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return err
	}
	if _, err := m.store.GetTenant(ctx, tenantID); err != nil {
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

	if err := m.StopInstance(ctx, tenantID, force); err != nil {
		return err
	}
	if m.llmProxy != nil {
		m.llmProxy.RevokeTenant(tenantID)
	}
	if err := m.store.DeleteTenant(ctx, tenantID); err != nil {
		return err
	}
	qEntry.deleted = true

	m.mu.Lock()
	delete(m.lastError, tenantID)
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

// ComputeDiskUsage calculates on-demand disk consumption for a tenant's volume path.
func (m *Manager) ComputeDiskUsage(ctx context.Context, tenantID string) (DiskUsageView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return DiskUsageView{}, err
	}
	rec, err := m.store.GetTenant(ctx, tenantID)
	if err != nil {
		return DiskUsageView{}, err
	}

	out := DiskUsageView{
		TenantID:   rec.TenantID,
		VolumePath: rec.VolumePath,
		QuotaBytes: rec.DiskQuotaBytes,
		ComputedAt: time.Now().UTC(),
	}

	if reader, ok := m.driver.(runtime.DiskUsageReader); ok {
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

	info, statErr := os.Lstat(rec.VolumePath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return out, nil
		}
		return DiskUsageView{}, fmt.Errorf("orchestrator: stat tenant volume: %w", statErr)
	}
	out.Exists = true
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			out.UsedBytes = info.Size()
			out.FileCount = 1
		}
		return out, nil
	}

	walkErr := filepath.WalkDir(rec.VolumePath, func(_ string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			// Skip transient files removed while walking live workspaces.
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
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
			out.UsedBytes += fi.Size()
			out.FileCount++
		}
		return nil
	})
	if walkErr != nil {
		return DiskUsageView{}, fmt.Errorf("orchestrator: walk tenant volume: %w", walkErr)
	}
	out.ComputedAt = time.Now().UTC()
	return out, nil
}

// ReadInstanceLogs fetches recent stdout/stderr logs for a tenant if supported by the active driver.
func (m *Manager) ReadInstanceLogs(ctx context.Context, tenantID string, tail int) (InstanceLogsView, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return InstanceLogsView{}, err
	}
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	rec, err := m.store.GetTenantInstance(ctx, tenantID)
	if err != nil {
		return InstanceLogsView{}, err
	}

	m.mu.Lock()
	view, _ := m.buildAdminViewLocked(rec)
	m.mu.Unlock()

	driverName := m.DriverName()
	out := InstanceLogsView{
		TenantID: tenantID,
		Driver:   driverName,
		State:    view.State,
		Tail:     tail,
	}

	reader, ok := m.driver.(runtime.LogReader)
	if !ok {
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

	logs, err := reader.ReadLogs(ctx, tenantID, view.RuntimeID, tail)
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
	view := AdminInstanceView{
		TenantID:        tenantID,
		State:           rec.Instance.State,
		Driver:          rec.Tenant.Driver,
		NodeID:          rec.Tenant.NodeID,
		RuntimeID:       rec.Instance.RuntimeID,
		Endpoint:        rec.Instance.Endpoint,
		VolumePath:      rec.Tenant.VolumePath,
		DiskQuotaBytes:  rec.Tenant.DiskQuotaBytes,
		LLMTokenQuota:   rec.Tenant.LLMTokenQuota,
		LLMTokensUsed:   rec.Tenant.LLMTokensUsed,
		LastTrafficAt:   rec.Instance.LastTrafficAt,
		NextScheduledAt: rec.Instance.NextScheduledAt,
		CreatedAt:       rec.Tenant.CreatedAt,
		UpdatedAt:       rec.Tenant.UpdatedAt,
		LastError:       m.lastError[tenantID],
	}
	if _, isQuiesced := m.quiesced[tenantID]; isQuiesced {
		view.Quiesced = true
	}

	live, isRunning := m.active[tenantID]
	_, isBooting := m.booting[tenantID]
	_, isStopping := m.stopping[tenantID]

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
	if gs.NextScheduledAt != nil && *gs.NextScheduledAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, *gs.NextScheduledAt); err == nil {
			view.NextScheduledAt = &t
		} else if t, err := time.Parse(time.RFC3339, *gs.NextScheduledAt); err == nil {
			view.NextScheduledAt = &t
		}
	}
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
