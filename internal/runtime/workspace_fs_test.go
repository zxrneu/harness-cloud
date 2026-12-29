package runtime

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalWorkspaceFS_CRUDUploadConflictQuotaAndZip(t *testing.T) {
	wsDir := t.TempDir()
	wfs, err := OpenLocalWorkspaceFS(wsDir, -1, -1)
	if err != nil {
		t.Fatalf("OpenLocalWorkspaceFS: %v", err)
	}
	defer wfs.Close()

	// Default dir auto-created.
	dir, entries, err := wfs.ListDir("/", false)
	if err != nil || dir != "/" || len(entries) != 1 || entries[0].Name != "default" || !entries[0].IsDir {
		t.Fatalf("ListDir(/) = (%q, %+v, %v), want single default dir", dir, entries, err)
	}

	// Upload nested folder file.
	saved, err := wfs.SaveFile("/default/src/hello.txt", strings.NewReader("hello world"), SaveFileOptions{
		Conflict:            ConflictFail,
		MaxFileBytes:        1024,
		RemainingQuotaBytes: 1024,
	})
	if err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	if saved.Path != "/default/src/hello.txt" || saved.Size != 11 {
		t.Fatalf("unexpected SaveFileResult: %+v", saved)
	}

	// Conflict=fail rejects duplicate.
	if _, err := wfs.SaveFile("/default/src/hello.txt", strings.NewReader("v2"), SaveFileOptions{Conflict: ConflictFail}); !errors.Is(err, ErrWorkspaceConflict) {
		t.Fatalf("expected ErrWorkspaceConflict, got %v", err)
	}

	// Conflict=rename creates "hello (1).txt".
	renamed, err := wfs.SaveFile("/default/src/hello.txt", strings.NewReader("v2"), SaveFileOptions{Conflict: ConflictRename})
	if err != nil || renamed.Path != "/default/src/hello (1).txt" || renamed.RenamedFrom != "/default/src/hello.txt" {
		t.Fatalf("ConflictRename = (%+v, %v)", renamed, err)
	}

	// Conflict=overwrite replaces in-place and credits previous size against quota.
	overwritten, err := wfs.SaveFile("/default/src/hello.txt", strings.NewReader("0123456789!"), SaveFileOptions{
		Conflict:            ConflictOverwrite,
		MaxFileBytes:        64,
		EnforceQuota:        true,
		RemainingQuotaBytes: 0, // 0 remaining, but overwriting 11-byte file with 11 bytes must succeed
	})
	if err != nil || !overwritten.Overwritten {
		t.Fatalf("ConflictOverwrite = (%+v, %v)", overwritten, err)
	}

	// File size limit enforced.
	if _, err := wfs.SaveFile("/default/big.bin", bytes.NewReader(make([]byte, 200)), SaveFileOptions{
		Conflict:            ConflictOverwrite,
		MaxFileBytes:        100,
		EnforceQuota:        true,
		RemainingQuotaBytes: 1000,
	}); !errors.Is(err, ErrWorkspaceFileTooBig) {
		t.Fatalf("expected ErrWorkspaceFileTooBig, got %v", err)
	}

	// Quota limit enforced.
	if _, err := wfs.SaveFile("/default/quota.bin", bytes.NewReader(make([]byte, 200)), SaveFileOptions{
		Conflict:            ConflictOverwrite,
		MaxFileBytes:        1000,
		EnforceQuota:        true,
		RemainingQuotaBytes: 100,
	}); !errors.Is(err, ErrWorkspaceQuotaExceed) {
		t.Fatalf("expected ErrWorkspaceQuotaExceed, got %v", err)
	}

	// Hidden files filtered by default, visible when showHidden=true.
	if _, err := wfs.SaveFile("/default/.env", strings.NewReader("SECRET=1"), SaveFileOptions{Conflict: ConflictOverwrite}); err != nil {
		t.Fatalf("save hidden file: %v", err)
	}
	_, hiddenOff, err := wfs.ListDir("/default", false)
	if err != nil {
		t.Fatalf("ListDir hiddenOff: %v", err)
	}
	for _, e := range hiddenOff {
		if e.Name == ".env" {
			t.Fatalf("expected .env to be hidden when showHidden=false")
		}
	}
	_, hiddenOn, err := wfs.ListDir("/default", true)
	if err != nil {
		t.Fatalf("ListDir hiddenOn: %v", err)
	}
	foundEnv := false
	for _, e := range hiddenOn {
		if e.Name == ".env" {
			foundEnv = true
		}
	}
	if !foundEnv {
		t.Fatalf("expected .env to appear when showHidden=true")
	}

	// Download single file.
	f, entry, err := wfs.OpenFileForDownload("/default/src/hello.txt")
	if err != nil {
		t.Fatalf("OpenFileForDownload: %v", err)
	}
	raw, _ := io.ReadAll(f)
	_ = f.Close()
	if string(raw) != "0123456789!" || entry.Name != "hello.txt" {
		t.Fatalf("downloaded = (%q, %+v)", string(raw), entry)
	}

	// Zip directory and re-extract safely.
	var zipBuf bytes.Buffer
	if err := wfs.WriteZip([]string{"/default/src"}, &zipBuf); err != nil {
		t.Fatalf("WriteZip: %v", err)
	}
	if _, err := wfs.SaveFile("/default/bundle.zip", bytes.NewReader(zipBuf.Bytes()), SaveFileOptions{Conflict: ConflictOverwrite}); err != nil {
		t.Fatalf("save bundle.zip: %v", err)
	}
	extRes, err := wfs.ExtractArchive("/default/bundle.zip", "/default/unpacked", ExtractOptions{
		Conflict:            ConflictOverwrite,
		MaxExtractBytes:     1024 * 1024,
		RemainingQuotaBytes: 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("ExtractArchive: %v", err)
	}
	if extRes.FilesExtracted != 2 {
		t.Fatalf("FilesExtracted = %d, want 2", extRes.FilesExtracted)
	}

	// Protected paths cannot be deleted or renamed.
	if _, err := wfs.Delete([]string{"/"}); !errors.Is(err, ErrWorkspaceProtected) {
		t.Fatalf("delete / err = %v, want ErrWorkspaceProtected", err)
	}
	if _, err := wfs.Delete([]string{"/default"}); !errors.Is(err, ErrWorkspaceProtected) {
		t.Fatalf("delete /default err = %v, want ErrWorkspaceProtected", err)
	}
	if _, err := wfs.Rename("/default", "/other"); !errors.Is(err, ErrWorkspaceProtected) {
		t.Fatalf("rename /default err = %v, want ErrWorkspaceProtected", err)
	}

	// Rename & Delete normal entry.
	if _, err := wfs.Rename("/default/unpacked", "/default/unpacked-v2"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	delCount, err := wfs.Delete([]string{"/default/unpacked-v2", "/default/bundle.zip"})
	if err != nil || delCount != 2 {
		t.Fatalf("Delete = (%d, %v), want (2, nil)", delCount, err)
	}
}

func TestLocalWorkspaceFS_SecurityTraversalSymlinkAndZipSlip(t *testing.T) {
	outer := t.TempDir()
	secretPath := filepath.Join(outer, "host-secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatalf("write host secret: %v", err)
	}
	wsDir := filepath.Join(outer, "workspaces")
	if err := os.MkdirAll(filepath.Join(wsDir, "default"), 0o700); err != nil {
		t.Fatalf("mkdir workspaces: %v", err)
	}
	// Plant an escaping symlink inside /workspace/default.
	if err := os.Symlink(secretPath, filepath.Join(wsDir, "default", "escape.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	wfs, err := OpenLocalWorkspaceFS(wsDir, -1, -1)
	if err != nil {
		t.Fatalf("OpenLocalWorkspaceFS: %v", err)
	}
	defer wfs.Close()

	// Traversal rejected.
	for _, bad := range []string{"../host-secret.txt", "/default/../../etc/passwd", "a\\b", "/default/foo\x00bar"} {
		if _, _, err := NormalizeWorkspacePath(bad); !errors.Is(err, ErrInvalidWorkspacePath) {
			t.Fatalf("NormalizeWorkspacePath(%q) = %v, want ErrInvalidWorkspacePath", bad, err)
		}
	}

	// Symlink download rejected.
	if _, _, err := wfs.OpenFileForDownload("/default/escape.txt"); !errors.Is(err, ErrWorkspaceSymlink) {
		t.Fatalf("OpenFileForDownload(symlink) = %v, want ErrWorkspaceSymlink", err)
	}

	// Symlink overwrite rejected.
	if _, err := wfs.SaveFile("/default/escape.txt", strings.NewReader("pwn"), SaveFileOptions{Conflict: ConflictOverwrite}); !errors.Is(err, ErrWorkspaceSymlink) {
		t.Fatalf("SaveFile(overwrite symlink) = %v, want ErrWorkspaceSymlink", err)
	}

	// Zip skips symlinks (never exfiltrates host-secret.txt).
	var zipBuf bytes.Buffer
	if err := wfs.WriteZip([]string{"/default"}, &zipBuf); err != nil {
		t.Fatalf("WriteZip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	for _, f := range zr.File {
		if strings.Contains(f.Name, "escape.txt") {
			t.Fatalf("zip unexpectedly packed symlink %q", f.Name)
		}
	}

	// ZipSlip archive extraction rejected.
	var slipBuf bytes.Buffer
	zw := zip.NewWriter(&slipBuf)
	fw, _ := zw.Create("../../evil.txt")
	_, _ = fw.Write([]byte("evil"))
	_ = zw.Close()
	if _, err := wfs.SaveFile("/default/slip.zip", bytes.NewReader(slipBuf.Bytes()), SaveFileOptions{Conflict: ConflictOverwrite}); err != nil {
		t.Fatalf("save slip.zip: %v", err)
	}
	if _, err := wfs.ExtractArchive("/default/slip.zip", "/default", ExtractOptions{}); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("ExtractArchive(ZipSlip) = %v, want ErrInvalidArchive", err)
	}

	// Zero remaining extraction budget must reject non-empty subsequent zip entries instead of falling back to 256 MiB.
	var twoBuf bytes.Buffer
	zw2 := zip.NewWriter(&twoBuf)
	f1, _ := zw2.Create("part1.bin")
	_, _ = f1.Write([]byte("1234567890"))
	f2, _ := zw2.Create("part2.bin")
	_, _ = f2.Write([]byte("x"))
	_ = zw2.Close()
	if _, err := wfs.SaveFile("/default/exact.zip", bytes.NewReader(twoBuf.Bytes()), SaveFileOptions{Conflict: ConflictOverwrite}); err != nil {
		t.Fatalf("save exact.zip: %v", err)
	}
	if _, err := wfs.ExtractArchive("/default/exact.zip", "/default/out-exact", ExtractOptions{MaxExtractBytes: 10}); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("ExtractArchive(budget exhausted) = %v, want ErrInvalidArchive", err)
	}

	// ValidateZipPaths rejects missing paths and symlinks before streaming HTTP 200.
	if err := wfs.ValidateZipPaths([]string{"/default/no-such-file.txt"}); !errors.Is(err, ErrWorkspaceNotFound) {
		t.Fatalf("ValidateZipPaths(missing) = %v, want ErrWorkspaceNotFound", err)
	}
	if err := wfs.ValidateZipPaths([]string{"/default/escape.txt"}); !errors.Is(err, ErrWorkspaceSymlink) {
		t.Fatalf("ValidateZipPaths(symlink) = %v, want ErrWorkspaceSymlink", err)
	}
}
