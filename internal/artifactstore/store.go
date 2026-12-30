package artifactstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// DefaultMaxArtifactBytes caps a single promoted artifact file when Options.MaxArtifactBytes <= 0 (256 MiB).
const DefaultMaxArtifactBytes int64 = 256 << 20

var (
	ErrInvalidArtifactPath   = errors.New("artifactstore: invalid sandbox artifact path (must be under /artifacts/)")
	ErrArtifactNotFound      = errors.New("artifactstore: artifact not found")
	ErrArtifactForbidden     = errors.New("artifactstore: cross-tenant artifact access forbidden")
	ErrArtifactSymlink       = errors.New("artifactstore: symlinks are forbidden in /artifacts promotion")
	ErrArtifactNotRegular    = errors.New("artifactstore: artifact target is not a regular file")
	ErrArtifactTooLarge      = errors.New("artifactstore: artifact exceeds maximum single-file size")
	ErrArtifactQuotaExceeded = errors.New("artifactstore: promotion exceeds tenant disk quota")
)

// ArtifactSourceInfo describes an unfollowed file candidate inside a sandbox's /artifacts directory.
type ArtifactSourceInfo struct {
	Size      int64
	IsSymlink bool
	IsDir     bool
	IsRegular bool
}

// ArtifactSource abstracts confined, non-symlink-following reads from a sandbox's /artifacts tree.
type ArtifactSource interface {
	StatNoFollow(ctx context.Context, relPath string) (ArtifactSourceInfo, error)
	OpenNoFollow(ctx context.Context, relPath string) (io.ReadCloser, error)
}

// FuncArtifactSource adapts backend closures into an ArtifactSource (used by remote MicroVM backends).
type FuncArtifactSource struct {
	StatFn func(ctx context.Context, relPath string) (ArtifactSourceInfo, error)
	OpenFn func(ctx context.Context, relPath string) (io.ReadCloser, error)
}

func (f FuncArtifactSource) StatNoFollow(ctx context.Context, relPath string) (ArtifactSourceInfo, error) {
	return f.StatFn(ctx, relPath)
}

func (f FuncArtifactSource) OpenNoFollow(ctx context.Context, relPath string) (io.ReadCloser, error) {
	return f.OpenFn(ctx, relPath)
}

// HostDirSource implements ArtifactSource over a host-backed sandbox /artifacts directory using os.OpenRoot + O_NOFOLLOW.
type HostDirSource struct {
	root *os.Root
}

// NewHostDirSource opens a kernel-confined os.Root over hostArtifactsDir after verifying hostArtifactsDir itself is not a symlink.
func NewHostDirSource(hostArtifactsDir string) (*HostDirSource, error) {
	info, err := os.Lstat(hostArtifactsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrArtifactNotFound
		}
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, ErrArtifactSymlink
	}
	if !info.IsDir() {
		return nil, ErrArtifactNotRegular
	}
	root, err := os.OpenRoot(hostArtifactsDir)
	if err != nil {
		return nil, err
	}
	return &HostDirSource{root: root}, nil
}

// Close releases the underlying os.Root file descriptor.
func (h *HostDirSource) Close() error {
	if h == nil || h.root == nil {
		return nil
	}
	return h.root.Close()
}

// StatNoFollow inspects every prefix component of relPath with Lstat so symlinked intermediate directories
// and symlinked leaf targets are both caught immediately without following links.
func (h *HostDirSource) StatNoFollow(_ context.Context, relPath string) (ArtifactSourceInfo, error) {
	parts := strings.Split(strings.Trim(relPath, "/"), "/")
	cur := ""
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return ArtifactSourceInfo{}, ErrInvalidArtifactPath
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		info, err := h.root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ArtifactSourceInfo{}, ErrArtifactNotFound
			}
			return ArtifactSourceInfo{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ArtifactSourceInfo{IsSymlink: true}, nil
		}
		isLast := i == len(parts)-1
		if !isLast && !info.IsDir() {
			return ArtifactSourceInfo{}, ErrArtifactNotFound
		}
		if isLast {
			return ArtifactSourceInfo{
				Size:      info.Size(),
				IsSymlink: false,
				IsDir:     info.IsDir(),
				IsRegular: info.Mode().IsRegular(),
			}, nil
		}
	}
	return ArtifactSourceInfo{}, ErrInvalidArtifactPath
}

