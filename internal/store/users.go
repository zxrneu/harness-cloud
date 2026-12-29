package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// UserStatus tracks whether a local user account is allowed to sign in and access their tenant.
type UserStatus string

const (
	UserActive   UserStatus = "active"
	UserDisabled UserStatus = "disabled"
)

// ErrUserAlreadyExists indicates a username already exists when creating a new user.
var ErrUserAlreadyExists = errors.New("store: user already exists")

// UserRecord stores a local dsh-cloud user account bound 1:1 to tenant_id == username.
type UserRecord struct {
	Username             string
	DisplayName          string
	Email                string
	PasswordHash         string
	Status               UserStatus
	MustChangePassword   bool
	DefaultWorkspace     string
	PiRoamSharingEnabled bool
	LastLoginAt          *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// UserSessionRecord stores one stateful browser session backed by a SHA-256 hashed opaque token.
type UserSessionRecord struct {
	SessionID  string
	TokenHash  string
	Username   string
	UserAgent  string
	IPAddr     string
	RememberMe bool
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}

// SessionAuthView joins a session record with its owning user record for single-query authentication.
type SessionAuthView struct {
	Session UserSessionRecord
	User    UserRecord
}

// AdminUserRecord joins user metadata with active session counts and tenant/instance summary.
type AdminUserRecord struct {
	User               UserRecord
	ActiveSessionCount int
	HasTenant          bool
	TenantState        InstanceState
	LLMTokenQuota      int64
	LLMTokensUsed      int64
	DiskQuotaBytes     int64
}

// MaxSessionsPerUser bounds concurrent active user_sessions rows per user (evicting oldest on insert).
const MaxSessionsPerUser = 32

// AdminSessionRecord stores one revocable stateful administrator browser session.
type AdminSessionRecord struct {
	SessionID  string
	TokenHash  string
	Username   string
	UserAgent  string
	IPAddr     string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}

// CreateUser inserts a new local user, returning ErrUserAlreadyExists on duplicate username.
func (s *Store) CreateUser(ctx context.Context, rec UserRecord) (UserRecord, error) {
	now := formatTime(time.Now())
	status := rec.Status
	if status == "" {
		status = UserActive
	}
	defaultWS := string(NormalizeWorkspaceKindOrDefault(rec.DefaultWorkspace))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UserRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
INSERT INTO users (username, display_name, email, password_hash, status, must_change_password, default_workspace, pi_roam_sharing_enabled, last_login_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)
ON CONFLICT(username) DO NOTHING
`, rec.Username, rec.DisplayName, rec.Email, rec.PasswordHash, string(status), boolToInt(rec.MustChangePassword), defaultWS, boolToInt(rec.PiRoamSharingEnabled), now, now)
	if err != nil {
		return UserRecord{}, fmt.Errorf("store: create user: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return UserRecord{}, err
	}
	if affected == 0 {
		return UserRecord{}, ErrUserAlreadyExists
	}
	created, err := getUserQuery(ctx, tx, rec.Username)
	if err != nil {
		return UserRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return UserRecord{}, err
	}
	return created, nil
}

// CreateUserWithTenant atomically creates a local user and creates (or, when allowAdoptExistingTenant is true,
// binds to an already-existing historical) tenant + stopped instance record.
// Public self-registration MUST pass allowAdoptExistingTenant=false so anonymous callers cannot hijack
// an unbound historical or preserved tenant volume.
func (s *Store) CreateUserWithTenant(ctx context.Context, userRec UserRecord, tenantRec TenantRecord, allowAdoptExistingTenant bool) (UserRecord, error) {
	now := formatTime(time.Now())
	status := userRec.Status
	if status == "" {
		status = UserActive
	}
	defaultWS := NormalizeWorkspaceKindOrDefault(userRec.DefaultWorkspace)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UserRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
INSERT INTO users (username, display_name, email, password_hash, status, must_change_password, default_workspace, pi_roam_sharing_enabled, last_login_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)
ON CONFLICT(username) DO NOTHING
`, userRec.Username, userRec.DisplayName, userRec.Email, userRec.PasswordHash, string(status), boolToInt(userRec.MustChangePassword), string(defaultWS), boolToInt(userRec.PiRoamSharingEnabled), now, now)
	if err != nil {
		return UserRecord{}, fmt.Errorf("store: create user: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return UserRecord{}, err
	}
	if affected == 0 {
		return UserRecord{}, ErrUserAlreadyExists
	}

	tenantID := tenantRec.TenantID
	if tenantID == "" {
		tenantID = userRec.Username
	}
	slug, err := allocatePreviewSlugTx(ctx, tx, tenantID, tenantRec.PreviewSlug)
	if err != nil {
		return UserRecord{}, fmt.Errorf("store: allocate preview slug for user: %w", err)
	}
	tRes, err := tx.ExecContext(ctx, `
INSERT INTO tenants (tenant_id, node_id, driver, volume_path, disk_quota_bytes, llm_token_quota, llm_tokens_used, preview_slug, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
ON CONFLICT(tenant_id) DO NOTHING
`, tenantID, tenantRec.NodeID, tenantRec.Driver, tenantRec.VolumePath, tenantRec.DiskQuotaBytes, tenantRec.LLMTokenQuota, slug, now, now)
	if err != nil {
		return UserRecord{}, fmt.Errorf("store: ensure tenant for user: %w", err)
	}
	if !allowAdoptExistingTenant {
		tAffected, err := tRes.RowsAffected()
		if err != nil {
			return UserRecord{}, err
		}
		if tAffected == 0 {
			return UserRecord{}, ErrTenantAlreadyExists
		}
	}

	initialAgent := AgentForWorkspace(defaultWS)
	if _, err := tx.ExecContext(ctx, `
INSERT INTO instances (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, ?, '', '', ?, NULL, ?)
ON CONFLICT(tenant_id, agent_type) DO NOTHING
`, tenantID, string(initialAgent), string(StateStopped), now, now); err != nil {
		return UserRecord{}, fmt.Errorf("store: ensure instance for user: %w", err)
	}
	if initialAgent != AgentDSH {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO instances (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
VALUES (?, ?, ?, '', '', ?, NULL, ?)
ON CONFLICT(tenant_id, agent_type) DO NOTHING
`, tenantID, string(AgentDSH), string(StateStopped), now, now); err != nil {
			return UserRecord{}, fmt.Errorf("store: ensure dsh instance for user: %w", err)
		}
	}

	created, err := getUserQuery(ctx, tx, userRec.Username)
	if err != nil {
		return UserRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return UserRecord{}, err
	}
	return created, nil
}

// GetUser fetches a user record by username, or returns sql.ErrNoRows if absent.
func (s *Store) GetUser(ctx context.Context, username string) (UserRecord, error) {
	return getUserQuery(ctx, s.reader(), username)
}

func getUserQuery(ctx context.Context, q queryRower, username string) (UserRecord, error) {
	row := q.QueryRowContext(ctx, `
SELECT username, display_name, email, password_hash, status, must_change_password, default_workspace, pi_roam_sharing_enabled, last_login_at, created_at, updated_at
FROM users WHERE username = ?
`, username)
	return scanUser(row)
}

func scanUser(row scanner) (UserRecord, error) {
	var rec UserRecord
	var statusStr, defaultWS, createdStr, updatedStr string
	var mustChangeInt, piRoamSharingInt int
	var lastLoginStr sql.NullString
	if err := row.Scan(
		&rec.Username, &rec.DisplayName, &rec.Email, &rec.PasswordHash,
		&statusStr, &mustChangeInt, &defaultWS, &piRoamSharingInt, &lastLoginStr, &createdStr, &updatedStr,
	); err != nil {
		return UserRecord{}, err
	}
	rec.Status = UserStatus(statusStr)
	rec.MustChangePassword = mustChangeInt != 0
	rec.DefaultWorkspace = string(NormalizeWorkspaceKindOrDefault(defaultWS))
	rec.PiRoamSharingEnabled = piRoamSharingInt != 0
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	rec.LastLoginAt = parseNullTime(lastLoginStr)
	return rec, nil
}

// ListAdminUsers returns all users joined with active session counts and tenant quota/state metadata.
func (s *Store) ListAdminUsers(ctx context.Context, now time.Time) ([]AdminUserRecord, error) {
	nowStr := formatTime(now)
	rows, err := s.reader().QueryContext(ctx, `
SELECT
	u.username, u.display_name, u.email, u.password_hash, u.status, u.must_change_password, u.default_workspace, u.pi_roam_sharing_enabled,
	u.last_login_at, u.created_at, u.updated_at,
	(SELECT COUNT(1) FROM user_sessions s WHERE s.username = u.username AND s.expires_at > ?),
	CASE WHEN t.tenant_id IS NOT NULL THEN 1 ELSE 0 END,
	COALESCE((
		SELECT i.state FROM instances i
		WHERE i.tenant_id = u.username
		ORDER BY CASE i.state WHEN 'running' THEN 0 WHEN 'starting' THEN 1 WHEN 'stopping' THEN 2 ELSE 3 END
		LIMIT 1
	), ?),
	COALESCE(t.llm_token_quota, 0),
	COALESCE(t.llm_tokens_used, 0),
	COALESCE(t.disk_quota_bytes, 0)
FROM users u
LEFT JOIN tenants t ON t.tenant_id = u.username
ORDER BY u.created_at DESC, u.username ASC
`, nowStr, string(StateStopped))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AdminUserRecord, 0)
	for rows.Next() {
		rec, err := scanAdminUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetAdminUser returns one user joined with active session counts and tenant quota/state metadata.
func (s *Store) GetAdminUser(ctx context.Context, username string, now time.Time) (AdminUserRecord, error) {
	nowStr := formatTime(now)
	row := s.reader().QueryRowContext(ctx, `
SELECT
	u.username, u.display_name, u.email, u.password_hash, u.status, u.must_change_password, u.default_workspace, u.pi_roam_sharing_enabled,
	u.last_login_at, u.created_at, u.updated_at,
	(SELECT COUNT(1) FROM user_sessions s WHERE s.username = u.username AND s.expires_at > ?),
	CASE WHEN t.tenant_id IS NOT NULL THEN 1 ELSE 0 END,
	COALESCE((
		SELECT i.state FROM instances i
		WHERE i.tenant_id = u.username
		ORDER BY CASE i.state WHEN 'running' THEN 0 WHEN 'starting' THEN 1 WHEN 'stopping' THEN 2 ELSE 3 END
		LIMIT 1
	), ?),
	COALESCE(t.llm_token_quota, 0),
	COALESCE(t.llm_tokens_used, 0),
	COALESCE(t.disk_quota_bytes, 0)
FROM users u
LEFT JOIN tenants t ON t.tenant_id = u.username
WHERE u.username = ?
`, nowStr, string(StateStopped), username)
	return scanAdminUser(row)
}

func scanAdminUser(row scanner) (AdminUserRecord, error) {
	var rec AdminUserRecord
	var statusStr, defaultWS, createdStr, updatedStr, stateStr string
	var mustChangeInt, piRoamSharingInt, hasTenantInt int
	var lastLoginStr sql.NullString
	if err := row.Scan(
		&rec.User.Username, &rec.User.DisplayName, &rec.User.Email, &rec.User.PasswordHash,
		&statusStr, &mustChangeInt, &defaultWS, &piRoamSharingInt, &lastLoginStr, &createdStr, &updatedStr,
		&rec.ActiveSessionCount, &hasTenantInt, &stateStr,
		&rec.LLMTokenQuota, &rec.LLMTokensUsed, &rec.DiskQuotaBytes,
	); err != nil {
		return AdminUserRecord{}, err
	}
	rec.User.Status = UserStatus(statusStr)
	rec.User.MustChangePassword = mustChangeInt != 0
	rec.User.DefaultWorkspace = string(NormalizeWorkspaceKindOrDefault(defaultWS))
	rec.User.PiRoamSharingEnabled = piRoamSharingInt != 0
	rec.User.CreatedAt = parseTime(createdStr)
	rec.User.UpdatedAt = parseTime(updatedStr)
	rec.User.LastLoginAt = parseNullTime(lastLoginStr)
	rec.HasTenant = hasTenantInt != 0
	rec.TenantState = InstanceState(stateStr)
	return rec, nil
}

// ListUnboundTenants returns tenants that do not yet have a matching local user account.
func (s *Store) ListUnboundTenants(ctx context.Context) ([]TenantInstanceRecord, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT
	t.tenant_id, t.node_id, t.driver, t.volume_path, t.disk_quota_bytes,
	t.llm_token_quota, t.llm_tokens_used, t.preview_slug, t.created_at, t.updated_at,
	COALESCE(i.agent_type, 'dsh'), COALESCE(i.state, ?), COALESCE(i.runtime_id, ''), COALESCE(i.endpoint, ''),
	COALESCE(i.last_traffic_at, t.created_at), i.next_scheduled_at, COALESCE(i.updated_at, t.updated_at)
FROM tenants t
LEFT JOIN instances i ON t.tenant_id = i.tenant_id AND i.agent_type = 'dsh'
LEFT JOIN users u ON u.username = t.tenant_id
WHERE u.username IS NULL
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

// UpdateUserProfile updates a user's display name and email address.
func (s *Store) UpdateUserProfile(ctx context.Context, username, displayName, email string) (UserRecord, error) {
	return s.UpdateUserSettings(ctx, username, &displayName, &email, nil, nil)
}

// UpdateUserSettings atomically updates any non-nil user profile/preference fields in a single transaction.
func (s *Store) UpdateUserSettings(ctx context.Context, username string, displayName, email *string, defaultWorkspace *WorkspaceKind, piRoamSharingEnabled *bool) (UserRecord, error) {
	now := formatTime(time.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UserRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := getUserQuery(ctx, tx, username)
	if err != nil {
		return UserRecord{}, err
	}
	nextDisplay := cur.DisplayName
	if displayName != nil {
		nextDisplay = *displayName
	}
	nextEmail := cur.Email
	if email != nil {
		nextEmail = *email
	}
	nextWS := cur.DefaultWorkspace
	if defaultWorkspace != nil {
		ws, err := NormalizeWorkspaceKind(string(*defaultWorkspace))
		if err != nil {
			return UserRecord{}, err
		}
		nextWS = string(ws)
	}
	nextShare := cur.PiRoamSharingEnabled
	if piRoamSharingEnabled != nil {
		nextShare = *piRoamSharingEnabled
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE users
SET display_name = ?, email = ?, default_workspace = ?, pi_roam_sharing_enabled = ?, updated_at = ?
WHERE username = ?
`, nextDisplay, nextEmail, nextWS, boolToInt(nextShare), now, username); err != nil {
		return UserRecord{}, err
	}
	updated, err := getUserQuery(ctx, tx, username)
	if err != nil {
		return UserRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return UserRecord{}, err
	}
	return updated, nil
}

// UpdateUserDefaultWorkspace updates a user's preferred landing workspace ("dsh", "pi-web", or "pi-roam").
func (s *Store) UpdateUserDefaultWorkspace(ctx context.Context, username, defaultWorkspace string) (UserRecord, error) {
	ws, err := NormalizeWorkspaceKind(defaultWorkspace)
	if err != nil {
		return UserRecord{}, err
	}
	return s.UpdateUserSettings(ctx, username, nil, nil, &ws, nil)
}

// UpdateUserPiRoamSharing updates whether a user allows external/cross-tenant Pi Roam collaboration via /r/<username>/*.
func (s *Store) UpdateUserPiRoamSharing(ctx context.Context, username string, enabled bool) (UserRecord, error) {
	return s.UpdateUserSettings(ctx, username, nil, nil, nil, &enabled)
}

// UpdateUserStatus updates a user's active/disabled status. Disabling atomically revokes all sessions.
func (s *Store) UpdateUserStatus(ctx context.Context, username string, status UserStatus) (UserRecord, error) {
	if status != UserActive && status != UserDisabled {
		return UserRecord{}, fmt.Errorf("store: invalid user status %q", status)
	}
	now := formatTime(time.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UserRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
UPDATE users SET status = ?, updated_at = ?
WHERE username = ?
`, string(status), now, username)
	if err != nil {
		return UserRecord{}, err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return UserRecord{}, sql.ErrNoRows
	}
	if status == UserDisabled {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE username = ?`, username); err != nil {
			return UserRecord{}, err
		}
	}
	updated, err := getUserQuery(ctx, tx, username)
	if err != nil {
		return UserRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return UserRecord{}, err
	}
	return updated, nil
}

// UpdateUserPassword updates a user's password hash and must_change_password flag, atomically
// revoking all sessions except keepSessionID (or all sessions if keepSessionID is empty).
func (s *Store) UpdateUserPassword(ctx context.Context, username, passwordHash string, mustChangePassword bool, keepSessionID string) (UserRecord, error) {
	now := formatTime(time.Now())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UserRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
UPDATE users SET password_hash = ?, must_change_password = ?, updated_at = ?
WHERE username = ?
`, passwordHash, boolToInt(mustChangePassword), now, username)
	if err != nil {
		return UserRecord{}, err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return UserRecord{}, sql.ErrNoRows
	}

	if keepSessionID == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE username = ?`, username); err != nil {
			return UserRecord{}, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_sessions WHERE username = ? AND session_id != ?`, username, keepSessionID); err != nil {
			return UserRecord{}, err
		}
	}

	updated, err := getUserQuery(ctx, tx, username)
	if err != nil {
		return UserRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return UserRecord{}, err
	}
	return updated, nil
}

// TouchUserLastLogin records a user's latest successful login timestamp.
func (s *Store) TouchUserLastLogin(ctx context.Context, username string, at time.Time) error {
	ts := formatTime(at)
	_, err := s.db.ExecContext(ctx, `
UPDATE users SET last_login_at = ?, updated_at = ? WHERE username = ?
`, ts, ts, username)
	return err
}

// DeleteUser removes a local user account (and cascades to all user_sessions).
func (s *Store) DeleteUser(ctx context.Context, username string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE username = ?`, username)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

// CreateSession persists a new stateful browser session record and evicts oldest sessions
// beyond MaxSessionsPerUser to prevent unbounded DB growth.
func (s *Store) CreateSession(ctx context.Context, rec UserSessionRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO user_sessions (session_id, token_hash, username, user_agent, ip_addr, remember_me, created_at, last_seen_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
`, rec.SessionID, rec.TokenHash, rec.Username, rec.UserAgent, rec.IPAddr, boolToInt(rec.RememberMe),
		formatTime(rec.CreatedAt), formatTime(rec.LastSeenAt), formatTime(rec.ExpiresAt)); err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx, `
DELETE FROM user_sessions
WHERE username = ? AND session_id NOT IN (
	SELECT session_id FROM user_sessions
	WHERE username = ?
	ORDER BY last_seen_at DESC, created_at DESC
	LIMIT ?
)
`, rec.Username, rec.Username, MaxSessionsPerUser); err != nil {
		return err
	}
	return tx.Commit()
}

// LookupSessionByTokenHash fetches a session joined with its owning user in one query.
func (s *Store) LookupSessionByTokenHash(ctx context.Context, tokenHash string) (SessionAuthView, error) {
	row := s.reader().QueryRowContext(ctx, `
SELECT
	s.session_id, s.token_hash, s.username, s.user_agent, s.ip_addr, s.remember_me,
	s.created_at, s.last_seen_at, s.expires_at,
	u.username, u.display_name, u.email, u.password_hash, u.status, u.must_change_password, u.default_workspace, u.pi_roam_sharing_enabled,
	u.last_login_at, u.created_at, u.updated_at
FROM user_sessions s
JOIN users u ON u.username = s.username
WHERE s.token_hash = ?
`, tokenHash)

	var out SessionAuthView
	var rememberInt, mustChangeInt, piRoamSharingInt int
	var sCreated, sLastSeen, sExpires string
	var statusStr, defaultWS, uCreated, uUpdated string
	var uLastLogin sql.NullString
	if err := row.Scan(
		&out.Session.SessionID, &out.Session.TokenHash, &out.Session.Username,
		&out.Session.UserAgent, &out.Session.IPAddr, &rememberInt,
		&sCreated, &sLastSeen, &sExpires,
		&out.User.Username, &out.User.DisplayName, &out.User.Email, &out.User.PasswordHash,
		&statusStr, &mustChangeInt, &defaultWS, &piRoamSharingInt, &uLastLogin, &uCreated, &uUpdated,
	); err != nil {
		return SessionAuthView{}, err
	}
	out.Session.RememberMe = rememberInt != 0
	out.Session.CreatedAt = parseTime(sCreated)
	out.Session.LastSeenAt = parseTime(sLastSeen)
	out.Session.ExpiresAt = parseTime(sExpires)
	out.User.Status = UserStatus(statusStr)
	out.User.MustChangePassword = mustChangeInt != 0
	out.User.DefaultWorkspace = string(NormalizeWorkspaceKindOrDefault(defaultWS))
	out.User.PiRoamSharingEnabled = piRoamSharingInt != 0
	out.User.CreatedAt = parseTime(uCreated)
	out.User.UpdatedAt = parseTime(uUpdated)
	out.User.LastLoginAt = parseNullTime(uLastLogin)
	return out, nil
}

// TouchSession updates last_seen_at and optionally slides expires_at forward.
func (s *Store) TouchSession(ctx context.Context, sessionID string, lastSeenAt time.Time, newExpiresAt *time.Time) error {
	if newExpiresAt != nil {
		_, err := s.db.ExecContext(ctx, `
UPDATE user_sessions SET last_seen_at = ?, expires_at = ?
WHERE session_id = ?
`, formatTime(lastSeenAt), formatTime(*newExpiresAt), sessionID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE user_sessions SET last_seen_at = ?
WHERE session_id = ?
`, formatTime(lastSeenAt), sessionID)
	return err
}

// ListUserSessions lists active (unexpired) sessions for a user, most recently seen first.
func (s *Store) ListUserSessions(ctx context.Context, username string, now time.Time) ([]UserSessionRecord, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT session_id, token_hash, username, user_agent, ip_addr, remember_me, created_at, last_seen_at, expires_at
FROM user_sessions
WHERE username = ? AND expires_at > ?
ORDER BY last_seen_at DESC, created_at DESC
`, username, formatTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]UserSessionRecord, 0)
	for rows.Next() {
		var rec UserSessionRecord
		var rememberInt int
		var createdStr, lastSeenStr, expiresStr string
		if err := rows.Scan(
			&rec.SessionID, &rec.TokenHash, &rec.Username, &rec.UserAgent, &rec.IPAddr,
			&rememberInt, &createdStr, &lastSeenStr, &expiresStr,
		); err != nil {
			return nil, err
		}
		rec.RememberMe = rememberInt != 0
		rec.CreatedAt = parseTime(createdStr)
		rec.LastSeenAt = parseTime(lastSeenStr)
		rec.ExpiresAt = parseTime(expiresStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// DeleteSessionByHash revokes one session identified by its token hash.
func (s *Store) DeleteSessionByHash(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM user_sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteSessionByID revokes one session owned by username, returning sql.ErrNoRows if absent.
func (s *Store) DeleteSessionByID(ctx context.Context, username, sessionID string) error {
	res, err := s.db.ExecContext(ctx, `
DELETE FROM user_sessions WHERE username = ? AND session_id = ?
`, username, sessionID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

// DeleteUserSessions revokes all sessions for username except exceptSessionID (if non-empty).
func (s *Store) DeleteUserSessions(ctx context.Context, username, exceptSessionID string) (int64, error) {
	var (
		res sql.Result
		err error
	)
	if exceptSessionID == "" {
		res, err = s.db.ExecContext(ctx, `DELETE FROM user_sessions WHERE username = ?`, username)
	} else {
		res, err = s.db.ExecContext(ctx, `DELETE FROM user_sessions WHERE username = ? AND session_id != ?`, username, exceptSessionID)
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CreateAdminSession persists a revocable stateful administrator browser session.
func (s *Store) CreateAdminSession(ctx context.Context, rec AdminSessionRecord) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO admin_sessions (session_id, token_hash, username, user_agent, ip_addr, created_at, last_seen_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
`, rec.SessionID, rec.TokenHash, rec.Username, rec.UserAgent, rec.IPAddr,
		formatTime(rec.CreatedAt), formatTime(rec.LastSeenAt), formatTime(rec.ExpiresAt)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM admin_sessions
WHERE session_id NOT IN (
	SELECT session_id FROM admin_sessions
	ORDER BY last_seen_at DESC, created_at DESC
	LIMIT ?
)
`, MaxSessionsPerUser); err != nil {
		return err
	}
	return tx.Commit()
}

// LookupAdminSessionByTokenHash fetches an administrator session by its SHA-256 token hash.
func (s *Store) LookupAdminSessionByTokenHash(ctx context.Context, tokenHash string) (AdminSessionRecord, error) {
	row := s.reader().QueryRowContext(ctx, `
SELECT session_id, token_hash, username, user_agent, ip_addr, created_at, last_seen_at, expires_at
FROM admin_sessions WHERE token_hash = ?
`, tokenHash)
	var rec AdminSessionRecord
	var createdStr, lastSeenStr, expiresStr string
	if err := row.Scan(
		&rec.SessionID, &rec.TokenHash, &rec.Username, &rec.UserAgent, &rec.IPAddr,
		&createdStr, &lastSeenStr, &expiresStr,
	); err != nil {
		return AdminSessionRecord{}, err
	}
	rec.CreatedAt = parseTime(createdStr)
	rec.LastSeenAt = parseTime(lastSeenStr)
	rec.ExpiresAt = parseTime(expiresStr)
	return rec, nil
}

// TouchAdminSession updates last_seen_at and optionally slides expires_at forward for an admin session.
func (s *Store) TouchAdminSession(ctx context.Context, sessionID string, lastSeenAt time.Time, newExpiresAt *time.Time) error {
	if newExpiresAt != nil {
		_, err := s.db.ExecContext(ctx, `
UPDATE admin_sessions SET last_seen_at = ?, expires_at = ?
WHERE session_id = ?
`, formatTime(lastSeenAt), formatTime(*newExpiresAt), sessionID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE admin_sessions SET last_seen_at = ?
WHERE session_id = ?
`, formatTime(lastSeenAt), sessionID)
	return err
}

// DeleteAdminSessionByHash revokes one administrator session identified by its token hash.
func (s *Store) DeleteAdminSessionByHash(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteExpiredSessions purges all expired rows from user_sessions and admin_sessions.
func (s *Store) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	ts := formatTime(now)
	res, err := s.db.ExecContext(ctx, `DELETE FROM user_sessions WHERE expires_at <= ?`, ts)
	if err != nil {
		return 0, err
	}
	n1, _ := res.RowsAffected()
	res2, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE expires_at <= ?`, ts)
	if err != nil {
		return n1, err
	}
	n2, _ := res2.RowsAffected()
	return n1 + n2, nil
}
