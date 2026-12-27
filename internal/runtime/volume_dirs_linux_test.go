//go:build linux

package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"unsafe"
)

type inodeID struct {
	dev uint64
	ino uint64
}

func statInode(t *testing.T, path string) inodeID {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	return inodeID{dev: uint64(st.Dev), ino: uint64(st.Ino)}
}

func sysRenameat2Number() (uintptr, bool) {
	// __NR_renameat2 values from Linux UAPI headers (stdlib syscall omits SYS_RENAMEAT2).
	switch runtime.GOARCH {
	case "amd64":
		return 316, true
	case "arm64", "riscv64", "loong64":
		return 276, true
	case "386":
		return 353, true
	case "arm":
		return 382, true
	case "ppc64", "ppc64le":
		return 357, true
	case "s390x":
		return 347, true
	default:
		return 0, false
	}
}

func renameExchangeAt(dirFD int, nameA, nameB string) error {
	sysno, ok := sysRenameat2Number()
	if !ok {
		return syscall.ENOSYS
	}
	pA, err := syscall.BytePtrFromString(nameA)
	if err != nil {
		return err
	}
	pB, err := syscall.BytePtrFromString(nameB)
	if err != nil {
		return err
	}
	const renameExchange = 1 << 1 // RENAME_EXCHANGE from <linux/fs.h>
	for {
		_, _, errno := syscall.Syscall6(
			sysno,
			uintptr(dirFD),
			uintptr(unsafe.Pointer(pA)),
			uintptr(dirFD),
			uintptr(unsafe.Pointer(pB)),
			uintptr(renameExchange),
			0,
		)
		runtime.KeepAlive(pA)
		runtime.KeepAlive(pB)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func startConcurrentRenameExchange(t *testing.T, parentDir, nameA, nameB string) (stop func() (swaps int64, err error)) {
	t.Helper()
	if _, ok := sysRenameat2Number(); !ok {
		t.Skipf("renameat2 syscall number not configured for GOARCH=%s", runtime.GOARCH)
	}
	dirFD, err := openNoEINTR(parentDir, dirOpenFlags, 0)
	if err != nil {
		t.Fatalf("open parent dir %s: %v", parentDir, err)
	}
	// Verify kernel supports renameat2(RENAME_EXCHANGE) on this filesystem before starting the loop.
	if err := renameExchangeAt(dirFD, nameA, nameB); err != nil {
		_ = syscall.Close(dirFD)
		if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) {
			t.Skipf("filesystem/kernel does not support renameat2(RENAME_EXCHANGE): %v", err)
		}
		t.Fatalf("initial renameat2(%s <-> %s): %v", nameA, nameB, err)
	}

	done := make(chan struct{})
	var swaps atomic.Int64
	swaps.Store(1)
	var swapErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			if err := renameExchangeAt(dirFD, nameA, nameB); err != nil {
				swapErr = err
				return
			}
			swaps.Add(1)
		}
	}()

	return func() (int64, error) {
		close(done)
		wg.Wait()
		_ = syscall.Close(dirFD)
		return swaps.Load(), swapErr
	}
}

