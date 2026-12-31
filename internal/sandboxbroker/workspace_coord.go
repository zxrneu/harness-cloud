package sandboxbroker

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/runtime"
)

// WorkspaceHandle matches every method required by portal/files_api.go plus Stat(),
// transparently routing to host LocalWorkspaceFS (0 sandbox wake when none/paused/destroyed)
// or the active sandbox backend (when active).
type WorkspaceHandle interface {
	Stat(filePath string) (runtime.WorkspaceEntry, error)
	ListDir(dirPath string, showHidden bool) (string, []runtime.WorkspaceEntry, error)
	Mkdir(dirPath string) (string, error)
	SaveFile(targetPath string, src io.Reader, opts runtime.SaveFileOptions) (runtime.SaveFileResult, error)
	OpenFileForDownload(filePath string) (io.ReadCloser, runtime.WorkspaceEntry, error)
	ValidateZipPaths(paths []string) error
	WriteZip(paths []string, dst io.Writer) error
	ExtractArchive(archivePath, targetDir string, opts runtime.ExtractOptions) (runtime.ExtractResult, error)
	Rename(fromPath, toPath string) (string, error)
	Delete(paths []string) (int, error)
	Close() error
}

// ActiveSandboxFS is the backend capability surface exposed by an active sandbox for /workspace I/O.
// All relPath arguments are validated relative paths under /workspace (e.g. ".", "default", "default/a.txt").
type ActiveSandboxFS interface {
	FSStat(ctx context.Context, sandboxID, relPath string) (runtime.WorkspaceEntry, error)
	FSListDir(ctx context.Context, sandboxID, relDir string) ([]runtime.WorkspaceEntry, error)
	FSMkdir(ctx context.Context, sandboxID, relDir string) error
	FSReadFile(ctx context.Context, sandboxID, relPath string) (io.ReadCloser, runtime.WorkspaceEntry, error)
	FSWriteFile(ctx context.Context, sandboxID, relPath string, src io.Reader, maxBytes int64) (int64, error)
	FSRename(ctx context.Context, sandboxID, fromRel, toRel string) error
	FSRemoveAll(ctx context.Context, sandboxID, relPath string) error
}

// ActiveSandboxResolver is implemented by Broker to report a tenant's currently active sandbox
// without waking sleeping/paused/destroyed sandboxes.
type ActiveSandboxResolver interface {
	ResolveActiveWorkspaceBackend(tenantID string) (sandboxID string, backend ActiveSandboxFS, isActive bool)
	NotifyHostWorkspaceMutated(tenantID string)
}

type tenantWorkspaceBarrier struct {
	rwMu sync.RWMutex
}

// WorkspaceCoordinator enforces split-brain-free dual-path /workspace consistency:
//   - When a tenant's sandbox state is none/paused/destroyed, reads and writes execute directly via
//     os.OpenRoot-confined LocalWorkspaceFS with 0 sandbox wake (unlocking /files even on cubesandbox).
//   - The instant a sandbox enters Active, all operations delegate exclusively to ActiveSandboxFS.
//
// Lock ordering invariant: tenantWorkspaceBarrier.rwMu MUST always be acquired BEFORE Broker.mu.
type WorkspaceCoordinator struct {
	dataDir  string
	chownUID int
	chownGID int
	resolver ActiveSandboxResolver

	mu       sync.Mutex
	barriers map[string]*tenantWorkspaceBarrier
}

// NewWorkspaceCoordinator constructs a WorkspaceCoordinator rooted at dataDir.
func NewWorkspaceCoordinator(dataDir string, chownUID, chownGID int, resolver ActiveSandboxResolver) *WorkspaceCoordinator {
	return &WorkspaceCoordinator{
		dataDir:  dataDir,
		chownUID: chownUID,
		chownGID: chownGID,
		resolver: resolver,
		barriers: make(map[string]*tenantWorkspaceBarrier),
	}
}

func (c *WorkspaceCoordinator) barrierFor(tenantID string) *tenantWorkspaceBarrier {
	c.mu.Lock()
	b, ok := c.barriers[tenantID]
	if !ok {
		b = &tenantWorkspaceBarrier{}
		c.barriers[tenantID] = b
	}
	c.mu.Unlock()
	return b
}

// LockTransition acquires the per-tenant exclusive transition write lock outside Broker.mu
// while a sandbox transitions into or out of StateActive.
func (c *WorkspaceCoordinator) LockTransition(tenantID string) func() {
	if c == nil {
		return func() {}
	}
	b := c.barrierFor(tenantID)
	b.rwMu.Lock()
	return b.rwMu.Unlock
}