// OpenNoFollow verifies relPath via StatNoFollow and opens the target with O_NOFOLLOW, checking f.Stat().Mode().IsRegular().
func (h *HostDirSource) OpenNoFollow(ctx context.Context, relPath string) (io.ReadCloser, error) {
	info, err := h.StatNoFollow(ctx, relPath)
	if err != nil {
		return nil, err
	}
	if info.IsSymlink {
		return nil, ErrArtifactSymlink
	}
	if info.IsDir || !info.IsRegular {
		return nil, ErrArtifactNotRegular
	}
	f, err := h.root.OpenFile(relPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, ErrArtifactSymlink
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrArtifactNotFound
		}
		return nil, err
	}
	fi, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, statErr
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, ErrArtifactNotRegular
	}
	return f, nil
}

// QuotaUsageFunc returns a tenant's non-artifact disk usage (workspaces/home) and configured DiskQuotaBytes (0 = unlimited).
type QuotaUsageFunc func(ctx context.Context, tenantID string) (otherUsedBytes, quotaBytes int64, err error)

// Options configures an out-of-sandbox ArtifactStore.
type Options struct {
	DataDir               string
	Store                 *store.Store
	DefaultDiskQuotaBytes int64
	MaxArtifactBytes      int64
	QuotaUsage            QuotaUsageFunc
}

// PromoteRequest matches POST /internal/sandbox/v1/artifacts/promote request fields (PROJECT.md § 2).
type PromoteRequest struct {
	LeaseID     string `json:"leaseId"`
	TenantID    string `json:"tenantId"`
	SessionID   string `json:"sessionId"`
	SandboxID   string `json:"-"`
	SandboxPath string `json:"sandboxPath"`
	MimeType    string `json:"mimeType,omitempty"`
}

// PromoteResponse matches POST /internal/sandbox/v1/artifacts/promote response fields verbatim (PROJECT.md § 2).
type PromoteResponse struct {
	ArtifactID   string `json:"artifactId"`
	TenantID     string `json:"tenantId"`
	SessionID    string `json:"sessionId"`
	Filename     string `json:"filename"`
	MimeType     string `json:"mimeType"`
	SizeBytes    int64  `json:"sizeBytes"`
	SHA256       string `json:"sha256"`
	DownloadPath string `json:"downloadPath"`
}

// Store validates and promotes sandbox /artifacts outputs into immutable host blobs + SQLite metadata,
// and serves sleep-safe downloads without waking sleeping/destroyed sandboxes.
type Store struct {
	dataDir               string
	store                 *store.Store
	defaultDiskQuotaBytes int64
	maxArtifactBytes      int64
	quotaUsage            QuotaUsageFunc

	locksMu     sync.Mutex
	tenantLocks map[string]*sync.Mutex
}

// New constructs an ArtifactStore rooted at opts.DataDir.
func New(opts Options) (*Store, error) {
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		return nil, errors.New("artifactstore: DataDir is required")
	}
	if opts.Store == nil {
		return nil, errors.New("artifactstore: SQLite Store is required")
	}
	maxBytes := opts.MaxArtifactBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxArtifactBytes
	}
	artifactsRoot := filepath.Join(dataDir, "artifacts")
	if err := os.MkdirAll(artifactsRoot, 0o700); err != nil {
		return nil, fmt.Errorf("artifactstore: create artifacts dir: %w", err)
	}
	_ = os.Chmod(artifactsRoot, 0o700)

	s := &Store{
		dataDir:               dataDir,
		store:                 opts.Store,
		defaultDiskQuotaBytes: opts.DefaultDiskQuotaBytes,
		maxArtifactBytes:      maxBytes,
		quotaUsage:            opts.QuotaUsage,
		tenantLocks:           make(map[string]*sync.Mutex),
	}
	return s, nil
}

