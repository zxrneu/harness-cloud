package runtime

import (
	"archive/tar"
	"archive/zip"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MaxWorkspaceZipEntries caps the number of files written into a streamed workspace zip download.
	MaxWorkspaceZipEntries = 50000
	// MaxWorkspaceZipBytes caps total uncompressed bytes written into a single workspace zip download (2 GiB).
	MaxWorkspaceZipBytes int64 = 2 << 30
	// DefaultMaxExtractBytes caps uncompressed archive extraction when caller passes <= 0 (512 MiB).
	DefaultMaxExtractBytes int64 = 512 << 20
	// workspaceUploadTempPrefix marks internal atomic-upload staging files hidden from directory listings.
	workspaceUploadTempPrefix = ".harness-upload-"
)

var (
	ErrInvalidWorkspacePath = errors.New("runtime: invalid workspace path")
	ErrWorkspaceNotFound    = errors.New("runtime: workspace path not found")
	ErrWorkspaceConflict    = errors.New("runtime: workspace entry already exists")
	ErrWorkspaceNotFile     = errors.New("runtime: workspace entry is not a regular file")
	ErrWorkspaceNotDir      = errors.New("runtime: workspace entry is not a directory")
	ErrWorkspaceProtected   = errors.New("runtime: protected workspace path cannot be modified")
	ErrWorkspaceSymlink     = errors.New("runtime: symlinks are not permitted in workspace file operations")
	ErrWorkspaceFileTooBig  = errors.New("runtime: uploaded file exceeds maximum upload size")
	ErrWorkspaceQuotaExceed = errors.New("runtime: operation exceeds tenant disk quota")
	ErrWorkspaceZipTooBig   = errors.New("runtime: zip archive exceeds safety limit")
	ErrUnsupportedArchive   = errors.New("runtime: unsupported archive format (expected .zip, .tar.gz, or .tgz)")
)

// ConflictPolicy controls how uploads and archive extraction handle an existing destination file.
type ConflictPolicy string

const (
	ConflictFail      ConflictPolicy = "fail"
	ConflictOverwrite ConflictPolicy = "overwrite"
	ConflictRename    ConflictPolicy = "rename"
)

// ParseConflictPolicy normalizes a conflict query/body string into a valid ConflictPolicy.
func ParseConflictPolicy(raw string, fallback ConflictPolicy) (ConflictPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return fallback, nil
	case "fail":
		return ConflictFail, nil
	case "overwrite":
		return ConflictOverwrite, nil
	case "rename":
		return ConflictRename, nil
	default:
		return "", fmt.Errorf("invalid conflict policy %q (expected fail, overwrite, or rename)", raw)
	}
}

// WorkspaceEntry describes one item inside a tenant's shared /workspace tree.
type WorkspaceEntry struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	IsDir     bool      `json:"isDir"`
	IsSymlink bool      `json:"isSymlink,omitempty"`
	Size      int64     `json:"size"`
	ModTime   time.Time `json:"modTime"`
	Ext       string    `json:"ext,omitempty"`
}

// SaveFileOptions configures size, quota, and collision enforcement for SaveFile.
type SaveFileOptions struct {
	Conflict            ConflictPolicy
	MaxFileBytes        int64 // <=0 defaults to 256 MiB
	EnforceQuota        bool  // when true, RemainingQuotaBytes is enforced (0 means no room left)
	RemainingQuotaBytes int64
}

// SaveFileResult reports the final normalized path and byte count saved by SaveFile.
type SaveFileResult struct {
	Path         string `json:"path"`
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	RenamedFrom  string `json:"renamedFrom,omitempty"`
	Overwritten  bool   `json:"overwritten,omitempty"`
	ReplacedSize int64  `json:"-"`
}

// ExtractOptions configures safe archive extraction inside /workspace.
type ExtractOptions struct {
	Conflict            ConflictPolicy
	MaxExtractBytes     int64 // <=0 defaults to 512 MiB
	EnforceQuota        bool  // when true, RemainingQuotaBytes is enforced
	RemainingQuotaBytes int64
}

