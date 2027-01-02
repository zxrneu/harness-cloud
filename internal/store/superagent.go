package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SuperAgentCollaboratorRole controls the inside-guest remoteAccess tier granted to a collaborator.
type SuperAgentCollaboratorRole string

const (
	SuperAgentRoleView  SuperAgentCollaboratorRole = "view"
	SuperAgentRoleWrite SuperAgentCollaboratorRole = "write"
)

// NormalizeSuperAgentCollaboratorRole validates and normalizes a collaborator role ("view" or "write").
func NormalizeSuperAgentCollaboratorRole(raw string) (SuperAgentCollaboratorRole, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(SuperAgentRoleWrite):
		return SuperAgentRoleWrite, nil
	case string(SuperAgentRoleView):
		return SuperAgentRoleView, nil
	default:
		return "", fmt.Errorf("unsupported collaborator role %q (expected view or write)", raw)
	}
}

// SuperAgentSettingsRecord stores per-tenant Super-agent lifecycle and host-side webhook verification settings.
type SuperAgentSettingsRecord struct {
	TenantID                string
	KeepAlive               bool
	WebhookEnabled          bool
	GitHubWebhookSecret     string
	GitLabWebhookSecret     string
	FeishuVerificationToken string
	FeishuEncryptKey        string
	LastWebhookAt           *time.Time
	LastWebhookSource       string
	LastWebhookEvent        string
	UpdatedAt               time.Time
}