func (s *Store) lockTenant(tenantID string) func() {
	s.locksMu.Lock()
	mu, ok := s.tenantLocks[tenantID]
	if !ok {
		mu = &sync.Mutex{}
		s.tenantLocks[tenantID] = mu
	}
	s.locksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// LockTenantQuota acquires the per-tenant disk-quota serialization mutex shared by Promote and remote FS writes,
// preventing concurrent write/promote requests from racing past DiskQuotaBytes.
func (s *Store) LockTenantQuota(tenantID string) func() {
	if s == nil {
		return func() {}
	}
	return s.lockTenant(tenantID)
}

func hasEncodedTraversalOrSeparator(seg string) bool {
	lower := strings.ToLower(seg)
	if lower == "." || lower == ".." ||
		lower == "%2e" || lower == "%2e%2e" || lower == ".%2e" || lower == "%2e." ||
		strings.Contains(lower, "%252e") || strings.Contains(lower, "%2f") ||
		strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") {
		return true
	}
	cur := seg
	for i := 0; i < 3; i++ {
		if !strings.Contains(cur, "%") {
			break
		}
		unescaped, err := url.PathUnescape(cur)
		if err != nil {
			break
		}
		if unescaped == "." || unescaped == ".." ||
			strings.Contains(unescaped, "/") || strings.Contains(unescaped, "\\") ||
			strings.ContainsRune(unescaped, 0) {
			return true
		}
		if unescaped == cur {
			break
		}
		cur = unescaped
	}
	return false
}

// NormalizeArtifactSandboxPath validates that raw is strictly a clean POSIX file path under /artifacts/.
func NormalizeArtifactSandboxPath(raw string) (cleanSandboxPath, relPath, filename string, err error) {
	if !utf8.ValidString(raw) {
		return "", "", "", fmt.Errorf("%w: invalid UTF-8", ErrInvalidArtifactPath)
	}
	for _, r := range raw {
		if r == 0 || r == '\\' || r < 0x20 {
			return "", "", "", fmt.Errorf("%w: illegal character in path", ErrInvalidArtifactPath)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > 4096 {
		return "", "", "", ErrInvalidArtifactPath
	}
	if !strings.HasPrefix(trimmed, "/artifacts/") {
		return "", "", "", ErrInvalidArtifactPath
	}
	rest := strings.TrimPrefix(trimmed, "/artifacts/")
	if rest == "" {
		return "", "", "", ErrInvalidArtifactPath
	}
	var cleanParts []string
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" {
			continue
		}
		if len(seg) > 255 || hasEncodedTraversalOrSeparator(seg) {
			return "", "", "", ErrInvalidArtifactPath
		}
		cleanParts = append(cleanParts, seg)
	}
	if len(cleanParts) == 0 {
		return "", "", "", ErrInvalidArtifactPath
	}
	rel := strings.Join(cleanParts, "/")
	cleaned := path.Clean("/artifacts/" + rel)
	if !strings.HasPrefix(cleaned, "/artifacts/") || cleaned == "/artifacts" {
		return "", "", "", ErrInvalidArtifactPath
	}
	base := path.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == "artifacts" || hasEncodedTraversalOrSeparator(base) {
		return "", "", "", ErrInvalidArtifactPath
	}
	return cleaned, rel, base, nil
}

// QuotaSnapshot computes total tenant disk usage (non-artifact dirs + active/paused sandbox ephemeral dirs + promoted artifacts)
// and remaining quota.
func (s *Store) QuotaSnapshot(ctx context.Context, tenantID string) (usedBytes, quotaBytes, remainingBytes int64, enforce bool, err error) {
	return s.quotaSnapshotInternal(ctx, tenantID, "", "")
}

