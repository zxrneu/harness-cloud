package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// sqliteTimeFormat uses fixed-width UTC RFC3339 nanoseconds so SQLite TEXT comparisons
// match chronological order even on exact whole seconds (where time.RFC3339Nano omits ".000").
const sqliteTimeFormat = "2006-01-02T15:04:05.000000000Z"

func formatTime(t time.Time) string {
	return t.UTC().Format(sqliteTimeFormat)
}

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

// LLMModelSpec describes one model entry exposed under an admin-managed LLM provider.
type LLMModelSpec struct {
	ID               string            `json:"id"`
	Name             string            `json:"name,omitempty"`
	ContextWindow    int               `json:"contextWindow,omitempty"`
	MaxTokens        int               `json:"maxTokens,omitempty"`
	Input            []string          `json:"input,omitempty"`
	ReasoningEfforts map[string]string `json:"reasoningEfforts,omitempty"`
}

// LLMProviderRecord stores one admin-configured unified LLM provider in SQLite.
// Real upstream APIKey values remain host-only and are never written into tenant containers.
type LLMProviderRecord struct {
	ProviderID     string         `json:"providerId"`
	DisplayName    string         `json:"displayName"`
	Protocol       string         `json:"protocol"` // openai-completions | openai-responses | anthropic-messages | google-generative-ai
	BaseURL        string         `json:"baseUrl"`
	APIKey         string         `json:"-"`
	Models         []LLMModelSpec `json:"models"`
	Enabled        bool           `json:"enabled"`
	IsDefault      bool           `json:"isDefault"`
	DefaultModelID string         `json:"defaultModelId,omitempty"`
	CreatedAt      time.Time      `json:"createdAt"`
	UpdatedAt      time.Time      `json:"updatedAt"`
}

// Store wraps SQLite persistence for the dsh-cloud control plane.
type Store struct {
	db *sql.DB
}

// Open initializes the SQLite database at dbPath with WAL mode and schema migrations.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("store: create parent dir: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	// Single writer connection keeps WAL writes serialized and deterministic.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Restrict SQLite DB and WAL/SHM sidecar permissions because llm_providers stores upstream API keys.
	_ = os.Chmod(dbPath, 0o600)
	_ = os.Chmod(dbPath+"-wal", 0o600)
	_ = os.Chmod(dbPath+"-shm", 0o600)
	return &Store{db: db}, nil
}

// Close releases the SQLite database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