func TestEnsureVolumeRenameat2TOCTOU(t *testing.T) {
	const iterations = 2500

	t.Run("LocalProcessDriver_WorkspacesWithoutHostDefault", func(t *testing.T) {
		dataDir := t.TempDir()
		drv := NewLocalProcessDriver(LocalConfig{DataDir: dataDir})
		homeDir, err := drv.EnsureVolume(context.Background(), "alice", 0)
		if err != nil {
			t.Fatalf("initial EnsureVolume: %v", err)
		}

		// Remove workspaces/default before starting the swap so EnsureVolume must also execute
		// mkdirat(wsFD, "default", 0700) under active renameat2(RENAME_EXCHANGE) contention.
		if err := os.Remove(filepath.Join(homeDir, "workspaces", "default")); err != nil {
			t.Fatalf("remove workspaces/default: %v", err)
		}
		hostTarget := t.TempDir()
		evilLink := filepath.Join(homeDir, "evil_link")
		if err := os.Symlink(hostTarget, evilLink); err != nil {
			t.Fatalf("symlink evil_link: %v", err)
		}

		stopSwap := startConcurrentRenameExchange(t, homeDir, "workspaces", "evil_link")
		for i := 0; i < iterations; i++ {
			if _, err := drv.EnsureVolume(context.Background(), "alice", 0); err != nil {
				_, _ = stopSwap()
				t.Fatalf("EnsureVolume iter %d failed: %v", i, err)
			}
		}
		swaps, swapErr := stopSwap()
		if swapErr != nil {
			t.Fatalf("concurrent renameat2 failed: %v", swapErr)
		}
		if swaps < 2 {
			t.Fatalf("expected concurrent renameat2 swaps > 1, got %d", swaps)
		}
		escapedDefault := filepath.Join(hostTarget, "default")
		if _, err := os.Lstat(escapedDefault); !os.IsNotExist(err) {
			t.Fatalf("TOCTOU escape: EnsureVolume created %s outside tenant volume (lstat err=%v)", escapedDefault, err)
		}
	})

	t.Run("PodmanDriver_WorkspacesWithoutHostDefault", func(t *testing.T) {
		dataDir := t.TempDir()
		drv := NewPodmanDriver(PodmanConfig{
			Binary:  "docker",
			Image:   "localhost/dsh-cloud-guest:latest",
			DataDir: dataDir,
		})
		drv.goos = "linux"
		drv.getuid = func() int { return 0 }
		drv.getgid = func() int { return 0 }

		hostTarget := t.TempDir()
		forbiddenInodes := map[inodeID]string{
			statInode(t, hostTarget): "hostTarget",
		}
		var fchownCount int
		drv.fchown = func(fd, uid, gid int) error {
			if fd < 0 {
				t.Fatalf("expected valid pinned dir fd, got %d", fd)
			}
			if uid != guestContainerUID || gid != guestContainerGID {
				t.Fatalf("unexpected fchown %d:%d", uid, gid)
			}
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				t.Fatalf("fstat pinned fd %d: %v", fd, err)
			}
			if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
				t.Fatalf("fchown called on non-directory fd mode=%#o", st.Mode)
			}
			id := inodeID{dev: uint64(st.Dev), ino: uint64(st.Ino)}
			if label, bad := forbiddenInodes[id]; bad {
				t.Fatalf("TOCTOU escape: fchown targeted forbidden host inode %s (%+v)", label, id)
			}
			fchownCount++
			return nil
		}

		homeDir, err := drv.EnsureVolume(context.Background(), "bob", 0)
		if err != nil {
			t.Fatalf("initial EnsureVolume: %v", err)
		}
		if err := os.Remove(filepath.Join(homeDir, "workspaces", "default")); err != nil {
			t.Fatalf("remove workspaces/default: %v", err)
		}
		evilLink := filepath.Join(homeDir, "evil_link")
		if err := os.Symlink(hostTarget, evilLink); err != nil {
			t.Fatalf("symlink evil_link: %v", err)
		}

		stopSwap := startConcurrentRenameExchange(t, homeDir, "workspaces", "evil_link")
		for i := 0; i < iterations; i++ {
			if _, err := drv.EnsureVolume(context.Background(), "bob", 0); err != nil {
				_, _ = stopSwap()
				t.Fatalf("EnsureVolume iter %d failed: %v", i, err)
			}
		}
		swaps, swapErr := stopSwap()
		if swapErr != nil {
			t.Fatalf("concurrent renameat2 failed: %v", swapErr)
		}
		if swaps < 2 || fchownCount < iterations {
			t.Fatalf("expected active concurrency: swaps=%d fchownCount=%d", swaps, fchownCount)
		}
		escapedDefault := filepath.Join(hostTarget, "default")
		if _, err := os.Lstat(escapedDefault); !os.IsNotExist(err) {
			t.Fatalf("TOCTOU escape: EnsureVolume created %s outside tenant volume (lstat err=%v)", escapedDefault, err)
		}
	})

	t.Run("PodmanDriver_WorkspacesWithPreexistingHostDefault", func(t *testing.T) {
		dataDir := t.TempDir()
		drv := NewPodmanDriver(PodmanConfig{
			Binary:  "docker",
			Image:   "localhost/dsh-cloud-guest:latest",
			DataDir: dataDir,
		})
		drv.goos = "linux"
		drv.getuid = func() int { return 0 }
		drv.getgid = func() int { return 0 }

		hostTarget := t.TempDir()
		hostDefault := filepath.Join(hostTarget, "default")
		if err := os.Mkdir(hostDefault, 0o700); err != nil {
			t.Fatalf("mkdir hostDefault: %v", err)
		}
		forbiddenInodes := map[inodeID]string{
			statInode(t, hostTarget):  "hostTarget",
			statInode(t, hostDefault): "hostTarget/default",
		}
		var fchownCount int
		drv.fchown = func(fd, uid, gid int) error {
			if fd < 0 {
				t.Fatalf("expected valid pinned dir fd, got %d", fd)
			}
			if uid != guestContainerUID || gid != guestContainerGID {
				t.Fatalf("unexpected fchown %d:%d", uid, gid)
			}
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				t.Fatalf("fstat pinned fd %d: %v", fd, err)
			}
			if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
				t.Fatalf("fchown called on non-directory fd mode=%#o", st.Mode)
			}
			id := inodeID{dev: uint64(st.Dev), ino: uint64(st.Ino)}
			if label, bad := forbiddenInodes[id]; bad {
				t.Fatalf("TOCTOU escape: fchown targeted forbidden host inode %s (%+v)", label, id)
			}
			fchownCount++
			return nil
		}

		homeDir, err := drv.EnsureVolume(context.Background(), "carol", 0)
		if err != nil {
			t.Fatalf("initial EnsureVolume: %v", err)
		}
		evilLink := filepath.Join(homeDir, "evil_link")
		if err := os.Symlink(hostTarget, evilLink); err != nil {
			t.Fatalf("symlink evil_link: %v", err)
		}

		stopSwap := startConcurrentRenameExchange(t, homeDir, "workspaces", "evil_link")
		for i := 0; i < iterations; i++ {
			if _, err := drv.EnsureVolume(context.Background(), "carol", 0); err != nil {
				_, _ = stopSwap()
				t.Fatalf("EnsureVolume iter %d failed: %v", i, err)
			}
		}
		swaps, swapErr := stopSwap()
		if swapErr != nil {
			t.Fatalf("concurrent renameat2 failed: %v", swapErr)
		}
		if swaps < 2 || fchownCount < iterations {
			t.Fatalf("expected active concurrency: swaps=%d fchownCount=%d", swaps, fchownCount)
		}
	})

	t.Run("PodmanDriver_DshRenameat2TOCTOU", func(t *testing.T) {
		dataDir := t.TempDir()
		drv := NewPodmanDriver(PodmanConfig{
			Binary:  "docker",
			Image:   "localhost/dsh-cloud-guest:latest",
			DataDir: dataDir,
		})
		drv.goos = "linux"
		drv.getuid = func() int { return 0 }
		drv.getgid = func() int { return 0 }

		hostTarget := t.TempDir()
		forbiddenInode := statInode(t, hostTarget)
		var fchownCount int
		drv.fchown = func(fd, uid, gid int) error {
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				t.Fatalf("fstat pinned fd %d: %v", fd, err)
			}
			if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
				t.Fatalf("fchown called on non-directory fd mode=%#o", st.Mode)
			}
			if uint64(st.Dev) == forbiddenInode.dev && uint64(st.Ino) == forbiddenInode.ino {
				t.Fatalf("TOCTOU escape: fchown targeted forbidden hostTarget inode via .dsh")
			}
			fchownCount++
			return nil
		}

		homeDir, err := drv.EnsureVolume(context.Background(), "dave", 0)
		if err != nil {
			t.Fatalf("initial EnsureVolume: %v", err)
		}
		evilLink := filepath.Join(homeDir, "evil_dsh")
		if err := os.Symlink(hostTarget, evilLink); err != nil {
			t.Fatalf("symlink evil_dsh: %v", err)
		}

		stopSwap := startConcurrentRenameExchange(t, homeDir, ".dsh", "evil_dsh")
		for i := 0; i < iterations; i++ {
			if _, err := drv.EnsureVolume(context.Background(), "dave", 0); err != nil {
				_, _ = stopSwap()
				t.Fatalf("EnsureVolume iter %d failed: %v", i, err)
			}
		}
		swaps, swapErr := stopSwap()
		if swapErr != nil {
			t.Fatalf("concurrent renameat2 failed: %v", swapErr)
		}
		if swaps < 2 || fchownCount < iterations {
			t.Fatalf("expected active concurrency: swaps=%d fchownCount=%d", swaps, fchownCount)
		}
	})

	t.Run("PodmanDriver_WorkspacesDefaultRenameat2TOCTOU", func(t *testing.T) {
		dataDir := t.TempDir()
		drv := NewPodmanDriver(PodmanConfig{
			Binary:  "docker",
			Image:   "localhost/dsh-cloud-guest:latest",
			DataDir: dataDir,
		})
		drv.goos = "linux"
		drv.getuid = func() int { return 0 }
		drv.getgid = func() int { return 0 }

		hostTarget := t.TempDir()
		forbiddenInode := statInode(t, hostTarget)
		var fchownCount int
		drv.fchown = func(fd, uid, gid int) error {
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				t.Fatalf("fstat pinned fd %d: %v", fd, err)
			}
			if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
				t.Fatalf("fchown called on non-directory fd mode=%#o", st.Mode)
			}
			if uint64(st.Dev) == forbiddenInode.dev && uint64(st.Ino) == forbiddenInode.ino {
				t.Fatalf("TOCTOU escape: fchown targeted forbidden hostTarget inode via workspaces/default")
			}
			fchownCount++
			return nil
		}

		homeDir, err := drv.EnsureVolume(context.Background(), "erin", 0)
		if err != nil {
			t.Fatalf("initial EnsureVolume: %v", err)
		}
		wsDir := filepath.Join(homeDir, "workspaces")
		evilLink := filepath.Join(wsDir, "evil_default")
		if err := os.Symlink(hostTarget, evilLink); err != nil {
			t.Fatalf("symlink evil_default: %v", err)
		}

		stopSwap := startConcurrentRenameExchange(t, wsDir, "default", "evil_default")
		for i := 0; i < iterations; i++ {
			if _, err := drv.EnsureVolume(context.Background(), "erin", 0); err != nil {
				_, _ = stopSwap()
				t.Fatalf("EnsureVolume iter %d failed: %v", i, err)
			}
		}
		swaps, swapErr := stopSwap()
		if swapErr != nil {
			t.Fatalf("concurrent renameat2 failed: %v", swapErr)
		}
		if swaps < 2 || fchownCount < iterations {
			t.Fatalf("expected active concurrency: swaps=%d fchownCount=%d", swaps, fchownCount)
		}
	})
}

