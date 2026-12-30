package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/httputil"
)

// TenantSecretKind distinguishes BYOK LLM provider keys from Egress Connector credentials.
type TenantSecretKind string

const (
	TenantSecretKindBYOK   TenantSecretKind = "byok"
	TenantSecretKindEgress TenantSecretKind = "egress"
)

var (
	// ErrEmptyTenantSecret indicates a new tenant secret was submitted without a secret value.
	ErrEmptyTenantSecret = errors.New("store: tenant secret value is required")
	// ErrInvalidSecretKind indicates a tenant secret kind other than "byok" or "egress".
	ErrInvalidSecretKind = errors.New("store: invalid tenant secret kind (expected byok or egress)")
)

// TenantSecretRecord represents an AES-256-GCM encrypted per-tenant BYOK or Egress Connector secret.
type TenantSecretRecord struct {
	TenantID    string            `json:"tenantId"`
	Kind        TenantSecretKind  `json:"kind"`
	Name        string            `json:"name"`
	Protocol    string            `json:"protocol,omitempty"`
	BaseURL     string            `json:"baseUrl,omitempty"`
	SecretValue string            `json:"-"`
	HasSecret   bool              `json:"hasSecret"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	Enabled     bool              `json:"enabled"`
	CreatedAt   time.Time         `json:"createdAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
}

func validateSecretKind(kind TenantSecretKind) error {
	switch kind {
	case TenantSecretKindBYOK, TenantSecretKindEgress:
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrInvalidSecretKind, kind)
	}
}

const tenantSecretSelectCols = `
tenant_id, kind, name, protocol, base_url, secret_ciphertext, metadata_json, enabled, created_at, updated_at
`