func migrate(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS tenants (
	tenant_id TEXT PRIMARY KEY,
	node_id TEXT NOT NULL,
	driver TEXT NOT NULL,
	volume_path TEXT NOT NULL,
	disk_quota_bytes INTEGER NOT NULL,
	llm_token_quota INTEGER NOT NULL DEFAULT 0,
	llm_tokens_used INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS instances (
	tenant_id TEXT PRIMARY KEY REFERENCES tenants(tenant_id) ON DELETE CASCADE,
	state TEXT NOT NULL,
	runtime_id TEXT NOT NULL DEFAULT '',
	endpoint TEXT NOT NULL DEFAULT '',
	last_traffic_at TEXT NOT NULL,
	next_scheduled_at TEXT,
	updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_instances_schedule
	ON instances(state, next_scheduled_at)
	WHERE next_scheduled_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS llm_providers (
	provider_id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	protocol TEXT NOT NULL,
	base_url TEXT NOT NULL,
	api_key TEXT NOT NULL DEFAULT '',
	models_json TEXT NOT NULL DEFAULT '[]',
	enabled INTEGER NOT NULL DEFAULT 1,
	is_default INTEGER NOT NULL DEFAULT 0,
	default_model_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
	username TEXT PRIMARY KEY,
	display_name TEXT NOT NULL DEFAULT '',
	email TEXT NOT NULL DEFAULT '',
	password_hash TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'active',
	must_change_password INTEGER NOT NULL DEFAULT 0,
	last_login_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS user_sessions (
	session_id TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	username TEXT NOT NULL REFERENCES users(username) ON DELETE CASCADE,
	user_agent TEXT NOT NULL DEFAULT '',
	ip_addr TEXT NOT NULL DEFAULT '',
	remember_me INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	expires_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_user_sessions_username
	ON user_sessions(username);

CREATE INDEX IF NOT EXISTS idx_user_sessions_expires
	ON user_sessions(expires_at);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("store: migrate schema: %w", err)
	}
	return nil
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

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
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
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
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
	rec.LastTrafficAt, _ = time.Parse(time.RFC3339Nano, lastStr)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	if nextStr.Valid && nextStr.String != "" {
		if t, parseErr := time.Parse(time.RFC3339Nano, nextStr.String); parseErr == nil {
			rec.NextScheduledAt = &t
		}
	}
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
	rec.Tenant.CreatedAt, _ = time.Parse(time.RFC3339Nano, tCreatedStr)
	rec.Tenant.UpdatedAt, _ = time.Parse(time.RFC3339Nano, tUpdatedStr)
	rec.Instance.TenantID = rec.Tenant.TenantID
	rec.Instance.State = InstanceState(iStateStr)
	rec.Instance.LastTrafficAt, _ = time.Parse(time.RFC3339Nano, iLastStr)
	rec.Instance.UpdatedAt, _ = time.Parse(time.RFC3339Nano, iUpdatedStr)
	if iNextStr.Valid && iNextStr.String != "" {
		if t, parseErr := time.Parse(time.RFC3339Nano, iNextStr.String); parseErr == nil {
			rec.Instance.NextScheduledAt = &t
		}
	}
	return rec, nil
}

// ListLLMProviders returns all admin-configured LLM providers ordered by default first, then ID.
func (s *Store) ListLLMProviders(ctx context.Context) ([]LLMProviderRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at
FROM llm_providers
ORDER BY is_default DESC, provider_id ASC
`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LLMProviderRecord
	for rows.Next() {
		rec, err := scanLLMProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetLLMProvider returns one admin-configured LLM provider by ID.
func (s *Store) GetLLMProvider(ctx context.Context, providerID string) (LLMProviderRecord, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at
FROM llm_providers WHERE provider_id = ?
`, providerID)
	return scanLLMProvider(row)
}

// UpsertLLMProvider creates or updates an admin-managed LLM provider.
// When rec.APIKey is empty on an existing provider, the previously stored APIKey is preserved.
func (s *Store) UpsertLLMProvider(ctx context.Context, rec LLMProviderRecord) (LLMProviderRecord, error) {
	now := formatTime(time.Now())
	modelsBytes, err := json.Marshal(rec.Models)
	if err != nil {
		return LLMProviderRecord{}, fmt.Errorf("store: marshal models: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LLMProviderRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingKey string
	var existingCreated string
	err = tx.QueryRowContext(ctx, `SELECT api_key, created_at FROM llm_providers WHERE provider_id = ?`, rec.ProviderID).Scan(&existingKey, &existingCreated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return LLMProviderRecord{}, err
	}
	apiKey := rec.APIKey
	if apiKey == "" {
		apiKey = existingKey
	}
	createdAt := existingCreated
	if createdAt == "" {
		createdAt = now
	}

	if rec.IsDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE llm_providers SET is_default = 0 WHERE provider_id != ?`, rec.ProviderID); err != nil {
			return LLMProviderRecord{}, err
		}
	}

	enabledInt := 0
	if rec.Enabled {
		enabledInt = 1
	}
	defaultInt := 0
	if rec.IsDefault {
		defaultInt = 1
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO llm_providers (provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(provider_id) DO UPDATE SET
	display_name = excluded.display_name,
	protocol = excluded.protocol,
	base_url = excluded.base_url,
	api_key = excluded.api_key,
	models_json = excluded.models_json,
	enabled = excluded.enabled,
	is_default = excluded.is_default,
	default_model_id = excluded.default_model_id,
	updated_at = excluded.updated_at
`, rec.ProviderID, rec.DisplayName, rec.Protocol, rec.BaseURL, apiKey, string(modelsBytes), enabledInt, defaultInt, rec.DefaultModelID, createdAt, now)
	if err != nil {
		return LLMProviderRecord{}, fmt.Errorf("store: upsert llm provider: %w", err)
	}

	saved, err := scanLLMProvider(tx.QueryRowContext(ctx, `
SELECT provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at
FROM llm_providers WHERE provider_id = ?
`, rec.ProviderID))
	if err != nil {
		return LLMProviderRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return LLMProviderRecord{}, err
	}
	return saved, nil
}

// DeleteLLMProvider removes an admin-managed LLM provider by ID.
func (s *Store) DeleteLLMProvider(ctx context.Context, providerID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM llm_providers WHERE provider_id = ?`, providerID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

// ErrOriginChangeRequiresAPIKey is returned when merge-importing an existing provider whose
// baseUrl origin changed while leaving apiKey empty.
var ErrOriginChangeRequiresAPIKey = errors.New("store: changing baseUrl origin requires providing apiKey again")

// ImportLLMProvidersResult reports the outcome of an atomic batch provider import.
type ImportLLMProvidersResult struct {
	Created []string
	Updated []string
	Deleted []string
}

// ImportLLMProviders atomically merges or replaces admin-managed LLM providers in a single SQLite transaction.
// In merge mode (replaceAll=false), an empty rec.APIKey preserves the previously stored key for an existing provider
// only when the baseUrl origin matches; changing origin without supplying apiKey fails the transaction.
// In replace mode (replaceAll=true), existing rows are cleared before inserting the imported providers verbatim.
func (s *Store) ImportLLMProviders(ctx context.Context, records []LLMProviderRecord, replaceAll bool) (ImportLLMProvidersResult, error) {
	now := formatTime(time.Now())
	type preparedRow struct {
		rec        LLMProviderRecord
		modelsJSON string
	}
	prepared := make([]preparedRow, 0, len(records))
	incomingIDs := make(map[string]struct{}, len(records))
	hasDefault := false
	for _, rec := range records {
		if _, dup := incomingIDs[rec.ProviderID]; dup {
			return ImportLLMProvidersResult{}, fmt.Errorf("store: duplicate provider_id %q in import batch", rec.ProviderID)
		}
		incomingIDs[rec.ProviderID] = struct{}{}
		modelsBytes, err := json.Marshal(rec.Models)
		if err != nil {
			return ImportLLMProvidersResult{}, fmt.Errorf("store: marshal models for %q: %w", rec.ProviderID, err)
		}
		if rec.IsDefault {
			hasDefault = true
		}
		prepared = append(prepared, preparedRow{rec: rec, modelsJSON: string(modelsBytes)})
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ImportLLMProvidersResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	type existingInfo struct {
		apiKey    string
		baseURL   string
		createdAt string
	}
	existing := make(map[string]existingInfo)
	var existingOrder []string
	rows, err := tx.QueryContext(ctx, `SELECT provider_id, api_key, base_url, created_at FROM llm_providers ORDER BY provider_id ASC`)
	if err != nil {
		return ImportLLMProvidersResult{}, err
	}
	for rows.Next() {
		var id, key, baseURL, created string
		if err := rows.Scan(&id, &key, &baseURL, &created); err != nil {
			_ = rows.Close()
			return ImportLLMProvidersResult{}, err
		}
		existing[id] = existingInfo{apiKey: key, baseURL: baseURL, createdAt: created}
		existingOrder = append(existingOrder, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return ImportLLMProvidersResult{}, err
	}
	_ = rows.Close()

	// Enforce same-origin key preservation inside the write transaction to prevent TOCTOU drift.
	if !replaceAll {
		for _, item := range prepared {
			rec := item.rec
			if rec.APIKey == "" {
				if prev, existed := existing[rec.ProviderID]; existed && prev.apiKey != "" {
					if !sameOriginURL(rec.BaseURL, prev.baseURL) {
						return ImportLLMProvidersResult{}, fmt.Errorf("%w (%s)", ErrOriginChangeRequiresAPIKey, rec.ProviderID)
					}
				}
			}
		}
	}

	res := ImportLLMProvidersResult{
		Created: []string{},
		Updated: []string{},
		Deleted: []string{},
	}

	if replaceAll {
		if _, err := tx.ExecContext(ctx, `DELETE FROM llm_providers`); err != nil {
			return ImportLLMProvidersResult{}, fmt.Errorf("store: clear llm providers: %w", err)
		}
		for _, id := range existingOrder {
			if _, kept := incomingIDs[id]; !kept {
				res.Deleted = append(res.Deleted, id)
			}
		}
	} else if hasDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE llm_providers SET is_default = 0`); err != nil {
			return ImportLLMProvidersResult{}, fmt.Errorf("store: reset default llm provider: %w", err)
		}
	}

	for _, item := range prepared {
		rec := item.rec
		prev, existed := existing[rec.ProviderID]
		if existed {
			res.Updated = append(res.Updated, rec.ProviderID)
		} else {
			res.Created = append(res.Created, rec.ProviderID)
		}

		apiKey := rec.APIKey
		if !replaceAll && apiKey == "" && existed {
			apiKey = prev.apiKey
		}
		createdAt := now
		if existed && prev.createdAt != "" {
			createdAt = prev.createdAt
		}
		enabledInt := 0
		if rec.Enabled {
			enabledInt = 1
		}
		defaultInt := 0
		if rec.IsDefault {
			defaultInt = 1
		}

		_, err = tx.ExecContext(ctx, `
INSERT INTO llm_providers (provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(provider_id) DO UPDATE SET
	display_name = excluded.display_name,
	protocol = excluded.protocol,
	base_url = excluded.base_url,
	api_key = excluded.api_key,
	models_json = excluded.models_json,
	enabled = excluded.enabled,
	is_default = excluded.is_default,
	default_model_id = excluded.default_model_id,
	updated_at = excluded.updated_at
`, rec.ProviderID, rec.DisplayName, rec.Protocol, rec.BaseURL, apiKey, item.modelsJSON, enabledInt, defaultInt, rec.DefaultModelID, createdAt, now)
		if err != nil {
			return ImportLLMProvidersResult{}, fmt.Errorf("store: import llm provider %q: %w", rec.ProviderID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return ImportLLMProvidersResult{}, err
	}
	return res, nil
}

func sameOriginURL(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

type scanner interface {
	Scan(dest ...any) error
}

func scanLLMProvider(row scanner) (LLMProviderRecord, error) {
	var rec LLMProviderRecord
	var modelsJSON, createdStr, updatedStr string
	var enabledInt, defaultInt int
	if err := row.Scan(
		&rec.ProviderID, &rec.DisplayName, &rec.Protocol, &rec.BaseURL, &rec.APIKey,
		&modelsJSON, &enabledInt, &defaultInt, &rec.DefaultModelID, &createdStr, &updatedStr,
	); err != nil {
		return LLMProviderRecord{}, err
	}
	rec.Enabled = enabledInt != 0
	rec.IsDefault = defaultInt != 0
	_ = json.Unmarshal([]byte(modelsJSON), &rec.Models)
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	return rec, nil
}