func TestEnsureVolumeTenantDirSymlinkFailsClosed(t *testing.T) {
	dataDir := t.TempDir()
	tenantsRoot := filepath.Join(dataDir, "tenants")
	if err := os.MkdirAll(tenantsRoot, 0o700); err != nil {
		t.Fatalf("mkdir tenants root: %v", err)
	}

	outsideDir := t.TempDir()
	validLinkTenant := filepath.Join(tenantsRoot, "symlink-tenant")
	if err := os.Symlink(outsideDir, validLinkTenant); err != nil {
		t.Fatalf("symlink tenantDir: %v", err)
	}
	danglingLinkTenant := filepath.Join(tenantsRoot, "dangling-tenant")
	if err := os.Symlink("/nonexistent/tenant/target", danglingLinkTenant); err != nil {
		t.Fatalf("symlink dangling tenantDir: %v", err)
	}
	fileTenant := filepath.Join(tenantsRoot, "file-tenant")
	if err := os.WriteFile(fileTenant, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("write file tenantDir: %v", err)
	}

	localDrv := NewLocalProcessDriver(LocalConfig{DataDir: dataDir})
	podmanDrv := NewPodmanDriver(PodmanConfig{
		Binary:  "docker",
		Image:   "localhost/dsh-cloud-guest:latest",
		DataDir: dataDir,
	})
	podmanDrv.goos = "linux"
	podmanDrv.getuid = func() int { return 0 }
	podmanDrv.getgid = func() int { return 0 }
	var fchownCalls int
	podmanDrv.fchown = func(fd, uid, gid int) error {
		fchownCalls++
		return nil
	}

	for _, tenantID := range []string{"symlink-tenant", "dangling-tenant", "file-tenant"} {
		if _, err := localDrv.EnsureVolume(context.Background(), tenantID, 0); err == nil {
			t.Fatalf("LocalProcessDriver.EnsureVolume(%q) expected fail-closed error, got nil", tenantID)
		}
		if _, err := podmanDrv.EnsureVolume(context.Background(), tenantID, 0); err == nil {
			t.Fatalf("PodmanDriver.EnsureVolume(%q) expected fail-closed error, got nil", tenantID)
		}
	}

	if fchownCalls != 0 {
		t.Fatalf("expected 0 fchown calls for invalid tenantDir, got %d", fchownCalls)
	}
	entries, err := os.ReadDir(outsideDir)
	if err != nil {
		t.Fatalf("readdir outsideDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("EnsureVolume must not create anything inside symlinked tenantDir target, found %d entries", len(entries))
	}
}

func TestEnsureVolumeProductionFchownPath(t *testing.T) {
	// Verify fchownDirFD directly succeeds against a real pinned directory FD with current uid:gid.
	dir := t.TempDir()
	fd, err := openNoEINTR(dir, dirOpenFlags, 0)
	if err != nil {
		t.Fatalf("open dir: %v", err)
	}
	defer syscall.Close(fd)
	if err := fchownDirFD(fd, os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("fchownDirFD on real dir fd failed: %v", err)
	}

	// Verify PodmanDriver.EnsureVolume with no chown/fchown test hooks exercises the production
	// syscall.Fchown path cleanly without error or fallback panic.
	drv := NewPodmanDriver(PodmanConfig{
		Binary:  "docker",
		Image:   "localhost/dsh-cloud-guest:latest",
		DataDir: t.TempDir(),
	})
	drv.goos = "linux"
	drv.getuid = func() int { return 0 }
	drv.getgid = func() int { return 0 }
	homeDir, err := drv.EnsureVolume(context.Background(), "prod-fchown", 0)
	if err != nil {
		t.Fatalf("EnsureVolume production fchown path failed: %v", err)
	}
	for _, want := range []string{
		homeDir,
		filepath.Join(homeDir, ".dsh"),
		filepath.Join(homeDir, "workspaces"),
		filepath.Join(homeDir, "workspaces", "default"),
	} {
		fi, err := os.Lstat(want)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("expected real dir at %s, got fi=%v err=%v", want, fi, err)
		}
	}
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestEnsureVolumeNoFDLeaks(t *testing.T) {
	dataDir := t.TempDir()
	localDrv := NewLocalProcessDriver(LocalConfig{DataDir: dataDir})
	podmanDrv := NewPodmanDriver(PodmanConfig{
		Binary:  "docker",
		Image:   "localhost/dsh-cloud-guest:latest",
		DataDir: dataDir,
	})
	podmanDrv.goos = "linux"
	podmanDrv.getuid = func() int { return 0 }
	podmanDrv.getgid = func() int { return 0 }
	podmanDrv.fchown = func(fd, uid, gid int) error { return nil }

	// Set up normal, symlinked-child, symlinked-home, and symlinked-tenant scenarios.
	normalHome, err := podmanDrv.EnsureVolume(context.Background(), "fd-normal", 0)
	if err != nil {
		t.Fatalf("setup fd-normal: %v", err)
	}
	symChildHome, err := podmanDrv.EnsureVolume(context.Background(), "fd-sym-child", 0)
	if err != nil {
		t.Fatalf("setup fd-sym-child: %v", err)
	}
	outside := t.TempDir()
	_ = os.RemoveAll(filepath.Join(symChildHome, ".dsh"))
	_ = os.Symlink(outside, filepath.Join(symChildHome, ".dsh"))
	_ = os.RemoveAll(filepath.Join(symChildHome, "workspaces"))
	_ = os.Symlink(outside, filepath.Join(symChildHome, "workspaces"))

	badHomeTenant := filepath.Join(dataDir, "tenants", "fd-bad-home")
	_ = os.MkdirAll(badHomeTenant, 0o700)
	_ = os.Symlink(outside, filepath.Join(badHomeTenant, "home"))

	badTenantDir := filepath.Join(dataDir, "tenants", "fd-bad-tenant")
	_ = os.Symlink(outside, badTenantDir)
	_ = normalHome

	before := countOpenFDs(t)
	for i := 0; i < 100; i++ {
		if _, err := localDrv.EnsureVolume(context.Background(), "fd-normal", 0); err != nil {
			t.Fatalf("local fd-normal iter %d: %v", i, err)
		}
		if _, err := podmanDrv.EnsureVolume(context.Background(), "fd-normal", 0); err != nil {
			t.Fatalf("podman fd-normal iter %d: %v", i, err)
		}
		if _, err := podmanDrv.EnsureVolume(context.Background(), "fd-sym-child", 0); err != nil {
			t.Fatalf("podman fd-sym-child iter %d: %v", i, err)
		}
		if _, err := podmanDrv.EnsureVolume(context.Background(), "fd-bad-home", 0); err == nil {
			t.Fatalf("expected error on fd-bad-home iter %d", i)
		}
		if _, err := podmanDrv.EnsureVolume(context.Background(), "fd-bad-tenant", 0); err == nil {
			t.Fatalf("expected error on fd-bad-tenant iter %d", i)
		}
	}
	after := countOpenFDs(t)
	if after > before+2 {
		t.Fatalf("FD leak detected across 500 EnsureVolume calls: before=%d after=%d", before, after)
	}
}

func TestEnsureVolumeFIFOSkippedWithoutBlocking(t *testing.T) {
	dataDir := t.TempDir()
	drv := NewPodmanDriver(PodmanConfig{
		Binary:  "docker",
		Image:   "localhost/dsh-cloud-guest:latest",
		DataDir: dataDir,
	})
	drv.goos = "linux"
	drv.getuid = func() int { return 0 }
	drv.getgid = func() int { return 0 }
	drv.fchown = func(fd, uid, gid int) error {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			t.Fatalf("fstat: %v", err)
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			t.Fatalf("fchown called on non-dir mode=%#o", st.Mode)
		}
		return nil
	}

	homeDir, err := drv.EnsureVolume(context.Background(), "fifo-user", 0)
	if err != nil {
		t.Fatalf("initial EnsureVolume: %v", err)
	}
	wsDir := filepath.Join(homeDir, "workspaces")
	if err := os.RemoveAll(wsDir); err != nil {
		t.Fatalf("remove workspaces: %v", err)
	}
	if err := syscall.Mkfifo(wsDir, 0o600); err != nil {
		t.Fatalf("mkfifo workspaces: %v", err)
	}
	if _, err := drv.EnsureVolume(context.Background(), "fifo-user", 0); err != nil {
		t.Fatalf("EnsureVolume with FIFO at workspaces failed: %v", err)
	}
}