// SuperAgentCollaboratorRecord stores one collaborator's access grant to another tenant's Super-agent panel.
type SuperAgentCollaboratorRecord struct {
	TenantID    string
	Username    string
	DisplayName string
	Role        SuperAgentCollaboratorRole
	AddedBy     string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// SharedSuperAgentSummary describes a Super-agent instance shared with a specific logged-in user.
type SharedSuperAgentSummary struct {
	TenantID         string                     `json:"tenantId"`
	OwnerDisplayName string                     `json:"ownerDisplayName,omitempty"`
	Role             SuperAgentCollaboratorRole `json:"role"`
	Path             string                     `json:"path"`
	State            InstanceState              `json:"state"`
	KeepAlive        bool                       `json:"keepAlive"`
	GrantedAt        time.Time                  `json:"grantedAt"`
}

// GetSuperAgentSettings returns a tenant's Super-agent settings, or default zero values when unset.
func (s *Store) GetSuperAgentSettings(ctx context.Context, tenantID string) (SuperAgentSettingsRecord, error) {
	var rec SuperAgentSettingsRecord
	var keepAliveInt, webhookInt int
	var lastWebhookStr sql.NullString
	var updatedStr string
	err := s.reader().QueryRowContext(ctx, `
SELECT tenant_id, keep_alive, webhook_enabled,
       github_webhook_secret, gitlab_webhook_secret, feishu_verification_token, feishu_encrypt_key,
       last_webhook_at, last_webhook_source, last_webhook_event, updated_at
FROM superagent_settings
WHERE tenant_id = ?
`, tenantID).Scan(
		&rec.TenantID, &keepAliveInt, &webhookInt,
		&rec.GitHubWebhookSecret, &rec.GitLabWebhookSecret, &rec.FeishuVerificationToken, &rec.FeishuEncryptKey,
		&lastWebhookStr, &rec.LastWebhookSource, &rec.LastWebhookEvent, &updatedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return SuperAgentSettingsRecord{TenantID: tenantID}, nil
	}
	if err != nil {
		return SuperAgentSettingsRecord{}, fmt.Errorf("store: get superagent settings %s: %w", tenantID, err)
	}
	rec.KeepAlive = keepAliveInt != 0
	rec.WebhookEnabled = webhookInt != 0
	rec.LastWebhookAt = parseNullTime(lastWebhookStr)
	rec.UpdatedAt = parseTime(updatedStr)
	return rec, nil
}

// ErrKeepAliveLimitReached is returned when enabling keep_alive would exceed the configured global cap.
var ErrKeepAliveLimitReached = errors.New("keep-alive super-agent limit reached")

// UpsertSuperAgentSettings inserts or updates a tenant's Super-agent lifecycle and webhook settings.
func (s *Store) UpsertSuperAgentSettings(ctx context.Context, rec SuperAgentSettingsRecord) (SuperAgentSettingsRecord, error) {
	return s.UpsertSuperAgentSettingsWithKeepAliveLimit(ctx, rec, 0)
}

// UpsertSuperAgentSettingsWithKeepAliveLimit atomically checks maxKeepAlive (when rec.KeepAlive is true
// and maxKeepAlive > 0), upserts the settings row, and reads it back in a single transaction.
func (s *Store) UpsertSuperAgentSettingsWithKeepAliveLimit(ctx context.Context, rec SuperAgentSettingsRecord, maxKeepAlive int) (SuperAgentSettingsRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SuperAgentSettingsRecord{}, fmt.Errorf("store: begin superagent settings tx %s: %w", rec.TenantID, err)
	}
	defer func() { _ = tx.Rollback() }()

	if rec.KeepAlive && maxKeepAlive > 0 {
		var otherCount int
		if err := tx.QueryRowContext(ctx, `
SELECT COUNT(*) FROM superagent_settings WHERE keep_alive = 1 AND tenant_id != ?
`, rec.TenantID).Scan(&otherCount); err != nil {
			return SuperAgentSettingsRecord{}, fmt.Errorf("store: count keep-alive superagents in tx: %w", err)
		}
		if otherCount >= maxKeepAlive {
			return SuperAgentSettingsRecord{}, fmt.Errorf("%w (%d/%d)", ErrKeepAliveLimitReached, otherCount, maxKeepAlive)
		}
	}

	now := formatTime(time.Now())
	_, err = tx.ExecContext(ctx, `
INSERT INTO superagent_settings (
	tenant_id, keep_alive, webhook_enabled,
	github_webhook_secret, gitlab_webhook_secret, feishu_verification_token, feishu_encrypt_key,
	last_webhook_at, last_webhook_source, last_webhook_event, updated_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, NULL, '', '', ?)
ON CONFLICT(tenant_id) DO UPDATE SET
	keep_alive = excluded.keep_alive,
	webhook_enabled = excluded.webhook_enabled,
	github_webhook_secret = excluded.github_webhook_secret,
	gitlab_webhook_secret = excluded.gitlab_webhook_secret,
	feishu_verification_token = excluded.feishu_verification_token,
	feishu_encrypt_key = excluded.feishu_encrypt_key,
	updated_at = excluded.updated_at
`, rec.TenantID, boolToInt(rec.KeepAlive), boolToInt(rec.WebhookEnabled),
		rec.GitHubWebhookSecret, rec.GitLabWebhookSecret, rec.FeishuVerificationToken, rec.FeishuEncryptKey, now)
	if err != nil {
		return SuperAgentSettingsRecord{}, fmt.Errorf("store: upsert superagent settings %s: %w", rec.TenantID, err)
	}

	var saved SuperAgentSettingsRecord
	var keepAliveInt, webhookInt int
	var lastWebhookStr sql.NullString
	var updatedStr string
	if err := tx.QueryRowContext(ctx, `
SELECT tenant_id, keep_alive, webhook_enabled,
       github_webhook_secret, gitlab_webhook_secret, feishu_verification_token, feishu_encrypt_key,
       last_webhook_at, last_webhook_source, last_webhook_event, updated_at
FROM superagent_settings
WHERE tenant_id = ?
`, rec.TenantID).Scan(
		&saved.TenantID, &keepAliveInt, &webhookInt,
		&saved.GitHubWebhookSecret, &saved.GitLabWebhookSecret, &saved.FeishuVerificationToken, &saved.FeishuEncryptKey,
		&lastWebhookStr, &saved.LastWebhookSource, &saved.LastWebhookEvent, &updatedStr,
	); err != nil {
		return SuperAgentSettingsRecord{}, fmt.Errorf("store: readback superagent settings %s: %w", rec.TenantID, err)
	}
	if err := tx.Commit(); err != nil {
		return SuperAgentSettingsRecord{}, fmt.Errorf("store: commit superagent settings %s: %w", rec.TenantID, err)
	}
	saved.KeepAlive = keepAliveInt != 0
	saved.WebhookEnabled = webhookInt != 0
	saved.LastWebhookAt = parseNullTime(lastWebhookStr)
	saved.UpdatedAt = parseTime(updatedStr)
	return saved, nil
}

