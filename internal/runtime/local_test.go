package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFilteredHostEnvStripsControlPlaneSecrets(t *testing.T) {
	input := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"LANG=en_US.UTF-8",
		"HOME=/Users/host",
		"DSH_HOME=/Users/host/.dsh",
		"DSH_CLOUD_AUTH_SECRET=super-secret",
		"DSH_CLOUD_ADMIN_PASSWORD=admin-pw",
		"DSH_CLOUD_ADMIN_TOKEN=admin-tok",
		"HARNESS_CLOUD_AUTH_SECRET=hc-super-secret",
		"HARNESS_CLOUD_ADMIN_PASSWORD=hc-admin-pw",
		"HARNESS_CLOUD_ADMIN_TOKEN=hc-admin-tok",
		"HARNESS_CLOUD_CUBE_API_KEY=hc-cube-key",
		"DEEPSEEK_API_KEY=sk-master-secret",
		"DEEPSEEK_BASE_URL=https://api.deepseek.com",
		"OPENAI_API_KEY=sk-openai-secret",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"GEMINI_API_KEY=AIza-gemini-secret",
	}
	got := filteredHostEnv(input)
	joined := strings.Join(got, "\n")
	for _, forbidden := range []string{
		"DSH_CLOUD_AUTH_SECRET",
		"DSH_CLOUD_ADMIN_PASSWORD",
		"DSH_CLOUD_ADMIN_TOKEN",
		"HARNESS_CLOUD_AUTH_SECRET",
		"HARNESS_CLOUD_ADMIN_PASSWORD",
		"HARNESS_CLOUD_ADMIN_TOKEN",
		"HARNESS_CLOUD_CUBE_API_KEY",
		"DEEPSEEK_API_KEY",
		"DEEPSEEK_BASE_URL",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"GEMINI_API_KEY",
		"HOME=",
		"DSH_HOME=",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("expected %q to be stripped from child env, got:\n%s", forbidden, joined)
		}
	}
	if !strings.Contains(joined, "PATH=/usr/local/bin:/usr/bin") || !strings.Contains(joined, "LANG=en_US.UTF-8") {
		t.Fatalf("expected safe host env vars preserved, got:\n%s", joined)
	}
}

func TestLogRingBufferAndLocalReadLogs(t *testing.T) {
	buf := newLogRingBuffer(5, 4096)
	for i := 1; i <= 8; i++ {
		_, _ = fmt.Fprintf(buf, "line-%d\n", i)
	}
	_, _ = buf.Write([]byte("trailing-partial"))

	got := buf.Tail(3)
	lines := strings.Split(got, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 tailed lines, got %d: %q", len(lines), got)
	}
	if !strings.Contains(lines[0], "line-7") || !strings.Contains(lines[1], "line-8") || !strings.Contains(lines[2], "trailing-partial") {
		t.Fatalf("unexpected tailed lines: %q", got)
	}

	drv := NewLocalProcessDriver(LocalConfig{DataDir: t.TempDir()})
	drv.logs["alice"] = buf
	logs, err := drv.ReadLogs(context.Background(), "alice", "", 2)
	if err != nil {
		t.Fatalf("ReadLogs: %v", err)
	}
	if !strings.Contains(logs, "line-8") || !strings.Contains(logs, "trailing-partial") {
		t.Fatalf("unexpected ReadLogs output: %q", logs)
	}
	drv.ClearLogs("alice")
	afterClear, err := drv.ReadLogs(context.Background(), "alice", "", 10)
	if err != nil || afterClear != "" {
		t.Fatalf("expected empty logs after ClearLogs, got %q err=%v", afterClear, err)
	}

	// Giant single line ending in newline must be capped rather than growing unbounded.
	huge := strings.Repeat("x", 64*1024) + "\n"
	capBuf := newLogRingBuffer(10, 64*1024)
	if _, err := capBuf.Write([]byte(huge)); err != nil {
		t.Fatalf("Write huge line: %v", err)
	}
	tailed := capBuf.Tail(1)
	if len(tailed) > 17*1024 {
		t.Fatalf("expected giant line to be capped near 16 KiB, got %d bytes", len(tailed))
	}
}

