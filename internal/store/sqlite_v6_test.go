package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSchemaV5ToV6MigrationIdempotencyAndLegacyProviderEncryption(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "v5_upgrade.sqlite")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open raw: %v", err)
	}
	v5DDL := `
CREATE TABLE tenants (
	tenant_id TEXT PRIMARY KEY,
	node_id TEXT NOT NULL,
	driver TEXT NOT NULL,
	volume_path TEXT NOT NULL,
	disk_quota_bytes INTEGER NOT NULL,
	llm_token_quota INTEGER NOT NULL DEFAULT 0,
	llm_tokens_used INTEGER NOT NULL DEFAULT 0,
	preview_slug TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE llm_providers (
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
PRAGMA user_version = 5;
INSERT INTO llm_providers VALUES (
	'legacy-ds', 'Legacy DeepSeek', 'openai-completions', 'https://api.deepseek.com/v1',
	'sk-legacy-plaintext-12345', '[{"id":"deepseek-chat"}]', 1, 1, 'deepseek-chat',
	'2026-01-01T00:00:00.000000000Z', '2026-01-01T00:00:00.000000000Z'
);
`
	if _, err := rawDB.Exec(v5DDL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v5 schema: %v", err)
	}
	_ = rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open first migration: %v", err)
	}
	var ver int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		t.Fatalf("query user_version: %v", err)
	}
	if ver != 6 {
		t.Fatalf("expected user_version=6, got %d", ver)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close first open: %v", err)
	}

	// Open second time to verify idempotent migration and master key persistence.
	st, err = Open(dbPath)
	if err != nil {
		t.Fatalf("Open second time: %v", err)
	}
	defer st.Close()

	keyInfo, err := os.Stat(filepath.Join(dir, masterKeyFilename))
	if err != nil {
		t.Fatalf("stat master key: %v", err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected master key perm 0600, got %o", keyInfo.Mode().Perm())
	}

	ctx := context.Background()
	prov, err := st.GetLLMProvider(ctx, "legacy-ds")
	if err != nil {
		t.Fatalf("GetLLMProvider legacy: %v", err)
	}
	if prov.APIKey != "sk-legacy-plaintext-12345" {
		t.Fatalf("expected legacy plaintext key readable, got %q", prov.APIKey)
	}

	// Updating with empty APIKey on same origin preserves and upgrades to encrypted at rest.
	updated, err := st.UpsertLLMProvider(ctx, LLMProviderRecord{
		ProviderID:  "legacy-ds",
		DisplayName: "Legacy DeepSeek Upgraded",
		Protocol:    "openai-completions",
		BaseURL:     "https://api.deepseek.com/v1",
		APIKey:      "",
		Models:      []LLMModelSpec{{ID: "deepseek-chat"}},
		Enabled:     true,
		IsDefault:   true,
	})
	if err != nil {
		t.Fatalf("UpsertLLMProvider preserve key: %v", err)
	}
	if updated.APIKey != "sk-legacy-plaintext-12345" {
		t.Fatalf("expected preserved key decrypted, got %q", updated.APIKey)
	}

	var rawStoredKey string
	if err := st.db.QueryRow(`SELECT api_key FROM llm_providers WHERE provider_id = 'legacy-ds'`).Scan(&rawStoredKey); err != nil {
		t.Fatalf("select raw api_key: %v", err)
	}
	if !strings.HasPrefix(rawStoredKey, encryptedValuePrefix) || strings.Contains(rawStoredKey, "sk-legacy-plaintext") {
		t.Fatalf("expected encrypted api_key in SQLite, got %q", rawStoredKey)
	}
}

