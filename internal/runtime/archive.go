package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	// MaxImportEntries caps the total tar headers accepted in a single archive to prevent CPU/inode DoS.
	MaxImportEntries = 50000
	// DefaultMaxUncompressedBytes is the default 512 MiB cap applied when maxUncompressedBytes <= 0.
	DefaultMaxUncompressedBytes = 512 * 1024 * 1024
)

func normalizeMaxUncompressedBytes(n int64) int64 {
	if n <= 0 {
		return DefaultMaxUncompressedBytes
	}
	return n
}

// boundedEntryReader enforces an upper bound on decompressed bytes read from one tar entry
// and records underlying stream read errors so callers can distinguish stream vs local disk failures.
type boundedEntryReader struct {
	r         io.Reader
	remaining int64
	read      int64
	eof       bool
	exceeded  bool
	readErr   error
}

func (b *boundedEntryReader) Read(p []byte) (int, error) {
	if b.exceeded {
		return 0, fmt.Errorf("%w: uncompressed size exceeds limit", ErrInvalidArchive)
	}
	if b.eof {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	left := b.remaining - b.read
	if left < math.MaxInt64 && int64(len(p)) > left+1 {
		p = p[:left+1]
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	if b.read > b.remaining {
		b.exceeded = true
		return 0, fmt.Errorf("%w: uncompressed size exceeds limit", ErrInvalidArchive)
	}
	if err == io.EOF {
		b.eof = true
	} else if err != nil {
		b.readErr = err
	}
	return n, err
}

// WalkTarGz validates a gzip-compressed tar stream against entry-count, entry-type, path-traversal,
// and uncompressed-size limits, invoking onEntry (when non-nil) for every accepted file or directory.
// Stream errors are wrapped with both ErrInvalidArchive and the underlying error (%w) so HTTP callers
// can still detect *http.MaxBytesError before falling back to ErrInvalidArchive.
func WalkTarGz(src io.Reader, maxUncompressedBytes int64, onEntry func(cleanRel string, hdr *tar.Header, r io.Reader) error) error {
	maxUncompressedBytes = normalizeMaxUncompressedBytes(maxUncompressedBytes)

	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip stream: %w", ErrInvalidArchive, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var totalBytes int64
	entryCount := 0
	seenFiles := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: invalid tar stream: %w", ErrInvalidArchive, err)
		}
		entryCount++
		if entryCount > MaxImportEntries {
			return fmt.Errorf("%w: archive exceeds maximum entry count (%d)", ErrInvalidArchive, MaxImportEntries)
		}
		// Reject symlinks, hardlinks, and device nodes to prevent container escape.
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			return fmt.Errorf("%w: unsupported archive entry type %d for %q", ErrInvalidArchive, hdr.Typeflag, hdr.Name)
		}
		if strings.ContainsRune(hdr.Name, '\x00') {
			return fmt.Errorf("%w: illegal path %q", ErrInvalidArchive, hdr.Name)
		}
		clean := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if clean == "." || clean == "" {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return fmt.Errorf("%w: illegal path %q", ErrInvalidArchive, hdr.Name)
		}
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: illegal path %q", ErrInvalidArchive, hdr.Name)
		}

		// Reject conflicting file/directory entry paths (e.g. file "foo" followed by "foo/bar",
		// or dir "bar" followed by regular file "bar") cleanly as ErrInvalidArchive.
		slashClean := filepath.ToSlash(clean)
		for parent := path.Dir(slashClean); parent != "." && parent != "/" && parent != ""; parent = path.Dir(parent) {
			if _, isFile := seenFiles[parent]; isFile {
				return fmt.Errorf("%w: conflicting entry path %q", ErrInvalidArchive, slashClean)
			}
			seenDirs[parent] = struct{}{}
		}
		if hdr.Typeflag == tar.TypeDir {
			if _, isFile := seenFiles[slashClean]; isFile {
				return fmt.Errorf("%w: conflicting entry path %q", ErrInvalidArchive, slashClean)
			}
			seenDirs[slashClean] = struct{}{}
			if onEntry != nil {
				if err := onEntry(clean, hdr, bytes.NewReader(nil)); err != nil {
					return err
				}
			}
			continue
		}
		if _, isDir := seenDirs[slashClean]; isDir {
			return fmt.Errorf("%w: conflicting entry path %q", ErrInvalidArchive, slashClean)
		}
		seenFiles[slashClean] = struct{}{}
		remaining := maxUncompressedBytes - totalBytes
		if hdr.Size < 0 || hdr.Size > remaining {
			return fmt.Errorf("%w: uncompressed size exceeds limit", ErrInvalidArchive)
		}
		er := &boundedEntryReader{
			r:         tr,
			remaining: remaining,
		}
		if onEntry != nil {
			if err := onEntry(clean, hdr, er); err != nil {
				if er.exceeded || errors.Is(err, ErrInvalidArchive) {
					return err
				}
				if er.readErr != nil && errors.Is(err, er.readErr) {
					return fmt.Errorf("%w: read entry %q: %w", ErrInvalidArchive, hdr.Name, er.readErr)
				}
				return err
			}
		}
		if !er.eof {
			if _, err := io.Copy(io.Discard, er); err != nil {
				if er.exceeded || errors.Is(err, ErrInvalidArchive) {
					return err
				}
				return fmt.Errorf("%w: read entry %q: %w", ErrInvalidArchive, hdr.Name, err)
			}
		}
		totalBytes += er.read
	}
	return nil
}

