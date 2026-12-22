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
}
