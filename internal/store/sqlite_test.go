package store

import (
	"context"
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
