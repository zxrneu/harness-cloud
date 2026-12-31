package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SandboxState identifies one of the 4 states in the SandboxBroker lifecycle state machine.
type SandboxState string

const (
	SandboxStateWarmPool  SandboxState = "warm_pool"
	SandboxStateActive    SandboxState = "active"
	SandboxStatePaused    SandboxState = "paused"
	SandboxStateDestroyed SandboxState = "destroyed"
)

// ErrSandboxTaintViolation is returned whenever an insert or update attempts to wash, clear,
// or cross-tenant reassign a sandbox's tainted_tenant_id or run an active/paused sandbox untainted.
var ErrSandboxTaintViolation = errors.New("store: sandbox tainted_tenant_id is immutable once set")

// SandboxRecord stores persistent lifecycle and single-tenant taint metadata for a remote tool sandbox.
type SandboxRecord struct {
	SandboxID              string       `json:"sandboxId"`
	Backend                string       `json:"backend"`
	RuntimeID              string       `json:"runtimeId,omitempty"`
	State                  SandboxState `json:"state"`
	TaintedTenantID        string       `json:"taintedTenantId"`
	SessionID              string       `json:"sessionId,omitempty"`
	NodeID                 string       `json:"nodeId,omitempty"`
	Endpoint               string       `json:"endpoint,omitempty"`
	EnvdAccessToken        string       `json:"-"`
	ImageDigest            string       `json:"imageDigest,omitempty"`
	SkillManifestHash      string       `json:"skillManifestHash,omitempty"`
	WorkspacePath          string       `json:"workspacePath,omitempty"`
	ActiveLeases           int          `json:"activeLeases"`
	ColdRebuilt            bool         `json:"coldRebuilt"`
	RecreatedNoticePending bool         `json:"recreatedNoticePending,omitempty"`
	CreatedAt              time.Time    `json:"createdAt"`
	ClaimedAt              *time.Time   `json:"claimedAt,omitempty"`
	LastActiveAt           time.Time    `json:"lastActiveAt"`
	PausedAt               *time.Time   `json:"pausedAt,omitempty"`
	DestroyedAt            *time.Time   `json:"destroyedAt,omitempty"`
	UpdatedAt              time.Time    `json:"updatedAt"`
}

func validateSandboxStateAndTaint(state SandboxState, taintedTenantID string) error {
	switch state {
	case SandboxStateWarmPool:
		if taintedTenantID != "" {
			return fmt.Errorf("%w: warm_pool sandbox cannot carry tainted_tenant_id %q", ErrSandboxTaintViolation, taintedTenantID)
		}
	case SandboxStateActive, SandboxStatePaused:
		if strings.TrimSpace(taintedTenantID) == "" {
			return fmt.Errorf("%w: %s sandbox requires non-empty tainted_tenant_id", ErrSandboxTaintViolation, state)
		}
	case SandboxStateDestroyed:
		// Both tainted (after tenant lifecycle) and untainted (evicted warm_pool standby) sandboxes may transition to destroyed.
	default:
		return fmt.Errorf("store: invalid sandbox state %q", state)
	}
	return nil
}

func mapSandboxSQLError(err error) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "taint") {
		return fmt.Errorf("%w: %v", ErrSandboxTaintViolation, err)
	}
	return err
}

func formatOptionalTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return formatTime(*t)
}

const sandboxSelectCols = `
sandbox_id, backend, runtime_id, state, tainted_tenant_id, session_id, node_id, endpoint,
envd_access_token, image_digest, skill_manifest_hash, workspace_path, active_leases,
cold_rebuilt, recreated_notice_pending, created_at, claimed_at, last_active_at,
paused_at, destroyed_at, updated_at
`