func TestSandboxesSingleTenantTaintStoreAndTriggerEnforcement(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "sandboxes.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 1. warm_pool cannot be created pre-tainted, and active/paused cannot be created untainted.
	if _, err := st.CreateSandbox(ctx, SandboxRecord{
		SandboxID:       "sbx-bad-warm",
		Backend:         "local",
		State:           SandboxStateWarmPool,
		TaintedTenantID: "alice",
	}); !errors.Is(err, ErrSandboxTaintViolation) {
		t.Fatalf("expected ErrSandboxTaintViolation on tainted warm_pool create, got %v", err)
	}
	if _, err := st.CreateSandbox(ctx, SandboxRecord{
		SandboxID: "sbx-bad-active",
		Backend:   "local",
		State:     SandboxStateActive,
	}); !errors.Is(err, ErrSandboxTaintViolation) {
		t.Fatalf("expected ErrSandboxTaintViolation on untainted active create, got %v", err)
	}
	// Verify raw SQLite BEFORE INSERT trigger also enforces this directly.
	if _, err := st.db.ExecContext(ctx, `
INSERT INTO sandboxes (sandbox_id, backend, state, tainted_tenant_id, created_at, last_active_at, updated_at)
VALUES ('sbx-raw-bad', 'local', 'active', '', ?, ?, ?)
`, formatTime(now), formatTime(now), formatTime(now)); err == nil {
		t.Fatalf("expected SQLite trg_sandboxes_taint_insert ABORT on untainted active insert")
	}

	// 2. Untainted warm_pool -> destroyed eviction is valid.
	evictable, err := st.CreateSandbox(ctx, SandboxRecord{
		SandboxID:       "sbx-warm-evict",
		Backend:         "local",
		State:           SandboxStateWarmPool,
		EnvdAccessToken: "secret-envd-tok-99",
		CreatedAt:       now,
	})
	if err != nil {
		t.Fatalf("CreateSandbox warm-evict: %v", err)
	}
	if evictable.EnvdAccessToken != "secret-envd-tok-99" {
		t.Fatalf("expected decrypted EnvdAccessToken, got %q", evictable.EnvdAccessToken)
	}
	var rawEnvd string
	if err := st.db.QueryRow(`SELECT envd_access_token FROM sandboxes WHERE sandbox_id = 'sbx-warm-evict'`).Scan(&rawEnvd); err != nil {
		t.Fatalf("query raw envd_access_token: %v", err)
	}
	if !strings.HasPrefix(rawEnvd, encryptedValuePrefix) || strings.Contains(rawEnvd, "secret-envd-tok") {
		t.Fatalf("expected EnvdAccessToken encrypted at rest, got %q", rawEnvd)
	}
	evicted, err := st.UpdateSandboxLifecycle(ctx, "sbx-warm-evict", SandboxStateDestroyed, 0, "", false, false, now.Add(time.Second))
	if err != nil || evicted.State != SandboxStateDestroyed || evicted.TaintedTenantID != "" {
		t.Fatalf("expected untainted warm_pool->destroyed to succeed, got %+v err=%v", evicted, err)
	}

	// 3. Full warm_pool -> active (claim) -> paused -> active -> destroyed lifecycle for alice.
	if _, err := st.CreateSandbox(ctx, SandboxRecord{
		SandboxID:         "sbx-claim-1",
		Backend:           "local",
		State:             SandboxStateWarmPool,
		ImageDigest:       "sha256:aaa",
		SkillManifestHash: "sha256:bbb",
		CreatedAt:         now,
	}); err != nil {
		t.Fatalf("CreateSandbox sbx-claim-1: %v", err)
	}

	claimed, err := st.ClaimWarmSandbox(ctx, "sbx-claim-1", "alice", "sess-1", "/data/tenants/alice/workspaces", 1, now.Add(10*time.Millisecond))
	if err != nil {
		t.Fatalf("ClaimWarmSandbox: %v", err)
	}
	if claimed.State != SandboxStateActive || claimed.TaintedTenantID != "alice" || claimed.ClaimedAt == nil {
		t.Fatalf("unexpected claimed sandbox: %+v", claimed)
	}

	// Attempting to re-claim, wash taint, reassign to bob, or return to warm_pool MUST fail in Go and raw SQL!
	if _, err := st.ClaimWarmSandbox(ctx, "sbx-claim-1", "bob", "sess-2", "/data/tenants/bob/workspaces", 1, now.Add(20*time.Millisecond)); !errors.Is(err, ErrSandboxTaintViolation) {
		t.Fatalf("expected ErrSandboxTaintViolation on cross-tenant claim, got %v", err)
	}
	if _, err := st.UpsertSandbox(ctx, SandboxRecord{
		SandboxID:       "sbx-claim-1",
		Backend:         "local",
		State:           SandboxStateActive,
		TaintedTenantID: "bob",
	}); !errors.Is(err, ErrSandboxTaintViolation) {
		t.Fatalf("expected ErrSandboxTaintViolation on cross-tenant upsert, got %v", err)
	}
	if _, err := st.UpsertSandbox(ctx, SandboxRecord{
		SandboxID:       "sbx-claim-1",
		Backend:         "local",
		State:           SandboxStateWarmPool,
		TaintedTenantID: "",
	}); !errors.Is(err, ErrSandboxTaintViolation) {
		t.Fatalf("expected ErrSandboxTaintViolation on taint wash to warm_pool, got %v", err)
	}
	if _, err := st.UpdateSandboxLifecycle(ctx, "sbx-claim-1", SandboxStateWarmPool, 0, "", false, false, now.Add(30*time.Millisecond)); !errors.Is(err, ErrSandboxTaintViolation) {
		t.Fatalf("expected ErrSandboxTaintViolation on lifecycle revert to warm_pool, got %v", err)
	}

	// Direct raw SQL mutation attempts must ALSO be blocked by trg_sandboxes_taint_immutable!
	if _, err := st.db.ExecContext(ctx, `UPDATE sandboxes SET tainted_tenant_id = 'bob' WHERE sandbox_id = 'sbx-claim-1'`); err == nil {
		t.Fatalf("expected SQLite trigger ABORT on raw cross-tenant tainted_tenant_id update")
	}
	if _, err := st.db.ExecContext(ctx, `UPDATE sandboxes SET tainted_tenant_id = '', state = 'warm_pool' WHERE sandbox_id = 'sbx-claim-1'`); err == nil {
		t.Fatalf("expected SQLite trigger ABORT on raw taint wash update")
	}

	// Valid transitions for same tenant succeed cleanly.
	paused, err := st.UpdateSandboxLifecycle(ctx, "sbx-claim-1", SandboxStatePaused, 0, "sess-1", false, false, now.Add(time.Minute))
	if err != nil || paused.State != SandboxStatePaused || paused.PausedAt == nil {
		t.Fatalf("pause failed: %+v err=%v", paused, err)
	}
	resumed, err := st.UpdateSandboxLifecycle(ctx, "sbx-claim-1", SandboxStateActive, 1, "sess-1", false, false, now.Add(2*time.Minute))
	if err != nil || resumed.State != SandboxStateActive || resumed.PausedAt != nil {
		t.Fatalf("resume failed: %+v err=%v", resumed, err)
	}
	destroyed, err := st.UpdateSandboxLifecycle(ctx, "sbx-claim-1", SandboxStateDestroyed, 0, "sess-1", true, true, now.Add(3*time.Minute))
	if err != nil || destroyed.State != SandboxStateDestroyed || destroyed.DestroyedAt == nil || !destroyed.ColdRebuilt || !destroyed.RecreatedNoticePending {
		t.Fatalf("destroy failed: %+v err=%v", destroyed, err)
	}

	aliceList, err := st.ListSandboxesByTenant(ctx, "alice")
	if err != nil || len(aliceList) != 1 || aliceList[0].SandboxID != "sbx-claim-1" {
		t.Fatalf("ListSandboxesByTenant(alice): %+v err=%v", aliceList, err)
	}
}