// ExtractResult summarizes files and bytes extracted from an archive.
type ExtractResult struct {
	TargetDir      string `json:"targetDir"`
	FilesExtracted int    `json:"filesExtracted"`
	DirsCreated    int    `json:"dirsCreated"`
	BytesExtracted int64  `json:"bytesExtracted"`
}

// LocalWorkspaceFS provides kernel-confined (os.OpenRoot) sleep-safe file operations
// rooted at a tenant's shared /workspace host directory.
type LocalWorkspaceFS struct {
	root     *os.Root
	chownUID int
	chownGID int
}

// OpenLocalWorkspaceFS opens a root-confined filesystem handle over hostWorkspaceDir.
// Callers must Close() the returned LocalWorkspaceFS when finished.
func OpenLocalWorkspaceFS(hostWorkspaceDir string, chownUID, chownGID int) (*LocalWorkspaceFS, error) {
	root, err := os.OpenRoot(hostWorkspaceDir)
	if err != nil {
		return nil, fmt.Errorf("workspace fs: open root: %w", err)
	}
	wfs := &LocalWorkspaceFS{
		root:     root,
		chownUID: chownUID,
		chownGID: chownGID,
	}
	// Ensure /default exists inside /workspace without following symlinks.
	if info, statErr := root.Lstat("default"); errors.Is(statErr, os.ErrNotExist) {
		if mkErr := root.Mkdir("default", 0o755); mkErr == nil {
			wfs.chownRel("default")
		}
	} else if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		// Leave existing symlink untouched.
	}
	return wfs, nil
}

// Close releases the underlying os.Root directory descriptor.
func (w *LocalWorkspaceFS) Close() error {
	if w == nil || w.root == nil {
		return nil
	}
	return w.root.Close()
}

// NormalizeWorkspacePath validates and canonicalizes a user-supplied workspace path into:
//   - displayPath: always POSIX absolute relative to /workspace (e.g. "/", "/default", "/default/a.txt")
//   - rootRel: relative path safe to pass to os.Root methods (e.g. ".", "default", "default/a.txt")
func NormalizeWorkspacePath(raw string) (displayPath string, rootRel string, err error) {
	if !utf8.ValidString(raw) {
		return "", "", fmt.Errorf("%w: invalid UTF-8", ErrInvalidWorkspacePath)
	}
	if strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", "", fmt.Errorf("%w: illegal character in path", ErrInvalidWorkspacePath)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" || trimmed == "." {
		return "/", ".", nil
	}
	if len(trimmed) > 4096 {
		return "", "", fmt.Errorf("%w: path too long", ErrInvalidWorkspacePath)
	}
	// Reject explicit traversal segments before path.Clean hides them.
	for _, seg := range strings.Split(strings.Trim(trimmed, "/"), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return "", "", fmt.Errorf("%w: parent traversal is not allowed", ErrInvalidWorkspacePath)
		}
		if len(seg) > 255 {
			return "", "", fmt.Errorf("%w: path segment too long", ErrInvalidWorkspacePath)
		}
	}
	cleaned := path.Clean("/" + trimmed)
	if cleaned == "/" {
		return "/", ".", nil
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
		return "", "", fmt.Errorf("%w: path escapes workspace root", ErrInvalidWorkspacePath)
	}
	return cleaned, rel, nil
}

func isProtectedWorkspacePath(displayPath string) bool {
	return displayPath == "/" || displayPath == "/default"
}

func (w *LocalWorkspaceFS) chownRel(rel string) {
	if w.chownUID < 0 || w.chownGID < 0 || rel == "" || rel == "." {
		return
	}
	f, err := w.root.Open(rel)
	if err != nil {
		return
	}
	_ = f.Chown(w.chownUID, w.chownGID)
	_ = f.Close()
}

