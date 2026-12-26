package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// InstanceState tracks the lifecycle phase of one tenant's DSH runtime instance.
type InstanceState string

const (
	StateStopped  InstanceState = "stopped"
	StateStarting InstanceState = "starting"
	StateRunning  InstanceState = "running"
	StateStopping InstanceState = "stopping"
)

// TenantRecord stores durable multi-tenant ownership, volume affinity, and quota accounting.
type TenantRecord struct {
	TenantID       string
	NodeID         string
	Driver         string
	VolumePath     string
	DiskQuotaBytes int64
	LLMTokenQuota  int64
	LLMTokensUsed  int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// InstanceRecord stores durable runtime state and next scheduled wake instant for a tenant.
type InstanceRecord struct {
	TenantID        string
	State           InstanceState
	RuntimeID       string
	Endpoint        string
	LastTrafficAt   time.Time
	NextScheduledAt *time.Time
	UpdatedAt       time.Time
}

// TenantInstanceRecord joins a tenant's durable metadata/quotas with its persisted instance state.
type TenantInstanceRecord struct {
	Tenant   TenantRecord
	Instance InstanceRecord
}

// ErrTenantAlreadyExists indicates a tenant_id already exists when performing an exclusive create.
var ErrTenantAlreadyExists = errors.New("store: tenant already exists")

// EnsureTenant creates a tenant and stopped instance record if absent, or returns the existing tenant.
func (s *Store) EnsureTenant(ctx context.Context, rec TenantRecord) (TenantRecord, error) {
	now := formatTime(time.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
INSERT INTO tenants (tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
ON CONFLICT(tenant_id) DO NOTHING
`, rec.TenantID, rec.NodeID, rec.Driver, rec.VolumePath, rec.DiskQuotaBytes, rec.LLMTokenQuota, now, now)
	if err != nil {
		return TenantRecord{}, fmt.Errorf("store: upsert tenant: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO instances (tenant_id, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, '', '', ?, NULL, ?)
ON CONFLICT(tenant_id) DO NOTHING
`, rec.TenantID, string(StateStopped), now, now)
	if err != nil {
		return TenantRecord{}, fmt.Errorf("store: upsert instance: %w", err)
	}

	out, err := getTenantTx(ctx, tx, rec.TenantID)
	if err != nil {
		return TenantRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return TenantRecord{}, err
	}
	return out, nil
}

// CreateTenant atomically inserts a new tenant and stopped instance record, returning ErrTenantAlreadyExists if present.
func (s *Store) CreateTenant(ctx context.Context, rec TenantRecord) (TenantRecord, error) {
	now := formatTime(time.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
INSERT INTO tenants (tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?)
ON CONFLICT(tenant_id) DO NOTHING
`, rec.TenantID, rec.NodeID, rec.Driver, rec.VolumePath, rec.DiskQuotaBytes, rec.LLMTokenQuota, now, now)
	if err != nil {
		return TenantRecord{}, fmt.Errorf("store: create tenant: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return TenantRecord{}, err
	}
	if affected == 0 {
		return TenantRecord{}, ErrTenantAlreadyExists
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO instances (tenant_id, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, '', '', ?, NULL, ?)
`, rec.TenantID, string(StateStopped), now, now); err != nil {
		return TenantRecord{}, fmt.Errorf("store: create instance: %w", err)
	}

	out, err := getTenantTx(ctx, tx, rec.TenantID)
	if err != nil {
		return TenantRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return TenantRecord{}, err
	}
	return out, nil
}

// GetTenant returns a tenant record by ID, or sql.ErrNoRows if absent.
func (s *Store) GetTenant(ctx context.Context, tenantID string) (TenantRecord, error) {
	return getTenantQuery(ctx, s.db, tenantID)
}

func getTenantTx(ctx context.Context, tx *sql.Tx, tenantID string) (TenantRecord, error) {
	return getTenantQuery(ctx, tx, tenantID)
}

func getTenantQuery(ctx context.Context, q queryRower, tenantID string) (TenantRecord, error) {
	var rec TenantRecord
	var createdStr, updatedStr string
	err := q.QueryRowContext(ctx, `
SELECT tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, created_at, updated_at
FROM tenants WHERE tenant_id = ?
`, tenantID).Scan(
		&rec.TenantID, &rec.NodeID, &rec.Driver, &rec.VolumePath,
		&rec.DiskQuotaBytes, &rec.LLMTokenQuota, &rec.LLMTokensUsed,
		&createdStr, &updatedStr,
	)
	if err != nil {
		return TenantRecord{}, err
	}
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	return rec, nil
}

// GetInstance returns the durable instance record for a tenant.
func (s *Store) GetInstance(ctx context.Context, tenantID string) (InstanceRecord, error) {
	var rec InstanceRecord
	var stateStr, lastStr, updatedStr string
	var nextStr sql.NullString
	err := s.db.QueryRowContext(ctx, `
SELECT tenant_id, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at
FROM instances WHERE tenant_id = ?
`, tenantID).Scan(&rec.TenantID, &stateStr, &rec.RuntimeID, &rec.Endpoint, &lastStr, &nextStr, &updatedStr)
	if err != nil {
		return InstanceRecord{}, err
	}
	rec.State = InstanceState(stateStr)
	rec.LastTrafficAt = parseTime(lastStr)
	rec.UpdatedAt = parseTime(updatedStr)
	rec.NextScheduledAt = parseNullTime(nextStr)
	return rec, nil
}

// UpdateInstance persists state, runtime metadata, traffic timestamp, and optional next schedule.
func (s *Store) UpdateInstance(ctx context.Context, rec InstanceRecord) error {
	now := formatTime(time.Now())
	lastStr := formatTime(rec.LastTrafficAt)
	if rec.LastTrafficAt.IsZero() {
		lastStr = now
	}
	var nextVal any
	if rec.NextScheduledAt != nil {
		nextVal = formatTime(*rec.NextScheduledAt)
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE instances
SET state = ?, runtime_id = ?, endpoint = ?, last_traffic_at = ?, next_scheduled_at = ?, updated_at = ?
WHERE tenant_id = ?
`, string(rec.State), rec.RuntimeID, rec.Endpoint, lastStr, nextVal, now, rec.TenantID)
	return err
}

// UpdateInstanceState updates instance lifecycle fields while preserving any existing next_scheduled_at.
func (s *Store) UpdateInstanceState(ctx context.Context, tenantID string, state InstanceState, runtimeID, endpoint string, lastTrafficAt time.Time) error {
	now := formatTime(time.Now())
	lastStr := formatTime(lastTrafficAt)
	if lastTrafficAt.IsZero() {
		lastStr = now
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE instances
SET state = ?, runtime_id = ?, endpoint = ?, last_traffic_at = ?, updated_at = ?
WHERE tenant_id = ?
`, string(state), runtimeID, endpoint, lastStr, now, tenantID)
	return err
}

// TouchTraffic updates a tenant instance's last_traffic_at timestamp.
func (s *Store) TouchTraffic(ctx context.Context, tenantID string, at time.Time) error {
	ts := formatTime(at)
	_, err := s.db.ExecContext(ctx, `
UPDATE instances SET last_traffic_at = ?, updated_at = ? WHERE tenant_id = ?
`, ts, ts, tenantID)
	return err
}

// ListDueScheduledTenants returns stopped tenants whose next_scheduled_at <= cutoff.
func (s *Store) ListDueScheduledTenants(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT tenant_id FROM instances
WHERE state = ? AND next_scheduled_at IS NOT NULL AND next_scheduled_at <= ?
ORDER BY next_scheduled_at ASC
`, string(StateStopped), formatTime(cutoff))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ResetTransientStates marks any starting/stopping/running instances from a prior process as stopped.
func (s *Store) ResetTransientStates(ctx context.Context) error {
	now := formatTime(time.Now())
	_, err := s.db.ExecContext(ctx, `
UPDATE instances SET state = ?, runtime_id = '', endpoint = '', updated_at = ?
WHERE state != ?
`, string(StateStopped), now, string(StateStopped))
	return err
}

// AddLLMTokens atomically increments a tenant's cumulative LLM token usage.
func (s *Store) AddLLMTokens(ctx context.Context, tenantID string, delta int64) error {
	if delta <= 0 {
		return nil
	}
	now := formatTime(time.Now())
	res, err := s.db.ExecContext(ctx, `
UPDATE tenants SET llm_tokens_used = llm_tokens_used + ?, updated_at = ?
WHERE tenant_id = ?
`, delta, now, tenantID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return errors.New("store: tenant not found")
	}
	return err
}

// ListTenantInstances returns all persisted tenants joined with their durable instance state,
// ordered newest tenant first then lexicographically by tenant_id.
func (s *Store) ListTenantInstances(ctx context.Context) ([]TenantInstanceRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT
	t.tenant_id, t.node_id, t.driver, t.volume_path, t.disk_quota_bytes,
	t.llm_token_quota, t.llm_tokens_used, t.created_at, t.updated_at,
	COALESCE(i.state, ?), COALESCE(i.runtime_id, ''), COALESCE(i.endpoint, ''),
	COALESCE(i.last_traffic_at, t.created_at), i.next_scheduled_at, COALESCE(i.updated_at, t.updated_at)
FROM tenants t
LEFT JOIN instances i ON t.tenant_id = i.tenant_id
ORDER BY t.created_at DESC, t.tenant_id ASC
`, string(StateStopped))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TenantInstanceRecord, 0)
	for rows.Next() {
		rec, err := scanTenantInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetTenantInstance returns one tenant joined with its persisted instance state, or sql.ErrNoRows if absent.
func (s *Store) GetTenantInstance(ctx context.Context, tenantID string) (TenantInstanceRecord, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT
	t.tenant_id, t.node_id, t.driver, t.volume_path, t.disk_quota_bytes,
	t.llm_token_quota, t.llm_tokens_used, t.created_at, t.updated_at,
	COALESCE(i.state, ?), COALESCE(i.runtime_id, ''), COALESCE(i.endpoint, ''),
	COALESCE(i.last_traffic_at, t.created_at), i.next_scheduled_at, COALESCE(i.updated_at, t.updated_at)
FROM tenants t
LEFT JOIN instances i ON t.tenant_id = i.tenant_id
WHERE t.tenant_id = ?
`, string(StateStopped), tenantID)
	return scanTenantInstance(row)
}

// UpdateTenantQuotas atomically updates a tenant's LLM token quota, disk quota, and/or resets used tokens.
func (s *Store) UpdateTenantQuotas(ctx context.Context, tenantID string, llmTokenQuota *int64, diskQuotaBytes *int64, resetUsedTokens bool) (TenantRecord, error) {
	if llmTokenQuota != nil && *llmTokenQuota < 0 {
		return TenantRecord{}, errors.New("store: llmTokenQuota must be >= 0")
	}
	if diskQuotaBytes != nil && *diskQuotaBytes < 0 {
		return TenantRecord{}, errors.New("store: diskQuotaBytes must be >= 0")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := getTenantTx(ctx, tx, tenantID)
	if err != nil {
		return TenantRecord{}, err
	}
	nextTokenQuota := cur.LLMTokenQuota
	if llmTokenQuota != nil {
		nextTokenQuota = *llmTokenQuota
	}
	nextDiskQuota := cur.DiskQuotaBytes
	if diskQuotaBytes != nil {
		nextDiskQuota = *diskQuotaBytes
	}
	nextUsed := cur.LLMTokensUsed
	if resetUsedTokens {
		nextUsed = 0
	}
	now := formatTime(time.Now())
	if _, err := tx.ExecContext(ctx, `
UPDATE tenants
SET llm_token_quota = ?, disk_quota_bytes = ?, llm_tokens_used = ?, updated_at = ?
WHERE tenant_id = ?
`, nextTokenQuota, nextDiskQuota, nextUsed, now, tenantID); err != nil {
		return TenantRecord{}, fmt.Errorf("store: update tenant quotas: %w", err)
	}

	updated, err := getTenantTx(ctx, tx, tenantID)
	if err != nil {
		return TenantRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return TenantRecord{}, err
	}
	return updated, nil
}

// DeleteTenant removes a tenant and cascades to its instances row, returning sql.ErrNoRows if absent.
func (s *Store) DeleteTenant(ctx context.Context, tenantID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tenants WHERE tenant_id = ?`, tenantID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

func scanTenantInstance(row scanner) (TenantInstanceRecord, error) {
	var rec TenantInstanceRecord
	var tCreatedStr, tUpdatedStr string
	var iStateStr, iLastStr, iUpdatedStr string
	var iNextStr sql.NullString
	if err := row.Scan(
		&rec.Tenant.TenantID, &rec.Tenant.NodeID, &rec.Tenant.Driver, &rec.Tenant.VolumePath,
		&rec.Tenant.DiskQuotaBytes, &rec.Tenant.LLMTokenQuota, &rec.Tenant.LLMTokensUsed,
		&tCreatedStr, &tUpdatedStr,
		&iStateStr, &rec.Instance.RuntimeID, &rec.Instance.Endpoint,
		&iLastStr, &iNextStr, &iUpdatedStr,
	); err != nil {
		return TenantInstanceRecord{}, err
	}
	rec.Tenant.CreatedAt = parseTime(tCreatedStr)
	rec.Tenant.UpdatedAt = parseTime(tUpdatedStr)
	rec.Instance.TenantID = rec.Tenant.TenantID
	rec.Instance.State = InstanceState(iStateStr)
	rec.Instance.LastTrafficAt = parseTime(iLastStr)
	rec.Instance.UpdatedAt = parseTime(iUpdatedStr)
	rec.Instance.NextScheduledAt = parseNullTime(iNextStr)
	return rec, nil
}