// ValidateAndBufferTarGz caps and buffers a tar.gz stream in memory, validates it with WalkTarGz,
// and returns the raw verified archive bytes.
func ValidateAndBufferTarGz(src io.Reader, maxUncompressedBytes int64) ([]byte, error) {
	maxUncompressedBytes = normalizeMaxUncompressedBytes(maxUncompressedBytes)
	readLimit := maxUncompressedBytes + 1
	if maxUncompressedBytes == math.MaxInt64 {
		readLimit = math.MaxInt64
	}
	// Cap compressed archive read as well to avoid unbounded memory buffering before decompression.
	rawBytes, err := io.ReadAll(io.LimitReader(src, readLimit))
	if err != nil {
		return nil, fmt.Errorf("%w: read archive: %w", ErrInvalidArchive, err)
	}
	if int64(len(rawBytes)) > maxUncompressedBytes {
		return nil, fmt.Errorf("%w: archive exceeds size limit", ErrInvalidArchive)
	}
	if err := WalkTarGz(bytes.NewReader(rawBytes), maxUncompressedBytes, nil); err != nil {
		return nil, err
	}
	return rawBytes, nil
}

// ensureNoSymlinkDir verifies that rootDir and every relative path segment of relDir under rootDir
// is a real directory (not a symlink or non-directory), creating missing directories with mode 0700.
func ensureNoSymlinkDir(rootDir, relDir string) error {
	fi, err := os.Lstat(rootDir)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(rootDir, 0o700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("extract destination contains symlink %q", rootDir)
	} else if !fi.IsDir() {
		return fmt.Errorf("extract destination %q is not a directory", rootDir)
	}

	if relDir == "." || relDir == "" {
		return nil
	}
	cur := rootDir
	for _, seg := range strings.Split(relDir, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0o700); err != nil {
				if !os.IsExist(err) {
					return err
				}
				fi, err = os.Lstat(cur)
				if err != nil {
					return err
				}
				if fi.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("extract destination contains symlink %q", cur)
				}
				if !fi.IsDir() {
					return fmt.Errorf("extract destination %q is not a directory", cur)
				}
			}
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("extract destination contains symlink %q", cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("extract destination %q is not a directory", cur)
		}
	}
	return nil
}

// ExtractTarGz safely extracts a validated tar.gz stream into dstDir with restrictive permissions
// (0700 directories, 0600 files), enforcing target-root containment and refusing to traverse or
// overwrite symlinks inside dstDir.
func ExtractTarGz(dstDir string, src io.Reader, maxUncompressedBytes int64) error {
	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return err
	}
	prefix := absDst
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return WalkTarGz(src, maxUncompressedBytes, func(cleanRel string, hdr *tar.Header, r io.Reader) error {
		target := filepath.Join(absDst, cleanRel)
		if !strings.HasPrefix(target, prefix) {
			return fmt.Errorf("%w: path escapes target root %q", ErrInvalidArchive, hdr.Name)
		}
		if hdr.Typeflag == tar.TypeDir {
			return ensureNoSymlinkDir(absDst, cleanRel)
		}
		if err := ensureNoSymlinkDir(absDst, filepath.Dir(cleanRel)); err != nil {
			return err
		}
		if fi, err := os.Lstat(target); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to extract over symlink %q", target)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, r)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

// ArchiveDir writes a gzip-compressed tar archive of regular files and directories under srcDir
// to dst, skipping symlinks/special files and any entries for which skip returns true.
func ArchiveDir(srcDir string, dst io.Writer, skip func(slashRel string, info os.FileInfo) bool) error {
	gz := gzip.NewWriter(dst)
	tw := tar.NewWriter(gz)

	walkErr := filepath.Walk(srcDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil || rel == "." {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if skip != nil && skip(slashRel, info) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Export only regular files and directories; skip symlinks, sockets, FIFOs, and device nodes.
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = slashRel
		if !info.Mode().IsRegular() {
			return tw.WriteHeader(hdr)
		}
		// Open regular files before writing the tar header so an unreadable first file fails
		// before flushing gzip header bytes to dst, and close immediately instead of deferring.
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			return err
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if walkErr != nil {
		// Do not close tw/gz on failure so callers with lazy response headers do not receive
		// a misleadingly valid empty gzip stream when archiving failed before writing data.
		return walkErr
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// WriteEmptyTarGz writes a valid empty gzip-compressed tar archive to dst.
func WriteEmptyTarGz(dst io.Writer) error {
	gz := gzip.NewWriter(dst)
	tw := tar.NewWriter(gz)
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return err
	}
	return gz.Close()
}