func (s *Store) quotaSnapshotInternal(ctx context.Context, tenantID, excludeSandboxID, excludeSandboxPath string) (usedBytes, quotaBytes, remainingBytes int64, enforce bool, err error) {
	var otherUsed, quota int64
	if s.quotaUsage != nil {
		otherUsed, quota, err = s.quotaUsage(ctx, tenantID)
	} else {
		otherUsed, quota, err = s.defaultQuotaUsageExcluding(ctx, tenantID, excludeSandboxID, excludeSandboxPath)
	}
	if err != nil {
		return 0, 0, 0, false, err
	}
	artBytes, _, err := s.store.SumTenantArtifactBytes(ctx, tenantID)
	if err != nil {
		return 0, 0, 0, false, err
	}
	used := otherUsed + artBytes
	if quota <= 0 {
		return used, 0, 0, false, nil
	}
	rem := quota - used
	return used, quota, rem, true, nil
}

func (s *Store) defaultQuotaUsage(ctx context.Context, tenantID string) (int64, int64, error) {
	return s.defaultQuotaUsageExcluding(ctx, tenantID, "", "")
}

func (s *Store) defaultQuotaUsageExcluding(ctx context.Context, tenantID, excludeSandboxID, excludeSandboxPath string) (int64, int64, error) {
	quotaBytes := s.defaultDiskQuotaBytes
	if rec, err := s.store.GetTenant(ctx, tenantID); err == nil {
		quotaBytes = rec.DiskQuotaBytes
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, err
	}

	tenantRoot := filepath.Join(s.dataDir, "tenants", tenantID)
	var nonWorkspaceBytes int64
	if entries, rErr := os.ReadDir(tenantRoot); rErr == nil {
		for _, de := range entries {
			if de.Type()&os.ModeSymlink != 0 || de.Name() == "workspaces" {
				continue
			}
			p := filepath.Join(tenantRoot, de.Name())
			if de.IsDir() {
				nonWorkspaceBytes += walkRegularFileBytesNoSymlinks(p)
			} else if de.Type().IsRegular() {
				if fi, iErr := de.Info(); iErr == nil && fi.Mode().IsRegular() {
					nonWorkspaceBytes += fi.Size()
				}
			}
		}
	}
	workspaceBytes := walkRegularFileBytesNoSymlinks(filepath.Join(tenantRoot, "workspaces"))

	// Also account for active/paused sandboxes tainted to tenantID:
	// - <DataDir>/sandboxes/<sandboxId>/{tmp,home}
	// - unpromoted files in <DataDir>/sandboxes/<sandboxId>/artifacts (avoiding double-counting already-promoted blobs)
	// - active warm-slot container <DataDir>/sandboxes/<sandboxId>/workspace-slot (taking max with host workspaces to avoid double-counting)
	var sandboxEphemeralBytes int64
	var activeSlotWorkspaceBytes int64
	hasActiveWarmSlot := false

	if sandboxes, lErr := s.store.ListSandboxes(ctx, ""); lErr == nil && len(sandboxes) > 0 {
		var promotedSet map[promotedArtifactKey]struct{}
		loadedPromoted := false

		for _, sbx := range sandboxes {
			if sbx.TaintedTenantID != tenantID || sbx.State == store.SandboxStateDestroyed {
				continue
			}
			sbxDir := filepath.Join(s.dataDir, "sandboxes", sbx.SandboxID)
			sandboxEphemeralBytes += walkRegularFileBytesNoSymlinks(filepath.Join(sbxDir, "tmp"))
			sandboxEphemeralBytes += walkRegularFileBytesNoSymlinks(filepath.Join(sbxDir, "home"))

			// Count unpromoted regular files in sandbox /artifacts.
			artRoot := filepath.Join(sbxDir, "artifacts")
			if fi, aErr := os.Lstat(artRoot); aErr == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
				if !loadedPromoted {
					loadedPromoted = true
					promotedSet = make(map[promotedArtifactKey]struct{})
					if arts, pErr := s.store.ListArtifactsByTenant(ctx, tenantID, ""); pErr == nil {
						for _, a := range arts {
							if a.SandboxID != "" && a.SandboxPath != "" {
								promotedSet[promotedArtifactKey{sandboxID: a.SandboxID, sandboxPath: a.SandboxPath}] = struct{}{}
							}
						}
					}
				}
				sandboxEphemeralBytes += walkSandboxUnpromotedArtifacts(artRoot, sbx.SandboxID, excludeSandboxID, excludeSandboxPath, promotedSet)
			}

			if sbx.State == store.SandboxStateActive && (sbx.Backend == "docker" || sbx.Backend == "podman") {
				slotDir := filepath.Join(sbxDir, "workspace-slot")
				if fi, sErr := os.Lstat(slotDir); sErr == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
					hasActiveWarmSlot = true
					activeSlotWorkspaceBytes += walkRegularFileBytesNoSymlinks(slotDir)
				}
			}
		}
	}

	if hasActiveWarmSlot && activeSlotWorkspaceBytes > workspaceBytes {
		workspaceBytes = activeSlotWorkspaceBytes
	}

	usedBytes := nonWorkspaceBytes + workspaceBytes + sandboxEphemeralBytes
	return usedBytes, quotaBytes, nil
}