// EnsureHostWorkspaceDir ensures <DataDir>/tenants/<tenantID>/workspaces/default exists without symlinks.
func (c *WorkspaceCoordinator) EnsureHostWorkspaceDir(tenantID string) (string, error) {
	if err := auth.ValidateTenantID(tenantID); err != nil {
		return "", fmt.Errorf("%w: %v", runtime.ErrInvalidWorkspacePath, err)
	}
	tenantsRoot := filepath.Join(c.dataDir, "tenants")
	if err := os.MkdirAll(tenantsRoot, 0o700); err != nil {
		return "", err
	}
	tenantDir := filepath.Join(tenantsRoot, tenantID)
	if info, err := os.Lstat(tenantDir); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(tenantDir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", mkErr
		}
	} else if err != nil {
		return "", err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", runtime.ErrWorkspaceSymlink
	}

	wsDir := filepath.Join(tenantDir, "workspaces")
	if info, err := os.Lstat(wsDir); errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(wsDir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", mkErr
		}
	} else if err != nil {
		return "", err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", runtime.ErrWorkspaceSymlink
	}

	localFS, err := runtime.OpenLocalWorkspaceFS(wsDir, c.chownUID, c.chownGID)
	if err != nil {
		return "", err
	}
	_ = localFS.Close()
	return wsDir, nil
}

// CanUseHostFastPath returns true iff no sandbox belonging to tenantID is currently in StateActive.
func (c *WorkspaceCoordinator) CanUseHostFastPath(tenantID string) bool {
	if c == nil || c.resolver == nil {
		return true
	}
	_, _, isActive := c.resolver.ResolveActiveWorkspaceBackend(tenantID)
	return !isActive
}

// OpenFS opens a dual-path WorkspaceHandle for tenantID without waking any sleeping/destroyed sandbox.
func (c *WorkspaceCoordinator) OpenFS(ctx context.Context, tenantID string) (WorkspaceHandle, error) {
	wsDir, err := c.EnsureHostWorkspaceDir(tenantID)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return &coordinatedWorkspaceHandle{
		ctx:      ctx,
		coord:    c,
		tenantID: tenantID,
		wsDir:    wsDir,
		barrier:  c.barrierFor(tenantID),
	}, nil
}

type coordinatedWorkspaceHandle struct {
	ctx      context.Context
	coord    *WorkspaceCoordinator
	tenantID string
	wsDir    string
	barrier  *tenantWorkspaceBarrier
}

func (h *coordinatedWorkspaceHandle) Close() error { return nil }

func (h *coordinatedWorkspaceHandle) resolveTarget() (string, ActiveSandboxFS, bool) {
	if h.coord.resolver == nil {
		return "", nil, false
	}
	return h.coord.resolver.ResolveActiveWorkspaceBackend(h.tenantID)
}

func (h *coordinatedWorkspaceHandle) notifyColdMutation() {
	if h.coord.resolver != nil {
		h.coord.resolver.NotifyHostWorkspaceMutated(h.tenantID)
	}
}

func (h *coordinatedWorkspaceHandle) Stat(filePath string) (runtime.WorkspaceEntry, error) {
	h.barrier.rwMu.RLock()
	defer h.barrier.rwMu.RUnlock()

	displayPath, relPath, err := runtime.NormalizeWorkspacePath(filePath)
	if err != nil {
		return runtime.WorkspaceEntry{}, err
	}

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.stat(displayPath, relPath)
	}

	root, err := os.OpenRoot(h.wsDir)
	if err != nil {
		return runtime.WorkspaceEntry{}, err
	}
	defer root.Close()

	if relPath == "." {
		fi, sErr := os.Stat(h.wsDir)
		if sErr != nil {
			return runtime.WorkspaceEntry{}, sErr
		}
		return runtime.WorkspaceEntry{Name: "/", Path: "/", IsDir: true, ModTime: fi.ModTime().UTC()}, nil
	}
	info, err := root.Lstat(relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return runtime.WorkspaceEntry{}, runtime.ErrWorkspaceNotFound
		}
		return runtime.WorkspaceEntry{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return runtime.WorkspaceEntry{}, runtime.ErrWorkspaceSymlink
	}
	ext := ""
	if !info.IsDir() {
		ext = strings.ToLower(path.Ext(relPath))
	}
	return runtime.WorkspaceEntry{
		Name:    path.Base(relPath),
		Path:    displayPath,
		IsDir:   info.IsDir(),
		Size:    info.Size(),
		ModTime: info.ModTime().UTC(),
		Ext:     ext,
	}, nil
}