func TestTenantSecretsAES256GCMAndAADAndRestartDurability(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "secrets.sqlite")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()

	if _, err := st.UpsertTenantSecret(ctx, TenantSecretRecord{
		TenantID: "alice",
		Kind:     TenantSecretKindBYOK,
		Name:     "openai",
	}); !errors.Is(err, ErrEmptyTenantSecret) {
		t.Fatalf("expected ErrEmptyTenantSecret, got %v", err)
	}

	savedAlice, err := st.UpsertTenantSecret(ctx, TenantSecretRecord{
		TenantID:    "alice",
		Kind:        TenantSecretKindBYOK,
		Name:        "openai",
		Protocol:    "openai-completions",
		BaseURL:     "https://api.openai.com/v1",
		SecretValue: "sk-alice-top-secret-111",
		Metadata:    map[string]string{"org": "org-alice"},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertTenantSecret alice: %v", err)
	}
	if !savedAlice.HasSecret || savedAlice.SecretValue != "sk-alice-top-secret-111" {
		t.Fatalf("unexpected savedAlice: %+v", savedAlice)
	}

	if _, err := st.UpsertTenantSecret(ctx, TenantSecretRecord{
		TenantID:    "bob",
		Kind:        TenantSecretKindEgress,
		Name:        "github",
		BaseURL:     "https://api.github.com",
		SecretValue: "ghp_bob_secret_token_222",
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertTenantSecret bob: %v", err)
	}

	// Raw SQLite inspection: must start with enc:v1: and never contain plaintext.
	var aliceCipher, bobCipher string
	if err := st.db.QueryRow(`SELECT secret_ciphertext FROM tenant_secrets WHERE tenant_id = 'alice'`).Scan(&aliceCipher); err != nil {
		t.Fatalf("raw query alice: %v", err)
	}
	if err := st.db.QueryRow(`SELECT secret_ciphertext FROM tenant_secrets WHERE tenant_id = 'bob'`).Scan(&bobCipher); err != nil {
		t.Fatalf("raw query bob: %v", err)
	}
	if !strings.HasPrefix(aliceCipher, encryptedValuePrefix) || strings.Contains(aliceCipher, "sk-alice") {
		t.Fatalf("alice secret not properly encrypted: %q", aliceCipher)
	}

	// SameOriginURL enforcement when SecretValue is omitted on update.
	if _, err := st.UpsertTenantSecret(ctx, TenantSecretRecord{
		TenantID: "alice",
		Kind:     TenantSecretKindBYOK,
		Name:     "openai",
		BaseURL:  "https://evil.example.com/v1",
		Enabled:  true,
	}); !errors.Is(err, ErrOriginChangeRequiresAPIKey) {
		t.Fatalf("expected ErrOriginChangeRequiresAPIKey on origin change without secret, got %v", err)
	}
	if _, err := st.UpsertTenantSecret(ctx, TenantSecretRecord{
		TenantID: "alice",
		Kind:     TenantSecretKindBYOK,
		Name:     "openai",
		BaseURL:  "https://api.openai.com/v1/chat",
		Metadata: map[string]string{"org": "org-alice-2"},
		Enabled:  true,
	}); err != nil {
		t.Fatalf("expected same-origin empty secret update to preserve secret, got %v", err)
	}

	// Close & reopen DB to prove master key persistence across process restarts.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer st2.Close()

	reloaded, err := st2.GetTenantSecret(ctx, "alice", TenantSecretKindBYOK, "openai")
	if err != nil {
		t.Fatalf("GetTenantSecret after restart: %v", err)
	}
	if reloaded.SecretValue != "sk-alice-top-secret-111" || reloaded.Metadata["org"] != "org-alice-2" {
		t.Fatalf("unexpected reloaded secret: %+v", reloaded)
	}

	// AAD binding test: swapping bob's ciphertext into alice's row MUST fail authentication!
	if _, err := st2.db.ExecContext(ctx, `UPDATE tenant_secrets SET secret_ciphertext = ? WHERE tenant_id = 'alice'`, bobCipher); err != nil {
		t.Fatalf("swap ciphertext: %v", err)
	}
	if _, err := st2.GetTenantSecret(ctx, "alice", TenantSecretKindBYOK, "openai"); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("expected ErrInvalidCiphertext on cross-tenant ciphertext swap (AAD mismatch), got %v", err)
	}
}

