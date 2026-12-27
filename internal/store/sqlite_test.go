package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestListDueScheduledTenantsExactWholeSecondAndStatePreservation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat db: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected sqlite file perm 0600, got %o", perm)
	}

	ctx := context.Background()
	_, err = st.EnsureTenant(ctx, TenantRecord{
		TenantID: "alice", NodeID: "n1", Driver: "local", VolumePath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	// Exact whole-second timestamp (where time.RFC3339Nano omits ".000") must compare <= fractional cutoff.
	wholeSec := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	if err := st.UpdateInstance(ctx, InstanceRecord{
		TenantID:        "alice",
		State:           StateStopped,
		LastTrafficAt:   wholeSec.Add(-time.Hour),
		NextScheduledAt: &wholeSec,
	}); err != nil {
		t.Fatalf("UpdateInstance: %v", err)
	}

	cutoff := wholeSec.Add(123456 * time.Microsecond)
	due, err := st.ListDueScheduledTenants(ctx, cutoff)
	if err != nil {
		t.Fatalf("ListDueScheduledTenants: %v", err)
	}
	if len(due) != 1 || due[0] != "alice" {
		t.Fatalf("expected alice to be due at %v (scheduled %v), got %v", cutoff, wholeSec, due)
	}

	// UpdateInstanceState must preserve NextScheduledAt across starting/stopped transitions.
	if err := st.UpdateInstanceState(ctx, "alice", StateStarting, "", "", cutoff); err != nil {
		t.Fatalf("UpdateInstanceState starting: %v", err)
	}
	if err := st.UpdateInstanceState(ctx, "alice", StateStopped, "", "", cutoff); err != nil {
		t.Fatalf("UpdateInstanceState stopped: %v", err)
	}
	rec, err := st.GetInstance(ctx, "alice")
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if rec.NextScheduledAt == nil || !rec.NextScheduledAt.Equal(wholeSec) {
		t.Fatalf("expected NextScheduledAt=%v to be preserved, got %v", wholeSec, rec.NextScheduledAt)
	}
}

func TestListGetUpdateQuotasAndDeleteTenant(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "tenants.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	_, err = st.EnsureTenant(ctx, TenantRecord{
		TenantID:       "alice",
		NodeID:         "n1",
		Driver:         "local",
		VolumePath:     "/tmp/alice",
		DiskQuotaBytes: 1024,
		LLMTokenQuota:  5000,
	})
	if err != nil {
		t.Fatalf("EnsureTenant alice: %v", err)
	}
	if _, err := st.EnsureTenant(ctx, TenantRecord{
		TenantID:       "bob",
		NodeID:         "n1",
		Driver:         "local",
		VolumePath:     "/tmp/bob",
		DiskQuotaBytes: 2048,
		LLMTokenQuota:  0,
	}); err != nil {
		t.Fatalf("EnsureTenant bob: %v", err)
	}
	if _, err := st.CreateTenant(ctx, TenantRecord{
		TenantID:       "bob",
		NodeID:         "n1",
		Driver:         "local",
		VolumePath:     "/tmp/bob",
		DiskQuotaBytes: 2048,
		LLMTokenQuota:  0,
	}); !errors.Is(err, ErrTenantAlreadyExists) {
		t.Fatalf("expected ErrTenantAlreadyExists on duplicate CreateTenant, got %v", err)
	}
	if err := st.AddLLMTokens(ctx, "alice", 1234); err != nil {
		t.Fatalf("AddLLMTokens: %v", err)
	}

	list, err := st.ListTenantInstances(ctx)
	if err != nil {
		t.Fatalf("ListTenantInstances: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 tenants, got %d", len(list))
	}

	got, err := st.GetTenantInstance(ctx, "alice")
	if err != nil {
		t.Fatalf("GetTenantInstance: %v", err)
	}
	if got.Tenant.LLMTokensUsed != 1234 || got.Instance.State != StateStopped {
		t.Fatalf("unexpected alice record: %+v", got)
	}

	// Negative quotas are rejected.
	neg := int64(-1)
	if _, err := st.UpdateTenantQuotas(ctx, "alice", &neg, nil, false); err == nil {
		t.Fatal("expected error for negative llmTokenQuota")
	}

	newTok := int64(99000)
	newDisk := int64(4096)
	updated, err := st.UpdateTenantQuotas(ctx, "alice", &newTok, &newDisk, true)
	if err != nil {
		t.Fatalf("UpdateTenantQuotas: %v", err)
	}
	if updated.LLMTokenQuota != 99000 || updated.DiskQuotaBytes != 4096 || updated.LLMTokensUsed != 0 {
		t.Fatalf("unexpected updated quotas: %+v", updated)
	}

	// DeleteTenant cascades to instances and returns sql.ErrNoRows on second delete.
	if err := st.DeleteTenant(ctx, "alice"); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	if _, err := st.GetTenantInstance(ctx, "alice"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows after delete, got %v", err)
	}
	if _, err := st.GetInstance(ctx, "alice"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected cascaded instance delete, got %v", err)
	}
	if err := st.DeleteTenant(ctx, "alice"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows on repeat delete, got %v", err)
	}
}

