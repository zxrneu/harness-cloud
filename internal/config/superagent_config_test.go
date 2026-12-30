package config

import (
	"testing"
	"time"
)

func TestSuperAgentConfigDefaultsAndValidation(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	if cfg.SuperAgentEnabled {
		t.Fatalf("expected SuperAgentEnabled default false")
	}
	if cfg.SuperAgentWebhookMinAwake != 5*time.Minute {
		t.Fatalf("expected SuperAgentWebhookMinAwake default 5m, got %v", cfg.SuperAgentWebhookMinAwake)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default Validate failed: %v", err)
	}

	// DefaultWorkspace=superagent requires SuperAgentEnabled=true.
	bad := cfg
	bad.DefaultWorkspace = "superagent"
	if err := bad.Validate(); err == nil {
		t.Fatalf("expected validation error when DefaultWorkspace=superagent with SuperAgentEnabled=false")
	}

	good := cfg
	good.SuperAgentEnabled = true
	good.DefaultWorkspace = "superagent"
	good.Driver = "local"
	good.SuperAgentCPUMilli = 4000
	good.SuperAgentMemoryBytes = 4 * 1024 * 1024 * 1024
	good.SuperAgentMaxKeepAlive = 5
	good.SuperAgentWebhookMinAwake = 3 * time.Minute
	if err := good.Validate(); err != nil {
		t.Fatalf("expected valid superagent config, got: %v", err)
	}

	// RuntimeStore dynamic overrides round-trip.
	rs, err := NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	enabled := true
	cpu := 3000
	mem := int64(3 * 1024 * 1024 * 1024)
	maxKA := 8
	minAwake := "4m"
	ws := "superagent"
	effective, err := rs.Apply(DynamicOverrides{
		SuperAgentEnabled:         &enabled,
		SuperAgentCPUMilli:        &cpu,
		SuperAgentMemoryBytes:     &mem,
		SuperAgentMaxKeepAlive:    &maxKA,
		SuperAgentWebhookMinAwake: &minAwake,
		DefaultWorkspace:          &ws,
	})
	if err != nil {
		t.Fatalf("RuntimeStore.Apply: %v", err)
	}
	if !effective.SuperAgentEnabled || effective.SuperAgentCPUMilli != 3000 || effective.SuperAgentMaxKeepAlive != 8 || effective.SuperAgentWebhookMinAwake != 4*time.Minute || effective.DefaultWorkspace != "superagent" {
		t.Fatalf("unexpected effective config: %+v", effective)
	}
}