func TestArtifactsAndDeleteTenantTransactionalCascade(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "artifacts.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	for _, tid := range []string{"alice", "bob"} {
		if _, err := st.EnsureTenant(ctx, TenantRecord{
			TenantID: tid, NodeID: "n1", Driver: "local", VolumePath: t.TempDir(),
		}); err != nil {
			t.Fatalf("EnsureTenant %s: %v", tid, err)
		}
	}

	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	a1, err := st.CreateArtifact(ctx, ArtifactRecord{
		ArtifactID:     "art_alice_1",
		TenantID:       "alice",
		SessionID:      "s1",
		SandboxID:      "sbx_1",
		LeaseID:        "lease_1",
		Filename:       "report.png",
		SandboxPath:    "/artifacts/report.png",
		StorageRelPath: "alice/art_alice_1",
		MimeType:       "image/png",
		SizeBytes:      1024,
		SHA256:         "deadbeef1111",
		CreatedAt:      t0,
	})
	if err != nil {
		t.Fatalf("CreateArtifact a1: %v", err)
	}
	if a1.DownloadPath != "/cloud-api/v1/me/artifacts/art_alice_1" {
		t.Fatalf("unexpected DownloadPath: %q", a1.DownloadPath)
	}
	if _, err := st.CreateArtifact(ctx, ArtifactRecord{
		ArtifactID:     "art_alice_2",
		TenantID:       "alice",
		SessionID:      "s2",
		SandboxID:      "sbx_1",
		Filename:       "data.csv",
		SandboxPath:    "/artifacts/data.csv",
		StorageRelPath: "alice/art_alice_2",
		MimeType:       "text/csv",
		SizeBytes:      2048,
		SHA256:         "deadbeef2222",
		CreatedAt:      t0.Add(time.Second),
	}); err != nil {
		t.Fatalf("CreateArtifact a2: %v", err)
	}
	if _, err := st.CreateArtifact(ctx, ArtifactRecord{
		ArtifactID:     "art_bob_1",
		TenantID:       "bob",
		SessionID:      "s1",
		Filename:       "bob.json",
		StorageRelPath: "bob/art_bob_1",
		MimeType:       "application/json",
		SizeBytes:      512,
		SHA256:         "cafebabe3333",
		CreatedAt:      t0,
	}); err != nil {
		t.Fatalf("CreateArtifact bob: %v", err)
	}

	sumBytes, cnt, err := st.SumTenantArtifactBytes(ctx, "alice")
	if err != nil || sumBytes != 3072 || cnt != 2 {
		t.Fatalf("SumTenantArtifactBytes(alice) = (%d, %d, %v), want (3072, 2, nil)", sumBytes, cnt, err)
	}

	found, err := st.FindArtifactBySandboxHash(ctx, "alice", "sbx_1", "/artifacts/report.png", "deadbeef1111")
	if err != nil || found.ArtifactID != "art_alice_1" {
		t.Fatalf("FindArtifactBySandboxHash: %+v err=%v", found, err)
	}

	s1List, err := st.ListArtifactsByTenant(ctx, "alice", "s1")
	if err != nil || len(s1List) != 1 || s1List[0].ArtifactID != "art_alice_1" {
		t.Fatalf("ListArtifactsByTenant(alice, s1): %+v err=%v", s1List, err)
	}

	// Seed secret and tainted sandbox for alice & bob, then DeleteTenant("alice").
	_, _ = st.UpsertTenantSecret(ctx, TenantSecretRecord{
		TenantID: "alice", Kind: TenantSecretKindEgress, Name: "gh", SecretValue: "tok-a", Enabled: true,
	})
	_, _ = st.UpsertTenantSecret(ctx, TenantSecretRecord{
		TenantID: "bob", Kind: TenantSecretKindEgress, Name: "gh", SecretValue: "tok-b", Enabled: true,
	})
	_, _ = st.CreateSandbox(ctx, SandboxRecord{
		SandboxID: "sbx_alice", Backend: "local", State: SandboxStatePaused, TaintedTenantID: "alice",
	})
	_, _ = st.CreateSandbox(ctx, SandboxRecord{
		SandboxID: "sbx_bob", Backend: "local", State: SandboxStatePaused, TaintedTenantID: "bob",
	})

	if err := st.DeleteTenant(ctx, "alice"); err != nil {
		t.Fatalf("DeleteTenant(alice): %v", err)
	}
	if _, err := st.GetArtifact(ctx, "art_alice_1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected alice artifact deleted, got %v", err)
	}
	if _, err := st.GetTenantSecret(ctx, "alice", TenantSecretKindEgress, "gh"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected alice secret deleted, got %v", err)
	}
	if _, err := st.GetSandbox(ctx, "sbx_alice"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected alice sandbox deleted, got %v", err)
	}

	// Verify bob's artifact, secret, and sandbox remain untouched!
	if _, err := st.GetArtifact(ctx, "art_bob_1"); err != nil {
		t.Fatalf("expected bob artifact intact, got %v", err)
	}
	if _, err := st.GetTenantSecret(ctx, "bob", TenantSecretKindEgress, "gh"); err != nil {
		t.Fatalf("expected bob secret intact, got %v", err)
	}
	if _, err := st.GetSandbox(ctx, "sbx_bob"); err != nil {
		t.Fatalf("expected bob sandbox intact, got %v", err)
	}
}