func (w *LocalWorkspaceFS) ensureDirRel(rel string) (int, error) {
	if rel == "" || rel == "." {
		return 0, nil
	}
	parts := strings.Split(rel, "/")
	cur := ""
	created := 0
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		info, err := w.root.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return created, fmt.Errorf("%w: %s", ErrWorkspaceSymlink, cur)
			}
			if !info.IsDir() {
				return created, fmt.Errorf("%w: %s", ErrWorkspaceNotDir, cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return created, err
		}
		if mkErr := w.root.Mkdir(cur, 0o755); mkErr != nil {
			if !errors.Is(mkErr, os.ErrExist) {
				return created, mkErr
			}
			info2, statErr := w.root.Lstat(cur)
			if statErr != nil || !info2.IsDir() || info2.Mode()&os.ModeSymlink != 0 {
				return created, fmt.Errorf("%w: %s", ErrWorkspaceNotDir, cur)
			}
			continue
		}
		w.chownRel(cur)
		created++
	}
	return created, nil
}

// ListDir returns sorted directory entries inside dirPath without following symlinks.
func (w *LocalWorkspaceFS) ListDir(dirPath string, showHidden bool) (string, []WorkspaceEntry, error) {
	displayDir, relDir, err := NormalizeWorkspacePath(dirPath)
	if err != nil {
		return "", nil, err
	}
	if relDir != "." {
		info, statErr := w.root.Lstat(relDir)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				return "", nil, ErrWorkspaceNotFound
			}
			return "", nil, statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", nil, ErrWorkspaceSymlink
		}
		if !info.IsDir() {
			return "", nil, ErrWorkspaceNotDir
		}
	}

	dirFile, err := w.root.Open(relDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, ErrWorkspaceNotFound
		}
		return "", nil, err
	}
	defer dirFile.Close()

	dirEntries, err := dirFile.ReadDir(-1)
	if err != nil {
		return "", nil, err
	}

	entries := make([]WorkspaceEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		name := de.Name()
		if strings.HasPrefix(name, workspaceUploadTempPrefix) {
			continue
		}
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		childRel := name
		if relDir != "." {
			childRel = relDir + "/" + name
		}
		info, lErr := w.root.Lstat(childRel)
		if lErr != nil {
			continue
		}
		isSymlink := info.Mode()&os.ModeSymlink != 0
		isDir := !isSymlink && info.IsDir()
		childDisplay := "/" + childRel
		ext := ""
		if !isDir && !isSymlink {
			ext = strings.ToLower(path.Ext(name))
		}
		entries = append(entries, WorkspaceEntry{
			Name:      name,
			Path:      childDisplay,
			IsDir:     isDir,
			IsSymlink: isSymlink,
			Size:      info.Size(),
			ModTime:   info.ModTime().UTC(),
			Ext:       ext,
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		li, lj := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		return entries[i].Name < entries[j].Name
	})

	return displayDir, entries, nil
}

// Mkdir creates a directory (and any missing parent directories) inside /workspace.
func (w *LocalWorkspaceFS) Mkdir(dirPath string) (string, error) {
	displayDir, relDir, err := NormalizeWorkspacePath(dirPath)
	if err != nil {
		return "", err
	}
	if displayDir == "/" {
		return "", ErrWorkspaceProtected
	}
	if info, statErr := w.root.Lstat(relDir); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", ErrWorkspaceSymlink
		}
		return "", ErrWorkspaceConflict
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	if _, err := w.ensureDirRel(relDir); err != nil {
		return "", err
	}
	return displayDir, nil
}