type promotedArtifactKey struct {
	sandboxID   string
	sandboxPath string
}

func isInternalEphemeralTempName(name string) bool {
	return strings.HasPrefix(name, ".dsh_ep_") ||
		strings.HasPrefix(name, ".dsh_pgid_") ||
		strings.HasPrefix(name, ".dsh_fs_tmp_") ||
		strings.HasPrefix(name, ".harness-upload-")
}

func walkSandboxUnpromotedArtifacts(
	artRoot, sandboxID, excludeSandboxID, excludeSandboxPath string,
	promotedSet map[promotedArtifactKey]struct{},
) int64 {
	var total int64
	_ = filepath.WalkDir(artRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if isInternalEphemeralTempName(d.Name()) {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, rErr := filepath.Rel(artRoot, p)
		if rErr != nil || rel == "." {
			return nil
		}
		sbxVirtualPath := "/artifacts/" + filepath.ToSlash(rel)
		if sandboxID == excludeSandboxID && sbxVirtualPath == excludeSandboxPath {
			return nil
		}
		if _, alreadyPromoted := promotedSet[promotedArtifactKey{sandboxID: sandboxID, sandboxPath: sbxVirtualPath}]; alreadyPromoted {
			return nil
		}
		if fi, statErr := d.Info(); statErr == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func walkRegularFileBytesNoSymlinks(rootDir string) int64 {
	info, err := os.Lstat(rootDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0
	}
	var total int64
	_ = filepath.WalkDir(rootDir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || isInternalEphemeralTempName(d.Name()) {
			return nil
		}
		if d.Type().IsRegular() {
			if fi, statErr := d.Info(); statErr == nil && fi.Mode().IsRegular() {
				total += fi.Size()
			}
		}
		return nil
	})
	return total
}

func (s *Store) ensureTenantArtifactDir(tenantID string) (string, error) {
	artifactsRoot := filepath.Join(s.dataDir, "artifacts")
	if err := os.MkdirAll(artifactsRoot, 0o700); err != nil {
		return "", err
	}
	rootInfo, err := os.Lstat(artifactsRoot)
	if err != nil {
		return "", err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", errors.New("artifactstore: artifacts root must be a real directory")
	}

	tenantDir := filepath.Join(artifactsRoot, tenantID)
	if info, err := os.Lstat(tenantDir); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(tenantDir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", mkErr
		}
	} else if err != nil {
		return "", err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", ErrArtifactSymlink
	}
	_ = os.Chmod(tenantDir, 0o700)
	return tenantDir, nil
}

func mintArtifactID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "art_" + hex.EncodeToString(raw[:]), nil
}

