//go:build linux

package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const (
	// dirOpenFlags opens an existing real directory without following a symlink at the final
	// path component, marks the FD close-on-exec, and avoids blocking on special files.
	dirOpenFlags = syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK

	// maxEnsureSubdirAttempts bounds retries when a concurrent process unlinks a child
	// directory between mkdirat and openat.
	maxEnsureSubdirAttempts = 8
)

func openNoEINTR(path string, flags int, mode uint32) (int, error) {
	for {
		fd, err := syscall.Open(path, flags, mode)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return fd, err
	}
}

func openatNoEINTR(dirFD int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := syscall.Openat(dirFD, name, flags, mode)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return fd, err
	}
}

func mkdiratNoEINTR(dirFD int, name string, mode uint32) error {
	for {
		err := syscall.Mkdirat(dirFD, name, mode)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

func fchownDirFD(fd, uid, gid int) error {
	for {
		err := syscall.Fchown(fd, uid, gid)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

// ensureTenantVolumeTree creates and optionally chowns tenantDir/{home,.dsh} and the shared
// tenantDir/workspaces/{default} hierarchy using kernel-pinned directory file descriptors
// (openat/mkdirat/fchown with O_DIRECTORY|O_NOFOLLOW).
//
// Pinning every parent directory to an open FD eliminates live-container TOCTOU races such as
// renameat2(RENAME_EXCHANGE) swapping default with a symlink between checking workspaces and
// creating/chowning workspaces/default.
//
// Behavior matches the non-Linux fallback:
//   - Symlinks or non-directories at tenantDir, home, or workspaces fail closed with an error.
//   - Symlinks or non-directories at .dsh or workspaces/default are skipped untouched
//     (never followed, never descended into, and never chowned).
func ensureTenantVolumeTree(driverLabel, tenantDir string, chownDir volumeDirChownFunc) (string, error) {
	if err := os.MkdirAll(tenantDir, 0o700); err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	tenantFD, err := openNoEINTR(tenantDir, dirOpenFlags, 0)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	defer syscall.Close(tenantFD)

	homeDir := filepath.Join(tenantDir, "home")
	homeFD, homeReal, err := ensureVolumeSubdirFD(tenantFD, tenantDir, "home", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, homeDir, err)
	}
	if !homeReal {
		return "", fmt.Errorf("%s: tenant home dir %s is not a real directory", driverLabel, homeDir)
	}
	defer syscall.Close(homeFD)

	dshFD, dshReal, err := ensureVolumeSubdirFD(homeFD, homeDir, ".dsh", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, filepath.Join(homeDir, ".dsh"), err)
	}
	if dshReal {
		_ = syscall.Close(dshFD)
	}

	if _, err := ensureSharedWorkspaceUnderFD(driverLabel, tenantFD, tenantDir, chownDir); err != nil {
		return "", err
	}

	return homeDir, nil
}

// ensurePiTenantVolumeTree creates and optionally chowns tenantDir/pi-home/{.pi/agent,.config/pi/server/default}
// and the shared tenantDir/workspaces/default hierarchy using kernel-pinned directory FDs (O_DIRECTORY|O_NOFOLLOW).
func ensurePiTenantVolumeTree(driverLabel, tenantDir string, chownDir volumeDirChownFunc) (string, error) {
	if err := os.MkdirAll(tenantDir, 0o700); err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	tenantFD, err := openNoEINTR(tenantDir, dirOpenFlags, 0)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	defer syscall.Close(tenantFD)

	homeDir := filepath.Join(tenantDir, "pi-home")
	homeFD, homeReal, err := ensureVolumeSubdirFD(tenantFD, tenantDir, "pi-home", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure pi tenant dir %s: %w", driverLabel, homeDir, err)
	}
	if !homeReal {
		return "", fmt.Errorf("%s: pi tenant home dir %s is not a real directory", driverLabel, homeDir)
	}
	defer syscall.Close(homeFD)

	ensureNested := func(segs ...string) error {
		curFD := homeFD
		curPath := homeDir
		var openFDs []int
		defer func() {
			for i := len(openFDs) - 1; i >= 0; i-- {
				_ = syscall.Close(openFDs[i])
			}
		}()
		for _, seg := range segs {
			nextPath := filepath.Join(curPath, seg)
			nextFD, isReal, subErr := ensureVolumeSubdirFD(curFD, curPath, seg, chownDir)
			if subErr != nil {
				return fmt.Errorf("%s: ensure pi tenant dir %s: %w", driverLabel, nextPath, subErr)
			}
			if !isReal {
				return nil
			}
			openFDs = append(openFDs, nextFD)
			curFD = nextFD
			curPath = nextPath
		}
		return nil
	}

	if err := ensureNested(".pi", "agent"); err != nil {
		return "", err
	}
	if err := ensureNested(".config", "pi", "server", "default"); err != nil {
		return "", err
	}
	if _, err := ensureSharedWorkspaceUnderFD(driverLabel, tenantFD, tenantDir, chownDir); err != nil {
		return "", err
	}
	return homeDir, nil
}

// ensureSuperAgentTenantVolumeTree creates and optionally chowns tenantDir/superagent-home/.dsh/superagent-state
// and the shared tenantDir/workspaces/default hierarchy using kernel-pinned directory FDs (O_DIRECTORY|O_NOFOLLOW).
func ensureSuperAgentTenantVolumeTree(driverLabel, tenantDir string, chownDir volumeDirChownFunc) (string, error) {
	if err := os.MkdirAll(tenantDir, 0o700); err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	tenantFD, err := openNoEINTR(tenantDir, dirOpenFlags, 0)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	defer syscall.Close(tenantFD)

	homeDir := filepath.Join(tenantDir, "superagent-home")
	homeFD, homeReal, err := ensureVolumeSubdirFD(tenantFD, tenantDir, "superagent-home", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure superagent tenant dir %s: %w", driverLabel, homeDir, err)
	}
	if !homeReal {
		return "", fmt.Errorf("%s: superagent tenant home dir %s is not a real directory", driverLabel, homeDir)
	}
	defer syscall.Close(homeFD)

	dshPath := filepath.Join(homeDir, ".dsh")
	dshFD, dshReal, err := ensureVolumeSubdirFD(homeFD, homeDir, ".dsh", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure superagent tenant dir %s: %w", driverLabel, dshPath, err)
	}
	if dshReal {
		defer syscall.Close(dshFD)
		stateFD, stateReal, stateErr := ensureVolumeSubdirFD(dshFD, dshPath, "superagent-state", chownDir)
		if stateErr != nil {
			return "", fmt.Errorf("%s: ensure superagent state dir %s: %w", driverLabel, filepath.Join(dshPath, "superagent-state"), stateErr)
		}
		if stateReal {
			_ = syscall.Close(stateFD)
		}
	}
	if _, err := ensureSharedWorkspaceUnderFD(driverLabel, tenantFD, tenantDir, chownDir); err != nil {
		return "", err
	}
	return homeDir, nil
}

// ensureSharedWorkspaceTree creates and optionally chowns tenantDir/workspaces/default shared by DSH and Pi.
func ensureSharedWorkspaceTree(driverLabel, tenantDir string, chownDir volumeDirChownFunc) (string, error) {
	if err := os.MkdirAll(tenantDir, 0o700); err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	tenantFD, err := openNoEINTR(tenantDir, dirOpenFlags, 0)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	defer syscall.Close(tenantFD)
	return ensureSharedWorkspaceUnderFD(driverLabel, tenantFD, tenantDir, chownDir)
}

func ensureSharedWorkspaceUnderFD(driverLabel string, tenantFD int, tenantDir string, chownDir volumeDirChownFunc) (string, error) {
	wsDir := filepath.Join(tenantDir, "workspaces")
	wsFD, wsReal, err := ensureVolumeSubdirFD(tenantFD, tenantDir, "workspaces", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant workspaces dir %s: %w", driverLabel, wsDir, err)
	}
	if !wsReal {
		return "", fmt.Errorf("%s: tenant workspaces dir %s is not a real directory", driverLabel, wsDir)
	}
	defer syscall.Close(wsFD)

	defaultFD, defaultReal, err := ensureVolumeSubdirFD(wsFD, wsDir, "default", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, filepath.Join(wsDir, "default"), err)
	}
	if defaultReal {
		_ = syscall.Close(defaultFD)
	}
	return wsDir, nil
}

// ensureVolumeSubdirFD ensures a single direct child directory under parentFD without ever
// following symlinks. On success with a real directory, it returns an open O_DIRECTORY|O_NOFOLLOW
// file descriptor (caller must close it) and isRealDir=true after invoking chownDir(fd, childPath).
// If name is a symlink or non-directory, it returns (-1, false, nil) without touching it.
func ensureVolumeSubdirFD(parentFD int, parentPath, name string, chownDir volumeDirChownFunc) (childFD int, isRealDir bool, err error) {
	childPath := filepath.Join(parentPath, name)
	for attempt := 0; attempt < maxEnsureSubdirAttempts; attempt++ {
		fd, openErr := openatNoEINTR(parentFD, name, dirOpenFlags, 0)
		if openErr == nil {
			if chownDir != nil {
				chownDir(fd, childPath)
			}
			return fd, true, nil
		}
		if errors.Is(openErr, syscall.ELOOP) || errors.Is(openErr, syscall.ENOTDIR) {
			return -1, false, nil
		}
		if !errors.Is(openErr, syscall.ENOENT) {
			return -1, false, openErr
		}
		if mkErr := mkdiratNoEINTR(parentFD, name, 0o700); mkErr != nil && !errors.Is(mkErr, syscall.EEXIST) {
			return -1, false, mkErr
		}
		err = openErr
	}
	return -1, false, err
}