// UpsertTenantSecret creates or updates an AES-256-GCM encrypted tenant secret with primary-key AAD binding.
// When rec.SecretValue is empty on an existing row, the previously stored secret is preserved only if BaseURL
// maintains the same origin (when BaseURL was non-empty).
func (s *Store) UpsertTenantSecret(ctx context.Context, rec TenantSecretRecord) (TenantSecretRecord, error) {
	rec.TenantID = strings.TrimSpace(rec.TenantID)
	rec.Name = strings.TrimSpace(rec.Name)
	if rec.TenantID == "" || rec.Name == "" {
		return TenantSecretRecord{}, errors.New("store: tenant_id and name are required")
	}
	if err := validateSecretKind(rec.Kind); err != nil {
		return TenantSecretRecord{}, err
	}

	metaMap := rec.Metadata
	if metaMap == nil {
		metaMap = map[string]string{}
	}
	metaBytes, err := json.Marshal(metaMap)
	if err != nil {
		return TenantSecretRecord{}, fmt.Errorf("store: marshal secret metadata: %w", err)
	}

	nowStr := formatTime(time.Now())
	aad := tenantSecretAAD(rec.TenantID, rec.Kind, rec.Name)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantSecretRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingBaseURL, existingCiphertext, existingCreatedStr string
	err = tx.QueryRowContext(ctx, `
SELECT base_url, secret_ciphertext, created_at
FROM tenant_secrets
WHERE tenant_id = ? AND kind = ? AND name = ?
`, rec.TenantID, string(rec.Kind), rec.Name).Scan(&existingBaseURL, &existingCiphertext, &existingCreatedStr)
	existed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return TenantSecretRecord{}, err
	}

	plainSecret := rec.SecretValue
	if plainSecret == "" {
		if !existed {
			return TenantSecretRecord{}, ErrEmptyTenantSecret
		}
		if existingBaseURL != "" && !httputil.SameOriginURL(rec.BaseURL, existingBaseURL) {
			return TenantSecretRecord{}, fmt.Errorf("%w: %s/%s", ErrOriginChangeRequiresAPIKey, rec.Kind, rec.Name)
		}
		plainSecret, err = s.decryptSecretStrict(aad, existingCiphertext)
		if err != nil {
			return TenantSecretRecord{}, err
		}
	}

	ciphertext, err := s.encryptSecret(aad, plainSecret)
	if err != nil {
		return TenantSecretRecord{}, err
	}

	createdStr := existingCreatedStr
	if createdStr == "" {
		createdStr = nowStr
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO tenant_secrets (
	tenant_id, kind, name, protocol, base_url, secret_ciphertext, metadata_json, enabled, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(tenant_id, kind, name) DO UPDATE SET
	protocol = excluded.protocol,
	base_url = excluded.base_url,
	secret_ciphertext = excluded.secret_ciphertext,
	metadata_json = excluded.metadata_json,
	enabled = excluded.enabled,
	updated_at = excluded.updated_at
`,
		rec.TenantID, string(rec.Kind), rec.Name, rec.Protocol, rec.BaseURL,
		ciphertext, string(metaBytes), boolToInt(rec.Enabled), createdStr, nowStr,
	); err != nil {
		return TenantSecretRecord{}, fmt.Errorf("store: upsert tenant secret: %w", err)
	}

	saved, err := s.scanTenantSecret(tx.QueryRowContext(ctx, `
SELECT `+tenantSecretSelectCols+`
FROM tenant_secrets
WHERE tenant_id = ? AND kind = ? AND name = ?
`, rec.TenantID, string(rec.Kind), rec.Name))
	if err != nil {
		return TenantSecretRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return TenantSecretRecord{}, err
	}
	return saved, nil
}

// GetTenantSecret retrieves and authenticates/decrypts one tenant secret by (tenantID, kind, name).
func (s *Store) GetTenantSecret(ctx context.Context, tenantID string, kind TenantSecretKind, name string) (TenantSecretRecord, error) {
	if err := validateSecretKind(kind); err != nil {
		return TenantSecretRecord{}, err
	}
	row := s.reader().QueryRowContext(ctx, `
SELECT `+tenantSecretSelectCols+`
FROM tenant_secrets
WHERE tenant_id = ? AND kind = ? AND name = ?
`, tenantID, string(kind), name)
	return s.scanTenantSecret(row)
}

// ListTenantSecrets lists and authenticates/decrypts all secrets for tenantID (optionally filtered by kind).
func (s *Store) ListTenantSecrets(ctx context.Context, tenantID string, kind TenantSecretKind) ([]TenantSecretRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if kind != "" {
		if err := validateSecretKind(kind); err != nil {
			return nil, err
		}
		rows, err = s.reader().QueryContext(ctx, `
SELECT `+tenantSecretSelectCols+`
FROM tenant_secrets
WHERE tenant_id = ? AND kind = ?
ORDER BY kind ASC, name ASC
`, tenantID, string(kind))
	} else {
		rows, err = s.reader().QueryContext(ctx, `
SELECT `+tenantSecretSelectCols+`
FROM tenant_secrets
WHERE tenant_id = ?
ORDER BY kind ASC, name ASC
`, tenantID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]TenantSecretRecord, 0)
	for rows.Next() {
		rec, err := s.scanTenantSecret(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// DeleteTenantSecret deletes one tenant secret by (tenantID, kind, name), returning sql.ErrNoRows if absent.
func (s *Store) DeleteTenantSecret(ctx context.Context, tenantID string, kind TenantSecretKind, name string) error {
	if err := validateSecretKind(kind); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM tenant_secrets WHERE tenant_id = ? AND kind = ? AND name = ?`, tenantID, string(kind), name)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err == nil && affected == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) scanTenantSecret(row scanner) (TenantSecretRecord, error) {
	var rec TenantSecretRecord
	var kindStr, ciphertext, metaJSON, createdStr, updatedStr string
	var enabledInt int
	if err := row.Scan(
		&rec.TenantID, &kindStr, &rec.Name, &rec.Protocol, &rec.BaseURL,
		&ciphertext, &metaJSON, &enabledInt, &createdStr, &updatedStr,
	); err != nil {
		return TenantSecretRecord{}, err
	}
	rec.Kind = TenantSecretKind(kindStr)
	plain, err := s.decryptSecretStrict(tenantSecretAAD(rec.TenantID, rec.Kind, rec.Name), ciphertext)
	if err != nil {
		return TenantSecretRecord{}, err
	}
	rec.SecretValue = plain
	rec.HasSecret = plain != ""
	rec.Enabled = enabledInt != 0
	if metaJSON != "" && metaJSON != "{}" {
		_ = json.Unmarshal([]byte(metaJSON), &rec.Metadata)
	}
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	return rec, nil
}
