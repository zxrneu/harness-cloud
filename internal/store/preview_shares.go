package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PreviewShareRecord stores a time-limited, revocable external share link bound to one (tenant, agent, port).
type PreviewShareRecord struct {
	ShareID    string     `json:"shareId"`
	TokenHash  string     `json:"-"`
	TenantID   string     `json:"tenantId"`
	AgentType  AgentType  `json:"agentType"`
	Port       int        `json:"port"`
	Label      string     `json:"label,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

// CreatePreviewShare persists a newly minted preview share token record.
func (s *Store) CreatePreviewShare(ctx context.Context, rec PreviewShareRecord) (PreviewShareRecord, error) {
	agent := NormalizeAgentTypeOrDefault(string(rec.AgentType))
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.AgentType = agent
	rec.Label = strings.TrimSpace(rec.Label)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO preview_shares (share_id, token_hash, tenant_id, agent_type, port, label, created_at, expires_at, revoked_at, last_used_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL)
`, rec.ShareID, rec.TokenHash, rec.TenantID, string(agent), rec.Port, rec.Label, formatTime(rec.CreatedAt), formatTime(rec.ExpiresAt))
	if err != nil {
		return PreviewShareRecord{}, fmt.Errorf("store: create preview share: %w", err)
	}
	return rec, nil
}

// ListActivePreviewShares returns all non-revoked, non-expired preview shares for tenantID (optionally filtered by agentType).
func (s *Store) ListActivePreviewShares(ctx context.Context, tenantID string, agentType AgentType, now time.Time) ([]PreviewShareRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var (
		rows *sql.Rows
		err  error
	)
	if agentType != "" {
		agent := NormalizeAgentTypeOrDefault(string(agentType))
		rows, err = s.reader().QueryContext(ctx, `
SELECT share_id, token_hash, tenant_id, agent_type, port, label, created_at, expires_at, revoked_at, last_used_at
FROM preview_shares
WHERE tenant_id = ? AND agent_type = ? AND revoked_at IS NULL AND expires_at > ?
ORDER BY created_at DESC
`, tenantID, string(agent), formatTime(now))
	} else {
		rows, err = s.reader().QueryContext(ctx, `
SELECT share_id, token_hash, tenant_id, agent_type, port, label, created_at, expires_at, revoked_at, last_used_at
FROM preview_shares
WHERE tenant_id = ? AND revoked_at IS NULL AND expires_at > ?
ORDER BY created_at DESC
`, tenantID, formatTime(now))
	}
	if err != nil {
		return nil, fmt.Errorf("store: list preview shares: %w", err)
	}
	defer rows.Close()
	out := make([]PreviewShareRecord, 0)
	for rows.Next() {
		rec, sErr := scanPreviewShare(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetActivePreviewShareByTokenHash resolves an active (unrevoked and unexpired) share link by SHA-256 token hash.
func (s *Store) GetActivePreviewShareByTokenHash(ctx context.Context, tokenHash string, now time.Time) (PreviewShareRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	row := s.reader().QueryRowContext(ctx, `
SELECT share_id, token_hash, tenant_id, agent_type, port, label, created_at, expires_at, revoked_at, last_used_at
FROM preview_shares
WHERE token_hash = ? AND revoked_at IS NULL AND expires_at > ?
`, tokenHash, formatTime(now))
	return scanPreviewShare(row)
}

// TouchPreviewShareLastUsed updates last_used_at for a preview share without altering expiry.
func (s *Store) TouchPreviewShareLastUsed(ctx context.Context, shareID string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE preview_shares SET last_used_at = ? WHERE share_id = ? AND revoked_at IS NULL
`, formatTime(at), shareID)
	return err
}

// RevokePreviewShare marks a tenant-owned share link as revoked, returning sql.ErrNoRows if not found or already revoked.
func (s *Store) RevokePreviewShare(ctx context.Context, tenantID, shareID string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE preview_shares SET revoked_at = ?
WHERE share_id = ? AND tenant_id = ? AND revoked_at IS NULL
`, formatTime(at), shareID, tenantID)
	if err != nil {
		return fmt.Errorf("store: revoke preview share: %w", err)
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

// DeleteExpiredPreviewShares prunes preview shares whose expiry or revocation passed before cutoff.
func (s *Store) DeleteExpiredPreviewShares(ctx context.Context, cutoff time.Time) (int64, error) {
	if cutoff.IsZero() {
		cutoff = time.Now().UTC()
	}
	res, err := s.db.ExecContext(ctx, `
DELETE FROM preview_shares
WHERE expires_at <= ? OR (revoked_at IS NOT NULL AND revoked_at <= ?)
`, formatTime(cutoff), formatTime(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanPreviewShare(row scanner) (PreviewShareRecord, error) {
	var rec PreviewShareRecord
	var agentStr, createdStr, expiresStr string
	var revokedStr, lastUsedStr sql.NullString
	if err := row.Scan(
		&rec.ShareID, &rec.TokenHash, &rec.TenantID, &agentStr, &rec.Port, &rec.Label,
		&createdStr, &expiresStr, &revokedStr, &lastUsedStr,
	); err != nil {
		return PreviewShareRecord{}, err
	}
	rec.AgentType = NormalizeAgentTypeOrDefault(agentStr)
	rec.CreatedAt = parseTime(createdStr)
	rec.ExpiresAt = parseTime(expiresStr)
	rec.RevokedAt = parseNullTime(revokedStr)
	rec.LastUsedAt = parseNullTime(lastUsedStr)
	return rec, nil
}

// IsUserSessionActive reports whether sessionID belongs to an active user whose password change
// is not pending and whose session has not expired.
func (s *Store) IsUserSessionActive(ctx context.Context, username, sessionID string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var ok int
	err := s.reader().QueryRowContext(ctx, `
SELECT 1
FROM user_sessions s
JOIN users u ON u.username = s.username
WHERE s.session_id = ? AND s.username = ? AND s.expires_at > ?
  AND u.status = 'active' AND u.must_change_password = 0
`, sessionID, username, formatTime(now)).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return ok == 1, nil
}