func (w *LocalWorkspaceFS) resolveConflictPath(parentRel, baseName string, policy ConflictPolicy) (finalRel string, existingSize int64, renamed bool, overwritten bool, err error) {
	joinRel := func(name string) string {
		if parentRel == "." || parentRel == "" {
			return name
		}
		return parentRel + "/" + name
	}

	cand := joinRel(baseName)
	info, statErr := w.root.Lstat(cand)
	if errors.Is(statErr, os.ErrNotExist) {
		return cand, 0, false, false, nil
	}
	if statErr != nil {
		return "", 0, false, false, statErr
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if policy != ConflictRename {
			return "", 0, false, false, ErrWorkspaceSymlink
		}
	} else if info.IsDir() {
		if policy != ConflictRename {
			return "", 0, false, false, ErrWorkspaceConflict
		}
	} else {
		switch policy {
		case ConflictFail:
			return "", 0, false, false, ErrWorkspaceConflict
		case ConflictOverwrite:
			return cand, info.Size(), false, true, nil
		}
	}

	// ConflictRename: find "<stem> (N)<ext>" that does not yet exist.
	ext := path.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	if stem == "" {
		stem = baseName
		ext = ""
	}
	for i := 1; i <= 999; i++ {
		altName := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		altRel := joinRel(altName)
		if _, err := w.root.Lstat(altRel); errors.Is(err, os.ErrNotExist) {
			return altRel, 0, true, false, nil
		}
	}
	return "", 0, false, false, ErrWorkspaceConflict
}

func randomTempName() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return workspaceUploadTempPrefix + hex.EncodeToString(buf[:]) + ".tmp", nil
}

// SaveFile atomically writes src to targetPath inside /workspace with size, quota, and conflict guards.
func (w *LocalWorkspaceFS) SaveFile(targetPath string, src io.Reader, opts SaveFileOptions) (SaveFileResult, error) {
	displayPath, relPath, err := NormalizeWorkspacePath(targetPath)
	if err != nil {
		return SaveFileResult{}, err
	}
	if displayPath == "/" {
		return SaveFileResult{}, ErrWorkspaceProtected
	}
	baseName := path.Base(relPath)
	if baseName == "." || baseName == ".." || baseName == "" || strings.HasPrefix(baseName, workspaceUploadTempPrefix) {
		return SaveFileResult{}, ErrInvalidWorkspacePath
	}

	policy := opts.Conflict
	if policy == "" {
		policy = ConflictFail
	}
	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = 256 * 1024 * 1024
	}

	parentRel := path.Dir(relPath)
	if parentRel != "." {
		if _, err := w.ensureDirRel(parentRel); err != nil {
			return SaveFileResult{}, err
		}
	}

	finalRel, existingSize, renamed, overwritten, err := w.resolveConflictPath(parentRel, baseName, policy)
	if err != nil {
		return SaveFileResult{}, err
	}

	quotaEnabled := opts.EnforceQuota
	effectiveQuota := opts.RemainingQuotaBytes + existingSize
	if quotaEnabled && effectiveQuota < 0 {
		return SaveFileResult{}, ErrWorkspaceQuotaExceed
	}

	tmpName, err := randomTempName()
	if err != nil {
		return SaveFileResult{}, err
	}
	tmpRel := tmpName
	if parentRel != "." {
		tmpRel = parentRel + "/" + tmpName
	}

	f, err := w.root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return SaveFileResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = w.root.Remove(tmpRel)
		}
	}()

	hardLimit := maxFile
	quotaIsTighter := false
	if quotaEnabled && effectiveQuota < hardLimit {
		hardLimit = effectiveQuota
		quotaIsTighter = true
	}

	n, copyErr := io.Copy(f, io.LimitReader(src, hardLimit+1))
	if copyErr != nil {
		return SaveFileResult{}, copyErr
	}
	if n > hardLimit {
		if quotaIsTighter || (quotaEnabled && n > effectiveQuota) {
			return SaveFileResult{}, ErrWorkspaceQuotaExceed
		}
		return SaveFileResult{}, ErrWorkspaceFileTooBig
	}

	if w.chownUID >= 0 && w.chownGID >= 0 {
		_ = f.Chown(w.chownUID, w.chownGID)
	}
	if err := f.Close(); err != nil {
		return SaveFileResult{}, err
	}

	// Re-check final target for races before atomic rename.
	if !overwritten {
		if _, statErr := w.root.Lstat(finalRel); statErr == nil {
			if policy == ConflictFail {
				return SaveFileResult{}, ErrWorkspaceConflict
			}
			if policy == ConflictRename {
				nextRel, _, nextRenamed, _, rErr := w.resolveConflictPath(parentRel, baseName, ConflictRename)
				if rErr != nil {
					return SaveFileResult{}, rErr
				}
				finalRel = nextRel
				renamed = renamed || nextRenamed
			}
		}
	} else {
		if info, statErr := w.root.Lstat(finalRel); statErr == nil && (info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			return SaveFileResult{}, ErrWorkspaceConflict
		}
	}

	if err := w.root.Rename(tmpRel, finalRel); err != nil {
		return SaveFileResult{}, err
	}
	committed = true

	res := SaveFileResult{
		Path:         "/" + finalRel,
		Name:         path.Base(finalRel),
		Size:         n,
		Overwritten:  overwritten,
		ReplacedSize: existingSize,
	}
	if renamed {
		res.RenamedFrom = displayPath
	}
	return res, nil
}

