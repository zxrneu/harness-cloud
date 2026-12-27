//go:build !linux

package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func fchownDirFD(_, _, _ int) error {
	return syscall.ENOSYS
}

// ensureTenantVolumeTree creates and optionally chowns tenantDir/{home,.dsh,workspaces,workspaces/default}
// using path-based Lstat/Mkdir checks on non-Linux platforms where Go's stdlib syscall package does
// not expose Openat/Mkdirat. Symlinks or non-directories at tenantDir or home fail closed; symlinks
// or non-directories at .dsh, workspaces, or workspaces/default are left untouched.
func ensureTenantVolumeTree(driverLabel, tenantDir string, chownDir volumeDirChownFunc) (string, error) {
	if err := os.MkdirAll(tenantDir, 0o700); err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	fi, err := os.Lstat(tenantDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return "", fmt.Errorf("%s: tenant dir %s is not a real directory", driverLabel, tenantDir)
	}

	homeDir := filepath.Join(tenantDir, "home")
	homeReal, err := ensureVolumeSubdirNoFollow(tenantDir, "home", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, homeDir, err)
	}
	if !homeReal {
		return "", fmt.Errorf("%s: tenant home dir %s is not a real directory", driverLabel, homeDir)
	}

	if _, err := ensureVolumeSubdirNoFollow(homeDir, ".dsh", chownDir); err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, filepath.Join(homeDir, ".dsh"), err)
	}
	wsReal, err := ensureVolumeSubdirNoFollow(homeDir, "workspaces", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, filepath.Join(homeDir, "workspaces"), err)
	}
	if wsReal {
		wsDir := filepath.Join(homeDir, "workspaces")
		if _, err := ensureVolumeSubdirNoFollow(wsDir, "default", chownDir); err != nil {
			return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, filepath.Join(wsDir, "default"), err)
		}
	}
	return homeDir, nil
}

// ensurePiTenantVolumeTree creates and optionally chowns tenantDir/pi-home/{.pi/agent,.config/pi/server/default,workspaces/default}.
func ensurePiTenantVolumeTree(driverLabel, tenantDir string, chownDir volumeDirChownFunc) (string, error) {
	if err := os.MkdirAll(tenantDir, 0o700); err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	fi, err := os.Lstat(tenantDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure tenant dir %s: %w", driverLabel, tenantDir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return "", fmt.Errorf("%s: tenant dir %s is not a real directory", driverLabel, tenantDir)
	}

	homeDir := filepath.Join(tenantDir, "pi-home")
	homeReal, err := ensureVolumeSubdirNoFollow(tenantDir, "pi-home", chownDir)
	if err != nil {
		return "", fmt.Errorf("%s: ensure pi tenant dir %s: %w", driverLabel, homeDir, err)
	}
	if !homeReal {
		return "", fmt.Errorf("%s: pi tenant home dir %s is not a real directory", driverLabel, homeDir)
	}

	ensureNested := func(segs ...string) error {
		cur := homeDir
		for _, seg := range segs {
			realDir, subErr := ensureVolumeSubdirNoFollow(cur, seg, chownDir)
			if subErr != nil {
				return fmt.Errorf("%s: ensure pi tenant dir %s: %w", driverLabel, filepath.Join(cur, seg), subErr)
			}
			if !realDir {
				return nil
			}
			cur = filepath.Join(cur, seg)
		}
		return nil
	}

	if err := ensureNested(".pi", "agent"); err != nil {
		return "", err
	}
	if err := ensureNested(".config", "pi", "server", "default"); err != nil {
		return "", err
	}
	if err := ensureNested("workspaces", "default"); err != nil {
		return "", err
	}
	return homeDir, nil
}

// ensureVolumeSubdirNoFollow ensures a single direct child directory under parent without
// following symlinks. Returns isRealDir=true only when the child is a real (non-symlink) directory.
func ensureVolumeSubdirNoFollow(parent, name string, chownDir volumeDirChownFunc) (isRealDir bool, err error) {
	child := filepath.Join(parent, name)
	fi, err := os.Lstat(child)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(child, 0o700); mkErr != nil {
			if !errors.Is(mkErr, os.ErrExist) {
				return false, mkErr
			}
			fi, err = os.Lstat(child)
			if err != nil {
				return false, err
			}
		} else {
			if chownDir != nil {
				chownDir(-1, child)
			}
			return true, nil
		}
	} else if err != nil {
		return false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false, nil
	}
	if chownDir != nil {
		chownDir(-1, child)
	}
	return true, nil
}
