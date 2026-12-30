package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPodmanDriverSuperAgentSupportAndArgs(t *testing.T) {
	dataDir := t.TempDir()
	var captured [][]string
	d := NewPodmanDriver(PodmanConfig{
		Binary:          "podman",
		Image:           "localhost/harness-cloud-dsh:latest",
		PiImage:         "localhost/harness-cloud-pi:latest",
		SuperAgentImage: "localhost/harness-cloud-superagent:latest",
		DataDir:         dataDir,
	})
	d.goos = "darwin"
	d.pickPort = func() (int, error) { return 43210, nil }
	d.execCmd = func(_ context.Context, _ bool, _ string, args ...string) (string, error) {
		captured = append(captured, append([]string{}, args...))
		if len(args) > 0 && args[0] == "run" {
			return "cid-sa-123\n", nil
		}
		return "", nil
	}

	if !d.SupportsAgent("superagent") {
		t.Fatalf("expected PodmanDriver to support superagent")
	}
	saVol, err := d.EnsureAgentVolume(context.Background(), "repo-bot", "superagent", 0)
	if err != nil {
		t.Fatalf("EnsureAgentVolume(superagent): %v", err)
	}
	if filepath.Base(saVol) != "superagent-home" {
		t.Fatalf("expected superagent-home, got %s", saVol)
	}
	if fi, err := os.Stat(filepath.Join(saVol, ".dsh", "superagent-state")); err != nil || !fi.IsDir() {
		t.Fatalf("expected .dsh/superagent-state dir, err=%v", err)
	}

	handle, err := d.Start(context.Background(), StartSpec{
		TenantID:         "repo-bot",
		AgentType:        "superagent",
		VolumePath:       saVol,
		PublicBaseURL:    "https://cloud.example.com/s/repo-bot/",
		TrustedAuthority: "cloud.example.com",
		GatewaySecret:    "abcdefghijklmnopqrstuvwxyz0123456789",
		LLMVirtualToken:  "dsh_vt_test",
		LLMProxyBaseURL:  "http://host.containers.internal:18091/internal/llm",
		CPUMilli:         4000,
		MemoryBytes:      4 * 1024 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("Start(superagent): %v", err)
	}
	if handle.RuntimeID != "cid-sa-123" {
		t.Fatalf("unexpected runtimeID %q", handle.RuntimeID)
	}

	var runArgs []string
	for _, call := range captured {
		if len(call) > 0 && call[0] == "run" {
			runArgs = call
			break
		}
	}
	joined := strings.Join(runArgs, " ")
	for _, want := range []string{
		"--name dsh-cloud-repo-bot-superagent",
		"dsh.cloud.agent=superagent",
		"DSH_CLOUD_PROFILE=superagent",
		"DSH_CLOUD_PATCH=/opt/dsh-cloud/images/superagent-guest.patch.yml",
		"DSH_SUPERAGENT_STATE_DIR=/home/harness/.dsh/superagent-state",
		"DSH_CLOUD_BROWSER_BRIDGE_DISABLED=1",
		"localhost/harness-cloud-superagent:latest",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("podman run args missing %q:\n%s", want, joined)
		}
	}

	// Secret directory is isolated under runtime-secrets/<tenant>/superagent/secret.
	saSecret := filepath.Join(dataDir, "runtime-secrets", "repo-bot", "superagent", "secret", "gateway-secret")
	if _, err := os.Stat(saSecret); err != nil {
		t.Fatalf("expected isolated superagent secret file: %v", err)
	}
	if err := d.StopForAgent(context.Background(), "repo-bot", "superagent", "", 2*time.Second); err != nil {
		t.Fatalf("StopForAgent(superagent): %v", err)
	}
	if _, err := os.Stat(saSecret); !os.IsNotExist(err) {
		t.Fatalf("expected superagent secret file removed on stop, err=%v", err)
	}
}

func TestLocalProcessDriverSuperAgentVolumeAndMultiAgent(t *testing.T) {
	dataDir := t.TempDir()
	d := NewLocalProcessDriver(LocalConfig{
		DataDir: dataDir,
	})
	var _ MultiAgentDriver = d
	if !d.SupportsAgent("dsh") || !d.SupportsAgent("superagent") || d.SupportsAgent("pi") {
		t.Fatalf("unexpected LocalProcessDriver SupportsAgent results")
	}
	saVol, err := d.EnsureAgentVolume(context.Background(), "alice", "superagent", 0)
	if err != nil {
		t.Fatalf("EnsureAgentVolume(superagent): %v", err)
	}
	if filepath.Base(saVol) != "superagent-home" {
		t.Fatalf("expected superagent-home, got %s", saVol)
	}
	if fi, err := os.Stat(filepath.Join(saVol, ".dsh", "superagent-state")); err != nil || !fi.IsDir() {
		t.Fatalf("expected superagent-state dir, err=%v", err)
	}
	if _, err := d.EnsureAgentVolume(context.Background(), "alice", "pi", 0); err == nil {
		t.Fatalf("expected local driver to reject pi volume")
	}
}
