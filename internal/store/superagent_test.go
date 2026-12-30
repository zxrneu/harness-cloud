package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestAgentAndWorkspaceSuperAgentNormalization(t *testing.T) {
	a, err := NormalizeAgentType("superagent")
	if err != nil || a != AgentSuperAgent {
		t.Fatalf("NormalizeAgentType(superagent) = %q, %v", a, err)
	}
	if got := NormalizeAgentTypeOrDefault("SUPERAGENT"); got != AgentSuperAgent {
		t.Fatalf("NormalizeAgentTypeOrDefault = %q, want superagent", got)
	}
	ws, err := NormalizeWorkspaceKind("superagent")
	if err != nil || ws != WorkspaceSuperAgent {
		t.Fatalf("NormalizeWorkspaceKind(superagent) = %q, %v", ws, err)
	}
	if got := AgentForWorkspace(WorkspaceSuperAgent); got != AgentSuperAgent {
		t.Fatalf("AgentForWorkspace(superagent) = %q", got)
	}
	if !IsSuperAgentWorkspace(WorkspaceSuperAgent) || IsSuperAgentWorkspace(WorkspaceDSH) {
		t.Fatalf("IsSuperAgentWorkspace mismatch")
	}
}

func TestSuperAgentSettingsAndCollaboratorsCRUD(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Create two users and tenant for repo-bot.
	for _, u := range []string{"repo-bot", "alice", "bob"} {
		if _, err := st.CreateUser(ctx, UserRecord{
			Username:     u,
			DisplayName:  u + " display",
			PasswordHash: "hash",
			Status:       UserActive,
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", u, err)
		}
	}
	if _, err := st.EnsureTenantForAgent(ctx, TenantRecord{
		TenantID:       "repo-bot",
		NodeID:         "node-1",
		Driver:         "podman",
		VolumePath:     "/tmp/repo-bot",
		DiskQuotaBytes: 1024,
	}, AgentSuperAgent); err != nil {
		t.Fatalf("EnsureTenantForAgent: %v", err)
	}

	// Default settings when absent.
	def, err := st.GetSuperAgentSettings(ctx, "repo-bot")
	if err != nil {
		t.Fatalf("GetSuperAgentSettings default: %v", err)
	}
	if def.KeepAlive || def.WebhookEnabled || def.TenantID != "repo-bot" {
		t.Fatalf("unexpected default settings: %+v", def)
	}

	// Upsert settings.
	saved, err := st.UpsertSuperAgentSettings(ctx, SuperAgentSettingsRecord{
		TenantID:                "repo-bot",
		KeepAlive:               true,
		WebhookEnabled:          true,
		GitHubWebhookSecret:     "gh-sec",
		GitLabWebhookSecret:     "gl-tok",
		FeishuVerificationToken: "fs-tok",
		FeishuEncryptKey:        "fs-enc",
	})
	if err != nil {
		t.Fatalf("UpsertSuperAgentSettings: %v", err)
	}
	if !saved.KeepAlive || !saved.WebhookEnabled || saved.GitHubWebhookSecret != "gh-sec" || saved.GitLabWebhookSecret != "gl-tok" {
		t.Fatalf("unexpected saved settings: %+v", saved)
	}

	// Keep-alive listing and counts.
	ka, err := st.ListKeepAliveSuperAgentTenants(ctx)
	if err != nil || len(ka) != 1 || ka[0] != "repo-bot" {
		t.Fatalf("ListKeepAliveSuperAgentTenants = %v, %v", ka, err)
	}
	cntAll, err := st.CountKeepAliveSuperAgents(ctx, "")
	if err != nil || cntAll != 1 {
		t.Fatalf("CountKeepAliveSuperAgents(all) = %d, %v", cntAll, err)
	}
	cntExcl, err := st.CountKeepAliveSuperAgents(ctx, "repo-bot")
	if err != nil || cntExcl != 0 {
		t.Fatalf("CountKeepAliveSuperAgents(excl) = %d, %v", cntExcl, err)
	}

	// Touch webhook metadata.
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := st.TouchSuperAgentWebhook(ctx, "repo-bot", "github", "issues", now); err != nil {
		t.Fatalf("TouchSuperAgentWebhook: %v", err)
	}
	reloaded, err := st.GetSuperAgentSettings(ctx, "repo-bot")
	if err != nil {
		t.Fatalf("GetSuperAgentSettings reload: %v", err)
	}
	if reloaded.LastWebhookAt == nil || reloaded.LastWebhookSource != "github" || reloaded.LastWebhookEvent != "issues" {
		t.Fatalf("webhook touch not recorded: %+v", reloaded)
	}

	// Collaborators upsert, role upgrade/downgrade, list, reverse lookup.
	if _, err := st.UpsertSuperAgentCollaborator(ctx, "repo-bot", "alice", SuperAgentRoleView, "admin"); err != nil {
		t.Fatalf("UpsertSuperAgentCollaborator alice: %v", err)
	}
	if _, err := st.UpsertSuperAgentCollaborator(ctx, "repo-bot", "bob", SuperAgentRoleWrite, "repo-bot"); err != nil {
		t.Fatalf("UpsertSuperAgentCollaborator bob: %v", err)
	}
	role, ok, err := st.GetSuperAgentCollaboratorRole(ctx, "repo-bot", "alice")
	if err != nil || !ok || role != SuperAgentRoleView {
		t.Fatalf("alice role = %q, %v, %v", role, ok, err)
	}
	// Upgrade alice to write.
	if _, err := st.UpsertSuperAgentCollaborator(ctx, "repo-bot", "alice", SuperAgentRoleWrite, "admin"); err != nil {
		t.Fatalf("upgrade alice: %v", err)
	}
	role, ok, err = st.GetSuperAgentCollaboratorRole(ctx, "repo-bot", "alice")
	if err != nil || !ok || role != SuperAgentRoleWrite {
		t.Fatalf("alice upgraded role = %q, %v, %v", role, ok, err)
	}

	shared, err := st.ListSharedSuperAgentsForUser(ctx, "alice")
	if err != nil || len(shared) != 1 || shared[0].TenantID != "repo-bot" || shared[0].Role != SuperAgentRoleWrite || !shared[0].KeepAlive {
		t.Fatalf("ListSharedSuperAgentsForUser(alice) = %+v, %v", shared, err)
	}

	removed, err := st.RemoveSuperAgentCollaborator(ctx, "repo-bot", "bob")
	if err != nil || !removed {
		t.Fatalf("RemoveSuperAgentCollaborator bob = %v, %v", removed, err)
	}
	if _, ok, err := st.GetSuperAgentCollaboratorRole(ctx, "repo-bot", "bob"); err != nil || ok {
		t.Fatalf("bob should be removed: ok=%v err=%v", ok, err)
	}

	// Cascade delete on tenant removal cleans up settings and collaborators.
	if err := st.DeleteTenant(ctx, "repo-bot"); err != nil {
		t.Fatalf("DeleteTenant: %v", err)
	}
	collabs, err := st.ListSuperAgentCollaborators(ctx, "repo-bot")
	if err != nil || len(collabs) != 0 {
		t.Fatalf("expected cascade delete of collaborators, got %+v, %v", collabs, err)
	}
	cntAfter, err := st.CountKeepAliveSuperAgents(ctx, "")
	if err != nil || cntAfter != 0 {
		t.Fatalf("expected cascade delete of settings, count=%d err=%v", cntAfter, err)
	}
}
