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
