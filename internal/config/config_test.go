package config

import (
	"os"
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

func TestHarnessCloudEnvPrecedenceAndLegacyFallback(t *testing.T) {
	t.Run("legacy DSH_CLOUD_* env vars continue working as fallback", func(t *testing.T) {
		t.Setenv("HARNESS_CLOUD_LISTEN", "")
		t.Setenv("HARNESS_CLOUD_DRIVER", "")
		t.Setenv("HARNESS_CLOUD_PI_ENABLED", "")
		t.Setenv("HARNESS_CLOUD_IDLE_TIMEOUT", "")
		t.Setenv("HARNESS_CLOUD_CPU_MILLI", "")

		t.Setenv("DSH_CLOUD_LISTEN", "127.0.0.1:9191")
		t.Setenv("DSH_CLOUD_DRIVER", "local")
		t.Setenv("DSH_CLOUD_PI_ENABLED", "false")
		t.Setenv("DSH_CLOUD_IDLE_TIMEOUT", "25m")
		t.Setenv("DSH_CLOUD_CPU_MILLI", "3500")

		cfg := Default()
		if cfg.ListenAddr != "127.0.0.1:9191" || cfg.Driver != "local" || cfg.PiEnabled || cfg.IdleTimeout.Minutes() != 25 || cfg.DefaultCPUMilli != 3500 {
			t.Fatalf("legacy DSH_CLOUD_* fallback failed: %+v", cfg)
		}
	})

	t.Run("HARNESS_CLOUD_* takes precedence over DSH_CLOUD_*", func(t *testing.T) {
		t.Setenv("DSH_CLOUD_LISTEN", "127.0.0.1:9191")
		t.Setenv("DSH_CLOUD_IMAGE", "localhost/legacy:v1")
		t.Setenv("DSH_CLOUD_PI_ENABLED", "false")
		t.Setenv("DSH_CLOUD_DEFAULT_WORKSPACE", "dsh")

		t.Setenv("HARNESS_CLOUD_LISTEN", "0.0.0.0:8181")
		t.Setenv("HARNESS_CLOUD_IMAGE", "localhost/harness-cloud-dsh:v2")
		t.Setenv("HARNESS_CLOUD_PI_ENABLED", "true")
		t.Setenv("HARNESS_CLOUD_DEFAULT_WORKSPACE", "pi-roam")

		cfg := Default()
		if cfg.ListenAddr != "0.0.0.0:8181" || cfg.ContainerImage != "localhost/harness-cloud-dsh:v2" || !cfg.PiEnabled || cfg.DefaultWorkspace != "pi-roam" {
			t.Fatalf("HARNESS_CLOUD_* precedence failed: %+v", cfg)
		}
	})

	t.Run("resolveDefaultDataDir reuses legacy ~/.dsh-cloud-data when present and defaults to ~/.harness-cloud-data otherwise", func(t *testing.T) {
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		t.Setenv("HARNESS_CLOUD_DATA_DIR", "")
		t.Setenv("DSH_CLOUD_DATA_DIR", "")

		// Fresh host -> ~/.harness-cloud-data
		if got := Default().DataDir; got != filepath.Join(fakeHome, ".harness-cloud-data") {
			t.Fatalf("fresh host DataDir = %q, want %q", got, filepath.Join(fakeHome, ".harness-cloud-data"))
		}

		// Legacy host with existing ~/.dsh-cloud-data -> automatically reuses it!
		legacyDir := filepath.Join(fakeHome, ".dsh-cloud-data")
		if err := os.MkdirAll(legacyDir, 0o700); err != nil {
			t.Fatalf("mkdir legacyDir: %v", err)
		}
		if got := Default().DataDir; got != legacyDir {
			t.Fatalf("upgraded host DataDir = %q, want legacy %q", got, legacyDir)
		}

		// Once ~/.harness-cloud-data exists, prefer the new directory.
		newDir := filepath.Join(fakeHome, ".harness-cloud-data")
		if err := os.MkdirAll(newDir, 0o700); err != nil {
			t.Fatalf("mkdir newDir: %v", err)
		}
		if got := Default().DataDir; got != newDir {
			t.Fatalf("migrated host DataDir = %q, want new %q", got, newDir)
		}
	})
}

func TestConfigFailFastEnvParsingAndHardening(t *testing.T) {
	t.Run("PiRoamSharingEnabled defaults to false", func(t *testing.T) {
		t.Setenv("HARNESS_CLOUD_PI_ROAM_SHARING_ENABLED", "")
		t.Setenv("DSH_CLOUD_PI_ROAM_SHARING_ENABLED", "")
		cfg := Default()
		if cfg.PiRoamSharingEnabled {
			t.Fatal("expected PiRoamSharingEnabled to default to false")
		}
	})

	t.Run("malformed boolean/int/duration env vars fail Validate()", func(t *testing.T) {
		t.Setenv("HARNESS_CLOUD_ALLOW_SELF_REGISTRATION", "fasle")
		cfg := Default()
		cfg.DataDir = t.TempDir()
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "HARNESS_CLOUD_ALLOW_SELF_REGISTRATION") {
			t.Fatalf("expected fail-fast error mentioning HARNESS_CLOUD_ALLOW_SELF_REGISTRATION, got %v", err)
		}
	})

	t.Run("TrustedProxies, LogLevel, PublicBaseURL path, and ContainerImage validation", func(t *testing.T) {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.TrustedProxies = []string{"127.0.0.1", "10.0.0.0/8", "::1"}
		cfg.LogLevel = "DEBUG"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.LogLevel != "debug" {
			t.Fatalf("LogLevel = %q, want debug", cfg.LogLevel)
		}
		if len(cfg.TrustedProxies) != 3 || cfg.TrustedProxies[0] != "127.0.0.1/32" || cfg.TrustedProxies[2] != "::1/128" {
			t.Fatalf("unexpected normalized TrustedProxies: %#v", cfg.TrustedProxies)
		}

		badProxy := Default()
		badProxy.DataDir = t.TempDir()
		badProxy.TrustedProxies = []string{"not-an-ip"}
		if err := badProxy.Validate(); err == nil || !strings.Contains(err.Error(), "TrustedProxies") {
			t.Fatalf("expected TrustedProxies error, got %v", err)
		}

		badPub := Default()
		badPub.DataDir = t.TempDir()
		badPub.PublicBaseURL = "https://cloud.example.com/subpath"
		if err := badPub.Validate(); err == nil || !strings.Contains(err.Error(), "PublicBaseURL") {
			t.Fatalf("expected PublicBaseURL path error, got %v", err)
		}

		badImg := Default()
		badImg.DataDir = t.TempDir()
		badImg.ContainerImage = "--privileged"
		if err := badImg.Validate(); err == nil || !strings.Contains(err.Error(), "ContainerImage") {
			t.Fatalf("expected ContainerImage error, got %v", err)
		}

		badWS := Default()
		badWS.DataDir = t.TempDir()
		badWS.Driver = "local"
		badWS.DefaultWorkspace = "pi-web"
		if err := badWS.Validate(); err == nil || !strings.Contains(err.Error(), "Driver=podman") {
			t.Fatalf("expected Driver=podman error, got %v", err)
		}
	})
}
