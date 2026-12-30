package sandboxbroker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

const emptySkillManifestHash = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// ComputeSkillManifestHash computes a deterministic os.OpenRoot-confined SHA-256 digest over all regular files
// inside skillsDir (skipping symlinks). When skillsDir is empty or does not exist, returns the canonical empty SHA-256 digest.
func ComputeSkillManifestHash(skillsDir string) (string, error) {
	trimmed := strings.TrimSpace(skillsDir)
	if trimmed == "" {
		return emptySkillManifestHash, nil
	}
	info, err := os.Lstat(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptySkillManifestHash, nil
		}
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("sandboxbroker: skills dir %q must be a real directory", trimmed)
	}

	root, err := os.OpenRoot(trimmed)
	if err != nil {
		return "", err
	}
	defer root.Close()

	var relFiles []string
	var walk func(relDir string) error
	walk = func(relDir string) error {
		f, err := root.Open(relDir)
		if err != nil {
			return err
		}
		entries, readErr := f.ReadDir(-1)
		_ = f.Close()
		if readErr != nil {
			return readErr
		}
		for _, de := range entries {
			name := de.Name()
			child := name
			if relDir != "." {
				child = relDir + "/" + name
			}
			fi, lErr := root.Lstat(child)
			if lErr != nil {
				continue
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if fi.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
				continue
			}
			if fi.Mode().IsRegular() {
				relFiles = append(relFiles, child)
			}
		}
		return nil
	}

	if err := walk("."); err != nil {
		return "", err
	}
	if len(relFiles) == 0 {
		return emptySkillManifestHash, nil
	}
	sort.Strings(relFiles)

	outer := sha256.New()
	buf := make([]byte, 32*1024)
	for _, rel := range relFiles {
		rf, err := root.Open(rel)
		if err != nil {
			return "", err
		}
		fileHash := sha256.New()
		_, copyErr := io.CopyBuffer(fileHash, rf, buf)
		_ = rf.Close()
		if copyErr != nil {
			return "", copyErr
		}
		_, _ = io.WriteString(outer, rel)
		_, _ = outer.Write([]byte{0})
		_, _ = outer.Write(fileHash.Sum(nil))
		_, _ = outer.Write([]byte{'\n'})
	}
	return "sha256:" + hex.EncodeToString(outer.Sum(nil)), nil
}