func TestSymlinkHardeningAndNoProxyHelper(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("original-secret"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}

	// WriteFileNoFollow must never overwrite the target of a pre-existing symlink.
	linkPath := filepath.Join(dir, "gateway-secret")
	if err := os.Symlink(victim, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := WriteFileNoFollow(linkPath, []byte("new-secret"), 0o600); err != nil {
		t.Fatalf("WriteFileNoFollow: %v", err)
	}
	gotVictim, _ := os.ReadFile(victim)
	if string(gotVictim) != "original-secret" {
		t.Fatalf("symlink target was overwritten! got %q", string(gotVictim))
	}

	// ensureContainedDirPath must reject a symlinked .dsh escaping the tenant volume.
	outside := t.TempDir()
	vol := filepath.Join(dir, "tenant-home")
	_ = os.MkdirAll(vol, 0o700)
	if err := os.Symlink(outside, filepath.Join(vol, ".dsh")); err != nil {
		t.Fatalf("symlink .dsh: %v", err)
	}
	if _, err := ensureContainedDirPath(vol, ".dsh", "profiles", "web"); err == nil {
		t.Fatal("expected ensureContainedDirPath to reject symlinked .dsh component")
	}

	// BuildNoProxyValue must include custom LLM proxy hostnames alongside defaults.
	noProxy := BuildNoProxyValue("http://host.docker.internal:18091/internal/llm")
	if !strings.Contains(noProxy, "host.docker.internal") || !strings.Contains(noProxy, "host.containers.internal") {
		t.Fatalf("unexpected NO_PROXY value: %q", noProxy)
	}
}

func TestComputeNodeMaxOldSpaceMB(t *testing.T) {
	const mib = 1024 * 1024
	const gib = 1024 * mib
	cases := []struct {
		memBytes int64
		percent  int
		want     int
	}{
		{2 * gib, 0, 0},
		{2 * gib, 50, 1024},
		{4 * gib, 60, 2457},
		{512 * mib, 20, 256}, // enforces 256 MiB floor when container has >= 256 MiB
		{128 * mib, 50, 128}, // never exceeds container memory
		{0, 50, 0},
	}
	for _, tc := range cases {
		if got := ComputeNodeMaxOldSpaceMB(tc.memBytes, tc.percent); got != tc.want {
			t.Fatalf("ComputeNodeMaxOldSpaceMB(%d, %d) = %d, want %d", tc.memBytes, tc.percent, got, tc.want)
		}
	}
}

func TestLocalProcessDriverReplacesDirAndWaitsAfterSIGKILL(t *testing.T) {
	dataDir := t.TempDir()
	cloudRoot := t.TempDir()
	repoRoot := t.TempDir()

	if err := os.MkdirAll(filepath.Join(cloudRoot, "guest-plugin"), 0o700); err != nil {
		t.Fatalf("mkdir guest-plugin: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(cloudRoot, "images"), 0o700); err != nil {
		t.Fatalf("mkdir images: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cloudRoot, "images", "cloud-guest.patch.yml"), []byte(""), 0o600); err != nil {
		t.Fatalf("write patch: %v", err)
	}

	// Fake "node" script that ignores SIGTERM so Stop must escalate to SIGKILL and wait for exit.
	fakeNode := filepath.Join(t.TempDir(), "fake-node.sh")
	script := "#!/bin/sh\ntrap '' TERM\nwhile true; do sleep 1; done\n"
	if err := os.WriteFile(fakeNode, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake-node: %v", err)
	}

	drv := NewLocalProcessDriver(LocalConfig{
		DataDir:   dataDir,
		RepoRoot:  repoRoot,
		CloudRoot: cloudRoot,
		NodeBin:   fakeNode,
	})
	vol, err := drv.EnsureVolume(context.Background(), "sigkill-user", 0)
	if err != nil {
		t.Fatalf("EnsureVolume: %v", err)
	}

	// Pre-create a NON-EMPTY directory where the dsh-cloud-guest symlink must go.
	nonEmptyDir := filepath.Join(vol, ".dsh", "profiles", "web", "node_modules", "@deepseek-ai", "dsh-cloud-guest")
	if err := os.MkdirAll(nonEmptyDir, 0o700); err != nil {
		t.Fatalf("mkdir nonEmptyDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "stale.txt"), []byte("old"), 0o600); err != nil {
		t.Fatalf("write stale.txt: %v", err)
	}

	handle, err := drv.Start(context.Background(), StartSpec{
		TenantID:      "sigkill-user",
		VolumePath:    vol,
		GatewaySecret: "sec-1",
	})
	if err != nil {
		t.Fatalf("Start failed when dsh-cloud-guest was a non-empty dir: %v", err)
	}

	// Verify the non-empty directory was replaced with a symlink to guest-plugin.
	target, err := os.Readlink(nonEmptyDir)
	if err != nil || target != filepath.Join(cloudRoot, "guest-plugin") {
		t.Fatalf("expected symlink to guest-plugin, got target=%q err=%v", target, err)
	}

	// Stop with short grace forces SIGKILL and must wait until the process is reaped from d.procs.
	if err := drv.Stop(context.Background(), "sigkill-user", handle.RuntimeID, 50*time.Millisecond); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	drv.mu.Lock()
	_, stillTracked := drv.procs[handle.RuntimeID]
	drv.mu.Unlock()
	if stillTracked {
		t.Fatal("expected process to be reaped and removed from d.procs before Stop returned after SIGKILL")
	}
}

func TestLocalProcessDriverEnsureVolumePreservesSymlinkedDsh(t *testing.T) {
	dataDir := t.TempDir()
	drv := NewLocalProcessDriver(LocalConfig{DataDir: dataDir})

	homeDir, err := drv.EnsureVolume(context.Background(), "alice", 0)
	if err != nil {
		t.Fatalf("initial EnsureVolume: %v", err)
	}
	dshDir := filepath.Join(homeDir, ".dsh")
	if fi, err := os.Lstat(dshDir); err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected initial .dsh dir, got fi=%v err=%v", fi, err)
	}

	// Replace .dsh with a dangling symlink; EnsureVolume must succeed and leave it untouched.
	if err := os.RemoveAll(dshDir); err != nil {
		t.Fatalf("remove .dsh: %v", err)
	}
	if err := os.Symlink("/nonexistent/dangling/target", dshDir); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	gotHome, err := drv.EnsureVolume(context.Background(), "alice", 0)
	if err != nil {
		t.Fatalf("EnsureVolume with dangling .dsh symlink failed: %v", err)
	}
	if gotHome != homeDir {
		t.Fatalf("EnsureVolume returned %q, want %q", gotHome, homeDir)
	}
	if fi, err := os.Lstat(dshDir); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected dangling .dsh symlink to remain untouched, got fi=%v err=%v", fi, err)
	}

	// Replace .dsh with a valid symlink to an external directory; EnsureVolume must still leave it untouched.
	outside := t.TempDir()
	if err := os.Remove(dshDir); err != nil {
		t.Fatalf("remove dangling symlink: %v", err)
	}
	if err := os.Symlink(outside, dshDir); err != nil {
		t.Fatalf("create valid symlink: %v", err)
	}
	if _, err := drv.EnsureVolume(context.Background(), "alice", 0); err != nil {
		t.Fatalf("EnsureVolume with valid .dsh symlink failed: %v", err)
	}
	if target, err := os.Readlink(dshDir); err != nil || target != outside {
		t.Fatalf("expected valid .dsh symlink to remain %q, got target=%q err=%v", outside, target, err)
	}
}

func TestLocalProcessDriverEnsureVolumeWorkspacesAndHomeSymlinkSafety(t *testing.T) {
	dataDir := t.TempDir()
	drv := NewLocalProcessDriver(LocalConfig{DataDir: dataDir})

	// 1. Fresh volume creates home, .dsh, shared workspaces, and workspaces/default as real 0700 directories.
	homeDir, err := drv.EnsureVolume(context.Background(), "alice", 0)
	if err != nil {
		t.Fatalf("initial EnsureVolume: %v", err)
	}
	wsDir := filepath.Join(dataDir, "tenants", "alice", "workspaces")
	wsDefault := filepath.Join(wsDir, "default")
	for _, dir := range []string{
		homeDir,
		filepath.Join(homeDir, ".dsh"),
		wsDir,
		wsDefault,
	} {
		fi, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("lstat %s: %v", dir, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			t.Fatalf("expected %s to be a real directory, got mode=%v", dir, fi.Mode())
		}
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Fatalf("expected %s mode 0700, got %04o", dir, perm)
		}
	}

	// 2. Shared workspaces -> hostDirWithoutDefault must fail closed and NEVER create hostDirWithoutDefault/default.
	hostWithoutDefault := t.TempDir()
	if err := os.RemoveAll(wsDir); err != nil {
		t.Fatalf("remove workspaces: %v", err)
	}
	if err := os.Symlink(hostWithoutDefault, wsDir); err != nil {
		t.Fatalf("symlink workspaces -> hostWithoutDefault: %v", err)
	}
	if _, err := drv.EnsureVolume(context.Background(), "alice", 0); err == nil {
		t.Fatal("expected EnsureVolume to reject symlinked shared workspaces dir")
	}
	escapedDefault := filepath.Join(hostWithoutDefault, "default")
	if _, err := os.Lstat(escapedDefault); !os.IsNotExist(err) {
		t.Fatalf("EnsureVolume must not create %s through symlinked workspaces (lstat err=%v)", escapedDefault, err)
	}

	// 3. Dangling workspaces/default symlink must succeed without EEXIST and remain untouched.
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
	if _, err := drv.EnsureVolume(context.Background(), "alice", 0); err != nil {
		t.Fatalf("EnsureVolume with dangling workspaces/default symlink failed: %v", err)
	}
	if target, err := os.Readlink(wsDefault); err != nil || target != danglingTarget {
		t.Fatalf("expected dangling workspaces/default symlink to remain %q, got target=%q err=%v", danglingTarget, target, err)
	}

	// 4. Regular file at workspaces/default must not fail with ENOTDIR.
	if err := os.Remove(wsDefault); err != nil {
		t.Fatalf("remove dangling workspaces/default symlink: %v", err)
	}
	if err := os.WriteFile(wsDefault, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("write workspaces/default file: %v", err)
	}
	if _, err := drv.EnsureVolume(context.Background(), "alice", 0); err != nil {
		t.Fatalf("EnsureVolume with non-dir workspaces/default failed: %v", err)
	}

	// 5. Symlinked homeDir itself must fail closed without creating children in the target.
	outsideHome := t.TempDir()
	evilTenantDir := filepath.Join(dataDir, "tenants", "mallory")
	if err := os.MkdirAll(evilTenantDir, 0o700); err != nil {
		t.Fatalf("mkdir mallory tenant dir: %v", err)
	}
	if err := os.Symlink(outsideHome, filepath.Join(evilTenantDir, "home")); err != nil {
		t.Fatalf("symlink mallory home: %v", err)
	}
	if _, err := drv.EnsureVolume(context.Background(), "mallory", 0); err == nil {
		t.Fatal("expected EnsureVolume to reject symlinked homeDir")
	}
	for _, unexpected := range []string{".dsh", "workspaces"} {
		if _, err := os.Lstat(filepath.Join(outsideHome, unexpected)); !os.IsNotExist(err) {
			t.Fatalf("EnsureVolume created %s inside symlinked homeDir target (err=%v)", unexpected, err)
		}
	}
}