func TestImportLLMProvidersMergeAndReplace(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "llm.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := st.UpsertLLMProvider(ctx, LLMProviderRecord{
		ProviderID:     "deepseek-corp",
		DisplayName:    "DeepSeek Old",
		Protocol:       "anthropic-messages",
		BaseURL:        "https://api.deepseek.com/anthropic",
		APIKey:         "sk-old-ds-secret",
		Models:         []LLMModelSpec{{ID: "deepseek-chat", Input: []string{"text"}}},
		Enabled:        true,
		IsDefault:      true,
		DefaultModelID: "deepseek-chat",
	}); err != nil {
		t.Fatalf("seed deepseek-corp: %v", err)
	}
	if _, err := st.UpsertLLMProvider(ctx, LLMProviderRecord{
		ProviderID:  "keep-me",
		DisplayName: "Keep Me",
		Protocol:    "openai-completions",
		BaseURL:     "https://keep.example.com/v1",
		APIKey:      "sk-keep",
		Models:      []LLMModelSpec{{ID: "m1", Input: []string{"text"}}},
		Enabled:     true,
	}); err != nil {
		t.Fatalf("seed keep-me: %v", err)
	}

	// 1. Merge mode: update deepseek-corp with empty APIKey (must preserve old key),
	// add openai-prod as new default (must clear IsDefault on deepseek-corp), and keep keep-me intact.
	mergeRes, err := st.ImportLLMProviders(ctx, []LLMProviderRecord{
		{
			ProviderID:     "deepseek-corp",
			DisplayName:    "DeepSeek Updated",
			Protocol:       "anthropic-messages",
			BaseURL:        "https://api.deepseek.com/anthropic",
			APIKey:         "",
			Models:         []LLMModelSpec{{ID: "deepseek-chat", Input: []string{"text"}}, {ID: "deepseek-reasoner", Input: []string{"text"}}},
			Enabled:        true,
			IsDefault:      false,
			DefaultModelID: "deepseek-chat",
		},
		{
			ProviderID:     "openai-prod",
			DisplayName:    "OpenAI Prod",
			Protocol:       "openai-responses",
			BaseURL:        "https://api.openai.com/v1",
			APIKey:         "sk-openai-new",
			Models:         []LLMModelSpec{{ID: "gpt-5", Input: []string{"text", "image"}}},
			Enabled:        true,
			IsDefault:      true,
			DefaultModelID: "gpt-5",
		},
	}, false)
	if err != nil {
		t.Fatalf("ImportLLMProviders merge: %v", err)
	}
	if len(mergeRes.Created) != 1 || mergeRes.Created[0] != "openai-prod" ||
		len(mergeRes.Updated) != 1 || mergeRes.Updated[0] != "deepseek-corp" ||
		len(mergeRes.Deleted) != 0 {
		t.Fatalf("unexpected merge summary: %+v", mergeRes)
	}

	ds, err := st.GetLLMProvider(ctx, "deepseek-corp")
	if err != nil {
		t.Fatalf("GetLLMProvider deepseek-corp: %v", err)
	}
	if ds.APIKey != "sk-old-ds-secret" || ds.DisplayName != "DeepSeek Updated" || ds.IsDefault || len(ds.Models) != 2 {
		t.Fatalf("unexpected merged deepseek-corp: %+v", ds)
	}
	oai, err := st.GetLLMProvider(ctx, "openai-prod")
	if err != nil {
		t.Fatalf("GetLLMProvider openai-prod: %v", err)
	}
	if !oai.IsDefault || oai.APIKey != "sk-openai-new" {
		t.Fatalf("unexpected merged openai-prod: %+v", oai)
	}
	if _, err := st.GetLLMProvider(ctx, "keep-me"); err != nil {
		t.Fatalf("expected keep-me to survive merge: %v", err)
	}

	// 1b. Merge mode must reject cross-origin baseUrl change when APIKey is empty inside the transaction.
	if _, err := st.ImportLLMProviders(ctx, []LLMProviderRecord{
		{
			ProviderID:  "deepseek-corp",
			DisplayName: "Cross Origin Attack",
			Protocol:    "anthropic-messages",
			BaseURL:     "https://evil.example.com/anthropic",
			APIKey:      "",
			Models:      []LLMModelSpec{{ID: "m1"}},
			Enabled:     true,
		},
	}, false); !errors.Is(err, ErrOriginChangeRequiresAPIKey) {
		t.Fatalf("expected ErrOriginChangeRequiresAPIKey, got %v", err)
	}

	// 2. Replace mode: clears existing providers, deletes unmentioned ones, and writes APIKey verbatim.
	repRes, err := st.ImportLLMProviders(ctx, []LLMProviderRecord{
		{
			ProviderID:  "deepseek-corp",
			DisplayName: "DeepSeek Replaced NoKey",
			Protocol:    "anthropic-messages",
			BaseURL:     "http://127.0.0.1:8000/anthropic",
			APIKey:      "",
			Models:      []LLMModelSpec{{ID: "local-ds", Input: []string{"text"}}},
			Enabled:     true,
			IsDefault:   true,
		},
		{
			ProviderID:  "gemini-lab",
			DisplayName: "Gemini Lab",
			Protocol:    "google-generative-ai",
			BaseURL:     "https://generativelanguage.googleapis.com/v1beta",
			APIKey:      "AIza-test-key",
			Models:      []LLMModelSpec{{ID: "gemini-2.5-pro", Input: []string{"text", "image"}}},
			Enabled:     true,
		},
	}, true)
	if err != nil {
		t.Fatalf("ImportLLMProviders replace: %v", err)
	}
	if len(repRes.Created) != 1 || repRes.Created[0] != "gemini-lab" ||
		len(repRes.Updated) != 1 || repRes.Updated[0] != "deepseek-corp" ||
		len(repRes.Deleted) != 2 || repRes.Deleted[0] != "keep-me" || repRes.Deleted[1] != "openai-prod" {
		t.Fatalf("unexpected replace summary: %+v", repRes)
	}

	list, err := st.ListLLMProviders(ctx)
	if err != nil {
		t.Fatalf("ListLLMProviders: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 providers after replace, got %d", len(list))
	}
	dsAfter, err := st.GetLLMProvider(ctx, "deepseek-corp")
	if err != nil {
		t.Fatalf("GetLLMProvider deepseek-corp after replace: %v", err)
	}
	if dsAfter.APIKey != "" || !dsAfter.IsDefault {
		t.Fatalf("expected replace mode to write empty APIKey verbatim and set IsDefault, got %+v", dsAfter)
	}
}

