package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zxrneu/harness-cloud/internal/httputil"
)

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

// ErrOriginChangeRequiresAPIKey is returned when merge-importing an existing provider whose
// baseUrl origin changed while leaving apiKey empty.
var ErrOriginChangeRequiresAPIKey = errors.New("store: changing baseUrl origin requires providing apiKey again")

// ImportLLMProvidersResult reports the outcome of an atomic batch provider import.
type ImportLLMProvidersResult struct {
	Created []string
	Updated []string
	Deleted []string
}

type preparedProviderRow struct {
	rec        LLMProviderRecord
	modelsJSON string
}

type existingProviderInfo struct {
	apiKey    string
	baseURL   string
	createdAt string
}

// ListLLMProviders returns all admin-configured LLM providers ordered by default first, then ID.
func (s *Store) ListLLMProviders(ctx context.Context) ([]LLMProviderRecord, error) {
	rows, err := s.reader().QueryContext(ctx, `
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
		rec, err := s.scanLLMProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetLLMProvider returns one admin-configured LLM provider by ID.
func (s *Store) GetLLMProvider(ctx context.Context, providerID string) (LLMProviderRecord, error) {
	row := s.reader().QueryRowContext(ctx, `
SELECT provider_id, display_name, protocol, base_url, api_key, models_json, enabled, is_default, default_model_id, created_at, updated_at
FROM llm_providers WHERE provider_id = ?
`, providerID)
	return s.scanLLMProvider(row)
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

	var existingBaseURL string
	var existingStoredKey string
	var existingCreated string
	err = tx.QueryRowContext(ctx, `SELECT base_url, api_key, created_at FROM llm_providers WHERE provider_id = ?`, rec.ProviderID).Scan(&existingBaseURL, &existingStoredKey, &existingCreated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return LLMProviderRecord{}, err
	}
	existingKey, err := s.decryptSecretAllowLegacy(llmProviderAAD(rec.ProviderID), existingStoredKey)
	if err != nil {
		return LLMProviderRecord{}, err
	}
	apiKey := rec.APIKey
	if apiKey == "" && existingKey != "" {
		if !httputil.SameOriginURL(rec.BaseURL, existingBaseURL) {
			return LLMProviderRecord{}, fmt.Errorf("%w: %s", ErrOriginChangeRequiresAPIKey, rec.ProviderID)
		}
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

	if err := s.execUpsertLLMProviderTx(ctx, tx, rec, apiKey, string(modelsBytes), createdAt, now); err != nil {
		return LLMProviderRecord{}, fmt.Errorf("store: upsert llm provider: %w", err)
	}

	saved, err := s.scanLLMProvider(tx.QueryRowContext(ctx, `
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

// ImportLLMProviders atomically merges or replaces admin-managed LLM providers in a single SQLite transaction.
// In merge mode (replaceAll=false), an empty rec.APIKey preserves the previously stored key for an existing provider
// only when the baseUrl origin matches; changing origin without supplying apiKey fails the transaction.
// In replace mode (replaceAll=true), existing rows are cleared before inserting the imported providers verbatim.
func (s *Store) ImportLLMProviders(ctx context.Context, records []LLMProviderRecord, replaceAll bool) (ImportLLMProvidersResult, error) {
	now := formatTime(time.Now())
	prepared, incomingIDs, hasDefault, err := prepareImportProviderRows(records)
	if err != nil {
		return ImportLLMProvidersResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ImportLLMProvidersResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, existingOrder, err := s.loadExistingProvidersTx(ctx, tx)
	if err != nil {
		return ImportLLMProvidersResult{}, err
	}

	// Enforce same-origin key preservation inside the write transaction to prevent TOCTOU drift.
	if !replaceAll {
		if err := validateMergeOrigins(prepared, existing); err != nil {
			return ImportLLMProvidersResult{}, err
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

		if err := s.execUpsertLLMProviderTx(ctx, tx, rec, apiKey, item.modelsJSON, createdAt, now); err != nil {
			return ImportLLMProvidersResult{}, fmt.Errorf("store: import llm provider %q: %w", rec.ProviderID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return ImportLLMProvidersResult{}, err
	}
	return res, nil
}

func prepareImportProviderRows(records []LLMProviderRecord) ([]preparedProviderRow, map[string]struct{}, bool, error) {
	prepared := make([]preparedProviderRow, 0, len(records))
	incomingIDs := make(map[string]struct{}, len(records))
	hasDefault := false
	for _, rec := range records {
		if _, dup := incomingIDs[rec.ProviderID]; dup {
			return nil, nil, false, fmt.Errorf("store: duplicate provider_id %q in import batch", rec.ProviderID)
		}
		incomingIDs[rec.ProviderID] = struct{}{}
		modelsBytes, err := json.Marshal(rec.Models)
		if err != nil {
			return nil, nil, false, fmt.Errorf("store: marshal models for %q: %w", rec.ProviderID, err)
		}
		if rec.IsDefault {
			hasDefault = true
		}
		prepared = append(prepared, preparedProviderRow{rec: rec, modelsJSON: string(modelsBytes)})
	}
	return prepared, incomingIDs, hasDefault, nil
}

func (s *Store) loadExistingProvidersTx(ctx context.Context, tx *sql.Tx) (map[string]existingProviderInfo, []string, error) {
	existing := make(map[string]existingProviderInfo)
	var existingOrder []string
	rows, err := tx.QueryContext(ctx, `SELECT provider_id, api_key, base_url, created_at FROM llm_providers ORDER BY provider_id ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id, storedKey, baseURL, created string
		if err := rows.Scan(&id, &storedKey, &baseURL, &created); err != nil {
			return nil, nil, err
		}
		plainKey, err := s.decryptSecretAllowLegacy(llmProviderAAD(id), storedKey)
		if err != nil {
			return nil, nil, err
		}
		existing[id] = existingProviderInfo{apiKey: plainKey, baseURL: baseURL, createdAt: created}
		existingOrder = append(existingOrder, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return existing, existingOrder, nil
}

func validateMergeOrigins(prepared []preparedProviderRow, existing map[string]existingProviderInfo) error {
	for _, item := range prepared {
		rec := item.rec
		if rec.APIKey == "" {
			if prev, existed := existing[rec.ProviderID]; existed && prev.apiKey != "" {
				if !httputil.SameOriginURL(rec.BaseURL, prev.baseURL) {
					return fmt.Errorf("%w (%s)", ErrOriginChangeRequiresAPIKey, rec.ProviderID)
				}
			}
		}
	}
	return nil
}

func (s *Store) execUpsertLLMProviderTx(ctx context.Context, tx *sql.Tx, rec LLMProviderRecord, plainAPIKey, modelsJSON, createdAt, updatedAt string) error {
	storedKey := ""
	if plainAPIKey != "" {
		var err error
		storedKey, err = s.encryptSecret(llmProviderAAD(rec.ProviderID), plainAPIKey)
		if err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `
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
`, rec.ProviderID, rec.DisplayName, rec.Protocol, rec.BaseURL, storedKey, modelsJSON, boolToInt(rec.Enabled), boolToInt(rec.IsDefault), rec.DefaultModelID, createdAt, updatedAt)
	return err
}

func (s *Store) scanLLMProvider(row scanner) (LLMProviderRecord, error) {
	var rec LLMProviderRecord
	var storedKey, modelsJSON, createdStr, updatedStr string
	var enabledInt, defaultInt int
	if err := row.Scan(
		&rec.ProviderID, &rec.DisplayName, &rec.Protocol, &rec.BaseURL, &storedKey,
		&modelsJSON, &enabledInt, &defaultInt, &rec.DefaultModelID, &createdStr, &updatedStr,
	); err != nil {
		return LLMProviderRecord{}, err
	}
	plainKey, err := s.decryptSecretAllowLegacy(llmProviderAAD(rec.ProviderID), storedKey)
	if err != nil {
		return LLMProviderRecord{}, err
	}
	rec.APIKey = plainKey
	rec.Enabled = enabledInt != 0
	rec.IsDefault = defaultInt != 0
	_ = json.Unmarshal([]byte(modelsJSON), &rec.Models)
	rec.CreatedAt = parseTime(createdStr)
	rec.UpdatedAt = parseTime(updatedStr)
	return rec, nil
}
