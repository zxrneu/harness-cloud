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

	wantVol := filepath.Join(hostDataDir, "tenants", "alice", "home") + ":/home/harness:rw"
	wantWS := filepath.Join(hostDataDir, "tenants", "alice", "workspaces") + ":/workspace:rw"
	wantSecret := filepath.Join(hostDataDir, "runtime-secrets", "alice", "secret") + ":/run/dsh-cloud:rw"
	wantLLM := filepath.Join(hostDataDir, "runtime-secrets", "alice", "llm") + ":/run/dsh-cloud-llm:ro"
	for _, want := range []string{wantVol, wantWS, wantSecret, wantLLM, "HOME=/home/harness", "DSH_HOME=/home/harness/.dsh", "DSH_CLOUD_DEFAULT_WORKSPACE=/workspace/default", "--userns=keep-id:uid=1000,gid=1000", "--network=pasta:--map-host-loopback,169.254.1.2"} {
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

	// 1. Fresh volume creates and chowns home, .dsh, shared workspaces, and workspaces/default.
	homeDir, err := d.EnsureVolume(context.Background(), "frank", 0)
	if err != nil {
		t.Fatalf("initial EnsureVolume: %v", err)
	}
	dshDir := filepath.Join(homeDir, ".dsh")
	wsDir := filepath.Join(dataDir, "tenants", "frank", "workspaces")
	for _, want := range []string{
		homeDir,
		wsDir,
		filepath.Join(wsDir, "default"),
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

func TestPodmanDriverEnsureVolumeWorkspacesAndHomeSymlinkSafety(t *testing.T) {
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

	// 1. Fresh volume creates all 4 real directories with 0700 perms and chowns all 4 to 1000:1000.
	homeDir, err := d.EnsureVolume(context.Background(), "grace", 0)
	if err != nil {
		t.Fatalf("initial EnsureVolume: %v", err)
	}
	wsDir := filepath.Join(dataDir, "tenants", "grace", "workspaces")
	wsDefault := filepath.Join(wsDir, "default")
	dshDir := filepath.Join(homeDir, ".dsh")
	for _, want := range []string{homeDir, dshDir, wsDir, wsDefault} {
		fi, err := os.Lstat(want)
		if err != nil {
			t.Fatalf("lstat %s: %v", want, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			t.Fatalf("expected real directory at %s, got mode=%v", want, fi.Mode())
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Fatalf("expected %s mode 0700, got %04o", want, perm)
		}
		if !chowned[want] {
			t.Errorf("expected initial EnsureVolume to chown %s", want)
		}
	}

	// 2. Shared workspaces -> hostDirWithDefault must fail closed and NEVER lchown target or target/default.
	hostWithDefault := t.TempDir()
	hostDefault := filepath.Join(hostWithDefault, "default")
	if err := os.Mkdir(hostDefault, 0o700); err != nil {
		t.Fatalf("mkdir hostDefault: %v", err)
	}
	if err := os.RemoveAll(wsDir); err != nil {
		t.Fatalf("remove workspaces: %v", err)
	}
	if err := os.Symlink(hostWithDefault, wsDir); err != nil {
		t.Fatalf("symlink workspaces -> hostWithDefault: %v", err)
	}
	clear(chowned)
	if _, err := d.EnsureVolume(context.Background(), "grace", 0); err == nil {
		t.Fatal("expected EnsureVolume with symlinked shared workspaces to fail closed")
	}
	for _, forbidden := range []string{wsDir, wsDefault, hostWithDefault, hostDefault} {
		if chowned[forbidden] {
			t.Fatalf("EnsureVolume must NEVER lchown %s through symlinked workspaces; chowned=%v", forbidden, chowned)
		}
	}

	// 3. Shared workspaces -> hostDirWithoutDefault must fail closed and NEVER create hostDirWithoutDefault/default.
	hostWithoutDefault := t.TempDir()
	if err := os.Remove(wsDir); err != nil {
		t.Fatalf("remove workspaces symlink: %v", err)
	}
	if err := os.Symlink(hostWithoutDefault, wsDir); err != nil {
		t.Fatalf("symlink workspaces -> hostWithoutDefault: %v", err)
	}
	clear(chowned)
	if _, err := d.EnsureVolume(context.Background(), "grace", 0); err == nil {
		t.Fatal("expected EnsureVolume with symlinked shared workspaces to fail closed")
	}
	escapedDefault := filepath.Join(hostWithoutDefault, "default")
	if _, err := os.Lstat(escapedDefault); !os.IsNotExist(err) {
		t.Fatalf("EnsureVolume must not create %s through symlinked workspaces (err=%v)", escapedDefault, err)
	}
	for _, forbidden := range []string{wsDir, wsDefault, hostWithoutDefault, escapedDefault} {
		if chowned[forbidden] {
			t.Fatalf("EnsureVolume must NEVER lchown %s; chowned=%v", forbidden, chowned)
		}
	}

	// 4. Dangling workspaces/default symlink inside real workspaces must succeed and remain untouched.
	if err := os.Remove(wsDir); err != nil {
		t.Fatalf("remove workspaces symlink: %v", err)
	}
	if err := os.Mkdir(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir workspaces: %v", err)
	}
	const danglingTarget = "/nonexistent/workspaces/target"
	if err := os.Symlink(danglingTarget, wsDefault); err != nil {
		t.Fatalf("create dangling workspaces/default symlink: %v", err)
	}
	clear(chowned)
	if _, err := d.EnsureVolume(context.Background(), "grace", 0); err != nil {
		t.Fatalf("EnsureVolume with dangling workspaces/default symlink failed: %v", err)
	}
	if !chowned[wsDir] || chowned[wsDefault] {
		t.Fatalf("expected workspaces chowned and dangling default untouched: %v", chowned)
	}
	if target, err := os.Readlink(wsDefault); err != nil || target != danglingTarget {
		t.Fatalf("expected dangling workspaces/default symlink to remain %q, got target=%q err=%v", danglingTarget, target, err)
	}

	// 5. Real workspaces dir with symlinked default child pointing to host dir must never chown default or its target.
	hostDefaultTarget := t.TempDir()
	if err := os.Remove(wsDefault); err != nil {
		t.Fatalf("remove dangling workspaces/default symlink: %v", err)
	}
	if err := os.Symlink(hostDefaultTarget, wsDefault); err != nil {
		t.Fatalf("symlink workspaces/default: %v", err)
	}
	clear(chowned)
	if _, err := d.EnsureVolume(context.Background(), "grace", 0); err != nil {
		t.Fatalf("EnsureVolume with symlinked workspaces/default failed: %v", err)
	}
	if !chowned[wsDir] {
		t.Fatalf("expected real workspaces dir to be chowned; chowned=%v", chowned)
	}
	if chowned[wsDefault] || chowned[hostDefaultTarget] {
		t.Fatalf("symlinked workspaces/default and its target must never be chowned: %v", chowned)
	}

	// 6. Symlinked homeDir itself must fail closed without creating or chowning anything in the target.
	outsideHome := t.TempDir()
	evilTenantDir := filepath.Join(dataDir, "tenants", "mallory")
	if err := os.MkdirAll(evilTenantDir, 0o700); err != nil {
		t.Fatalf("mkdir mallory tenant dir: %v", err)
	}
	evilHome := filepath.Join(evilTenantDir, "home")
	if err := os.Symlink(outsideHome, evilHome); err != nil {
		t.Fatalf("symlink mallory home: %v", err)
	}
	clear(chowned)
	if _, err := d.EnsureVolume(context.Background(), "mallory", 0); err == nil {
		t.Fatal("expected EnsureVolume to reject symlinked homeDir")
	}
	if len(chowned) != 0 {
		t.Fatalf("expected zero chown calls for symlinked homeDir, got %v", chowned)
	}
	for _, unexpected := range []string{".dsh", "workspaces"} {
		if _, err := os.Lstat(filepath.Join(outsideHome, unexpected)); !os.IsNotExist(err) {
			t.Fatalf("EnsureVolume created %s inside symlinked homeDir target (err=%v)", unexpected, err)
		}
	}
}

func TestPodmanDriverPastaMapHostLoopbackFallback(t *testing.T) {
	tests := []struct {
		name      string
		supported bool
		wantArg   string
	}{
		{"modern pasta supports map-host-loopback", true, "--network=pasta:--map-host-loopback,169.254.1.2"},
		{"older pasta falls back to plain pasta", false, "--network=pasta"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			d := NewPodmanDriver(PodmanConfig{
				Binary:  "podman",
				Image:   "localhost/dsh-cloud-guest:latest",
				DataDir: dataDir,
			})
			d.goos = "linux"
			d.getuid = func() int { return 1001 }
			d.getgid = func() int { return 1001 }
			d.getenv = func(string) string { return "" }
			d.pickPort = func() (int, error) { return 43211, nil }
			probeCalls := 0
			d.probePastaLoopback = func(context.Context) bool {
				probeCalls++
				return tc.supported
			}
			var runArgs []string
			d.execCmd = func(_ context.Context, _ bool, _ string, args ...string) (string, error) {
				if len(args) > 0 && args[0] == "run" {
					runArgs = append([]string(nil), args...)
					return "cid-pasta-test\n", nil
				}
				return "", nil
			}

			spec := makeTestStartSpec(t, dataDir, "alice", false)
			if _, err := d.Start(context.Background(), spec); err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			if !slices.Contains(runArgs, tc.wantArg) {
				t.Fatalf("expected %q in run args, got %v", tc.wantArg, runArgs)
			}
			// Second call must reuse cached probe result.
			if _, err := d.Start(context.Background(), spec); err != nil {
				t.Fatalf("second Start failed: %v", err)
			}
			if probeCalls != 1 {
				t.Fatalf("expected pasta probe to be cached after 1 call, got %d", probeCalls)
			}
		})
	}
}

func TestPodmanDriverPiStartStopAndLogsIsolation(t *testing.T) {
	dataDir := t.TempDir()
	piModelsSrc := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(piModelsSrc, []byte(`{"providers":{"dsh-cloud":{"apiKey":"$DEEPSEEK_API_KEY"}}}`), 0o600); err != nil {
		t.Fatalf("write piModelsSrc: %v", err)
	}

	var calls [][]string
	d := NewPodmanDriver(PodmanConfig{
		Binary:       "podman",
		Image:        "localhost/dsh-cloud-guest:latest",
		DataDir:      dataDir,
		DevRepoMount: "/host/dev/dsh-repo",
	})
	d.goos = "linux"
	d.getuid = func() int { return 1000 }
	d.getgid = func() int { return 1000 }
	d.pickPort = func() (int, error) { return 42345, nil }
	d.probePastaLoopback = func(context.Context) bool { return true }
	d.execCmd = func(_ context.Context, _ bool, name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(args) > 0 && args[0] == "run" {
			return "cid-pi-alice\n", nil
		}
		if len(args) > 0 && args[0] == "logs" {
			return "2026-12-27T00:00:00Z pi-cloud-shim listening\n", nil
		}
		return "", nil
	}

	piVol, err := d.EnsureAgentVolume(context.Background(), "alice", "pi", 0)
	if err != nil {
		t.Fatalf("EnsureAgentVolume pi: %v", err)
	}
	if !strings.HasSuffix(piVol, filepath.Join("tenants", "alice", "pi-home")) {
		t.Fatalf("unexpected pi volume path: %q", piVol)
	}
	if _, err := os.Stat(filepath.Join(piVol, ".pi", "agent")); err != nil {
		t.Fatalf("expected .pi/agent subdir: %v", err)
	}

	// Pre-create DSH secret file so we can verify StopForAgent(pi) never touches DSH's secret!
	dshSecretFile := filepath.Join(dataDir, "runtime-secrets", "alice", "secret", "gateway-secret")
	if err := os.MkdirAll(filepath.Dir(dshSecretFile), 0o700); err != nil {
		t.Fatalf("mkdir dsh secret: %v", err)
	}
	if err := os.WriteFile(dshSecretFile, []byte("dsh-secret-must-survive\n"), 0o600); err != nil {
		t.Fatalf("write dsh secret: %v", err)
	}

	handle, err := d.Start(context.Background(), StartSpec{
		TenantID:           "alice",
		AgentType:          "pi",
		VolumePath:         piVol,
		PublicBaseURL:      "https://cloud.example.com/",
		TrustedAuthority:   "cloud.example.com",
		GatewaySecret:      "pi-secret-12345678901234567890",
		LLMVirtualToken:    "dsh_vt_pi",
		LLMProxyBaseURL:    "http://169.254.1.2:18091/internal/llm",
		PiModelsFile:       piModelsSrc,
		DefaultLLMProvider: "dsh-cloud",
		DefaultLLMModel:    "deepseek-chat",
		CPUMilli:           2000,
		MemoryBytes:        2 * 1024 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("Start pi: %v", err)
	}
	if handle.RuntimeID != "cid-pi-alice" {
		t.Fatalf("unexpected runtimeID: %q", handle.RuntimeID)
	}

	var runArgs []string
	for _, c := range calls {
		if len(c) > 1 && c[1] == "run" {
			runArgs = c
		}
	}
	joined := strings.Join(runArgs, " ")
	for _, want := range []string{
		"--name dsh-cloud-alice-pi",
		"--label dsh.cloud.agent=pi",
		filepath.Join(dataDir, "tenants", "alice", "pi-home") + ":/home/harness:rw",
		filepath.Join(dataDir, "tenants", "alice", "workspaces") + ":/workspace:rw",
		"-e HOME=/home/harness",
		"-e PI_CODING_AGENT_DIR=/home/harness/.pi/agent",
		"-e PI_CLOUD_WORKSPACE_DIR=/workspace/default",
		"-e DSH_CLOUD_LLM_MODELS_JSON=/run/dsh-cloud-llm/models.json",
		"-e DSH_CLOUD_DEFAULT_PROVIDER=dsh-cloud",
		"-e DSH_CLOUD_DEFAULT_MODEL=deepseek-chat",
		"localhost/harness-cloud-pi:latest",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("pi run args missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "/opt/dsh") {
		t.Fatalf("pi container must not receive DSH DevRepoMount: %s", joined)
	}

	// Verify pi secret exists before stop.
	piSecretFile := filepath.Join(dataDir, "runtime-secrets", "alice", "pi", "secret", "gateway-secret")
	if _, err := os.Stat(piSecretFile); err != nil {
		t.Fatalf("expected pi secret file before stop: %v", err)
	}

	// ReadLogsForAgent with empty runtimeID must resolve dsh-cloud-alice-pi.
	logs, err := d.ReadLogsForAgent(context.Background(), "alice", "pi", "", 50)
	if err != nil || !strings.Contains(logs, "pi-cloud-shim listening") {
		t.Fatalf("ReadLogsForAgent pi: logs=%q err=%v", logs, err)
	}
	lastCall := strings.Join(calls[len(calls)-1], " ")
	if !strings.Contains(lastCall, "dsh-cloud-alice-pi") {
		t.Fatalf("ReadLogsForAgent pi should target dsh-cloud-alice-pi, got: %s", lastCall)
	}

	// StopForAgent(pi) with empty runtimeID must target dsh-cloud-alice-pi, clean pi/secret, and preserve DSH secret!
	if err := d.StopForAgent(context.Background(), "alice", "pi", "", 5*time.Second); err != nil {
		t.Fatalf("StopForAgent pi: %v", err)
	}
	stopCall := strings.Join(calls[len(calls)-1], " ")
	if !strings.Contains(stopCall, "dsh-cloud-alice-pi") {
		t.Fatalf("StopForAgent pi should target dsh-cloud-alice-pi, got: %s", stopCall)
	}
	if _, err := os.Stat(piSecretFile); !os.IsNotExist(err) {
		t.Fatalf("expected pi secret file cleaned on StopForAgent(pi), err=%v", err)
	}
	if raw, err := os.ReadFile(dshSecretFile); err != nil || string(raw) != "dsh-secret-must-survive\n" {
		t.Fatalf("StopForAgent(pi) must NOT touch DSH secret file! got raw=%q err=%v", string(raw), err)
	}
}

func TestPodmanPiHostnameAndOwnerEnv(t *testing.T) {
	cases := []struct {
		tenant string
		want   string
	}{
		{"alice", "alice-pi"},
		{"bob_dev_01", "bob-dev-01-pi"},
		{strings.Repeat("a", 63), strings.Repeat("a", 60) + "-pi"},
		{strings.Repeat("a", 59) + "_z", strings.Repeat("a", 59) + "-pi"},
	}
	for _, tc := range cases {
		if got := containerHostnameForTenantAgent(tc.tenant, "pi"); got != tc.want {
			t.Fatalf("containerHostnameForTenantAgent(%q, pi) = %q, want %q", tc.tenant, got, tc.want)
		}
		if len(containerHostnameForTenantAgent(tc.tenant, "pi")) > 63 {
			t.Fatalf("hostname for %q exceeded 63 chars", tc.tenant)
		}
	}

	dataDir := t.TempDir()
	var runArgs []string
	d := NewPodmanDriver(PodmanConfig{
		Binary:  "podman",
		Image:   "localhost/harness-cloud-dsh:latest",
		PiImage: "localhost/harness-cloud-pi:latest",
		DataDir: dataDir,
	})
	d.goos = "linux"
	d.getuid = func() int { return 1000 }
	d.getgid = func() int { return 1000 }
	d.pickPort = func() (int, error) { return 43210, nil }
	d.probePastaLoopback = func(context.Context) bool { return true }
	d.execCmd = func(_ context.Context, _ bool, _ string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "run" {
			runArgs = append([]string(nil), args...)
			return "cid-pi-identity\n", nil
		}
		return "", nil
	}

	piVol, err := d.EnsureAgentVolume(context.Background(), "alice_dev", "pi", 0)
	if err != nil {
		t.Fatalf("EnsureAgentVolume: %v", err)
	}
	if _, err := d.Start(context.Background(), StartSpec{
		TenantID:         "alice_dev",
		OwnerDisplayName: "Alice Chen",
		AgentType:        "pi",
		VolumePath:       piVol,
		PublicBaseURL:    "https://cloud.example.com/",
		PiRoamPublicBase: "https://cloud.example.com/r/alice_dev",
		TrustedAuthority: "cloud.example.com",
		GatewaySecret:    "sec-12345678901234567890123456789012",
		LLMVirtualToken:  "dsh_vt_test",
		LLMProxyBaseURL:  "http://host.containers.internal:18091/internal/llm",
		CPUMilli:         1000,
		MemoryBytes:      1024 * 1024 * 1024,
	}); err != nil {
		t.Fatalf("Start pi: %v", err)
	}

	joined := strings.Join(runArgs, " ")
	for _, want := range []string{
		"--hostname alice-dev-pi",
		"-e DSH_CLOUD_OWNER_NAME=Alice Chen",
		"-e DSH_CLOUD_ROAM_PUBLIC_BASE=https://cloud.example.com/r/alice_dev",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("pi run args missing %q:\n%s", want, joined)
		}
	}
}