func (h *coordinatedWorkspaceHandle) ListDir(dirPath string, showHidden bool) (string, []runtime.WorkspaceEntry, error) {
	h.barrier.rwMu.RLock()
	defer h.barrier.rwMu.RUnlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.listDir(dirPath, showHidden)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return "", nil, err
	}
	defer localFS.Close()
	return localFS.ListDir(dirPath, showHidden)
}

func (h *coordinatedWorkspaceHandle) Mkdir(dirPath string) (string, error) {
	h.barrier.rwMu.Lock()
	defer h.barrier.rwMu.Unlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.mkdir(dirPath)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return "", err
	}
	defer localFS.Close()
	out, err := localFS.Mkdir(dirPath)
	if err == nil {
		h.notifyColdMutation()
	}
	return out, err
}

func (h *coordinatedWorkspaceHandle) SaveFile(targetPath string, src io.Reader, opts runtime.SaveFileOptions) (runtime.SaveFileResult, error) {
	h.barrier.rwMu.Lock()
	defer h.barrier.rwMu.Unlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.saveFile(targetPath, src, opts)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return runtime.SaveFileResult{}, err
	}
	defer localFS.Close()
	res, err := localFS.SaveFile(targetPath, src, opts)
	if err == nil {
		h.notifyColdMutation()
	}
	return res, err
}

func (h *coordinatedWorkspaceHandle) OpenFileForDownload(filePath string) (io.ReadCloser, runtime.WorkspaceEntry, error) {
	h.barrier.rwMu.RLock()
	defer h.barrier.rwMu.RUnlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.openFileForDownload(filePath)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return nil, runtime.WorkspaceEntry{}, err
	}
	defer localFS.Close()
	return localFS.OpenFileForDownload(filePath)
}

func (h *coordinatedWorkspaceHandle) ValidateZipPaths(paths []string) error {
	h.barrier.rwMu.RLock()
	defer h.barrier.rwMu.RUnlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.validateZipPaths(paths)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return err
	}
	defer localFS.Close()
	return localFS.ValidateZipPaths(paths)
}

func (h *coordinatedWorkspaceHandle) WriteZip(paths []string, dst io.Writer) error {
	h.barrier.rwMu.RLock()
	defer h.barrier.rwMu.RUnlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.writeZip(paths, dst)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return err
	}
	defer localFS.Close()
	return localFS.WriteZip(paths, dst)
}

func (h *coordinatedWorkspaceHandle) ExtractArchive(archivePath, targetDir string, opts runtime.ExtractOptions) (runtime.ExtractResult, error) {
	h.barrier.rwMu.Lock()
	defer h.barrier.rwMu.Unlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.extractArchive(archivePath, targetDir, opts)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return runtime.ExtractResult{}, err
	}
	defer localFS.Close()
	res, err := localFS.ExtractArchive(archivePath, targetDir, opts)
	if err == nil {
		h.notifyColdMutation()
	}
	return res, err
}

func (h *coordinatedWorkspaceHandle) Rename(fromPath, toPath string) (string, error) {
	h.barrier.rwMu.Lock()
	defer h.barrier.rwMu.Unlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.rename(fromPath, toPath)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return "", err
	}
	defer localFS.Close()
	out, err := localFS.Rename(fromPath, toPath)
	if err == nil {
		h.notifyColdMutation()
	}
	return out, err
}

func (h *coordinatedWorkspaceHandle) Delete(paths []string) (int, error) {
	h.barrier.rwMu.Lock()
	defer h.barrier.rwMu.Unlock()

	if sbxID, backend, active := h.resolveTarget(); active {
		return activeAdapter{h.ctx, sbxID, backend}.deletePaths(paths)
	}
	localFS, err := runtime.OpenLocalWorkspaceFS(h.wsDir, h.coord.chownUID, h.coord.chownGID)
	if err != nil {
		return 0, err
	}
	defer localFS.Close()
	n, err := localFS.Delete(paths)
	if err == nil && n > 0 {
		h.notifyColdMutation()
	}
	return n, err
}

type activeAdapter struct {
	ctx       context.Context
	sandboxID string
	backend   ActiveSandboxFS
}

