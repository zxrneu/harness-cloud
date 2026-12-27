package runtime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type recordedCmd struct {
	combineStderr bool
	name          string
	args          []string
}

func makeTestStartSpec(t *testing.T, dataDir, tenantID string, withLLMPatch bool) StartSpec {
	t.Helper()
	homeDir := filepath.Join(dataDir, "tenants", tenantID, "home")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var patchPath string
	if withLLMPatch {
		patchPath = filepath.Join(dataDir, "runtime-secrets", tenantID, "cloud-llm.patch.yml")
		if err := os.MkdirAll(filepath.Dir(patchPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(patchPath, []byte("plugins: {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return StartSpec{
		TenantID:         tenantID,
		VolumePath:       homeDir,
		PublicBaseURL:    "http://127.0.0.1:8090/u/" + tenantID + "/",
		TrustedAuthority: "127.0.0.1:8090",
		GatewaySecret:    "secret-token-xyz",
		LLMVirtualToken:  "dsh_vt_test",
		LLMProxyBaseURL:  "http://host.containers.internal:18091/internal/llm",
		LLMPatchFile:     patchPath,
		CPUMilli:         2000,
		MemoryBytes:      2 * 1024 * 1024 * 1024,
	}
}

func TestPodmanDriverHostDataDirTranslationAndEscapeGuard(t *testing.T) {
	dataDir := t.TempDir()
	hostDataDir := "/srv/host-dsh-data"
	d := NewPodmanDriver(PodmanConfig{
		Binary:      "podman-remote",
		Image:       "localhost/dsh-cloud-guest:latest",
		DataDir:     dataDir,
		HostDataDir: hostDataDir,
	})
	d.goos = "linux"
	d.getuid = func() int { return 1000 }
	d.getgid = func() int { return 1000 }
	d.getenv = func(k string) string {
		if k == "CONTAINER_HOST" {
			return "unix:///run/user/1000/podman/podman.sock"
		}
		return ""
	}
	d.pickPort = func() (int, error) { return 43210, nil }

	var calls []recordedCmd
	d.execCmd = func(_ context.Context, combine bool, name string, args ...string) (string, error) {
		calls = append(calls, recordedCmd{combineStderr: combine, name: name, args: append([]string(nil), args...)})
		if len(args) > 0 && args[0] == "info" {
			return "true\n", nil
		}
		if len(args) > 0 && args[0] == "run" {
			return "cid-alice-123\n", nil
		}
		return "", nil
	}

	spec := makeTestStartSpec(t, dataDir, "alice", true)
	handle, err := d.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if handle.RuntimeID != "cid-alice-123" || handle.Endpoint != "http://127.0.0.1:43210" {
		t.Fatalf("unexpected handle: %+v", handle)
	}

	// Ensure podman-remote was NOT given a redundant --remote flag.
	var runArgs []string
	for _, c := range calls {
		if c.name != "podman-remote" {
			t.Fatalf("expected binary podman-remote, got %q", c.name)
		}
		if slices.Contains(c.args, "--remote") {
			t.Fatalf("podman-remote must not receive --remote flag: %v", c.args)
		}
		if len(c.args) > 0 && c.args[0] == "run" {
			runArgs = c.args
		}
	}
	if len(runArgs) == 0 {
		t.Fatal("expected podman-remote run invocation")
	}

	wantVol := filepath.Join(hostDataDir, "tenants", "alice", "home") + ":/home/dsh:rw"
	wantSecret := filepath.Join(hostDataDir, "runtime-secrets", "alice", "secret") + ":/run/dsh-cloud:rw"
	wantLLM := filepath.Join(hostDataDir, "runtime-secrets", "alice", "llm") + ":/run/dsh-cloud-llm:ro"
	for _, want := range []string{wantVol, wantSecret, wantLLM, "--userns=keep-id:uid=1000,gid=1000", "--network=pasta:--map-host-loopback,169.254.1.2"} {
		if !slices.Contains(runArgs, want) {
			t.Fatalf("missing expected arg %q in %v", want, runArgs)
		}
	}

	// Escape guard rejects paths outside DataDir.
	if _, err := d.translateMountPath("/etc/passwd"); err == nil {
		t.Fatal("expected error for path outside DataDir")
	}
}

func TestPodmanDriverAutoPrependsRemoteFlagWhenContainerHostSet(t *testing.T) {
	dataDir := t.TempDir()
	d := NewPodmanDriver(PodmanConfig{
		Binary:  "podman",
		Image:   "localhost/dsh-cloud-guest:latest",
		DataDir: dataDir,
	})
	d.goos = "linux"
	d.getuid = func() int { return 0 }
	d.getgid = func() int { return 0 }
	d.getenv = func(k string) string {
		if k == "CONTAINER_HOST" {
			return "unix:///run/podman/podman.sock"
		}
		return ""
	}
	d.pickPort = func() (int, error) { return 44001, nil }

	var chowned []string
	d.chown = func(path string, uid, gid int) error {
		if uid != 1000 || gid != 1000 {
			t.Fatalf("unexpected chown %d:%d on %s", uid, gid, path)
		}
		chowned = append(chowned, path)
		return nil
	}

	var calls []recordedCmd
	d.execCmd = func(_ context.Context, combine bool, name string, args ...string) (string, error) {
		calls = append(calls, recordedCmd{combineStderr: combine, name: name, args: append([]string(nil), args...)})
		if len(args) >= 2 && args[0] == "--remote" && args[1] == "info" {
			return "false\n", nil // rootful host podman.sock
		}
		if len(args) >= 2 && args[0] == "--remote" && args[1] == "run" {
			return "cid-rootful\n", nil
		}
		if len(args) >= 2 && args[0] == "--remote" && args[1] == "logs" {
			return "2026-12-22T00:00:00Z hello\n", nil
		}
		return "", nil
	}

	if _, err := d.EnsureVolume(context.Background(), "bob", 0); err != nil {
		t.Fatalf("EnsureVolume: %v", err)
	}
	if len(chowned) < 4 {
		t.Fatalf("expected chown on home/.dsh/workspaces/workspaces/default, got %v", chowned)
	}

	spec := makeTestStartSpec(t, dataDir, "bob", false)
	if _, err := d.Start(context.Background(), spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	logs, err := d.ReadLogs(context.Background(), "bob", "cid-rootful", 50)
	if err != nil || !strings.Contains(logs, "hello") {
		t.Fatalf("ReadLogs = %q, err=%v", logs, err)
	}
	if err := d.Stop(context.Background(), "bob", "cid-rootful", 5*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	var runArgs []string
	for _, c := range calls {
		if len(c.args) == 0 || c.args[0] != "--remote" {
			t.Fatalf("expected --remote prefix on all podman calls when CONTAINER_HOST is set, got %v", c.args)
		}
		if len(c.args) > 1 && c.args[1] == "run" {
			runArgs = c.args
		}
	}
	// Rootful daemon must NOT get rootless-only --userns=keep-id, --network=pasta, or Docker's host-gateway flag.
	for _, forbidden := range []string{
		"--userns=keep-id:uid=1000,gid=1000",
		"--network=pasta:--map-host-loopback,169.254.1.2",
		"--add-host=host.containers.internal:host-gateway",
	} {
		if slices.Contains(runArgs, forbidden) {
			t.Fatalf("rootful podman must not receive %q: %v", forbidden, runArgs)
		}
	}
	if !slices.Contains(runArgs, "--user") || !slices.Contains(runArgs, "1000:1000") {
		t.Fatalf("expected --user 1000:1000 for rootful podman, got %v", runArgs)
	}
}

func TestPodmanDriverDockerSharedNetworkAndRootDowngrade(t *testing.T) {
	dataDir := t.TempDir()
	hostDataDir := "/Users/dev/.dsh-cloud-data"
	d := NewPodmanDriver(PodmanConfig{
		Binary:           "docker",
		Image:            "localhost/dsh-cloud-guest:latest",
		DataDir:          dataDir,
		HostDataDir:      hostDataDir,
		ContainerNetwork: "dsh-cloud-net",
	})
	d.goos = "linux"
	d.getuid = func() int { return 0 } // root inside control-plane container mounting docker.sock
	d.getgid = func() int { return 0 }
	d.chown = func(_ string, _, _ int) error { return nil }
	d.pickPort = func() (int, error) {
		t.Fatal("pickPort must not be called when ContainerNetwork is configured")
		return 0, nil
	}

	var runArgs []string
	d.execCmd = func(_ context.Context, _ bool, name string, args ...string) (string, error) {
		if name != "docker" {
			t.Fatalf("expected docker binary, got %q", name)
		}
		if len(args) > 0 && args[0] == "run" {
			runArgs = append([]string(nil), args...)
			return "docker-cid-1\n", nil
		}
		if len(args) > 0 && args[0] == "ps" {
			return `{"ID":"docker-cid-1","Labels":"dsh.cloud.managed=true,dsh.cloud.tenant=carol,dsh.cloud.endpoint=http://dsh-cloud-carol:3080"}` + "\n" +
				`{"ID":"docker-cid-legacy","Labels":"dsh.cloud.managed=true,dsh.cloud.tenant=dave,dsh.cloud.port=45001"}` + "\n", nil
		}
		return "", nil
	}

	spec := makeTestStartSpec(t, dataDir, "carol", false)
	handle, err := d.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if handle.Endpoint != "http://dsh-cloud-carol:3080" {
		t.Fatalf("Endpoint = %q, want http://dsh-cloud-carol:3080", handle.Endpoint)
	}
	if slices.Contains(runArgs, "-p") {
		t.Fatalf("shared network mode must not publish loopback -p port: %v", runArgs)
	}
	for _, want := range []string{"--network", "dsh-cloud-net", "dsh.cloud.endpoint=http://dsh-cloud-carol:3080", "--user", "1000:1000"} {
		if !slices.Contains(runArgs, want) {
			t.Fatalf("missing expected arg %q in %v", want, runArgs)
		}
	}
	if slices.Contains(runArgs, "0:0") {
		t.Fatalf("docker root control plane must never run tenant as 0:0: %v", runArgs)
	}

	managed, err := d.ListManaged(context.Background())
	if err != nil {
		t.Fatalf("ListManaged: %v", err)
	}
	if len(managed) != 2 {
		t.Fatalf("expected 2 managed containers, got %+v", managed)
	}
	if managed[0].TenantID != "carol" || managed[0].Endpoint != "http://dsh-cloud-carol:3080" {
		t.Fatalf("unexpected shared-network managed entry: %+v", managed[0])
	}
	if managed[1].TenantID != "dave" || managed[1].Endpoint != "http://127.0.0.1:45001" {
		t.Fatalf("unexpected legacy port managed entry: %+v", managed[1])
	}
}

func TestPodmanDriverRootModeRecursivelyChownsDshSkippingSymlinks(t *testing.T) {
	dataDir := t.TempDir()
	d := NewPodmanDriver(PodmanConfig{
		Binary:  "docker",
		Image:   "localhost/dsh-cloud-guest:latest",
		DataDir: dataDir,
	})
	d.goos = "linux"
	d.getuid = func() int { return 0 }
	d.getgid = func() int { return 0 }
	d.pickPort = func() (int, error) { return 44555, nil }
	d.execCmd = func(_ context.Context, _ bool, _ string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "run" {
			return "cid-chown-1\n", nil
		}
		return "", nil
	}

	spec := makeTestStartSpec(t, dataDir, "eve", false)
	dshDir := filepath.Join(spec.VolumePath, ".dsh")
	nestedDir := filepath.Join(dshDir, "profiles", "web")
	if err := os.MkdirAll(nestedDir, 0o700); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	nestedFile := filepath.Join(nestedDir, "settings.yml")
	if err := os.WriteFile(nestedFile, []byte("theme: dark\n"), 0o600); err != nil {
		t.Fatalf("write nestedFile: %v", err)
	}
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outsideFile: %v", err)
	}
	symPath := filepath.Join(dshDir, "escape-link")
	if err := os.Symlink(outsideFile, symPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	chowned := make(map[string]bool)
	d.chown = func(p string, uid, gid int) error {
		if uid != guestContainerUID || gid != guestContainerGID {
			t.Fatalf("unexpected chown %d:%d on %s", uid, gid, p)
		}
		chowned[p] = true
		return nil
	}

	if _, err := d.Start(context.Background(), spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	for _, want := range []string{dshDir, nestedDir, nestedFile} {
		if !chowned[want] {
			t.Errorf("expected %s to be chowned to 1000:1000", want)
		}
	}
	if chowned[symPath] || chowned[outsideFile] {
		t.Fatalf("symlinks and their targets must never be chowned: %v", chowned)
	}
}

func TestPodmanDriverEnsureVolumeDanglingAndValidSymlinkSafety(t *testing.T) {
	dataDir := t.TempDir()
	d := NewPodmanDriver(PodmanConfig{
		Binary:  "docker",
		Image:   "localhost/dsh-cloud-guest:latest",
		DataDir: dataDir,
	})
	d.goos = "linux"
	d.getuid = func() int { return 0 }
	d.getgid = func() int { return 0 }

	chowned := make(map[string]bool)
	d.chown = func(p string, uid, gid int) error {
		if uid != guestContainerUID || gid != guestContainerGID {
			t.Fatalf("unexpected chown %d:%d on %s", uid, gid, p)
		}
		chowned[p] = true
		return nil
	}

	// 1. Fresh volume creates and chowns home, workspaces, workspaces/default, and .dsh.
	homeDir, err := d.EnsureVolume(context.Background(), "frank", 0)
	if err != nil {
		t.Fatalf("initial EnsureVolume: %v", err)
	}
	dshDir := filepath.Join(homeDir, ".dsh")
	for _, want := range []string{
		homeDir,
		filepath.Join(homeDir, "workspaces"),
		filepath.Join(homeDir, "workspaces", "default"),
		dshDir,
	} {
		if !chowned[want] {
			t.Errorf("expected initial EnsureVolume to chown %s", want)
		}
	}

	// 2. Dangling .dsh symlink must NOT error and must NOT be chowned.
	if err := os.RemoveAll(dshDir); err != nil {
		t.Fatalf("remove .dsh: %v", err)
	}
	if err := os.Symlink("/nonexistent/dangling/target", dshDir); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	clear(chowned)
	if _, err := d.EnsureVolume(context.Background(), "frank", 0); err != nil {
		t.Fatalf("EnsureVolume with dangling .dsh symlink failed: %v", err)
	}
	if chowned[dshDir] {
		t.Fatalf("dangling .dsh symlink must not be chowned: %v", chowned)
	}
	if fi, err := os.Lstat(dshDir); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected dangling .dsh symlink to remain untouched, got fi=%v err=%v", fi, err)
	}

	// 3. Valid .dsh symlink pointing to an external host directory must NOT be followed or chowned.
	outsideDir := t.TempDir()
	if err := os.Remove(dshDir); err != nil {
		t.Fatalf("remove dangling symlink: %v", err)
	}
	if err := os.Symlink(outsideDir, dshDir); err != nil {
		t.Fatalf("create valid symlink: %v", err)
	}
	clear(chowned)
	if _, err := d.EnsureVolume(context.Background(), "frank", 0); err != nil {
		t.Fatalf("EnsureVolume with valid .dsh symlink failed: %v", err)
	}
	if chowned[dshDir] || chowned[outsideDir] {
		t.Fatalf("symlinked .dsh and its host target must never be chowned: %v", chowned)
	}
}
