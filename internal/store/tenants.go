package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
	PreviewSlug    string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// GeneratePreviewSlug deterministically derives a compact, DNS-RFC-1123-safe single-label slug
// (at most 29 lowercase alphanumeric/hyphen characters) for tenantID so preview subdomains
// `p<port>-<agent>-<slug>.<base>` always fit within the 63-byte DNS label limit even when
// tenantID contains underscores or is 63 characters long.
func GeneratePreviewSlug(tenantID string, salt int) string {
	var b strings.Builder
	b.Grow(20)
	prevHyphen := true
	for i := 0; i < len(tenantID) && b.Len() < 20; i++ {
		ch := tenantID[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
			prevHyphen = false
		} else if !prevHyphen && b.Len() < 19 {
			b.WriteByte('-')
			prevHyphen = true
		}
	}
	prefix := strings.Trim(b.String(), "-")
	if prefix == "" {
		prefix = "t"
	}
	seed := tenantID
	if salt > 0 {
		seed += "#" + strconv.Itoa(salt)
	}
	sum := sha256.Sum256([]byte(seed))
	return prefix + "-" + hex.EncodeToString(sum[:4])
}

func allocatePreviewSlugTx(ctx context.Context, tx *sql.Tx, tenantID, preferred string) (string, error) {
	if s := strings.TrimSpace(preferred); s != "" {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM tenants WHERE preview_slug = ? AND tenant_id != ?`, s, tenantID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return s, nil
		}
		if err != nil {
			return "", err
		}
	}
	for salt := 0; salt < 32; salt++ {
		slug := GeneratePreviewSlug(tenantID, salt)
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM tenants WHERE preview_slug = ? AND tenant_id != ?`, slug, tenantID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return slug, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("store: unable to allocate unique preview_slug for %s", tenantID)
}

// InstanceRecord stores durable runtime state and next scheduled wake instant for one tenant + agent engine.
type InstanceRecord struct {
	TenantID        string
	AgentType       AgentType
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

// EnsureTenant creates a tenant and stopped default (dsh) instance record if absent, or returns the existing tenant.
func (s *Store) EnsureTenant(ctx context.Context, rec TenantRecord) (TenantRecord, error) {
	return s.EnsureTenantForAgent(ctx, rec, AgentDSH)
}

// EnsureTenantForAgent creates a tenant and stopped instance record for agentType if absent, or returns the existing tenant.
func (s *Store) EnsureTenantForAgent(ctx context.Context, rec TenantRecord, agentType AgentType) (TenantRecord, error) {
	agent := NormalizeAgentTypeOrDefault(string(agentType))
	now := formatTime(time.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	slug, err := allocatePreviewSlugTx(ctx, tx, rec.TenantID, rec.PreviewSlug)
	if err != nil {
		return TenantRecord{}, fmt.Errorf("store: allocate preview slug: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO tenants (tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, preview_slug, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
ON CONFLICT(tenant_id) DO NOTHING
`, rec.TenantID, rec.NodeID, rec.Driver, rec.VolumePath, rec.DiskQuotaBytes, rec.LLMTokenQuota, slug, now, now)
	if err != nil {
		return TenantRecord{}, fmt.Errorf("store: upsert tenant: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO instances (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, ?, '', '', ?, NULL, ?)
ON CONFLICT(tenant_id, agent_type) DO NOTHING
`, rec.TenantID, string(agent), string(StateStopped), now, now)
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

// EnsureInstance guarantees a stopped instance row exists for (tenantID, agentType) when the tenant already exists.
func (s *Store) EnsureInstance(ctx context.Context, tenantID string, agentType AgentType) error {
	agent := NormalizeAgentTypeOrDefault(string(agentType))
	now := formatTime(time.Now())
	_, err := s.db.ExecContext(ctx, `
INSERT INTO instances (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, ?, '', '', ?, NULL, ?)
ON CONFLICT(tenant_id, agent_type) DO NOTHING
`, tenantID, string(agent), string(StateStopped), now, now)
	if err != nil {
		return fmt.Errorf("store: ensure instance (%s/%s): %w", tenantID, agent, err)
	}
	return nil
}

// CreateTenant atomically inserts a new tenant and stopped dsh instance record, returning ErrTenantAlreadyExists if present.
func (s *Store) CreateTenant(ctx context.Context, rec TenantRecord) (TenantRecord, error) {
	return s.CreateTenantForAgent(ctx, rec, AgentDSH)
}

// CreateTenantForAgent atomically inserts a new tenant and initial stopped instance row for agentType.
func (s *Store) CreateTenantForAgent(ctx context.Context, rec TenantRecord, agentType AgentType) (TenantRecord, error) {
	agent := NormalizeAgentTypeOrDefault(string(agentType))
	now := formatTime(time.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	slug, err := allocatePreviewSlugTx(ctx, tx, rec.TenantID, rec.PreviewSlug)
	if err != nil {
		return TenantRecord{}, fmt.Errorf("store: allocate preview slug: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
INSERT INTO tenants (tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, preview_slug, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
ON CONFLICT(tenant_id) DO NOTHING
`, rec.TenantID, rec.NodeID, rec.Driver, rec.VolumePath, rec.DiskQuotaBytes, rec.LLMTokenQuota, slug, now, now)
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
INSERT INTO instances (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, ?, '', '', ?, NULL, ?)
`, rec.TenantID, string(agent), string(StateStopped), now, now); err != nil {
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
	return getTenantQuery(ctx, s.reader(), tenantID)
}

// GetTenantByPreviewSlug resolves a preview subdomain slug back to its owning tenant record.
func (s *Store) GetTenantByPreviewSlug(ctx context.Context, slug string) (TenantRecord, error) {
	var rec TenantRecord
	var createdStr, updatedStr string
	err := s.reader().QueryRowContext(ctx, `
SELECT tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, preview_slug, created_at, updated_at
FROM tenants WHERE preview_slug = ?
`, strings.ToLower(strings.TrimSpace(slug))).Scan(
		&rec.TenantID, &rec.NodeID, &rec.Driver, &rec.VolumePath,
		&rec.DiskQuotaBytes, &rec.LLMTokenQuota, &rec.LLMTokensUsed, &rec.PreviewSlug,
		&createdStr, &updatedStr,
	)
	if err != nil {
		return TenantRecord{}, err
	}
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	return rec, nil
}

func getTenantTx(ctx context.Context, tx *sql.Tx, tenantID string) (TenantRecord, error) {
	return getTenantQuery(ctx, tx, tenantID)
}

func getTenantQuery(ctx context.Context, q queryRower, tenantID string) (TenantRecord, error) {
	var rec TenantRecord
	var createdStr, updatedStr string
	err := q.QueryRowContext(ctx, `
SELECT tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, preview_slug, created_at, updated_at
FROM tenants WHERE tenant_id = ?
`, tenantID).Scan(
		&rec.TenantID, &rec.NodeID, &rec.Driver, &rec.VolumePath,
		&rec.DiskQuotaBytes, &rec.LLMTokenQuota, &rec.LLMTokensUsed, &rec.PreviewSlug,
		&createdStr, &updatedStr,
	)
	if err != nil {
		return TenantRecord{}, err
	}
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	return rec, nil
}

// GetInstance returns the durable DSH instance record for a tenant.
func (s *Store) GetInstance(ctx context.Context, tenantID string) (InstanceRecord, error) {
	return s.GetInstanceForAgent(ctx, tenantID, AgentDSH)
}

// GetInstanceForAgent returns the durable instance record for (tenantID, agentType).
func (s *Store) GetInstanceForAgent(ctx context.Context, tenantID string, agentType AgentType) (InstanceRecord, error) {
	agent := NormalizeAgentTypeOrDefault(string(agentType))
	var rec InstanceRecord
	var agentStr, stateStr, lastStr, updatedStr string
	var nextStr sql.NullString
	err := s.reader().QueryRowContext(ctx, `
SELECT tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at
FROM instances WHERE tenant_id = ? AND agent_type = ?
`, tenantID, string(agent)).Scan(&rec.TenantID, &agentStr, &stateStr, &rec.RuntimeID, &rec.Endpoint, &lastStr, &nextStr, &updatedStr)
	if err != nil {
		return InstanceRecord{}, err
	}
	rec.AgentType = NormalizeAgentTypeOrDefault(agentStr)
	rec.State = InstanceState(stateStr)
	rec.LastTrafficAt = parseTime(lastStr)
	rec.UpdatedAt = parseTime(updatedStr)
	rec.NextScheduledAt = parseNullTime(nextStr)
	return rec, nil
}

// UpdateInstance persists state, runtime metadata, traffic timestamp, and optional next schedule.
func (s *Store) UpdateInstance(ctx context.Context, rec InstanceRecord) error {
	agent := NormalizeAgentTypeOrDefault(string(rec.AgentType))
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
INSERT INTO instances (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(tenant_id, agent_type) DO UPDATE SET
	state = excluded.state,
	runtime_id = excluded.runtime_id,
	endpoint = excluded.endpoint,
	last_traffic_at = excluded.last_traffic_at,
	next_scheduled_at = excluded.next_scheduled_at,
	updated_at = excluded.updated_at
`, rec.TenantID, string(agent), string(rec.State), rec.RuntimeID, rec.Endpoint, lastStr, nextVal, now)
	return err
}

// UpdateInstanceState updates DSH instance lifecycle fields while preserving any existing next_scheduled_at.
func (s *Store) UpdateInstanceState(ctx context.Context, tenantID string, state InstanceState, runtimeID, endpoint string, lastTrafficAt time.Time) error {
	return s.UpdateInstanceStateForAgent(ctx, tenantID, AgentDSH, state, runtimeID, endpoint, lastTrafficAt)
}

// UpdateInstanceStateForAgent updates instance lifecycle fields for (tenantID, agentType) while preserving next_scheduled_at.
func (s *Store) UpdateInstanceStateForAgent(ctx context.Context, tenantID string, agentType AgentType, state InstanceState, runtimeID, endpoint string, lastTrafficAt time.Time) error {
	agent := NormalizeAgentTypeOrDefault(string(agentType))
	now := formatTime(time.Now())
	lastStr := formatTime(lastTrafficAt)
	if lastTrafficAt.IsZero() {
		lastStr = now
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO instances (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, NULL, ?)
ON CONFLICT(tenant_id, agent_type) DO UPDATE SET
	state = excluded.state,
	runtime_id = excluded.runtime_id,
	endpoint = excluded.endpoint,
	last_traffic_at = excluded.last_traffic_at,
	updated_at = excluded.updated_at
`, tenantID, string(agent), string(state), runtimeID, endpoint, lastStr, now)
	return err
}

// TouchTraffic updates a tenant's DSH instance last_traffic_at timestamp.
func (s *Store) TouchTraffic(ctx context.Context, tenantID string, at time.Time) error {
	return s.TouchTrafficForAgent(ctx, tenantID, AgentDSH, at)
}

// TouchTrafficForAgent updates a tenant instance's last_traffic_at timestamp for agentType.
func (s *Store) TouchTrafficForAgent(ctx context.Context, tenantID string, agentType AgentType, at time.Time) error {
	agent := NormalizeAgentTypeOrDefault(string(agentType))
	ts := formatTime(at)
	_, err := s.db.ExecContext(ctx, `
UPDATE instances SET last_traffic_at = ?, updated_at = ? WHERE tenant_id = ? AND agent_type = ?
`, ts, ts, tenantID, string(agent))
	return err
}

// ListDueScheduledTenants returns stopped DSH tenants whose next_scheduled_at <= cutoff.
func (s *Store) ListDueScheduledTenants(ctx context.Context, cutoff time.Time) ([]string, error) {
	keys, err := s.ListDueScheduledInstances(ctx, cutoff)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.TenantID)
	}
	return ids, nil
}

// ListDueScheduledInstances returns stopped (tenantID, agentType) instances whose next_scheduled_at <= cutoff.
func (s *Store) ListDueScheduledInstances(ctx context.Context, cutoff time.Time) ([]InstanceKey, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT tenant_id, agent_type FROM instances
WHERE state = ? AND next_scheduled_at IS NOT NULL AND next_scheduled_at <= ?
ORDER BY next_scheduled_at ASC
`, string(StateStopped), formatTime(cutoff))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []InstanceKey
	for rows.Next() {
		var id, agentStr string
		if err := rows.Scan(&id, &agentStr); err != nil {
			return nil, err
		}
		keys = append(keys, InstanceKey{
			TenantID:  id,
			AgentType: NormalizeAgentTypeOrDefault(agentStr),
		})
	}
	return keys, rows.Err()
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

// ListTenantInstances returns all persisted tenants joined with their durable instance rows across agent types,
// ordered newest tenant first then lexicographically by tenant_id and agent_type.
func (s *Store) ListTenantInstances(ctx context.Context) ([]TenantInstanceRecord, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT
	t.tenant_id, t.node_id, t.driver, t.volume_path, t.disk_quota_bytes,
	t.llm_token_quota, t.llm_tokens_used, t.preview_slug, t.created_at, t.updated_at,
	COALESCE(i.agent_type, 'dsh'), COALESCE(i.state, ?), COALESCE(i.runtime_id, ''), COALESCE(i.endpoint, ''),
	COALESCE(i.last_traffic_at, t.created_at), i.next_scheduled_at, COALESCE(i.updated_at, t.updated_at)
FROM tenants t
LEFT JOIN instances i ON t.tenant_id = i.tenant_id
ORDER BY t.created_at DESC, t.tenant_id ASC, COALESCE(i.agent_type, 'dsh') ASC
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

// GetTenantInstance returns one tenant joined with its persisted DSH instance state, or sql.ErrNoRows if absent.
func (s *Store) GetTenantInstance(ctx context.Context, tenantID string) (TenantInstanceRecord, error) {
	return s.GetTenantInstanceForAgent(ctx, tenantID, AgentDSH)
}

// GetTenantInstanceForAgent returns one tenant joined with its persisted instance state for agentType, or sql.ErrNoRows if tenant is absent.
func (s *Store) GetTenantInstanceForAgent(ctx context.Context, tenantID string, agentType AgentType) (TenantInstanceRecord, error) {
	agent := NormalizeAgentTypeOrDefault(string(agentType))
	row := s.reader().QueryRowContext(ctx, `
SELECT
	t.tenant_id, t.node_id, t.driver, t.volume_path, t.disk_quota_bytes,
	t.llm_token_quota, t.llm_tokens_used, t.preview_slug, t.created_at, t.updated_at,
	COALESCE(i.agent_type, ?), COALESCE(i.state, ?), COALESCE(i.runtime_id, ''), COALESCE(i.endpoint, ''),
	COALESCE(i.last_traffic_at, t.created_at), i.next_scheduled_at, COALESCE(i.updated_at, t.updated_at)
FROM tenants t
LEFT JOIN instances i ON t.tenant_id = i.tenant_id AND i.agent_type = ?
WHERE t.tenant_id = ?
`, string(agent), string(StateStopped), string(agent), tenantID)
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

// DeleteTenant removes a tenant and cascades to its instances, preview_shares, tenant_secrets,
// artifacts, and tainted sandboxes rows inside a single write transaction, returning sql.ErrNoRows if absent.
func (s *Store) DeleteTenant(ctx context.Context, tenantID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM tenant_secrets WHERE tenant_id = ?`, tenantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE tenant_id = ?`, tenantID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sandboxes WHERE tainted_tenant_id = ?`, tenantID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM tenants WHERE tenant_id = ?`, tenantID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func scanTenantInstance(row scanner) (TenantInstanceRecord, error) {
	var rec TenantInstanceRecord
	var tCreatedStr, tUpdatedStr string
	var iAgentStr, iStateStr, iLastStr, iUpdatedStr string
	var iNextStr sql.NullString
	if err := row.Scan(
		&rec.Tenant.TenantID, &rec.Tenant.NodeID, &rec.Tenant.Driver, &rec.Tenant.VolumePath,
		&rec.Tenant.DiskQuotaBytes, &rec.Tenant.LLMTokenQuota, &rec.Tenant.LLMTokensUsed, &rec.Tenant.PreviewSlug,
		&tCreatedStr, &tUpdatedStr,
		&iAgentStr, &iStateStr, &rec.Instance.RuntimeID, &rec.Instance.Endpoint,
		&iLastStr, &iNextStr, &iUpdatedStr,
	); err != nil {
		return TenantInstanceRecord{}, err
	}
	rec.Tenant.CreatedAt = parseTime(tCreatedStr)
	rec.Tenant.UpdatedAt = parseTime(tUpdatedStr)
	rec.Instance.TenantID = rec.Tenant.TenantID
	rec.Instance.AgentType = NormalizeAgentTypeOrDefault(iAgentStr)
	rec.Instance.State = InstanceState(iStateStr)
	rec.Instance.LastTrafficAt = parseTime(iLastStr)
	rec.Instance.UpdatedAt = parseTime(iUpdatedStr)
	rec.Instance.NextScheduledAt = parseNullTime(iNextStr)
	return rec, nil
}