func mapActiveBackendError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrFSNotFound), errors.Is(err, runtime.ErrWorkspaceNotFound), errors.Is(err, os.ErrNotExist):
		return runtime.ErrWorkspaceNotFound
	case errors.Is(err, ErrSymlinkDisallowed), errors.Is(err, runtime.ErrWorkspaceSymlink):
		return runtime.ErrWorkspaceSymlink
	case errors.Is(err, ErrProtectedSandboxPath), errors.Is(err, runtime.ErrWorkspaceProtected):
		return runtime.ErrWorkspaceProtected
	case errors.Is(err, ErrFSAlreadyExists), errors.Is(err, runtime.ErrWorkspaceConflict):
		return runtime.ErrWorkspaceConflict
	case errors.Is(err, ErrFSNotRegular), errors.Is(err, runtime.ErrWorkspaceNotFile):
		return runtime.ErrWorkspaceNotFile
	case errors.Is(err, ErrFSNotDirectory), errors.Is(err, runtime.ErrWorkspaceNotDir):
		return runtime.ErrWorkspaceNotDir
	case errors.Is(err, ErrFSTooLarge), errors.Is(err, runtime.ErrWorkspaceFileTooBig):
		return runtime.ErrWorkspaceFileTooBig
	case errors.Is(err, ErrDiskQuotaExceeded), errors.Is(err, runtime.ErrWorkspaceQuotaExceed):
		return runtime.ErrWorkspaceQuotaExceed
	case errors.Is(err, ErrInvalidSandboxPath), errors.Is(err, runtime.ErrInvalidWorkspacePath):
		return runtime.ErrInvalidWorkspacePath
	default:
		return err
	}
}

func (a activeAdapter) stat(displayPath, relPath string) (runtime.WorkspaceEntry, error) {
	entry, err := a.backend.FSStat(a.ctx, a.sandboxID, relPath)
	if err != nil {
		return runtime.WorkspaceEntry{}, mapActiveBackendError(err)
	}
	if entry.IsSymlink {
		return runtime.WorkspaceEntry{}, runtime.ErrWorkspaceSymlink
	}
	entry.Path = displayPath
	return entry, nil
}

