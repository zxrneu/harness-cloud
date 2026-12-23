package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestUsersAndSessionsLifecycle(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "cloud.sqlite"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Pre-create a historical tenant without a user account.
	if _, err := st.CreateTenant(ctx, TenantRecord{
		TenantID:       "legacy",
		NodeID:         "node-1",
		Driver:         "local",
		VolumePath:     "/tmp/legacy",
		DiskQuotaBytes: 1024,
		LLMTokenQuota:  5000,
	}); err != nil {
		t.Fatalf("CreateTenant legacy: %v", err)
	}

	unbound, err := st.ListUnboundTenants(ctx)
	if err != nil || len(unbound) != 1 || unbound[0].Tenant.TenantID != "legacy" {
		t.Fatalf("expected 1 unbound tenant 'legacy', got %+v err=%v", unbound, err)
	}

	// Non-adopting registration must reject an existing unbound tenant and roll back the user insert.
	if _, err := st.CreateUserWithTenant(ctx, UserRecord{
		Username:     "legacy",
		PasswordHash: "attacker-hash",
	}, TenantRecord{
		TenantID:   "legacy",
		NodeID:     "node-1",
		Driver:     "local",
		VolumePath: "/tmp/attacker",
	}, false); !errors.Is(err, ErrTenantAlreadyExists) {
		t.Fatalf("expected ErrTenantAlreadyExists when allowAdoptExistingTenant=false, got %v", err)
	}
	if _, err := st.GetUser(ctx, "legacy"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected rolled-back user insert to leave no user row, got %v", err)
	}

	// Admin adoption (allowAdoptExistingTenant=true) adopts existing tenant cleanly and creates new user.
	created, err := st.CreateUserWithTenant(ctx, UserRecord{
		Username:     "legacy",
		DisplayName:  "Legacy User",
		Email:        "legacy@example.com",
		PasswordHash: "hash-1",
	}, TenantRecord{
		TenantID:   "legacy",
		NodeID:     "node-1",
		Driver:     "local",
		VolumePath: "/tmp/ignored-should-keep-existing",
	}, true)
	if err != nil {
		t.Fatalf("CreateUserWithTenant legacy: %v", err)
	}
	if created.Status != UserActive || created.DisplayName != "Legacy User" {
		t.Fatalf("unexpected created user: %+v", created)
	}

	// Verify existing tenant quota/volume was preserved.
	legacyTenant, err := st.GetTenant(ctx, "legacy")
	if err != nil || legacyTenant.LLMTokenQuota != 5000 || legacyTenant.VolumePath != "/tmp/legacy" {
		t.Fatalf("legacy tenant should have been preserved, got %+v err=%v", legacyTenant, err)
	}

	// Duplicate user fails with ErrUserAlreadyExists.
	if _, err := st.CreateUser(ctx, UserRecord{Username: "legacy", PasswordHash: "x"}); !errors.Is(err, ErrUserAlreadyExists) {
		t.Fatalf("expected ErrUserAlreadyExists, got %v", err)
	}

	// Create two sessions for legacy.
	now := time.Now().UTC()
	s1 := UserSessionRecord{
		SessionID:  "sess-1",
		TokenHash:  "hash-tok-1",
		Username:   "legacy",
		UserAgent:  "Chrome",
		IPAddr:     "127.0.0.1",
		CreatedAt:  now,
		LastSeenAt: now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}
	s2 := UserSessionRecord{
		SessionID:  "sess-2",
		TokenHash:  "hash-tok-2",
		Username:   "legacy",
		UserAgent:  "Firefox",
		IPAddr:     "127.0.0.2",
		RememberMe: true,
		CreatedAt:  now,
		LastSeenAt: now.Add(time.Minute),
		ExpiresAt:  now.Add(7 * 24 * time.Hour),
	}
	if err := st.CreateSession(ctx, s1); err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	if err := st.CreateSession(ctx, s2); err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}

	// Lookup session joined with user.
	view, err := st.LookupSessionByTokenHash(ctx, "hash-tok-1")
	if err != nil || view.User.Username != "legacy" || view.Session.SessionID != "sess-1" {
		t.Fatalf("LookupSessionByTokenHash mismatch: %+v err=%v", view, err)
	}

	// UpdateUserPassword keeps sess-1 and revokes sess-2.
	if _, err := st.UpdateUserPassword(ctx, "legacy", "hash-2", false, "sess-1"); err != nil {
		t.Fatalf("UpdateUserPassword: %v", err)
	}
	sessions, err := st.ListUserSessions(ctx, "legacy", now)
	if err != nil || len(sessions) != 1 || sessions[0].SessionID != "sess-1" {
		t.Fatalf("expected only sess-1 to remain, got %+v err=%v", sessions, err)
	}

	// Disabling user immediately revokes remaining sessions.
	disabled, err := st.UpdateUserStatus(ctx, "legacy", UserDisabled)
	if err != nil || disabled.Status != UserDisabled {
		t.Fatalf("UpdateUserStatus disabled: %+v err=%v", disabled, err)
	}
	if _, err := st.LookupSessionByTokenHash(ctx, "hash-tok-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sess-1 revoked on disable, got %v", err)
	}

	// Expired session cleanup.
	expired := UserSessionRecord{
		SessionID:  "sess-exp",
		TokenHash:  "hash-exp",
		Username:   "legacy",
		CreatedAt:  now.Add(-2 * time.Hour),
		LastSeenAt: now.Add(-2 * time.Hour),
		ExpiresAt:  now.Add(-1 * time.Hour),
	}
	if err := st.CreateSession(ctx, expired); err != nil {
		t.Fatalf("CreateSession expired: %v", err)
	}
	purged, err := st.DeleteExpiredSessions(ctx, now)
	if err != nil || purged != 1 {
		t.Fatalf("expected 1 expired session purged, got %d err=%v", purged, err)
	}

	// Admin user list and unbound check.
	adminUsers, err := st.ListAdminUsers(ctx, now)
	if err != nil || len(adminUsers) != 1 || !adminUsers[0].HasTenant {
		t.Fatalf("unexpected ListAdminUsers: %+v err=%v", adminUsers, err)
	}
	unboundAfter, err := st.ListUnboundTenants(ctx)
	if err != nil || len(unboundAfter) != 0 {
		t.Fatalf("expected 0 unbound tenants after binding, got %+v err=%v", unboundAfter, err)
	}
}