func resolveArtifactMimeType(explicitMime, filename string, sniffSample []byte) string {
	trimmed := strings.TrimSpace(explicitMime)
	if trimmed != "" {
		if parsed, _, err := mime.ParseMediaType(trimmed); err == nil && parsed != "" && !strings.ContainsAny(parsed, "\r\n") {
			return parsed
		}
	}
	ext := strings.ToLower(path.Ext(filename))
	switch ext {
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".json":
		return "application/json"
	case ".csv":
		return "text/csv"
	case ".txt", ".md", ".log":
		return "text/plain; charset=utf-8"
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".zip":
		return "application/zip"
	}
	if ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			return byExt
		}
	}
	if len(sniffSample) > 0 {
		return http.DetectContentType(sniffSample)
	}
	return "application/octet-stream"
}

// Promote validates a candidate file under /artifacts inside a sandbox, enforces anti-symlink, anti-traversal,
// max file size, and tenant DiskQuotaBytes rules, deduplicates idempotently per (tenantId, sandboxId, sandboxPath, sha256),
// and persists an immutable blob under <DataDir>/artifacts/<tenantId>/<artifactId> + SQLite metadata.
func (s *Store) Promote(ctx context.Context, req PromoteRequest, src ArtifactSource) (PromoteResponse, error) {
	if src == nil {
		return PromoteResponse{}, errors.New("artifactstore: ArtifactSource is required")
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return PromoteResponse{}, fmt.Errorf("%w: %v", ErrInvalidArtifactPath, err)
	}
	cleanSandboxPath, relPath, filename, err := NormalizeArtifactSandboxPath(req.SandboxPath)
	if err != nil {
		return PromoteResponse{}, err
	}

	unlock := s.lockTenant(tenantID)
	defer unlock()

	info, err := src.StatNoFollow(ctx, relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrArtifactNotFound) {
			return PromoteResponse{}, ErrArtifactNotFound
		}
		if errors.Is(err, ErrArtifactSymlink) {
			return PromoteResponse{}, ErrArtifactSymlink
		}
		if errors.Is(err, ErrInvalidArtifactPath) {
			return PromoteResponse{}, ErrInvalidArtifactPath
		}
		return PromoteResponse{}, err
	}
	if info.IsSymlink {
		return PromoteResponse{}, ErrArtifactSymlink
	}
	if info.IsDir || !info.IsRegular {
		return PromoteResponse{}, ErrArtifactNotRegular
	}
	if info.Size > s.maxArtifactBytes {
		return PromoteResponse{}, ErrArtifactTooLarge
	}

	_, _, remainingQuota, enforceQuota, err := s.quotaSnapshotInternal(ctx, tenantID, strings.TrimSpace(req.SandboxID), cleanSandboxPath)
	if err != nil {
		return PromoteResponse{}, err
	}
	if enforceQuota && (remainingQuota < 0 || info.Size > remainingQuota) {
		return PromoteResponse{}, ErrArtifactQuotaExceeded
	}

	tenantDir, err := s.ensureTenantArtifactDir(tenantID)
	if err != nil {
		return PromoteResponse{}, err
	}
	tenantRoot, err := os.OpenRoot(tenantDir)
	if err != nil {
		return PromoteResponse{}, err
	}
	defer tenantRoot.Close()

	artifactID, err := mintArtifactID()
	if err != nil {
		return PromoteResponse{}, err
	}

	rc, err := src.OpenNoFollow(ctx, relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PromoteResponse{}, ErrArtifactNotFound
		}
		return PromoteResponse{}, err
	}
	defer rc.Close()

	tmpName := ".tmp-" + artifactID
	tmpFile, err := tenantRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return PromoteResponse{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tmpFile.Close()
			_ = tenantRoot.Remove(tmpName)
		}
	}()

	hardLimit := s.maxArtifactBytes
	quotaIsTighter := false
	if enforceQuota && remainingQuota < hardLimit {
		hardLimit = remainingQuota
		quotaIsTighter = true
	}

	hasher := sha256.New()
	var sniffBuf [512]byte
	sniffN := 0

	buf := make([]byte, 32*1024)
	limited := io.LimitReader(rc, hardLimit+1)
	var written int64
	for {
		n, readErr := limited.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			written += int64(n)
			if written > hardLimit {
				if quotaIsTighter || (enforceQuota && written > remainingQuota) {
					return PromoteResponse{}, ErrArtifactQuotaExceeded
				}
				return PromoteResponse{}, ErrArtifactTooLarge
			}
			_, _ = hasher.Write(chunk)
			if sniffN < len(sniffBuf) {
				copied := copy(sniffBuf[sniffN:], chunk)
				sniffN += copied
			}
			if _, wErr := tmpFile.Write(chunk); wErr != nil {
				return PromoteResponse{}, wErr
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return PromoteResponse{}, readErr
		}
	}

	if err := tmpFile.Close(); err != nil {
		return PromoteResponse{}, err
	}

	shaHex := hex.EncodeToString(hasher.Sum(nil))
	sessionID := strings.TrimSpace(req.SessionID)
	sandboxID := strings.TrimSpace(req.SandboxID)

	// Idempotent deduplication across /exec auto-promotion and explicit POST /internal/sandbox/v1/artifacts/promote:
	// if the exact same (tenantID, sandboxID, cleanSandboxPath, sha256) already exists and its blob is present,
	// discard the staged temp file without charging duplicate disk usage and return the existing record.
	if sandboxID != "" {
		if existing, findErr := s.store.FindArtifactBySandboxHash(ctx, tenantID, sandboxID, cleanSandboxPath, shaHex); findErr == nil {
			if blobInfo, statErr := tenantRoot.Lstat(existing.ArtifactID); statErr == nil && blobInfo.Mode().IsRegular() {
				_ = tenantRoot.Remove(tmpName)
				return recordToPromoteResponse(existing), nil
			}
		}
	}

	if err := tenantRoot.Rename(tmpName, artifactID); err != nil {
		return PromoteResponse{}, err
	}
	committed = true

	mimeType := resolveArtifactMimeType(req.MimeType, filename, sniffBuf[:sniffN])
	savedRec, err := s.store.CreateArtifact(ctx, store.ArtifactRecord{
		ArtifactID:     artifactID,
		TenantID:       tenantID,
		SessionID:      sessionID,
		SandboxID:      sandboxID,
		LeaseID:        strings.TrimSpace(req.LeaseID),
		Filename:       filename,
		SandboxPath:    cleanSandboxPath,
		StorageRelPath: tenantID + "/" + artifactID,
		MimeType:       mimeType,
		SizeBytes:      written,
		SHA256:         shaHex,
		CreatedAt:      time.Now().UTC(),
	})
	if err != nil {
		_ = tenantRoot.Remove(artifactID)
		return PromoteResponse{}, err
	}
	return recordToPromoteResponse(savedRec), nil
}

func recordToPromoteResponse(rec store.ArtifactRecord) PromoteResponse {
	dl := rec.DownloadPath
	if dl == "" {
		dl = "/cloud-api/v1/me/artifacts/" + rec.ArtifactID
	}
	return PromoteResponse{
		ArtifactID:   rec.ArtifactID,
		TenantID:     rec.TenantID,
		SessionID:    rec.SessionID,
		Filename:     rec.Filename,
		MimeType:     rec.MimeType,
		SizeBytes:    rec.SizeBytes,
		SHA256:       rec.SHA256,
		DownloadPath: dl,
	}
}