// CreateSandbox inserts a brand-new sandbox row, enforcing state/taint invariants and encrypting EnvdAccessToken.
func (s *Store) CreateSandbox(ctx context.Context, rec SandboxRecord) (SandboxRecord, error) {
	rec.SandboxID = strings.TrimSpace(rec.SandboxID)
	if rec.SandboxID == "" {
		return SandboxRecord{}, errors.New("store: sandbox_id is required")
	}
	rec.TaintedTenantID = strings.TrimSpace(rec.TaintedTenantID)
	if err := validateSandboxStateAndTaint(rec.State, rec.TaintedTenantID); err != nil {
		return SandboxRecord{}, err
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.LastActiveAt.IsZero() {
		rec.LastActiveAt = rec.CreatedAt
	}
	rec.UpdatedAt = now

	encToken := ""
	if rec.EnvdAccessToken != "" {
		var err error
		encToken, err = s.encryptSecret(sandboxTokenAAD(rec.SandboxID), rec.EnvdAccessToken)
		if err != nil {
			return SandboxRecord{}, err
		}
	}

	_, err := s.db.ExecContext(ctx, `
INSERT INTO sandboxes (
	sandbox_id, backend, runtime_id, state, tainted_tenant_id, session_id, node_id, endpoint,
	envd_access_token, image_digest, skill_manifest_hash, workspace_path, active_leases,
	cold_rebuilt, recreated_notice_pending, created_at, claimed_at, last_active_at,
	paused_at, destroyed_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`,
		rec.SandboxID, rec.Backend, rec.RuntimeID, string(rec.State), rec.TaintedTenantID,
		rec.SessionID, rec.NodeID, rec.Endpoint, encToken, rec.ImageDigest,
		rec.SkillManifestHash, rec.WorkspacePath, rec.ActiveLeases,
		boolToInt(rec.ColdRebuilt), boolToInt(rec.RecreatedNoticePending),
		formatTime(rec.CreatedAt), formatOptionalTime(rec.ClaimedAt),
		formatTime(rec.LastActiveAt), formatOptionalTime(rec.PausedAt),
		formatOptionalTime(rec.DestroyedAt), formatTime(rec.UpdatedAt),
	)
	if err != nil {
		return SandboxRecord{}, mapSandboxSQLError(err)
	}
	return s.GetSandbox(ctx, rec.SandboxID)
}

// GetSandbox retrieves one persisted sandbox record by sandbox_id.
func (s *Store) GetSandbox(ctx context.Context, sandboxID string) (SandboxRecord, error) {
	row := s.reader().QueryRowContext(ctx, `SELECT `+sandboxSelectCols+` FROM sandboxes WHERE sandbox_id = ?`, sandboxID)
	return s.scanSandbox(row)
}

// ClaimWarmSandbox atomically transitions an untainted warm_pool sandbox to active and stamps tainted_tenant_id.
func (s *Store) ClaimWarmSandbox(ctx context.Context, sandboxID, tenantID, sessionID, workspacePath string, activeLeases int, at time.Time) (SandboxRecord, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return SandboxRecord{}, fmt.Errorf("%w: tenant_id is required to claim warm sandbox", ErrSandboxTaintViolation)
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	atStr := formatTime(at)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SandboxRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curState, curTaint string
	if err := tx.QueryRowContext(ctx, `SELECT state, tainted_tenant_id FROM sandboxes WHERE sandbox_id = ?`, sandboxID).Scan(&curState, &curTaint); err != nil {
		return SandboxRecord{}, err
	}
	if curTaint != "" && curTaint != tenantID {
		return SandboxRecord{}, ErrSandboxTaintViolation
	}
	if SandboxState(curState) != SandboxStateWarmPool || curTaint != "" {
		return SandboxRecord{}, fmt.Errorf("%w: sandbox %s is in state %s (taint=%q), cannot claim from warm_pool", ErrSandboxTaintViolation, sandboxID, curState, curTaint)
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE sandboxes
SET state = ?, tainted_tenant_id = ?, session_id = ?, workspace_path = ?,
    active_leases = ?, claimed_at = ?, last_active_at = ?, updated_at = ?
WHERE sandbox_id = ?
`, string(SandboxStateActive), tenantID, sessionID, workspacePath, activeLeases, atStr, atStr, atStr, sandboxID); err != nil {
		return SandboxRecord{}, mapSandboxSQLError(err)
	}

	saved, err := s.scanSandbox(tx.QueryRowContext(ctx, `SELECT `+sandboxSelectCols+` FROM sandboxes WHERE sandbox_id = ?`, sandboxID))
	if err != nil {
		return SandboxRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SandboxRecord{}, err
	}
	return saved, nil
}

// UpsertSandbox inserts or updates a sandbox record inside a write transaction while strictly enforcing
// irreversible single-tenant taint and state invariants.
func (s *Store) UpsertSandbox(ctx context.Context, rec SandboxRecord) (SandboxRecord, error) {
	rec.SandboxID = strings.TrimSpace(rec.SandboxID)
	if rec.SandboxID == "" {
		return SandboxRecord{}, errors.New("store: sandbox_id is required")
	}
	rec.TaintedTenantID = strings.TrimSpace(rec.TaintedTenantID)
	if err := validateSandboxStateAndTaint(rec.State, rec.TaintedTenantID); err != nil {
		return SandboxRecord{}, err
	}

	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	if rec.LastActiveAt.IsZero() {
		rec.LastActiveAt = rec.CreatedAt
	}
	rec.UpdatedAt = now

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SandboxRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var oldTaint, oldEncToken, oldCreatedStr string
	err = tx.QueryRowContext(ctx, `SELECT tainted_tenant_id, envd_access_token, created_at FROM sandboxes WHERE sandbox_id = ?`, rec.SandboxID).
		Scan(&oldTaint, &oldEncToken, &oldCreatedStr)
	existed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return SandboxRecord{}, err
	}
	if existed {
		if oldTaint != "" && (rec.TaintedTenantID != oldTaint || rec.State == SandboxStateWarmPool) {
			return SandboxRecord{}, ErrSandboxTaintViolation
		}
		if oldCreatedStr != "" {
			rec.CreatedAt = parseTime(oldCreatedStr)
		}
	}

	encToken := oldEncToken
	if rec.EnvdAccessToken != "" {
		encToken, err = s.encryptSecret(sandboxTokenAAD(rec.SandboxID), rec.EnvdAccessToken)
		if err != nil {
			return SandboxRecord{}, err
		}
	}

	_, err = tx.ExecContext(ctx, `
INSERT INTO sandboxes (
	sandbox_id, backend, runtime_id, state, tainted_tenant_id, session_id, node_id, endpoint,
	envd_access_token, image_digest, skill_manifest_hash, workspace_path, active_leases,
	cold_rebuilt, recreated_notice_pending, created_at, claimed_at, last_active_at,
	paused_at, destroyed_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(sandbox_id) DO UPDATE SET
	backend = excluded.backend,
	runtime_id = excluded.runtime_id,
	state = excluded.state,
	tainted_tenant_id = excluded.tainted_tenant_id,
	session_id = excluded.session_id,
	node_id = excluded.node_id,
	endpoint = excluded.endpoint,
	envd_access_token = excluded.envd_access_token,
	image_digest = excluded.image_digest,
	skill_manifest_hash = excluded.skill_manifest_hash,
	workspace_path = excluded.workspace_path,
	active_leases = excluded.active_leases,
	cold_rebuilt = excluded.cold_rebuilt,
	recreated_notice_pending = excluded.recreated_notice_pending,
	claimed_at = COALESCE(excluded.claimed_at, sandboxes.claimed_at),
	last_active_at = excluded.last_active_at,
	paused_at = excluded.paused_at,
	destroyed_at = excluded.destroyed_at,
	updated_at = excluded.updated_at
`,
		rec.SandboxID, rec.Backend, rec.RuntimeID, string(rec.State), rec.TaintedTenantID,
		rec.SessionID, rec.NodeID, rec.Endpoint, encToken, rec.ImageDigest,
		rec.SkillManifestHash, rec.WorkspacePath, rec.ActiveLeases,
		boolToInt(rec.ColdRebuilt), boolToInt(rec.RecreatedNoticePending),
		formatTime(rec.CreatedAt), formatOptionalTime(rec.ClaimedAt),
		formatTime(rec.LastActiveAt), formatOptionalTime(rec.PausedAt),
		formatOptionalTime(rec.DestroyedAt), formatTime(rec.UpdatedAt),
	)
	if err != nil {
		return SandboxRecord{}, mapSandboxSQLError(err)
	}

	saved, err := s.scanSandbox(tx.QueryRowContext(ctx, `SELECT `+sandboxSelectCols+` FROM sandboxes WHERE sandbox_id = ?`, rec.SandboxID))
	if err != nil {
		return SandboxRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SandboxRecord{}, err
	}
	return saved, nil
}

// UpdateSandboxLifecycle transitions an existing sandbox's lifecycle state and timestamps atomically.
func (s *Store) UpdateSandboxLifecycle(
	ctx context.Context,
	sandboxID string,
	nextState SandboxState,
	activeLeases int,
	sessionID string,
	coldRebuilt, recreatedNoticePending bool,
	at time.Time,
) (SandboxRecord, error) {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SandboxRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := s.scanSandbox(tx.QueryRowContext(ctx, `SELECT `+sandboxSelectCols+` FROM sandboxes WHERE sandbox_id = ?`, sandboxID))
	if err != nil {
		return SandboxRecord{}, err
	}
	if err := validateSandboxStateAndTaint(nextState, cur.TaintedTenantID); err != nil {
		return SandboxRecord{}, err
	}
	if nextState == SandboxStateWarmPool && cur.TaintedTenantID != "" {
		return SandboxRecord{}, ErrSandboxTaintViolation
	}

	if sessionID != "" {
		cur.SessionID = sessionID
	}
	lastActive := cur.LastActiveAt
	pausedAt := cur.PausedAt
	destroyedAt := cur.DestroyedAt

	switch nextState {
	case SandboxStateActive:
		lastActive = at
		pausedAt = nil
		destroyedAt = nil
	case SandboxStatePaused:
		pausedAt = &at
	case SandboxStateDestroyed:
		destroyedAt = &at
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE sandboxes
SET state = ?, active_leases = ?, session_id = ?, cold_rebuilt = ?, recreated_notice_pending = ?,
    last_active_at = ?, paused_at = ?, destroyed_at = ?, updated_at = ?
WHERE sandbox_id = ?
`,
		string(nextState), activeLeases, cur.SessionID,
		boolToInt(coldRebuilt), boolToInt(recreatedNoticePending),
		formatTime(lastActive), formatOptionalTime(pausedAt),
		formatOptionalTime(destroyedAt), formatTime(at), sandboxID,
	); err != nil {
		return SandboxRecord{}, mapSandboxSQLError(err)
	}

	saved, err := s.scanSandbox(tx.QueryRowContext(ctx, `SELECT `+sandboxSelectCols+` FROM sandboxes WHERE sandbox_id = ?`, sandboxID))
	if err != nil {
		return SandboxRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SandboxRecord{}, err
	}
	return saved, nil
}

// ListSandboxes lists all persisted sandboxes (or filters by stateFilter when non-empty).
func (s *Store) ListSandboxes(ctx context.Context, stateFilter SandboxState) ([]SandboxRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if stateFilter != "" {
		rows, err = s.reader().QueryContext(ctx, `
SELECT `+sandboxSelectCols+`
FROM sandboxes
WHERE state = ?
ORDER BY created_at ASC, sandbox_id ASC
`, string(stateFilter))
	} else {
		rows, err = s.reader().QueryContext(ctx, `
SELECT `+sandboxSelectCols+`
FROM sandboxes
ORDER BY created_at ASC, sandbox_id ASC
`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SandboxRecord, 0)
	for rows.Next() {
		rec, err := s.scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListSandboxesByTenant returns all sandboxes tainted to tenantID ordered most-recently-updated first.
func (s *Store) ListSandboxesByTenant(ctx context.Context, tenantID string) ([]SandboxRecord, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT `+sandboxSelectCols+`
FROM sandboxes
WHERE tainted_tenant_id = ?
ORDER BY updated_at DESC, sandbox_id ASC
`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]SandboxRecord, 0)
	for rows.Next() {
		rec, err := s.scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// DeleteSandbox deletes a sandbox row by ID, returning sql.ErrNoRows if absent.
func (s *Store) DeleteSandbox(ctx context.Context, sandboxID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sandboxes WHERE sandbox_id = ?`, sandboxID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) scanSandbox(row scanner) (SandboxRecord, error) {
	var rec SandboxRecord
	var stateStr, encToken, createdStr, lastActiveStr, updatedStr string
	var claimedStr, pausedStr, destroyedStr sql.NullString
	var coldInt, noticeInt int
	if err := row.Scan(
		&rec.SandboxID, &rec.Backend, &rec.RuntimeID, &stateStr, &rec.TaintedTenantID,
		&rec.SessionID, &rec.NodeID, &rec.Endpoint, &encToken, &rec.ImageDigest,
		&rec.SkillManifestHash, &rec.WorkspacePath, &rec.ActiveLeases,
		&coldInt, &noticeInt, &createdStr, &claimedStr, &lastActiveStr,
		&pausedStr, &destroyedStr, &updatedStr,
	); err != nil {
		return SandboxRecord{}, err
	}
	rec.State = SandboxState(stateStr)
	rec.ColdRebuilt = coldInt != 0
	rec.RecreatedNoticePending = noticeInt != 0
	rec.CreatedAt = parseTime(createdStr)
	rec.ClaimedAt = parseNullTime(claimedStr)
	rec.LastActiveAt = parseTime(lastActiveStr)
	rec.PausedAt = parseNullTime(pausedStr)
	rec.DestroyedAt = parseNullTime(destroyedStr)
	rec.UpdatedAt = parseTime(updatedStr)
	if encToken != "" {
		plain, err := s.decryptSecretAllowLegacy(sandboxTokenAAD(rec.SandboxID), encToken)
		if err != nil {
			return SandboxRecord{}, err
		}
		rec.EnvdAccessToken = plain
	}
	return rec, nil
}