// OpenFileForDownload opens a single regular file inside /workspace (rejecting dirs and symlinks).
func (w *LocalWorkspaceFS) OpenFileForDownload(filePath string) (*os.File, WorkspaceEntry, error) {
	displayPath, relPath, err := NormalizeWorkspacePath(filePath)
	if err != nil {
		return nil, WorkspaceEntry{}, err
	}
	if displayPath == "/" {
		return nil, WorkspaceEntry{}, ErrWorkspaceNotFile
	}
	info, err := w.root.Lstat(relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, WorkspaceEntry{}, ErrWorkspaceNotFound
		}
		return nil, WorkspaceEntry{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, WorkspaceEntry{}, ErrWorkspaceSymlink
	}
	if !info.Mode().IsRegular() {
		return nil, WorkspaceEntry{}, ErrWorkspaceNotFile
	}
	f, err := w.root.Open(relPath)
	if err != nil {
		return nil, WorkspaceEntry{}, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, WorkspaceEntry{}, err
		}
		return nil, WorkspaceEntry{}, ErrWorkspaceNotFile
	}
	return f, WorkspaceEntry{
		Name:    path.Base(relPath),
		Path:    displayPath,
		IsDir:   false,
		Size:    fi.Size(),
		ModTime: fi.ModTime().UTC(),
		Ext:     strings.ToLower(path.Ext(relPath)),
	}, nil
}

// ValidateZipPaths verifies all target paths exist and are not symlinks before streaming an HTTP 200 zip response.
func (w *LocalWorkspaceFS) ValidateZipPaths(paths []string) error {
	if len(paths) == 0 {
		return fmt.Errorf("%w: at least one path is required", ErrInvalidWorkspacePath)
	}
	for _, raw := range paths {
		_, relPath, err := NormalizeWorkspacePath(raw)
		if err != nil {
			return err
		}
		if relPath == "." {
			continue
		}
		info, err := w.root.Lstat(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ErrWorkspaceNotFound
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ErrWorkspaceSymlink
		}
	}
	return nil
}

