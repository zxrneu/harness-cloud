package sandboxbroker

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
)

type fakeActiveWorkspaceFS struct {
	mu           sync.Mutex
	calls        atomic.Int64
	active       atomic.Bool
	dirtyNotices atomic.Int64
	files        map[string][]byte
	dirs         map[string]bool
	symlinks     map[string]bool
}

func newFakeActiveWorkspaceFS() *fakeActiveWorkspaceFS {
	return &fakeActiveWorkspaceFS{
		files:    make(map[string][]byte),
		dirs:     map[string]bool{".": true, "default": true},
		symlinks: make(map[string]bool),
	}
}

func (f *fakeActiveWorkspaceFS) ResolveActiveWorkspaceBackend(_ string) (string, ActiveSandboxFS, bool) {
	if f.active.Load() {
		return "sbx_active_1", f, true
	}
	return "", nil, false
}

func (f *fakeActiveWorkspaceFS) NotifyHostWorkspaceMutated(_ string) {
	f.dirtyNotices.Add(1)
}

func (f *fakeActiveWorkspaceFS) FSStat(_ context.Context, _, relPath string) (runtime.WorkspaceEntry, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.symlinks[relPath] {
		return runtime.WorkspaceEntry{}, ErrSymlinkDisallowed
	}
	if f.dirs[relPath] {
		return runtime.WorkspaceEntry{
			Name:    filepath.Base(relPath),
			Path:    "/" + relPath,
			IsDir:   true,
			ModTime: time.Now().UTC(),
		}, nil
	}
	if data, ok := f.files[relPath]; ok {
		return runtime.WorkspaceEntry{
			Name:    filepath.Base(relPath),
			Path:    "/" + relPath,
			IsDir:   false,
			Size:    int64(len(data)),
			ModTime: time.Now().UTC(),
		}, nil
	}
	return runtime.WorkspaceEntry{}, ErrFSNotFound
}

func (f *fakeActiveWorkspaceFS) FSListDir(_ context.Context, _, relDir string) ([]runtime.WorkspaceEntry, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirs[relDir] {
		return nil, ErrFSNotFound
	}
	prefix := ""
	if relDir != "." {
		prefix = relDir + "/"
	}
	seen := make(map[string]bool)
	var out []runtime.WorkspaceEntry
	for d := range f.dirs {
		if d == "." || d == relDir || !strings.HasPrefix(d, prefix) {
			continue
		}
		rest := strings.TrimPrefix(d, prefix)
		if strings.Contains(rest, "/") || seen[rest] {
			continue
		}
		seen[rest] = true
		out = append(out, runtime.WorkspaceEntry{Name: rest, IsDir: true, ModTime: time.Now().UTC()})
	}
	for k, v := range f.files {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		if strings.Contains(rest, "/") || seen[rest] {
			continue
		}
		seen[rest] = true
		out = append(out, runtime.WorkspaceEntry{Name: rest, IsDir: false, Size: int64(len(v)), ModTime: time.Now().UTC()})
	}
	return out, nil
}

func (f *fakeActiveWorkspaceFS) FSMkdir(_ context.Context, _, relDir string) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := ""
	for _, seg := range strings.Split(relDir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		f.dirs[cur] = true
	}
	return nil
}

func (f *fakeActiveWorkspaceFS) FSReadFile(_ context.Context, _, relPath string) (io.ReadCloser, runtime.WorkspaceEntry, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.symlinks[relPath] {
		return nil, runtime.WorkspaceEntry{}, ErrSymlinkDisallowed
	}
	data, ok := f.files[relPath]
	if !ok {
		return nil, runtime.WorkspaceEntry{}, ErrFSNotFound
	}
	cp := append([]byte(nil), data...)
	return io.NopCloser(bytes.NewReader(cp)), runtime.WorkspaceEntry{
		Name:    filepath.Base(relPath),
		Path:    "/" + relPath,
		Size:    int64(len(cp)),
		ModTime: time.Now().UTC(),
	}, nil
}

