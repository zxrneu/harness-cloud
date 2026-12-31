package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ArtifactRecord represents an out-of-sandbox promoted immutable artifact blob stored under <DataDir>/artifacts/<tenantId>/<artifactId>.
type ArtifactRecord struct {
	ArtifactID     string    `json:"artifactId"`
	TenantID       string    `json:"tenantId"`
	SessionID      string    `json:"sessionId"`
	SandboxID      string    `json:"sandboxId,omitempty"`
	LeaseID        string    `json:"leaseId,omitempty"`
	Filename       string    `json:"filename"`
	SandboxPath    string    `json:"sandboxPath,omitempty"`
	StorageRelPath string    `json:"-"`
	MimeType       string    `json:"mimeType"`
	SizeBytes      int64     `json:"sizeBytes"`
	SHA256         string    `json:"sha256"`
	DownloadPath   string    `json:"downloadPath"`
	CreatedAt      time.Time `json:"createdAt"`
}

const artifactSelectCols = `
artifact_id, tenant_id, session_id, sandbox_id, lease_id, filename,
sandbox_path, storage_rel_path, mime_type, size_bytes, sha256, created_at
`

// CreateArtifact inserts one promoted artifact record and sets its sleep-safe public DownloadPath.
func (s *Store) CreateArtifact(ctx context.Context, rec ArtifactRecord) (ArtifactRecord, error) {
	rec.ArtifactID = strings.TrimSpace(rec.ArtifactID)
	rec.TenantID = strings.TrimSpace(rec.TenantID)
	if rec.ArtifactID == "" || rec.TenantID == "" {
		return ArtifactRecord{}, errors.New("store: artifact_id and tenant_id are required")
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	rec.DownloadPath = "/cloud-api/v1/me/artifacts/" + rec.ArtifactID

	_, err := s.db.ExecContext(ctx, `
INSERT INTO artifacts (
	artifact_id, tenant_id, session_id, sandbox_id, lease_id, filename,
	sandbox_path, storage_rel_path, mime_type, size_bytes, sha256, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`,
		rec.ArtifactID, rec.TenantID, rec.SessionID, rec.SandboxID, rec.LeaseID,
		rec.Filename, rec.SandboxPath, rec.StorageRelPath, rec.MimeType,
		rec.SizeBytes, rec.SHA256, formatTime(rec.CreatedAt),
	)
	if err != nil {
		return ArtifactRecord{}, err
	}
	return rec, nil
}

// GetArtifact queries an artifact strictly by primary key artifact_id (without filtering by tenant_id)
// so HTTP handlers can distinguish 404 NOT_FOUND (missing row) from 403 FORBIDDEN (cross-tenant access).
func (s *Store) GetArtifact(ctx context.Context, artifactID string) (ArtifactRecord, error) {
	row := s.reader().QueryRowContext(ctx, `SELECT `+artifactSelectCols+` FROM artifacts WHERE artifact_id = ?`, artifactID)
	return scanArtifact(row)
}

// FindArtifactBySandboxHash looks up an already-promoted artifact matching (tenantID, sandboxID, sandboxPath, sha256)
// for idempotent deduplication across /exec auto-promotion and explicit POST /internal/sandbox/v1/artifacts/promote.
func (s *Store) FindArtifactBySandboxHash(ctx context.Context, tenantID, sandboxID, sandboxPath, sha256Hex string) (ArtifactRecord, error) {
	row := s.reader().QueryRowContext(ctx, `
SELECT `+artifactSelectCols+`
FROM artifacts
WHERE tenant_id = ? AND sandbox_id = ? AND sandbox_path = ? AND sha256 = ?
ORDER BY created_at DESC, artifact_id ASC
LIMIT 1
`, tenantID, sandboxID, sandboxPath, sha256Hex)
	return scanArtifact(row)
}

// ListArtifactsByTenant returns promoted artifacts owned by tenantID (optionally filtered by sessionID),
// ordered newest first. Always returns a non-nil slice.
func (s *Store) ListArtifactsByTenant(ctx context.Context, tenantID, sessionID string) ([]ArtifactRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(sessionID) != "" {
		rows, err = s.reader().QueryContext(ctx, `
SELECT `+artifactSelectCols+`
FROM artifacts
WHERE tenant_id = ? AND session_id = ?
ORDER BY created_at DESC, artifact_id ASC
`, tenantID, strings.TrimSpace(sessionID))
	} else {
		rows, err = s.reader().QueryContext(ctx, `
SELECT `+artifactSelectCols+`
FROM artifacts
WHERE tenant_id = ?
ORDER BY created_at DESC, artifact_id ASC
`, tenantID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ArtifactRecord, 0)
	for rows.Next() {
		rec, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SumTenantArtifactBytes returns the total bytes and count of artifacts stored for tenantID.
func (s *Store) SumTenantArtifactBytes(ctx context.Context, tenantID string) (totalBytes int64, count int, err error) {
	err = s.reader().QueryRowContext(ctx, `
SELECT COALESCE(SUM(size_bytes), 0), COUNT(*)
FROM artifacts
WHERE tenant_id = ?
`, tenantID).Scan(&totalBytes, &count)
	return totalBytes, count, err
}

// DeleteArtifact deletes one artifact owned by tenantID, returning sql.ErrNoRows if absent.
func (s *Store) DeleteArtifact(ctx context.Context, tenantID, artifactID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM artifacts WHERE tenant_id = ? AND artifact_id = ?`, tenantID, artifactID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

func scanArtifact(row scanner) (ArtifactRecord, error) {
	var rec ArtifactRecord
	var createdStr string
	if err := row.Scan(
		&rec.ArtifactID, &rec.TenantID, &rec.SessionID, &rec.SandboxID, &rec.LeaseID,
		&rec.Filename, &rec.SandboxPath, &rec.StorageRelPath, &rec.MimeType,
		&rec.SizeBytes, &rec.SHA256, &createdStr,
	); err != nil {
		return ArtifactRecord{}, err
	}
	rec.CreatedAt = parseTime(createdStr)
	rec.DownloadPath = "/cloud-api/v1/me/artifacts/" + rec.ArtifactID
	return rec, nil
}