// WriteZip streams one or more files/directories inside /workspace as a zip archive to dst.
// Symlinks and internal temp files are skipped; entry count and total bytes are strictly bounded.
func (w *LocalWorkspaceFS) WriteZip(paths []string, dst io.Writer) error {
	if len(paths) == 0 {
		return fmt.Errorf("%w: at least one path is required", ErrInvalidWorkspacePath)
	}
	zw := zip.NewWriter(dst)
	defer zw.Close()

	var (
		totalEntries int
		totalBytes   int64
		seenZipNames = make(map[string]bool)
	)

	var addRel func(relPath, zipName string) error
	addRel = func(relPath, zipName string) error {
		info, err := w.root.Lstat(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ErrWorkspaceNotFound
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil // never follow or pack symlinks
		}
		if info.IsDir() {
			dirF, err := w.root.Open(relPath)
			if err != nil {
				return err
			}
			entries, readErr := dirF.ReadDir(-1)
			_ = dirF.Close()
			if readErr != nil {
				return readErr
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			if zipName != "" && !seenZipNames[zipName+"/"] {
				totalEntries++
				if totalEntries > MaxWorkspaceZipEntries {
					return ErrWorkspaceZipTooBig
				}
				seenZipNames[zipName+"/"] = true
				hdr := &zip.FileHeader{
					Name:     zipName + "/",
					Method:   zip.Store,
					Modified: info.ModTime().UTC(),
				}
				hdr.SetMode(fs.ModeDir | 0o755)
				if _, err := zw.CreateHeader(hdr); err != nil {
					return err
				}
			}
			for _, de := range entries {
				name := de.Name()
				if strings.HasPrefix(name, workspaceUploadTempPrefix) {
					continue
				}
				childRel := name
				if relPath != "." {
					childRel = relPath + "/" + name
				}
				childZip := name
				if zipName != "" {
					childZip = zipName + "/" + name
				}
				if err := addRel(childRel, childZip); err != nil {
					return err
				}
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if zipName == "" || seenZipNames[zipName] {
			return nil
		}
		totalEntries++
		if totalEntries > MaxWorkspaceZipEntries {
			return ErrWorkspaceZipTooBig
		}
		totalBytes += info.Size()
		if totalBytes > MaxWorkspaceZipBytes {
			return ErrWorkspaceZipTooBig
		}
		seenZipNames[zipName] = true

		f, err := w.root.Open(relPath)
		if err != nil {
			return err
		}
		defer f.Close()

		hdr := &zip.FileHeader{
			Name:     zipName,
			Method:   zip.Deflate,
			Modified: info.ModTime().UTC(),
		}
		hdr.SetMode(info.Mode().Perm())
		entryW, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = io.Copy(entryW, io.LimitReader(f, MaxWorkspaceZipBytes))
		return err
	}

	for _, raw := range paths {
		displayPath, relPath, err := NormalizeWorkspacePath(raw)
		if err != nil {
			return err
		}
		zipBase := ""
		if displayPath != "/" {
			zipBase = path.Base(relPath)
		}
		if err := addRel(relPath, zipBase); err != nil {
			return err
		}
	}

	return zw.Close()
}

// ExtractArchive safely extracts a .zip or .tar.gz/.tgz file located inside /workspace into targetDir.
func (w *LocalWorkspaceFS) ExtractArchive(archivePath, targetDir string, opts ExtractOptions) (ExtractResult, error) {
	displayArch, relArch, err := NormalizeWorkspacePath(archivePath)
	if err != nil {
		return ExtractResult{}, err
	}
	if displayArch == "/" {
		return ExtractResult{}, ErrWorkspaceNotFile
	}
	if strings.TrimSpace(targetDir) == "" {
		targetDir = path.Dir(displayArch)
	}
	displayTarget, relTarget, err := NormalizeWorkspacePath(targetDir)
	if err != nil {
		return ExtractResult{}, err
	}

	lower := strings.ToLower(relArch)
	isZip := strings.HasSuffix(lower, ".zip")
	isTarGz := strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz")
	if !isZip && !isTarGz {
		return ExtractResult{}, ErrUnsupportedArchive
	}

	info, err := w.root.Lstat(relArch)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ExtractResult{}, ErrWorkspaceNotFound
		}
		return ExtractResult{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ExtractResult{}, ErrWorkspaceSymlink
	}
	if !info.Mode().IsRegular() {
		return ExtractResult{}, ErrWorkspaceNotFile
	}

	if relTarget != "." {
		if _, err := w.ensureDirRel(relTarget); err != nil {
			return ExtractResult{}, err
		}
	}

	policy := opts.Conflict
	if policy == "" {
		policy = ConflictRename
	}
	maxExtract := opts.MaxExtractBytes
	if maxExtract <= 0 {
		maxExtract = DefaultMaxExtractBytes
	}
	quotaEnabled := opts.EnforceQuota
	remainingQuota := opts.RemainingQuotaBytes
	if quotaEnabled && remainingQuota < 0 {
		return ExtractResult{}, ErrWorkspaceQuotaExceed
	}

	f, err := w.root.Open(relArch)
	if err != nil {
		return ExtractResult{}, err
	}
	defer f.Close()

	res := ExtractResult{TargetDir: displayTarget}

	joinTarget := func(cleanEntry string) string {
		if displayTarget == "/" {
			return "/" + cleanEntry
		}
		return displayTarget + "/" + cleanEntry
	}

	if isZip {
		zr, err := zip.NewReader(f, info.Size())
		if err != nil {
			return ExtractResult{}, fmt.Errorf("%w: %v", ErrInvalidArchive, err)
		}
		if len(zr.File) > MaxImportEntries {
			return ExtractResult{}, fmt.Errorf("%w: too many archive entries", ErrInvalidArchive)
		}
		var totalUncompressed int64
		for _, zf := range zr.File {
			if zf.Mode()&os.ModeSymlink != 0 {
				return ExtractResult{}, fmt.Errorf("%w: symlinks in archives are not allowed", ErrInvalidArchive)
			}
			cleanRel, cleanErr := sanitizeArchiveEntryName(zf.Name)
			if cleanErr != nil {
				return ExtractResult{}, cleanErr
			}
			if cleanRel == "" {
				continue
			}
			if zf.FileInfo().IsDir() {
				dirDest := cleanRel
				if relTarget != "." {
					dirDest = relTarget + "/" + cleanRel
				}
				created, mkErr := w.ensureDirRel(dirDest)
				if mkErr != nil {
					return ExtractResult{}, mkErr
				}
				res.DirsCreated += created
				continue
			}
			rc, openErr := zf.Open()
			if openErr != nil {
				return ExtractResult{}, openErr
			}
			budget := maxExtract - totalUncompressed
			if budget <= 0 {
				// Prevent MaxFileBytes=0 from falling back to SaveFile's 256 MiB default:
				// only zero-byte entries are allowed once the extraction budget is exhausted.
				var probe [1]byte
				nProbe, probeErr := rc.Read(probe[:])
				_ = rc.Close()
				if nProbe > 0 || (probeErr != nil && !errors.Is(probeErr, io.EOF)) {
					return ExtractResult{}, fmt.Errorf("%w: archive exceeds max extract size", ErrInvalidArchive)
				}
				saved, saveErr := w.SaveFile(joinTarget(cleanRel), strings.NewReader(""), SaveFileOptions{
					Conflict:            policy,
					MaxFileBytes:        1,
					EnforceQuota:        quotaEnabled,
					RemainingQuotaBytes: remainingQuota,
				})
				if saveErr != nil {
					return ExtractResult{}, saveErr
				}
				res.FilesExtracted++
				res.BytesExtracted += saved.Size
				continue
			}
			saveOpts := SaveFileOptions{
				Conflict:            policy,
				MaxFileBytes:        budget,
				EnforceQuota:        quotaEnabled,
				RemainingQuotaBytes: remainingQuota,
			}
			saved, saveErr := w.SaveFile(joinTarget(cleanRel), rc, saveOpts)
			_ = rc.Close()
			if saveErr != nil {
				return ExtractResult{}, saveErr
			}
			totalUncompressed += saved.Size
			if quotaEnabled {
				remainingQuota -= saved.Size - saved.ReplacedSize
				if remainingQuota < 0 {
					remainingQuota = 0
				}
			}
			res.FilesExtracted++
			res.BytesExtracted += saved.Size
		}
		return res, nil
	}

	// .tar.gz / .tgz extraction reusing WalkTarGz security checks.
	maxBudget := maxExtract
	if quotaEnabled && remainingQuota < maxBudget {
		maxBudget = remainingQuota
	}
	err = WalkTarGz(f, maxBudget, func(cleanRel string, hdr *tar.Header, r io.Reader) error {
		if cleanRel == "" {
			return nil
		}
		if hdr.Typeflag == tar.TypeDir {
			dirDest := cleanRel
			if relTarget != "." {
				dirDest = relTarget + "/" + cleanRel
			}
			created, mkErr := w.ensureDirRel(dirDest)
			if mkErr != nil {
				return mkErr
			}
			res.DirsCreated += created
			return nil
		}
		saveOpts := SaveFileOptions{
			Conflict:            policy,
			MaxFileBytes:        maxExtract,
			EnforceQuota:        quotaEnabled,
			RemainingQuotaBytes: remainingQuota,
		}
		saved, saveErr := w.SaveFile(joinTarget(cleanRel), r, saveOpts)
		if saveErr != nil {
			return saveErr
		}
		if quotaEnabled {
			remainingQuota -= saved.Size - saved.ReplacedSize
			if remainingQuota < 0 {
				remainingQuota = 0
			}
		}
		res.FilesExtracted++
		res.BytesExtracted += saved.Size
		return nil
	})
	if err != nil {
		return ExtractResult{}, err
	}
	return res, nil
}

func sanitizeArchiveEntryName(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("%w: illegal archive entry %q", ErrInvalidArchive, raw)
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("%w: absolute archive path %q not allowed", ErrInvalidArchive, raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal in archive entry %q", ErrInvalidArchive, raw)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: invalid archive entry %q", ErrInvalidArchive, raw)
	}
	return cleaned, nil
}

// Rename moves or renames an entry inside /workspace, refusing to clobber existing entries or touch protected roots.
func (w *LocalWorkspaceFS) Rename(fromPath, toPath string) (string, error) {
	fromDisplay, fromRel, err := NormalizeWorkspacePath(fromPath)
	if err != nil {
		return "", err
	}
	toDisplay, toRel, err := NormalizeWorkspacePath(toPath)
	if err != nil {
		return "", err
	}
	if isProtectedWorkspacePath(fromDisplay) || isProtectedWorkspacePath(toDisplay) {
		return "", ErrWorkspaceProtected
	}
	if fromDisplay == toDisplay {
		return toDisplay, nil
	}
	if strings.HasPrefix(toDisplay, fromDisplay+"/") {
		return "", fmt.Errorf("%w: cannot move directory into itself", ErrInvalidWorkspacePath)
	}

	if _, err := w.root.Lstat(fromRel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", ErrWorkspaceNotFound
		}
		return "", err
	}
	if _, err := w.root.Lstat(toRel); err == nil {
		return "", ErrWorkspaceConflict
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	if parent := path.Dir(toRel); parent != "." {
		if _, err := w.ensureDirRel(parent); err != nil {
			return "", err
		}
	}
	if err := w.root.Rename(fromRel, toRel); err != nil {
		return "", err
	}
	return toDisplay, nil
}

// Delete permanently removes one or more files or directories inside /workspace.
// Protected paths ("/" and "/default") are always rejected.
func (w *LocalWorkspaceFS) Delete(paths []string) (int, error) {
	if len(paths) == 0 {
		return 0, fmt.Errorf("%w: at least one path is required", ErrInvalidWorkspacePath)
	}
	rels := make([]string, 0, len(paths))
	for _, raw := range paths {
		displayPath, relPath, err := NormalizeWorkspacePath(raw)
		if err != nil {
			return 0, err
		}
		if isProtectedWorkspacePath(displayPath) {
			return 0, ErrWorkspaceProtected
		}
		rels = append(rels, relPath)
	}

	deleted := 0
	for _, rel := range rels {
		if _, err := w.root.Lstat(rel); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := w.root.RemoveAll(rel); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}
