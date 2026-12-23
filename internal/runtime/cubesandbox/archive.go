package cubesandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
)

// ErrInvalidArchive indicates a user-supplied $DSH_HOME archive failed security or format validation.
var ErrInvalidArchive = runtime.ErrInvalidArchive

const maxImportEntries = 50000

// validateAndBufferTarGz validates a Desktop-compatible .dsh tar.gz stream on the control plane
// (rejecting symlinks, hardlinks, device nodes, path traversal, excessive entries, and zip bombs)
// and returns the raw verified archive bytes ready for upload into the guest MicroVM.
func validateAndBufferTarGz(src io.Reader, maxUncompressedBytes int64) ([]byte, error) {
	if maxUncompressedBytes <= 0 {
		maxUncompressedBytes = 512 * 1024 * 1024
	}
	// Cap compressed archive read as well to avoid unbounded memory buffering before decompression.
	rawBytes, err := io.ReadAll(io.LimitReader(src, maxUncompressedBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read archive: %v", ErrInvalidArchive, err)
	}
	if int64(len(rawBytes)) > maxUncompressedBytes {
		return nil, fmt.Errorf("%w: archive exceeds size limit", ErrInvalidArchive)
	}

	gz, err := gzip.NewReader(bytes.NewReader(rawBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gzip stream: %v", ErrInvalidArchive, err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var totalBytes int64
	entryCount := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: invalid tar stream: %v", ErrInvalidArchive, err)
		}
		entryCount++
		if entryCount > maxImportEntries {
			return nil, fmt.Errorf("%w: archive exceeds maximum entry count (%d)", ErrInvalidArchive, maxImportEntries)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			return nil, fmt.Errorf("%w: unsupported archive entry type %d for %q", ErrInvalidArchive, hdr.Typeflag, hdr.Name)
		}
		clean := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if clean == "." || clean == "" {
			continue
		}
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%w: illegal path %q", ErrInvalidArchive, hdr.Name)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Size < 0 || hdr.Size > maxUncompressedBytes-totalBytes {
			return nil, fmt.Errorf("%w: uncompressed size exceeds limit", ErrInvalidArchive)
		}
		n, copyErr := io.Copy(io.Discard, io.LimitReader(tr, maxUncompressedBytes-totalBytes+1))
		if copyErr != nil {
			return nil, fmt.Errorf("%w: read entry %q: %v", ErrInvalidArchive, hdr.Name, copyErr)
		}
		totalBytes += n
		if totalBytes > maxUncompressedBytes {
			return nil, fmt.Errorf("%w: uncompressed size exceeds limit", ErrInvalidArchive)
		}
	}
	return rawBytes, nil
}

func writeEmptyTarGz(dst io.Writer) error {
	gz := gzip.NewWriter(dst)
	tw := tar.NewWriter(gz)
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return err
	}
	return gz.Close()
}