func (a activeAdapter) listDir(dirPath string, showHidden bool) (string, []runtime.WorkspaceEntry, error) {
	displayDir, relDir, err := runtime.NormalizeWorkspacePath(dirPath)
	if err != nil {
		return "", nil, err
	}
	if relDir != "." {
		st, sErr := a.backend.FSStat(a.ctx, a.sandboxID, relDir)
		if sErr != nil {
			return "", nil, mapActiveBackendError(sErr)
		}
		if st.IsSymlink {
			return "", nil, runtime.ErrWorkspaceSymlink
		}
		if !st.IsDir {
			return "", nil, runtime.ErrWorkspaceNotDir
		}
	}
	rawEntries, err := a.backend.FSListDir(a.ctx, a.sandboxID, relDir)
	if err != nil {
		return "", nil, mapActiveBackendError(err)
	}
	entries := make([]runtime.WorkspaceEntry, 0, len(rawEntries))
	for _, e := range rawEntries {
		if strings.HasPrefix(e.Name, ".harness-upload-") || strings.HasPrefix(e.Name, ".dsh_fs_tmp_") {
			continue
		}
		if !showHidden && strings.HasPrefix(e.Name, ".") {
			continue
		}
		if displayDir == "/" {
			e.Path = "/" + e.Name
		} else {
			e.Path = displayDir + "/" + e.Name
		}
		entries = append(entries, e)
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

func (a activeAdapter) mkdir(dirPath string) (string, error) {
	displayDir, relDir, err := runtime.NormalizeWorkspacePath(dirPath)
	if err != nil {
		return "", err
	}
	if displayDir == "/" {
		return "", runtime.ErrWorkspaceProtected
	}
	if existing, sErr := a.backend.FSStat(a.ctx, a.sandboxID, relDir); sErr == nil {
		if existing.IsSymlink {
			return "", runtime.ErrWorkspaceSymlink
		}
		return "", runtime.ErrWorkspaceConflict
	} else if errors.Is(sErr, ErrSymlinkDisallowed) || errors.Is(sErr, runtime.ErrWorkspaceSymlink) {
		return "", runtime.ErrWorkspaceSymlink
	}
	if err := a.backend.FSMkdir(a.ctx, a.sandboxID, relDir); err != nil {
		return "", mapActiveBackendError(err)
	}
	return displayDir, nil
}

func (a activeAdapter) saveFile(targetPath string, src io.Reader, opts runtime.SaveFileOptions) (runtime.SaveFileResult, error) {
	displayPath, relPath, err := runtime.NormalizeWorkspacePath(targetPath)
	if err != nil {
		return runtime.SaveFileResult{}, err
	}
	if displayPath == "/" {
		return runtime.SaveFileResult{}, runtime.ErrWorkspaceProtected
	}
	baseName := path.Base(relPath)
	if baseName == "." || baseName == ".." || baseName == "" || strings.HasPrefix(baseName, ".harness-upload-") {
		return runtime.SaveFileResult{}, runtime.ErrInvalidWorkspacePath
	}

	policy := opts.Conflict
	if policy == "" {
		policy = runtime.ConflictFail
	}
	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = 256 << 20
	}

	parentRel := path.Dir(relPath)
	if parentRel != "." {
		if err := a.backend.FSMkdir(a.ctx, a.sandboxID, parentRel); err != nil {
			return runtime.SaveFileResult{}, mapActiveBackendError(err)
		}
	}

	joinRel := func(name string) string {
		if parentRel == "." || parentRel == "" {
			return name
		}
		return parentRel + "/" + name
	}

	finalRel := relPath
	var existingSize int64
	renamed := false
	overwritten := false

	curEntry, statErr := a.backend.FSStat(a.ctx, a.sandboxID, relPath)
	if errors.Is(statErr, ErrSymlinkDisallowed) || errors.Is(statErr, runtime.ErrWorkspaceSymlink) || (statErr == nil && curEntry.IsSymlink) {
		if policy != runtime.ConflictRename {
			return runtime.SaveFileResult{}, runtime.ErrWorkspaceSymlink
		}
		statErr = nil
		curEntry.IsSymlink = true
	}
	if statErr == nil {
		if curEntry.IsDir || curEntry.IsSymlink {
			if policy != runtime.ConflictRename {
				if curEntry.IsSymlink {
					return runtime.SaveFileResult{}, runtime.ErrWorkspaceSymlink
				}
				return runtime.SaveFileResult{}, runtime.ErrWorkspaceConflict
			}
		} else {
			switch policy {
			case runtime.ConflictFail:
				return runtime.SaveFileResult{}, runtime.ErrWorkspaceConflict
			case runtime.ConflictOverwrite:
				existingSize = curEntry.Size
				overwritten = true
			}
		}
		if policy == runtime.ConflictRename {
			ext := path.Ext(baseName)
			stem := strings.TrimSuffix(baseName, ext)
			if stem == "" {
				stem = baseName
				ext = ""
			}
			foundFree := false
			for i := 1; i <= 999; i++ {
				cand := joinRel(fmt.Sprintf("%s (%d)%s", stem, i, ext))
				_, cErr := a.backend.FSStat(a.ctx, a.sandboxID, cand)
				if errors.Is(mapActiveBackendError(cErr), runtime.ErrWorkspaceNotFound) {
					finalRel = cand
					renamed = true
					foundFree = true
					break
				}
			}
			if !foundFree {
				return runtime.SaveFileResult{}, runtime.ErrWorkspaceConflict
			}
		}
	} else if !errors.Is(mapActiveBackendError(statErr), runtime.ErrWorkspaceNotFound) {
		return runtime.SaveFileResult{}, mapActiveBackendError(statErr)
	}

	effectiveQuota := opts.RemainingQuotaBytes + existingSize
	if opts.EnforceQuota && effectiveQuota < 0 {
		return runtime.SaveFileResult{}, runtime.ErrWorkspaceQuotaExceed
	}
	hardLimit := maxFile
	quotaIsTighter := false
	if opts.EnforceQuota && effectiveQuota < hardLimit {
		hardLimit = effectiveQuota
		quotaIsTighter = true
	}

	data, err := io.ReadAll(io.LimitReader(src, hardLimit+1))
	if err != nil {
		return runtime.SaveFileResult{}, err
	}
	if int64(len(data)) > hardLimit {
		if quotaIsTighter || (opts.EnforceQuota && int64(len(data)) > effectiveQuota) {
			return runtime.SaveFileResult{}, runtime.ErrWorkspaceQuotaExceed
		}
		return runtime.SaveFileResult{}, runtime.ErrWorkspaceFileTooBig
	}

	written, err := a.backend.FSWriteFile(a.ctx, a.sandboxID, finalRel, bytes.NewReader(data), hardLimit)
	if err != nil {
		return runtime.SaveFileResult{}, mapActiveBackendError(err)
	}
	out := runtime.SaveFileResult{
		Path:         "/" + finalRel,
		Name:         path.Base(finalRel),
		Size:         written,
		Overwritten:  overwritten,
		ReplacedSize: existingSize,
	}
	if renamed {
		out.RenamedFrom = displayPath
	}
	return out, nil
}

func (a activeAdapter) openFileForDownload(filePath string) (io.ReadCloser, runtime.WorkspaceEntry, error) {
	displayPath, relPath, err := runtime.NormalizeWorkspacePath(filePath)
	if err != nil {
		return nil, runtime.WorkspaceEntry{}, err
	}
	if displayPath == "/" {
		return nil, runtime.WorkspaceEntry{}, runtime.ErrWorkspaceNotFile
	}
	rc, entry, err := a.backend.FSReadFile(a.ctx, a.sandboxID, relPath)
	if err != nil {
		return nil, runtime.WorkspaceEntry{}, mapActiveBackendError(err)
	}
	entry.Path = displayPath
	return rc, entry, nil
}

func (a activeAdapter) validateZipPaths(paths []string) error {
	if len(paths) == 0 {
		return fmt.Errorf("%w: at least one path is required", runtime.ErrInvalidWorkspacePath)
	}
	for _, raw := range paths {
		_, rel, err := runtime.NormalizeWorkspacePath(raw)
		if err != nil {
			return err
		}
		if rel == "." {
			continue
		}
		st, sErr := a.backend.FSStat(a.ctx, a.sandboxID, rel)
		if sErr != nil {
			return mapActiveBackendError(sErr)
		}
		if st.IsSymlink {
			return runtime.ErrWorkspaceSymlink
		}
	}
	return nil
}

func (a activeAdapter) writeZip(paths []string, dst io.Writer) error {
	if err := a.validateZipPaths(paths); err != nil {
		return err
	}
	zw := zip.NewWriter(dst)
	defer zw.Close()

	var (
		totalEntries int
		totalBytes   int64
		seenNames    = make(map[string]bool)
	)
	var addRel func(relPath, zipName string) error
	addRel = func(relPath, zipName string) error {
		if relPath == "." {
			children, lErr := a.backend.FSListDir(a.ctx, a.sandboxID, ".")
			if lErr != nil {
				return mapActiveBackendError(lErr)
			}
			for _, ch := range children {
				if ch.IsSymlink || strings.HasPrefix(ch.Name, ".harness-upload-") {
					continue
				}
				if err := addRel(ch.Name, ch.Name); err != nil {
					return err
				}
			}
			return nil
		}
		st, sErr := a.backend.FSStat(a.ctx, a.sandboxID, relPath)
		if errors.Is(sErr, ErrSymlinkDisallowed) || (sErr == nil && st.IsSymlink) {
			return nil
		}
		if sErr != nil {
			return mapActiveBackendError(sErr)
		}
		if st.IsDir {
			if zipName != "" && !seenNames[zipName+"/"] {
				totalEntries++
				if totalEntries > runtime.MaxWorkspaceZipEntries {
					return runtime.ErrWorkspaceZipTooBig
				}
				seenNames[zipName+"/"] = true
				hdr := &zip.FileHeader{Name: zipName + "/", Method: zip.Store, Modified: st.ModTime}
				hdr.SetMode(fs.ModeDir | 0o755)
				if _, err := zw.CreateHeader(hdr); err != nil {
					return err
				}
			}
			children, lErr := a.backend.FSListDir(a.ctx, a.sandboxID, relPath)
			if lErr != nil {
				return mapActiveBackendError(lErr)
			}
			for _, ch := range children {
				if ch.IsSymlink || strings.HasPrefix(ch.Name, ".harness-upload-") {
					continue
				}
				cZip := ch.Name
				if zipName != "" {
					cZip = zipName + "/" + ch.Name
				}
				if err := addRel(relPath+"/"+ch.Name, cZip); err != nil {
					return err
				}
			}
			return nil
		}
		if zipName == "" || seenNames[zipName] {
			return nil
		}
		totalEntries++
		if totalEntries > runtime.MaxWorkspaceZipEntries {
			return runtime.ErrWorkspaceZipTooBig
		}
		totalBytes += st.Size
		if totalBytes > runtime.MaxWorkspaceZipBytes {
			return runtime.ErrWorkspaceZipTooBig
		}
		seenNames[zipName] = true
		rc, _, rErr := a.backend.FSReadFile(a.ctx, a.sandboxID, relPath)
		if rErr != nil {
			return mapActiveBackendError(rErr)
		}
		defer rc.Close()
		hdr := &zip.FileHeader{Name: zipName, Method: zip.Deflate, Modified: st.ModTime}
		hdr.SetMode(0o644)
		ew, cErr := zw.CreateHeader(hdr)
		if cErr != nil {
			return cErr
		}
		_, copyErr := io.Copy(ew, io.LimitReader(rc, runtime.MaxWorkspaceZipBytes))
		return copyErr
	}

	for _, raw := range paths {
		displayPath, relPath, err := runtime.NormalizeWorkspacePath(raw)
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

func (a activeAdapter) extractArchive(archivePath, targetDir string, opts runtime.ExtractOptions) (runtime.ExtractResult, error) {
	displayArch, relArch, err := runtime.NormalizeWorkspacePath(archivePath)
	if err != nil {
		return runtime.ExtractResult{}, err
	}
	if displayArch == "/" {
		return runtime.ExtractResult{}, runtime.ErrWorkspaceNotFile
	}
	if strings.TrimSpace(targetDir) == "" {
		targetDir = path.Dir(displayArch)
	}
	displayTarget, relTarget, err := runtime.NormalizeWorkspacePath(targetDir)
	if err != nil {
		return runtime.ExtractResult{}, err
	}
	lower := strings.ToLower(relArch)
	isZip := strings.HasSuffix(lower, ".zip")
	isTarGz := strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz")
	if !isZip && !isTarGz {
		return runtime.ExtractResult{}, runtime.ErrUnsupportedArchive
	}

	rc, archEntry, err := a.backend.FSReadFile(a.ctx, a.sandboxID, relArch)
	if err != nil {
		return runtime.ExtractResult{}, mapActiveBackendError(err)
	}
	defer rc.Close()

	if relTarget != "." {
		if err := a.backend.FSMkdir(a.ctx, a.sandboxID, relTarget); err != nil {
			return runtime.ExtractResult{}, mapActiveBackendError(err)
		}
	}

	policy := opts.Conflict
	if policy == "" {
		policy = runtime.ConflictRename
	}
	maxExtract := opts.MaxExtractBytes
	if maxExtract <= 0 {
		maxExtract = runtime.DefaultMaxExtractBytes
	}
	remainingQuota := opts.RemainingQuotaBytes
	if opts.EnforceQuota && remainingQuota < 0 {
		return runtime.ExtractResult{}, runtime.ErrWorkspaceQuotaExceed
	}

	joinTarget := func(cleanEntry string) string {
		if displayTarget == "/" {
			return "/" + cleanEntry
		}
		return displayTarget + "/" + cleanEntry
	}

	res := runtime.ExtractResult{TargetDir: displayTarget}
	rawArchive, err := io.ReadAll(io.LimitReader(rc, maxExtract+1))
	if err != nil {
		return runtime.ExtractResult{}, err
	}

	if isZip {
		zr, zErr := zip.NewReader(bytes.NewReader(rawArchive), int64(len(rawArchive)))
		if zErr != nil || archEntry.IsDir {
			return runtime.ExtractResult{}, fmt.Errorf("%w: %v", runtime.ErrInvalidArchive, zErr)
		}
		for _, zf := range zr.File {
			if zf.Mode()&os.ModeSymlink != 0 {
				return runtime.ExtractResult{}, fmt.Errorf("%w: symlinks in archives are not allowed", runtime.ErrInvalidArchive)
			}
			_, cleanRel, nErr := runtime.NormalizeWorkspacePath("/" + strings.TrimPrefix(zf.Name, "./"))
			if nErr != nil {
				return runtime.ExtractResult{}, fmt.Errorf("%w: %v", runtime.ErrInvalidArchive, nErr)
			}
			if cleanRel == "." {
				continue
			}
			if zf.FileInfo().IsDir() {
				destRel := cleanRel
				if relTarget != "." {
					destRel = relTarget + "/" + cleanRel
				}
				if err := a.backend.FSMkdir(a.ctx, a.sandboxID, destRel); err != nil {
					return runtime.ExtractResult{}, mapActiveBackendError(err)
				}
				res.DirsCreated++
				continue
			}
			frc, oErr := zf.Open()
			if oErr != nil {
				return runtime.ExtractResult{}, oErr
			}
			saved, sErr := a.saveFile(joinTarget(cleanRel), frc, runtime.SaveFileOptions{
				Conflict:            policy,
				MaxFileBytes:        maxExtract - res.BytesExtracted,
				EnforceQuota:        opts.EnforceQuota,
				RemainingQuotaBytes: remainingQuota,
			})
			_ = frc.Close()
			if sErr != nil {
				return runtime.ExtractResult{}, sErr
			}
			if opts.EnforceQuota {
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

	maxBudget := maxExtract
	if opts.EnforceQuota && remainingQuota < maxBudget {
		maxBudget = remainingQuota
	}
	err = runtime.WalkTarGz(bytes.NewReader(rawArchive), maxBudget, func(cleanRel string, hdr *tar.Header, r io.Reader) error {
		if cleanRel == "" {
			return nil
		}
		if hdr.Typeflag == tar.TypeDir {
			destRel := cleanRel
			if relTarget != "." {
				destRel = relTarget + "/" + cleanRel
			}
			if err := a.backend.FSMkdir(a.ctx, a.sandboxID, destRel); err != nil {
				return mapActiveBackendError(err)
			}
			res.DirsCreated++
			return nil
		}
		saved, sErr := a.saveFile(joinTarget(cleanRel), r, runtime.SaveFileOptions{
			Conflict:            policy,
			MaxFileBytes:        maxExtract,
			EnforceQuota:        opts.EnforceQuota,
			RemainingQuotaBytes: remainingQuota,
		})
		if sErr != nil {
			return sErr
		}
		if opts.EnforceQuota {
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
		return runtime.ExtractResult{}, err
	}
	return res, nil
}

func (a activeAdapter) rename(fromPath, toPath string) (string, error) {
	fromDisplay, fromRel, err := runtime.NormalizeWorkspacePath(fromPath)
	if err != nil {
		return "", err
	}
	toDisplay, toRel, err := runtime.NormalizeWorkspacePath(toPath)
	if err != nil {
		return "", err
	}
	if fromDisplay == "/" || fromDisplay == "/default" || toDisplay == "/" || toDisplay == "/default" {
		return "", runtime.ErrWorkspaceProtected
	}
	if fromDisplay == toDisplay {
		return toDisplay, nil
	}
	if strings.HasPrefix(toDisplay, fromDisplay+"/") {
		return "", fmt.Errorf("%w: cannot move directory into itself", runtime.ErrInvalidWorkspacePath)
	}
	if _, err := a.backend.FSStat(a.ctx, a.sandboxID, fromRel); err != nil {
		return "", mapActiveBackendError(err)
	}
	if _, err := a.backend.FSStat(a.ctx, a.sandboxID, toRel); err == nil {
		return "", runtime.ErrWorkspaceConflict
	} else if errors.Is(err, ErrSymlinkDisallowed) {
		return "", runtime.ErrWorkspaceConflict
	}
	if err := a.backend.FSRename(a.ctx, a.sandboxID, fromRel, toRel); err != nil {
		return "", mapActiveBackendError(err)
	}
	return toDisplay, nil
}

func (a activeAdapter) deletePaths(paths []string) (int, error) {
	if len(paths) == 0 {
		return 0, fmt.Errorf("%w: at least one path is required", runtime.ErrInvalidWorkspacePath)
	}
	rels := make([]string, 0, len(paths))
	for _, raw := range paths {
		displayPath, relPath, err := runtime.NormalizeWorkspacePath(raw)
		if err != nil {
			return 0, err
		}
		if displayPath == "/" || displayPath == "/default" {
			return 0, runtime.ErrWorkspaceProtected
		}
		rels = append(rels, relPath)
	}
	deleted := 0
	for _, rel := range rels {
		_, sErr := a.backend.FSStat(a.ctx, a.sandboxID, rel)
		if errors.Is(mapActiveBackendError(sErr), runtime.ErrWorkspaceNotFound) {
			continue
		}
		if sErr != nil {
			return deleted, mapActiveBackendError(sErr)
		}
		if err := a.backend.FSRemoveAll(a.ctx, a.sandboxID, rel); err != nil {
			return deleted, mapActiveBackendError(err)
		}
		deleted++
	}
	return deleted, nil
}
