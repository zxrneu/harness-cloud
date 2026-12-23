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

func TestValidateCubeSandboxAndMaxRunningInstances(t *testing.T) {
	t.Run("accepts valid cubesandbox config", func(t *testing.T) {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.Driver = "cubesandbox"
		cfg.CubeSandboxAPIURL = "http://192.168.110.20:13000/"
		cfg.CubeSandboxProxyURL = "http://192.168.110.20:18080/"
		cfg.CubeSandboxTemplateID = "tpl-test-123"
		cfg.MaxRunningInstances = 8
		if err := cfg.Validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.CubeSandboxAPIURL != "http://192.168.110.20:13000" || cfg.CubeSandboxProxyURL != "http://192.168.110.20:18080" {
			t.Fatalf("expected trimmed trailing slashes, got api=%q proxy=%q", cfg.CubeSandboxAPIURL, cfg.CubeSandboxProxyURL)
		}
	})

	t.Run("rejects cubesandbox missing required fields", func(t *testing.T) {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.Driver = "cubesandbox"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "CubeSandboxAPIURL") {
			t.Fatalf("expected CubeSandboxAPIURL error, got %v", err)
		}
		cfg.CubeSandboxAPIURL = "http://192.168.110.20:13000"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "CubeSandboxProxyURL") {
			t.Fatalf("expected CubeSandboxProxyURL error, got %v", err)
		}
		cfg.CubeSandboxProxyURL = "http://192.168.110.20:18080"
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "CubeSandboxTemplateID") {
			t.Fatalf("expected CubeSandboxTemplateID error, got %v", err)
		}
	})

	t.Run("rejects negative MaxRunningInstances and validates dynamic override", func(t *testing.T) {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.MaxRunningInstances = -1
		if err := cfg.Validate(); err == nil {
			t.Fatal("expected error for negative MaxRunningInstances")
		}

		base := Default()
		base.DataDir = t.TempDir()
		base.Driver = "cubesandbox"
		base.CubeSandboxAPIURL = "http://192.168.110.20:13000"
		base.CubeSandboxProxyURL = "http://192.168.110.20:18080"
		base.CubeSandboxTemplateID = "tpl-v1"
		if err := base.Validate(); err != nil {
			t.Fatal(err)
		}
		lim := 10
		tpl := "tpl-v2"
		_, merged, err := MergeAndValidate(base, DynamicOverrides{
			MaxRunningInstances:   &lim,
			CubeSandboxTemplateID: &tpl,
		})
		if err != nil {
			t.Fatalf("MergeAndValidate: %v", err)
		}
		if merged.MaxRunningInstances != 10 || merged.CubeSandboxTemplateID != "tpl-v2" {
			t.Fatalf("unexpected merged config: max=%d tpl=%q", merged.MaxRunningInstances, merged.CubeSandboxTemplateID)
		}
	})
}