func TestLegacySchemaMigrationAndMultiAgentInstances(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.sqlite")

	// 1. Seed a legacy single-PK instances table and users table without default_workspace.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	legacyDDL := `
CREATE TABLE tenants (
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
CREATE TABLE instances (
	tenant_id TEXT PRIMARY KEY REFERENCES tenants(tenant_id) ON DELETE CASCADE,
	state TEXT NOT NULL,
	runtime_id TEXT NOT NULL DEFAULT '',
	endpoint TEXT NOT NULL DEFAULT '',
	last_traffic_at TEXT NOT NULL,
	next_scheduled_at TEXT,
	updated_at TEXT NOT NULL
);
CREATE TABLE users (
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
INSERT INTO tenants VALUES ('alice', 'node-1', 'podman', '/tmp/alice/home', 1024, 5000, 123, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
INSERT INTO instances VALUES ('alice', 'stopped', '', '', '2026-01-01T00:00:00Z', NULL, '2026-01-01T00:00:00Z');
INSERT INTO users VALUES ('alice', 'Alice', 'alice@example.com', 'hash', 'active', 0, NULL, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy schema: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// 2. Open with store.Open (triggers idempotent migrations) and re-open to verify idempotency.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close first open: %v", err)
	}
	st, err = Open(dbPath)
	if err != nil {
		t.Fatalf("Open second time (idempotency): %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	user, err := st.GetUser(ctx, "alice")
	if err != nil {
		t.Fatalf("GetUser(alice): %v", err)
	}
	if user.DefaultWorkspace != string(WorkspaceDSH) {
		t.Fatalf("expected migrated user default_workspace=dsh, got %q", user.DefaultWorkspace)
	}
	if _, err := st.UpdateUserDefaultWorkspace(ctx, "alice", string(WorkspacePiRoam)); err != nil {
		t.Fatalf("UpdateUserDefaultWorkspace: %v", err)
	}
	user, _ = st.GetUser(ctx, "alice")
	if user.DefaultWorkspace != string(WorkspacePiRoam) {
		t.Fatalf("expected updated default_workspace=pi-roam, got %q", user.DefaultWorkspace)
	}

	// 3. Coexistence of (alice, dsh) and (alice, pi) instances.
	if err := st.EnsureInstance(ctx, "alice", AgentPi); err != nil {
		t.Fatalf("EnsureInstance(alice, pi): %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpdateInstanceStateForAgent(ctx, "alice", AgentPi, StateRunning, "cid-pi", "http://127.0.0.1:41000", now); err != nil {
		t.Fatalf("UpdateInstanceStateForAgent pi: %v", err)
	}
	dshInst, err := st.GetInstanceForAgent(ctx, "alice", AgentDSH)
	if err != nil || dshInst.State != StateStopped || dshInst.AgentType != AgentDSH {
		t.Fatalf("unexpected dsh instance: %+v err=%v", dshInst, err)
	}
	piInst, err := st.GetInstanceForAgent(ctx, "alice", AgentPi)
	if err != nil || piInst.State != StateRunning || piInst.RuntimeID != "cid-pi" || piInst.AgentType != AgentPi {
		t.Fatalf("unexpected pi instance: %+v err=%v", piInst, err)
	}

	// 4. ListTenantInstances returns both rows; ListAdminUsers returns alice once (no duplicate join rows).
	allInsts, err := st.ListTenantInstances(ctx)
	if err != nil || len(allInsts) != 2 {
		t.Fatalf("ListTenantInstances: len=%d err=%v", len(allInsts), err)
	}
	adminUsers, err := st.ListAdminUsers(ctx, now)
	if err != nil || len(adminUsers) != 1 || adminUsers[0].User.Username != "alice" {
		t.Fatalf("ListAdminUsers should not duplicate user across agent rows: got %d (%+v) err=%v", len(adminUsers), adminUsers, err)
	}

	// 5. DeleteTenant cascades both instance rows.
	if err := st.DeleteTenant(ctx, "alice"); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	if _, err := st.GetInstanceForAgent(ctx, "alice", AgentPi); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected pi instance cascaded on delete, got %v", err)
	}
}

