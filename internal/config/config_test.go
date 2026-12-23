package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateHostDataDirAndContainerNetwork(t *testing.T) {
	t.Run("accepts clean absolute HostDataDir and valid ContainerNetwork", func(t *testing.T) {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.HostDataDir = "/srv/dsh-cloud-data/"
		cfg.ContainerNetwork = "dsh-cloud-net"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.HostDataDir != filepath.Clean("/srv/dsh-cloud-data/") {
			t.Fatalf("HostDataDir = %q, want /srv/dsh-cloud-data", cfg.HostDataDir)
		}
		if cfg.ContainerNetwork != "dsh-cloud-net" {
			t.Fatalf("ContainerNetwork = %q, want dsh-cloud-net", cfg.ContainerNetwork)
		}
	})

	t.Run("rejects relative HostDataDir", func(t *testing.T) {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.HostDataDir = "relative/data"
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "HostDataDir") {
			t.Fatalf("expected HostDataDir error, got %v", err)
		}
	})

	t.Run("rejects unsafe ContainerNetwork values", func(t *testing.T) {
		for _, bad := range []string{"-bad-flag", "net with space", "net\ttab"} {
			cfg := Default()
			cfg.DataDir = t.TempDir()
			cfg.ContainerNetwork = bad
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "ContainerNetwork") {
				t.Fatalf("expected ContainerNetwork error for %q, got %v", bad, err)
			}
		}
	})

	t.Run("validates session TTL invariants and does not set default weak admin password", func(t *testing.T) {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.AdminPassword = ""
		if err := cfg.Validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.AdminPassword != "" {
			t.Fatalf("expected empty AdminPassword without fallback, got %q", cfg.AdminPassword)
		}
		if cfg.AuthSigningSecret == "" {
			t.Fatal("expected ephemeral AuthSigningSecret to be generated")
		}

		bad := Default()
		bad.DataDir = t.TempDir()
		bad.SessionTTL = 60_000_000_000 // 1m < 5m
		if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "SessionTTL") {
			t.Fatalf("expected SessionTTL error, got %v", err)
		}

		badRem := Default()
		badRem.DataDir = t.TempDir()
		badRem.SessionTTL = 24 * 3600_000_000_000
		badRem.RememberSessionTTL = 12 * 3600_000_000_000
		if err := badRem.Validate(); err == nil || !strings.Contains(err.Error(), "RememberSessionTTL") {
			t.Fatalf("expected RememberSessionTTL error, got %v", err)
		}
	})
}