func (f *fakeActiveWorkspaceFS) FSWriteFile(_ context.Context, _, relPath string, src io.Reader, _ int64) (int64, error) {
	f.calls.Add(1)
	data, err := io.ReadAll(src)
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[relPath] = data
	return int64(len(data)), nil
}

func (f *fakeActiveWorkspaceFS) FSRename(_ context.Context, _, fromRel, toRel string) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.files[fromRel]
	if !ok {
		return ErrFSNotFound
	}
	f.files[toRel] = data
	delete(f.files, fromRel)
	return nil
}

func (f *fakeActiveWorkspaceFS) FSRemoveAll(_ context.Context, _, relPath string) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, relPath)
	delete(f.dirs, relPath)
	prefix := relPath + "/"
	for k := range f.files {
		if strings.HasPrefix(k, prefix) {
			delete(f.files, k)
		}
	}
	for k := range f.dirs {
		if strings.HasPrefix(k, prefix) {
			delete(f.dirs, k)
		}
	}
	return nil
}

func TestWorkspaceCoordinatorColdFastPathAndActiveSwitchover(t *testing.T) {
	dataDir := t.TempDir()
	fakeActive := newFakeActiveWorkspaceFS()
	coord := NewWorkspaceCoordinator(dataDir, -1, -1, fakeActive)
	ctx := context.Background()

	// 1. Cold state (none/paused/destroyed) -> CanUseHostFastPath == true, 0 backend calls!
	if !coord.CanUseHostFastPath("alice") {
		t.Fatalf("expected CanUseHostFastPath=true when inactive")
	}
	h, err := coord.OpenFS(ctx, "alice")
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	defer h.Close()

	saved, err := h.SaveFile("/default/cold.txt", strings.NewReader("cold-host-content"), runtime.SaveFileOptions{
		Conflict: runtime.ConflictOverwrite,
	})
	if err != nil || saved.Path != "/default/cold.txt" {
		t.Fatalf("cold SaveFile: %+v err=%v", saved, err)
	}
	if fakeActive.calls.Load() != 0 {
		t.Fatalf("expected 0 active backend calls during cold operation, got %d", fakeActive.calls.Load())
	}
	if fakeActive.dirtyNotices.Load() == 0 {
		t.Fatalf("expected NotifyHostWorkspaceMutated on cold write")
	}

	rc, entry, err := h.OpenFileForDownload("/default/cold.txt")
	if err != nil {
		t.Fatalf("cold OpenFileForDownload: %v", err)
	}
	rawCold, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(rawCold) != "cold-host-content" || entry.Size != int64(len("cold-host-content")) {
		t.Fatalf("unexpected cold read: %q (%+v)", string(rawCold), entry)
	}

	// Protected path deletion rejected on cold path.
	if _, err := h.Delete([]string{"/default"}); !errors.Is(err, runtime.ErrWorkspaceProtected) {
		t.Fatalf("expected ErrWorkspaceProtected deleting /default, got %v", err)
	}

	// 2. Transition to Active -> CanUseHostFastPath == false, all ops route exclusively through ActiveSandboxFS!
	fakeActive.mu.Lock()
	fakeActive.files["default/live.txt"] = []byte("live-vm-content")
	fakeActive.symlinks["default/evil_link"] = true
	fakeActive.mu.Unlock()
	fakeActive.active.Store(true)

	if coord.CanUseHostFastPath("alice") {
		t.Fatalf("expected CanUseHostFastPath=false when active")
	}

	_, list, err := h.ListDir("/default", false)
	if err != nil {
		t.Fatalf("active ListDir: %v", err)
	}
	if len(list) != 1 || list[0].Name != "live.txt" {
		t.Fatalf("expected active backend view [live.txt], got %+v", list)
	}
	if fakeActive.calls.Load() == 0 {
		t.Fatalf("expected active backend calls > 0")
	}

	// ConflictRename policy on active path
	renSaved, err := h.SaveFile("/default/live.txt", strings.NewReader("v2"), runtime.SaveFileOptions{
		Conflict: runtime.ConflictRename,
	})
	if err != nil || renSaved.Path != "/default/live (1).txt" {
		t.Fatalf("active SaveFile ConflictRename: %+v err=%v", renSaved, err)
	}

	// Quota enforcement on active path
	if _, err := h.SaveFile("/default/big.bin", strings.NewReader("1234567890"), runtime.SaveFileOptions{
		Conflict:            runtime.ConflictOverwrite,
		EnforceQuota:        true,
		RemainingQuotaBytes: 4,
	}); !errors.Is(err, runtime.ErrWorkspaceQuotaExceed) {
		t.Fatalf("expected ErrWorkspaceQuotaExceed on active SaveFile, got %v", err)
	}

	// Symlink rejection on active path
	if _, _, err := h.OpenFileForDownload("/default/evil_link"); !errors.Is(err, runtime.ErrWorkspaceSymlink) {
		t.Fatalf("expected ErrWorkspaceSymlink on active symlink read, got %v", err)
	}

	// Protected root deletion rejected on active path
	if _, err := h.Delete([]string{"/default"}); !errors.Is(err, runtime.ErrWorkspaceProtected) {
		t.Fatalf("expected ErrWorkspaceProtected on active /default delete, got %v", err)
	}

	// Zip streaming & ExtractArchive on active path
	var zipBuf bytes.Buffer
	if err := h.WriteZip([]string{"/default/live.txt"}, &zipBuf); err != nil {
		t.Fatalf("active WriteZip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil || len(zr.File) != 1 || zr.File[0].Name != "live.txt" {
		t.Fatalf("unexpected active zip output: len=%d err=%v", len(zr.File), err)
	}

	if _, err := h.SaveFile("/default/bundle.zip", bytes.NewReader(zipBuf.Bytes()), runtime.SaveFileOptions{
		Conflict: runtime.ConflictOverwrite,
	}); err != nil {
		t.Fatalf("upload bundle.zip: %v", err)
	}
	extRes, err := h.ExtractArchive("/default/bundle.zip", "/default/unpacked", runtime.ExtractOptions{
		Conflict: runtime.ConflictOverwrite,
	})
	if err != nil || extRes.FilesExtracted != 1 {
		t.Fatalf("active ExtractArchive: %+v err=%v", extRes, err)
	}

	// Concurrent -race stress test toggling Paused <-> Active via LockTransition while 16 workers read/write!
	wsHostDir := filepath.Join(dataDir, "tenants", "alice", "workspaces", "default")
	_ = os.WriteFile(filepath.Join(wsHostDir, "live.txt"), []byte("host-synced"), 0o644)

	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	go func() {
		for i := 0; i < 30; i++ {
			unlock := coord.LockTransition("alice")
			fakeActive.active.Store(i%2 == 0)
			unlock()
			time.Sleep(time.Millisecond)
		}
		close(stopCh)
	}()

	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			wh, oErr := coord.OpenFS(ctx, "alice")
			if oErr != nil {
				t.Errorf("worker OpenFS: %v", oErr)
				return
			}
			defer wh.Close()
			for {
				select {
				case <-stopCh:
					return
				default:
					_, _, _ = wh.ListDir("/default", false)
					_, _ = wh.SaveFile("/default/w.txt", strings.NewReader("payload"), runtime.SaveFileOptions{
						Conflict: runtime.ConflictOverwrite,
					})
					if rc, _, dErr := wh.OpenFileForDownload("/default/live.txt"); dErr == nil {
						_, _ = io.Copy(io.Discard, rc)
						_ = rc.Close()
					}
				}
			}
		}(w)
	}
	wg.Wait()
}