// TouchSuperAgentWebhook records the timestamp, source, and event type of the latest accepted webhook.
func (s *Store) TouchSuperAgentWebhook(ctx context.Context, tenantID, source, event string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	ts := formatTime(at)
	_, err := s.db.ExecContext(ctx, `
UPDATE superagent_settings
SET last_webhook_at = ?, last_webhook_source = ?, last_webhook_event = ?, updated_at = ?
WHERE tenant_id = ?
`, ts, strings.TrimSpace(source), strings.TrimSpace(event), ts, tenantID)
	if err != nil {
		return fmt.Errorf("store: touch superagent webhook %s: %w", tenantID, err)
	}
	return nil
}

// ListKeepAliveSuperAgentTenants returns tenant IDs whose Super-agent keep_alive flag is enabled.
func (s *Store) ListKeepAliveSuperAgentTenants(ctx context.Context) ([]string, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT tenant_id FROM superagent_settings
WHERE keep_alive = 1
ORDER BY tenant_id ASC
`)
	if err != nil {
		return nil, fmt.Errorf("store: list keep-alive superagent tenants: %w", err)
	}
	defer rows.Close()
	var tenants []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return nil, err
		}
		tenants = append(tenants, tid)
	}
	return tenants, rows.Err()
}

// CountKeepAliveSuperAgents returns how many tenants currently have Super-agent keep_alive enabled.
// When excludeTenantID is non-empty, that tenant is excluded from the count.
func (s *Store) CountKeepAliveSuperAgents(ctx context.Context, excludeTenantID string) (int, error) {
	var count int
	var err error
	if excludeTenantID != "" {
		err = s.reader().QueryRowContext(ctx, `
SELECT COUNT(*) FROM superagent_settings WHERE keep_alive = 1 AND tenant_id != ?
`, excludeTenantID).Scan(&count)
	} else {
		err = s.reader().QueryRowContext(ctx, `
SELECT COUNT(*) FROM superagent_settings WHERE keep_alive = 1
`).Scan(&count)
	}
	if err != nil {
		return 0, fmt.Errorf("store: count keep-alive superagents: %w", err)
	}
	return count, nil
}

// UpsertSuperAgentCollaborator grants or updates a user's collaborator access to tenantID's Super-agent.
func (s *Store) UpsertSuperAgentCollaborator(ctx context.Context, tenantID, username string, role SuperAgentCollaboratorRole, addedBy string) (SuperAgentCollaboratorRecord, error) {
	normRole, err := NormalizeSuperAgentCollaboratorRole(string(role))
	if err != nil {
		return SuperAgentCollaboratorRecord{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SuperAgentCollaboratorRecord{}, fmt.Errorf("store: begin collaborator tx (%s -> %s): %w", username, tenantID, err)
	}
	defer func() { _ = tx.Rollback() }()

	now := formatTime(time.Now())
	_, err = tx.ExecContext(ctx, `
INSERT INTO superagent_collaborators (tenant_id, username, role, added_by, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(tenant_id, username) DO UPDATE SET
	role = excluded.role,
	added_by = excluded.added_by,
	updated_at = excluded.updated_at
`, tenantID, username, string(normRole), strings.TrimSpace(addedBy), now, now)
	if err != nil {
		return SuperAgentCollaboratorRecord{}, fmt.Errorf("store: upsert superagent collaborator (%s -> %s): %w", username, tenantID, err)
	}
	var rec SuperAgentCollaboratorRecord
	var roleStr, createdStr, updatedStr string
	var displayName sql.NullString
	err = tx.QueryRowContext(ctx, `
SELECT c.tenant_id, c.username, u.display_name, c.role, c.added_by, c.created_at, c.updated_at
FROM superagent_collaborators c
LEFT JOIN users u ON u.username = c.username
WHERE c.tenant_id = ? AND c.username = ?
`, tenantID, username).Scan(&rec.TenantID, &rec.Username, &displayName, &roleStr, &rec.AddedBy, &createdStr, &updatedStr)
	if err != nil {
		return SuperAgentCollaboratorRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return SuperAgentCollaboratorRecord{}, fmt.Errorf("store: commit collaborator tx (%s -> %s): %w", username, tenantID, err)
	}
	rec.DisplayName = displayName.String
	rec.Role = SuperAgentCollaboratorRole(roleStr)
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	return rec, nil
}

// RemoveSuperAgentCollaborator revokes username's collaborator access to tenantID's Super-agent.
func (s *Store) RemoveSuperAgentCollaborator(ctx context.Context, tenantID, username string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
DELETE FROM superagent_collaborators WHERE tenant_id = ? AND username = ?
`, tenantID, username)
	if err != nil {
		return false, fmt.Errorf("store: remove superagent collaborator (%s -> %s): %w", username, tenantID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// GetSuperAgentCollaboratorRole returns (role, true, nil) if username is an active collaborator for tenantID
// and the owner account (when present in users) is active.
func (s *Store) GetSuperAgentCollaboratorRole(ctx context.Context, tenantID, username string) (SuperAgentCollaboratorRole, bool, error) {
	var roleStr string
	err := s.reader().QueryRowContext(ctx, `
SELECT c.role
FROM superagent_collaborators c
LEFT JOIN users u ON u.username = c.tenant_id
WHERE c.tenant_id = ? AND c.username = ?
  AND (u.username IS NULL OR u.status = 'active')
`, tenantID, username).Scan(&roleStr)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("store: get superagent collaborator role (%s -> %s): %w", username, tenantID, err)
	}
	role, err := NormalizeSuperAgentCollaboratorRole(roleStr)
	if err != nil {
		return "", false, err
	}
	return role, true, nil
}

// ListTenantsForSuperAgentCollaborator returns all tenant IDs where username is listed as a collaborator.
func (s *Store) ListTenantsForSuperAgentCollaborator(ctx context.Context, username string) ([]string, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT tenant_id FROM superagent_collaborators WHERE username = ? ORDER BY tenant_id ASC
`, username)
	if err != nil {
		return nil, fmt.Errorf("store: list tenants for collaborator %s: %w", username, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return nil, err
		}
		out = append(out, tid)
	}
	return out, rows.Err()
}

// ListSuperAgentCollaborators lists all collaborators granted access to tenantID's Super-agent.
func (s *Store) ListSuperAgentCollaborators(ctx context.Context, tenantID string) ([]SuperAgentCollaboratorRecord, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT c.tenant_id, c.username, COALESCE(u.display_name, ''), c.role, c.added_by, c.created_at, c.updated_at
FROM superagent_collaborators c
LEFT JOIN users u ON u.username = c.username
WHERE c.tenant_id = ?
ORDER BY c.username ASC
`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("store: list superagent collaborators %s: %w", tenantID, err)
	}
	defer rows.Close()
	out := make([]SuperAgentCollaboratorRecord, 0)
	for rows.Next() {
		var rec SuperAgentCollaboratorRecord
		var roleStr, createdStr, updatedStr string
		if err := rows.Scan(&rec.TenantID, &rec.Username, &rec.DisplayName, &roleStr, &rec.AddedBy, &createdStr, &updatedStr); err != nil {
			return nil, err
		}
		rec.Role = SuperAgentCollaboratorRole(roleStr)
		rec.CreatedAt = parseTime(createdStr)
		rec.UpdatedAt = parseTime(updatedStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// CountSuperAgentCollaboratorsByTenant returns a map of tenantID -> collaborator count.
func (s *Store) CountSuperAgentCollaboratorsByTenant(ctx context.Context) (map[string]int, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT tenant_id, COUNT(*) FROM superagent_collaborators GROUP BY tenant_id
`)
	if err != nil {
		return nil, fmt.Errorf("store: count superagent collaborators: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var tid string
		var cnt int
		if err := rows.Scan(&tid, &cnt); err != nil {
			return nil, err
		}
		out[tid] = cnt
	}
	return out, rows.Err()
}

// ListAllSuperAgentSettings returns all persisted superagent_settings rows keyed by tenantID.
func (s *Store) ListAllSuperAgentSettings(ctx context.Context) (map[string]SuperAgentSettingsRecord, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT tenant_id, keep_alive, webhook_enabled,
       github_webhook_secret, gitlab_webhook_secret, feishu_verification_token, feishu_encrypt_key,
       last_webhook_at, last_webhook_source, last_webhook_event, updated_at
FROM superagent_settings
`)
	if err != nil {
		return nil, fmt.Errorf("store: list all superagent settings: %w", err)
	}
	defer rows.Close()
	out := make(map[string]SuperAgentSettingsRecord)
	for rows.Next() {
		var rec SuperAgentSettingsRecord
		var keepAliveInt, webhookInt int
		var lastWebhookStr sql.NullString
		var updatedStr string
		if err := rows.Scan(
			&rec.TenantID, &keepAliveInt, &webhookInt,
			&rec.GitHubWebhookSecret, &rec.GitLabWebhookSecret, &rec.FeishuVerificationToken, &rec.FeishuEncryptKey,
			&lastWebhookStr, &rec.LastWebhookSource, &rec.LastWebhookEvent, &updatedStr,
		); err != nil {
			return nil, err
		}
		rec.KeepAlive = keepAliveInt != 0
		rec.WebhookEnabled = webhookInt != 0
		rec.LastWebhookAt = parseNullTime(lastWebhookStr)
		rec.UpdatedAt = parseTime(updatedStr)
		out[rec.TenantID] = rec
	}
	return out, rows.Err()
}

// ListSharedSuperAgentsForUser returns all Super-agent instances shared with username whose owner is active.
func (s *Store) ListSharedSuperAgentsForUser(ctx context.Context, username string) ([]SharedSuperAgentSummary, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT c.tenant_id, COALESCE(u.display_name, ''), c.role, COALESCE(i.state, 'stopped'),
       COALESCE(s.keep_alive, 0), c.created_at
FROM superagent_collaborators c
LEFT JOIN users u ON u.username = c.tenant_id
LEFT JOIN instances i ON i.tenant_id = c.tenant_id AND i.agent_type = 'superagent'
LEFT JOIN superagent_settings s ON s.tenant_id = c.tenant_id
WHERE c.username = ?
  AND (u.username IS NULL OR u.status = 'active')
ORDER BY c.tenant_id ASC
`, username)
	if err != nil {
		return nil, fmt.Errorf("store: list shared superagents for %s: %w", username, err)
	}
	defer rows.Close()
	out := make([]SharedSuperAgentSummary, 0)
	for rows.Next() {
		var item SharedSuperAgentSummary
		var roleStr, stateStr, grantedStr string
		var keepAliveInt int
		if err := rows.Scan(&item.TenantID, &item.OwnerDisplayName, &roleStr, &stateStr, &keepAliveInt, &grantedStr); err != nil {
			return nil, err
		}
		item.Role = SuperAgentCollaboratorRole(roleStr)
		item.Path = "/s/" + item.TenantID + "/"
		item.State = InstanceState(stateStr)
		item.KeepAlive = keepAliveInt != 0
		item.GrantedAt = parseTime(grantedStr)
		out = append(out, item)
	}
	return out, rows.Err()
}