func TestLegacySHA256MasterKeyDecryptionCompatibility(t *testing.T) {
	t.Setenv("HARNESS_CLOUD_MASTER_KEY", "existing-prod-master-passphrase")
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_kdf.sqlite")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	if _, err := st.EnsureTenant(ctx, TenantRecord{TenantID: "alice", NodeID: "n1", Driver: "local"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	// Simulate an existing enc:v1: ciphertext previously written with legacy single-round SHA-256 derivation.
	legacyKey := deriveLegacyStoreKey("existing-prod-master-passphrase")
	aad := tenantSecretAAD("alice", TenantSecretKindEgress, "github")
	legacyCiphertext, err := encryptSecretWithKey(legacyKey, aad, "ghp_legacy_secret_value")
	if err != nil {
		t.Fatalf("encryptSecretWithKey: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO tenant_secrets (tenant_id, kind, name, protocol, base_url, secret_ciphertext, metadata_json, enabled, created_at, updated_at)
		VALUES ('alice', 'egress', 'github', 'bearer', 'https://api.github.com', ?, '{}', 1, ?, ?)
	`, legacyCiphertext, now, now); err != nil {
		t.Fatalf("seed legacy secret row: %v", err)
	}

	// Upgraded PBKDF2 store must seamlessly decrypt the legacy row via fallback.
	got, err := st.GetTenantSecret(ctx, "alice", TenantSecretKindEgress, "github")
	if err != nil {
		t.Fatalf("GetTenantSecret legacy fallback: %v", err)
	}
	if got.SecretValue != "ghp_legacy_secret_value" {
		t.Fatalf("expected legacy secret value decrypted, got %q", got.SecretValue)
	}

	// Re-saving must migrate the row to PBKDF2 ciphertext (no longer decryptable by legacyKey alone).
	if _, err := st.UpsertTenantSecret(ctx, got); err != nil {
		t.Fatalf("re-save UpsertTenantSecret: %v", err)
	}
	var migratedCiphertext string
	if err := st.db.QueryRowContext(ctx, `SELECT secret_ciphertext FROM tenant_secrets WHERE tenant_id='alice' AND name='github'`).Scan(&migratedCiphertext); err != nil {
		t.Fatalf("query migrated ciphertext: %v", err)
	}
	if _, err := decryptSecretStrictWithKey(legacyKey, aad, migratedCiphertext); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("expected re-saved secret to use PBKDF2 key (not legacy SHA-256), got err=%v", err)
	}

	// Wrong master key must still fail strictly.
	st.SetEncryptionKey("wrong-passphrase")
	if _, err := st.GetTenantSecret(ctx, "alice", TenantSecretKindEgress, "github"); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("expected ErrInvalidCiphertext with wrong key, got %v", err)
	}
}
