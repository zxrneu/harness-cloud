package sandboxbroker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/runtime"
)

// DefaultBlockedPreviewPorts lists internal control ports that may never be discovered or proxied as app previews.
var DefaultBlockedPreviewPorts = map[int]struct{}{
	3080:  {},
	30141: {},
	8799:  {},
	49983: {},
}

// ValidateSandboxPreviewPort enforces 1024..65535 excluding reserved guest/envd control ports and control-plane listen ports.
func ValidateSandboxPreviewPort(port int, extraBlocked map[int]struct{}) bool {
	if port < 1024 || port > 65535 {
		return false
	}
	if _, blocked := DefaultBlockedPreviewPorts[port]; blocked {
		return false
	}
	if extraBlocked != nil {
		if _, blocked := extraBlocked[port]; blocked {
			return false
		}
	}
	return true
}

// BackendSandboxInfo reports runtime identity and image digest returned when creating a sandbox.
type BackendSandboxInfo struct {
	SandboxID        string
	BackendRuntimeID string
	Endpoint         string
	EnvdAccessToken  string
	ImageDigest      string
}

// ManagedBackendSandbox describes a live or paused tool sandbox discovered during startup Reconcile.
type ManagedBackendSandbox struct {
	SandboxID        string
	BackendRuntimeID string
	TaintedTenantID  string // empty if WarmPool standby
	NodeID           string
	State            SandboxState
}

// BackendExecSpec describes one structured command execution inside an active sandbox.
type BackendExecSpec struct {
	ExecID         string
	Cmd            string
	Args           []string
	Cwd            string
	Env            map[string]string
	Umask          string
	Stdin          []byte
	MaxOutputBytes int
	CaptureShell   bool
}

// BackendExecResult reports structured execution output, process group identity, and optional shell epilogue state.
type BackendExecResult struct {
	PID           int
	PGID          int
	ExitCode      int
	Stdout        string
	Stderr        string
	Truncated     bool
	CapturedCwd   string
	CapturedUmask string
	CapturedEnv   map[string]string
}

// PTYOpenSpec configures an interactive PTY session inside an active sandbox.
type PTYOpenSpec struct {
	PTYID string
	Shell string
	Term  string
	Cols  uint16
	Rows  uint16
	Cwd   string
	Env   map[string]string
}

// PTYExitStatus captures the exit code and signal when a PTY shell terminates.
type PTYExitStatus struct {
	ExitCode int
	Signal   string
}

// PTYHandle abstracts a bidirectional interactive PTY attached to an active sandbox.
type PTYHandle interface {
	ID() string
	PID() int
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows uint16) error
	SignalForeground(sig syscall.Signal) (int, error)
	Inspect() TerminalActivityItem
	Done() <-chan PTYExitStatus
	Close() error
}

// FSOp enumerates remote sandbox filesystem operations exposed on /internal/sandbox/v1/fs.
type FSOp string

const (
	FSOpStat   FSOp = "stat"
	FSOpLstat  FSOp = "lstat"
	FSOpList   FSOp = "list"
	FSOpRead   FSOp = "read"
	FSOpWrite  FSOp = "write"
	FSOpMkdir  FSOp = "mkdir"
	FSOpRemove FSOp = "remove"
	FSOpMove   FSOp = "move"
)

// FSEntryMetadata carries DSH FileSystem metadata including version token, type, and size.
type FSEntryMetadata struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Type      string    `json:"type"` // "file" | "directory" | "symlink" | "other"
	IsDir     bool      `json:"isDir"`
	IsSymlink bool      `json:"isSymlink,omitempty"`
	Size      int64     `json:"size"`
	Version   string    `json:"version"`
	ModTime   time.Time `json:"modTime"`
	Ext       string    `json:"ext,omitempty"`
}

// BackendFSRequest describes one remote sandbox filesystem operation.
type BackendFSRequest struct {
	Op            FSOp
	Path          string
	DestPath      string
	Content       []byte
	Offset        int64
	Length        int64 // <= 0 means read to EOF
	MaxBytes      int64 // > 0 rejects files exceeding MaxBytes with ErrFSTooLarge
	CreateParents bool
	Recursive     bool
	Overwrite     bool
	IfAbsent      bool
	IfVersion     string
}

// BackendFSResult holds the outcome of a remote sandbox filesystem operation.
type BackendFSResult struct {
	Entry   *FSEntryMetadata  `json:"entry,omitempty"`
	Entries []FSEntryMetadata `json:"entries,omitempty"`
	Content []byte            `json:"-"`
}

// BackendActivity reports live running exec jobs and open/busy PTY terminals inside a sandbox.
type BackendActivity struct {
	RunningExecs int
	PTY          PTYActivitySnapshot
}

// SandboxBackend is the pluggable runtime adapter implemented by LocalProcessSandboxBackend,
// ContainerSandboxBackend (Docker/Podman), and CubeSandboxBackend (MicroVM + envd).
type SandboxBackend interface {
	Name() string

	// Lifecycle
	CreateWarm(ctx context.Context, sandboxID string) (BackendSandboxInfo, error)
	BindTenant(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) error
	CreateForTenant(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) (BackendSandboxInfo, error)
	Pause(ctx context.Context, sandboxID string) error
	Resume(ctx context.Context, sandboxID, hostWorkspaceDir string, hostWorkspaceDirty bool) error
	Destroy(ctx context.Context, sandboxID string) error
	RenewTTL(ctx context.Context, sandboxID string, ttl time.Duration) error
	ListManaged(ctx context.Context) ([]ManagedBackendSandbox, error)

	// Execution, Cancellation & PTY
	Exec(ctx context.Context, sandboxID string, spec BackendExecSpec) (BackendExecResult, error)
	KillProcessGroup(ctx context.Context, sandboxID string, pgid int, grace time.Duration) error
	OpenPTY(ctx context.Context, sandboxID string, spec PTYOpenSpec) (PTYHandle, error)
	InspectActivity(ctx context.Context, sandboxID string) (BackendActivity, error)

	// Remote FS, Artifact Source & Port Preview
	FS(ctx context.Context, sandboxID string, req BackendFSRequest) (BackendFSResult, error)
	ArtifactSource(ctx context.Context, sandboxID string) (artifactstore.ArtifactSource, io.Closer, error)
	ListArtifactCandidates(ctx context.Context, sandboxID string) ([]string, error)
	DiscoverPorts(ctx context.Context, sandboxID string) ([]DiscoveredPort, error)
	DialPort(ctx context.Context, sandboxID string, port int) (conn net.Conn, upstreamHost string, err error)
}

// NormalizeSandboxVirtualPath validates a sandbox POSIX path and resolves which mount root owns it.
func NormalizeSandboxVirtualPath(raw string) (mountRoot, relPath, cleanAbs string, readOnly bool, err error) {
	if !utf8.ValidString(raw) {
		return "", "", "", false, fmt.Errorf("%w: invalid UTF-8", ErrInvalidSandboxPath)
	}
	for _, r := range raw {
		if r == 0 || r == '\\' || r < 0x20 {
			return "", "", "", false, fmt.Errorf("%w: illegal character in path", ErrInvalidSandboxPath)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 4096 || !strings.HasPrefix(trimmed, "/") {
		return "", "", "", false, ErrInvalidSandboxPath
	}
	for _, seg := range strings.Split(strings.Trim(trimmed, "/"), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." || len(seg) > 255 || hasEncodedSandboxTraversalSegment(seg) {
			return "", "", "", false, ErrInvalidSandboxPath
		}
	}
	cleaned := path.Clean(trimmed)

	type mountDef struct {
		prefix   string
		readOnly bool
	}
	mounts := []mountDef{
		{prefix: "/workspace", readOnly: false},
		{prefix: "/tmp", readOnly: false},
		{prefix: "/artifacts", readOnly: false},
		{prefix: "/opt/skills", readOnly: true},
		{prefix: "/opt/dsh-plugin-store", readOnly: true},
	}
	for _, m := range mounts {
		if cleaned == m.prefix {
			return m.prefix, ".", cleaned, m.readOnly, nil
		}
		if strings.HasPrefix(cleaned, m.prefix+"/") {
			rel := strings.TrimPrefix(cleaned, m.prefix+"/")
			if rel == "" || strings.HasPrefix(rel, "..") {
				return "", "", "", false, ErrInvalidSandboxPath
			}
			return m.prefix, rel, cleaned, m.readOnly, nil
		}
	}
	return "", "", "", false, ErrInvalidSandboxPath
}

func hasEncodedSandboxTraversalSegment(seg string) bool {
	lower := strings.ToLower(seg)
	if lower == "%2e" || lower == "%2e%2e" || lower == ".%2e" || lower == "%2e." ||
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

func isProtectedSandboxMountPath(cleanAbs string) bool {
	switch cleanAbs {
	case "/workspace", "/workspace/default", "/tmp", "/artifacts", "/opt/skills", "/opt/dsh-plugin-store":
		return true
	default:
		return false
	}
}

func computeFSVersion(info os.FileInfo) string {
	return fmt.Sprintf("v1:%x:%x:%x", info.Size(), info.ModTime().UTC().UnixNano(), uint32(info.Mode()))
}

func fileInfoToMetadata(cleanAbs string, info os.FileInfo) FSEntryMetadata {
	isSymlink := info.Mode()&os.ModeSymlink != 0
	isDir := !isSymlink && info.IsDir()
	typ := "other"
	if isSymlink {
		typ = "symlink"
	} else if isDir {
		typ = "directory"
	} else if info.Mode().IsRegular() {
		typ = "file"
	}
	name := path.Base(cleanAbs)
	ext := ""
	if typ == "file" {
		ext = strings.ToLower(path.Ext(name))
	}
	return FSEntryMetadata{
		Name:      name,
		Path:      cleanAbs,
		Type:      typ,
		IsDir:     isDir,
		IsSymlink: isSymlink,
		Size:      info.Size(),
		Version:   computeFSVersion(info),
		ModTime:   info.ModTime().UTC(),
		Ext:       ext,
	}
}

func metadataToWorkspaceEntry(meta FSEntryMetadata) runtime.WorkspaceEntry {
	wsPath := strings.TrimPrefix(meta.Path, "/workspace")
	if wsPath == "" {
		wsPath = "/"
	}
	return runtime.WorkspaceEntry{
		Name:      meta.Name,
		Path:      wsPath,
		IsDir:     meta.IsDir,
		IsSymlink: meta.IsSymlink,
		Size:      meta.Size,
		ModTime:   meta.ModTime,
		Ext:       meta.Ext,
	}
}

// execHostMountFS executes a BackendFSRequest using kernel-confined os.OpenRoot handles over host mount directories.
func execHostMountFS(mounts map[string]string, req BackendFSRequest) (BackendFSResult, error) {
	mountRoot, relPath, cleanAbs, readOnly, err := NormalizeSandboxVirtualPath(req.Path)
	if err != nil {
		return BackendFSResult{}, err
	}
	switch req.Op {
	case FSOpWrite, FSOpMkdir, FSOpRemove, FSOpMove:
		if readOnly {
			return BackendFSResult{}, ErrReadOnlySandboxMount
		}
	}

	hostDir := strings.TrimSpace(mounts[mountRoot])
	if hostDir == "" {
		if readOnly && (req.Op == FSOpStat || req.Op == FSOpLstat || req.Op == FSOpList || req.Op == FSOpRead) {
			if relPath == "." && req.Op == FSOpList {
				return BackendFSResult{Entries: make([]FSEntryMetadata, 0)}, nil
			}
			return BackendFSResult{}, ErrFSNotFound
		}
		return BackendFSResult{}, ErrInvalidSandboxPath
	}

	dirInfo, err := os.Lstat(hostDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return BackendFSResult{}, ErrFSNotFound
		}
		return BackendFSResult{}, err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 {
		return BackendFSResult{}, ErrSymlinkDisallowed
	}

	root, err := os.OpenRoot(hostDir)
	if err != nil {
		return BackendFSResult{}, err
	}
	defer root.Close()

	// Verify no intermediate parent directory component is a symlink.
	checkParentNoSymlinks := func(r *os.Root, rel string) error {
		if rel == "." || rel == "" {
			return nil
		}
		parts := strings.Split(rel, "/")
		cur := ""
		for i := 0; i < len(parts)-1; i++ {
			if parts[i] == "" || parts[i] == "." {
				continue
			}
			if cur == "" {
				cur = parts[i]
			} else {
				cur = cur + "/" + parts[i]
			}
			fi, sErr := r.Lstat(cur)
			if sErr != nil {
				if errors.Is(sErr, os.ErrNotExist) {
					return nil
				}
				return sErr
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return ErrSymlinkDisallowed
			}
		}
		return nil
	}

	ensureParents := func(r *os.Root, rel string) error {
		if rel == "." || rel == "" {
			return nil
		}
		parts := strings.Split(rel, "/")
		cur := ""
		for _, part := range parts {
			if part == "" || part == "." {
				continue
			}
			if cur == "" {
				cur = part
			} else {
				cur = cur + "/" + part
			}
			fi, sErr := r.Lstat(cur)
			if sErr == nil {
				if fi.Mode()&os.ModeSymlink != 0 {
					return ErrSymlinkDisallowed
				}
				if !fi.IsDir() {
					return ErrFSNotDirectory
				}
				continue
			}
			if !errors.Is(sErr, os.ErrNotExist) {
				return sErr
			}
			if mkErr := r.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return mkErr
			}
		}
		return nil
	}

	if err := checkParentNoSymlinks(root, relPath); err != nil {
		return BackendFSResult{}, err
	}

	switch req.Op {
	case FSOpLstat:
		if relPath == "." {
			meta := fileInfoToMetadata(cleanAbs, dirInfo)
			return BackendFSResult{Entry: &meta}, nil
		}
		info, err := root.Lstat(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return BackendFSResult{}, ErrFSNotFound
			}
			return BackendFSResult{}, err
		}
		meta := fileInfoToMetadata(cleanAbs, info)
		return BackendFSResult{Entry: &meta}, nil

	case FSOpStat:
		if relPath == "." {
			meta := fileInfoToMetadata(cleanAbs, dirInfo)
			return BackendFSResult{Entry: &meta}, nil
		}
		info, err := root.Lstat(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return BackendFSResult{}, ErrFSNotFound
			}
			return BackendFSResult{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return BackendFSResult{}, ErrSymlinkDisallowed
		}
		meta := fileInfoToMetadata(cleanAbs, info)
		return BackendFSResult{Entry: &meta}, nil

	case FSOpList:
		if relPath != "." {
			info, err := root.Lstat(relPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return BackendFSResult{}, ErrFSNotFound
				}
				return BackendFSResult{}, err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return BackendFSResult{}, ErrSymlinkDisallowed
			}
			if !info.IsDir() {
				return BackendFSResult{}, ErrFSNotDirectory
			}
		}
		df, err := root.Open(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return BackendFSResult{}, ErrFSNotFound
			}
			return BackendFSResult{}, err
		}
		defer df.Close()
		des, err := df.ReadDir(-1)
		if err != nil {
			return BackendFSResult{}, err
		}
		entries := make([]FSEntryMetadata, 0, len(des))
		for _, de := range des {
			name := de.Name()
			if strings.HasPrefix(name, ".harness-upload-") || strings.HasPrefix(name, ".dsh_fs_tmp_") {
				continue
			}
			childRel := name
			if relPath != "." {
				childRel = relPath + "/" + name
			}
			fi, lErr := root.Lstat(childRel)
			if lErr != nil {
				continue
			}
			childAbs := cleanAbs + "/" + name
			if cleanAbs == "/" {
				childAbs = "/" + name
			}
			entries = append(entries, fileInfoToMetadata(childAbs, fi))
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].IsDir != entries[j].IsDir {
				return entries[i].IsDir
			}
			return entries[i].Name < entries[j].Name
		})
		return BackendFSResult{Entries: entries}, nil

	case FSOpRead:
		if relPath == "." {
			return BackendFSResult{}, ErrFSNotRegular
		}
		info, err := root.Lstat(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return BackendFSResult{}, ErrFSNotFound
			}
			return BackendFSResult{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return BackendFSResult{}, ErrSymlinkDisallowed
		}
		if !info.Mode().IsRegular() {
			return BackendFSResult{}, ErrFSNotRegular
		}
		if req.MaxBytes > 0 && info.Size() > req.MaxBytes && req.Length <= 0 {
			return BackendFSResult{}, ErrFSTooLarge
		}
		f, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			if errors.Is(err, syscall.ELOOP) {
				return BackendFSResult{}, ErrSymlinkDisallowed
			}
			return BackendFSResult{}, err
		}
		defer f.Close()

		if req.Offset > 0 {
			if _, err := f.Seek(req.Offset, io.SeekStart); err != nil {
				return BackendFSResult{}, err
			}
		}
		var reader io.Reader = f
		if req.Length > 0 {
			if req.MaxBytes > 0 && req.Length > req.MaxBytes {
				return BackendFSResult{}, ErrFSTooLarge
			}
			reader = io.LimitReader(f, req.Length)
		} else if req.MaxBytes > 0 {
			reader = io.LimitReader(f, req.MaxBytes+1)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return BackendFSResult{}, err
		}
		if req.MaxBytes > 0 && int64(len(data)) > req.MaxBytes {
			return BackendFSResult{}, ErrFSTooLarge
		}
		meta := fileInfoToMetadata(cleanAbs, info)
		return BackendFSResult{Entry: &meta, Content: data}, nil

	case FSOpWrite:
		if relPath == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		existingInfo, statErr := root.Lstat(relPath)
		existed := statErr == nil
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return BackendFSResult{}, statErr
		}
		if existed {
			if existingInfo.Mode()&os.ModeSymlink != 0 {
				return BackendFSResult{}, ErrSymlinkDisallowed
			}
			if existingInfo.IsDir() {
				return BackendFSResult{}, ErrFSNotRegular
			}
			if req.IfAbsent {
				return BackendFSResult{}, ErrFSAlreadyExists
			}
			if req.IfVersion != "" && computeFSVersion(existingInfo) != req.IfVersion {
				return BackendFSResult{}, ErrFSVersionMismatch
			}
		} else if req.IfVersion != "" {
			return BackendFSResult{}, ErrFSVersionMismatch
		}

		parentRel := path.Dir(relPath)
		if parentRel != "." {
			if req.CreateParents {
				if err := ensureParents(root, parentRel); err != nil {
					return BackendFSResult{}, err
				}
			} else {
				pInfo, pErr := root.Lstat(parentRel)
				if pErr != nil {
					if errors.Is(pErr, os.ErrNotExist) {
						return BackendFSResult{}, ErrFSNotFound
					}
					return BackendFSResult{}, pErr
				}
				if pInfo.Mode()&os.ModeSymlink != 0 {
					return BackendFSResult{}, ErrSymlinkDisallowed
				}
				if !pInfo.IsDir() {
					return BackendFSResult{}, ErrFSNotDirectory
				}
			}
		}

		var rnd [8]byte
		_, _ = rand.Read(rnd[:])
		tmpBase := ".dsh_fs_tmp_" + hex.EncodeToString(rnd[:])
		tmpRel := tmpBase
		if parentRel != "." {
			tmpRel = parentRel + "/" + tmpBase
		}
		tf, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			return BackendFSResult{}, err
		}
		_, writeErr := tf.Write(req.Content)
		closeErr := tf.Close()
		if writeErr != nil || closeErr != nil {
			_ = root.Remove(tmpRel)
			if writeErr != nil {
				return BackendFSResult{}, writeErr
			}
			return BackendFSResult{}, closeErr
		}
		if err := root.Rename(tmpRel, relPath); err != nil {
			_ = root.Remove(tmpRel)
			return BackendFSResult{}, err
		}
		finalInfo, err := root.Lstat(relPath)
		if err != nil {
			return BackendFSResult{}, err
		}
		meta := fileInfoToMetadata(cleanAbs, finalInfo)
		return BackendFSResult{Entry: &meta}, nil

	case FSOpMkdir:
		if relPath == "." {
			meta := fileInfoToMetadata(cleanAbs, dirInfo)
			return BackendFSResult{Entry: &meta}, nil
		}
		if info, err := root.Lstat(relPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return BackendFSResult{}, ErrSymlinkDisallowed
			}
			if !info.IsDir() {
				return BackendFSResult{}, ErrFSAlreadyExists
			}
			if !req.Recursive {
				return BackendFSResult{}, ErrFSAlreadyExists
			}
			meta := fileInfoToMetadata(cleanAbs, info)
			return BackendFSResult{Entry: &meta}, nil
		}
		if req.Recursive {
			if err := ensureParents(root, relPath); err != nil {
				return BackendFSResult{}, err
			}
		} else {
			if err := root.Mkdir(relPath, 0o755); err != nil {
				if errors.Is(err, os.ErrExist) {
					return BackendFSResult{}, ErrFSAlreadyExists
				}
				if errors.Is(err, os.ErrNotExist) {
					return BackendFSResult{}, ErrFSNotFound
				}
				return BackendFSResult{}, err
			}
		}
		finalInfo, err := root.Lstat(relPath)
		if err != nil {
			return BackendFSResult{}, err
		}
		meta := fileInfoToMetadata(cleanAbs, finalInfo)
		return BackendFSResult{Entry: &meta}, nil

	case FSOpRemove:
		if isProtectedSandboxMountPath(cleanAbs) || relPath == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		info, err := root.Lstat(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return BackendFSResult{}, ErrFSNotFound
			}
			return BackendFSResult{}, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return BackendFSResult{}, ErrSymlinkDisallowed
		}
		if req.IfVersion != "" && computeFSVersion(info) != req.IfVersion {
			return BackendFSResult{}, ErrFSVersionMismatch
		}
		if info.IsDir() && !req.Recursive {
			if err := root.Remove(relPath); err != nil {
				return BackendFSResult{}, err
			}
			return BackendFSResult{}, nil
		}
		if err := root.RemoveAll(relPath); err != nil {
			return BackendFSResult{}, err
		}
		return BackendFSResult{}, nil

	case FSOpMove:
		if isProtectedSandboxMountPath(cleanAbs) || relPath == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		destMount, destRel, destCleanAbs, destRO, err := NormalizeSandboxVirtualPath(req.DestPath)
		if err != nil {
			return BackendFSResult{}, err
		}
		if destRO {
			return BackendFSResult{}, ErrReadOnlySandboxMount
		}
		if isProtectedSandboxMountPath(destCleanAbs) || destRel == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		if strings.HasPrefix(destCleanAbs, cleanAbs+"/") {
			return BackendFSResult{}, ErrInvalidSandboxPath
		}
		srcInfo, err := root.Lstat(relPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return BackendFSResult{}, ErrFSNotFound
			}
			return BackendFSResult{}, err
		}
		if srcInfo.Mode()&os.ModeSymlink != 0 {
			return BackendFSResult{}, ErrSymlinkDisallowed
		}

		var destRoot *os.Root
		if destMount == mountRoot {
			destRoot = root
		} else {
			destHostDir := strings.TrimSpace(mounts[destMount])
			if destHostDir == "" {
				return BackendFSResult{}, ErrInvalidSandboxPath
			}
			destRoot, err = os.OpenRoot(destHostDir)
			if err != nil {
				return BackendFSResult{}, err
			}
			defer destRoot.Close()
		}
		if err := checkParentNoSymlinks(destRoot, destRel); err != nil {
			return BackendFSResult{}, err
		}
		if dstInfo, dstErr := destRoot.Lstat(destRel); dstErr == nil {
			if dstInfo.Mode()&os.ModeSymlink != 0 {
				return BackendFSResult{}, ErrSymlinkDisallowed
			}
			if !req.Overwrite {
				return BackendFSResult{}, ErrFSAlreadyExists
			}
			if err := destRoot.RemoveAll(destRel); err != nil {
				return BackendFSResult{}, err
			}
		}
		if dstParent := path.Dir(destRel); dstParent != "." {
			if err := ensureParents(destRoot, dstParent); err != nil {
				return BackendFSResult{}, err
			}
		}
		if destMount == mountRoot {
			if err := root.Rename(relPath, destRel); err != nil {
				return BackendFSResult{}, err
			}
		} else {
			if srcInfo.IsDir() {
				return BackendFSResult{}, ErrInvalidSandboxPath
			}
			rf, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return BackendFSResult{}, err
			}
			data, rErr := io.ReadAll(rf)
			_ = rf.Close()
			if rErr != nil {
				return BackendFSResult{}, rErr
			}
			wf, err := destRoot.OpenFile(destRel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, srcInfo.Mode().Perm())
			if err != nil {
				return BackendFSResult{}, err
			}
			_, wErr := wf.Write(data)
			cErr := wf.Close()
			if wErr != nil || cErr != nil {
				_ = destRoot.Remove(destRel)
				if wErr != nil {
					return BackendFSResult{}, wErr
				}
				return BackendFSResult{}, cErr
			}
			_ = root.Remove(relPath)
		}
		finalInfo, err := destRoot.Lstat(destRel)
		if err != nil {
			return BackendFSResult{}, err
		}
		meta := fileInfoToMetadata(destCleanAbs, finalInfo)
		return BackendFSResult{Entry: &meta}, nil

	default:
		return BackendFSResult{}, fmt.Errorf("%w: unsupported fs op %q", ErrInvalidSandboxPath, req.Op)
	}
}

// listRegularArtifactSandboxPaths walks a host-backed /artifacts directory using os.OpenRoot (skipping symlinks)
// and returns sorted "/artifacts/<rel>" paths for auto-promotion scanning.
func listRegularArtifactSandboxPaths(hostArtifactsDir string) ([]string, error) {
	info, err := os.Lstat(hostArtifactsDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil
	}
	root, err := os.OpenRoot(hostArtifactsDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	var out []string
	var walk func(relDir string)
	walk = func(relDir string) {
		f, err := root.Open(relDir)
		if err != nil {
			return
		}
		entries, err := f.ReadDir(-1)
		_ = f.Close()
		if err != nil {
			return
		}
		for _, de := range entries {
			name := de.Name()
			if strings.HasPrefix(name, ".dsh_fs_tmp_") || strings.HasPrefix(name, ".harness-upload-") {
				continue
			}
			child := name
			if relDir != "." {
				child = relDir + "/" + name
			}
			fi, lErr := root.Lstat(child)
			if lErr != nil || fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if fi.IsDir() {
				walk(child)
				continue
			}
			if fi.Mode().IsRegular() {
				out = append(out, "/artifacts/"+child)
			}
		}
	}
	walk(".")
	sort.Strings(out)
	return out, nil
}

// syncDirTreeNoSymlinks mirrors regular files and directories from srcDir into dstDir using os.OpenRoot
// and sibling staging under <DataDir>, removing stale regular files/dirs in dstDir that no longer exist
// in srcDir, skipping all symlinks, and never wiping dstDir on archive/IO failure.
func syncDirTreeNoSymlinks(srcDir, dstDir string) error {
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := runtime.ArchiveDir(srcDir, &buf, func(slashRel string, info fs.FileInfo) bool {
		base := path.Base(slashRel)
		return strings.HasPrefix(base, ".harness-upload-") || strings.HasPrefix(base, ".dsh_fs_tmp_") || info.Mode()&os.ModeSymlink != 0
	}); err != nil {
		return err
	}
	return extractWorkspaceTarGzSafely(dstDir, &buf, 2<<30)
}

// extractWorkspaceTarGzSafely extracts a workspace tar.gz stream into a sibling staging directory next to dstDir
// (strictly inside <DataDir>, zero host /tmp usage) via os.OpenRoot, safely skipping non-regular/non-directory
// entries (TypeSymlink, TypeLink, FIFOs, devices) while strictly enforcing path-traversal, entry-count, and
// maxUncompressedBytes limits. dstDir is mutated ONLY after 100% of the archive has been validated and staged.
func extractWorkspaceTarGzSafely(dstDir string, tarGzReader io.Reader, maxUncompressedBytes int64) error {
	if maxUncompressedBytes <= 0 {
		maxUncompressedBytes = 2 << 30
	}
	cleanDst := filepath.Clean(dstDir)
	if fi, err := os.Lstat(cleanDst); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return ErrSymlinkDisallowed
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(cleanDst, 0o700); err != nil {
		return err
	}

	parentDir := filepath.Dir(cleanDst)
	stageDir, err := os.MkdirTemp(parentDir, ".ws-stage-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = os.RemoveAll(stageDir)
	}()

	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		return err
	}
	defer stageRoot.Close()

	ensureStageDir := func(relDir string) error {
		if relDir == "" || relDir == "." {
			return nil
		}
		cur := ""
		for _, part := range strings.Split(relDir, "/") {
			if part == "" || part == "." {
				continue
			}
			if cur == "" {
				cur = part
			} else {
				cur = cur + "/" + part
			}
			fi, sErr := stageRoot.Lstat(cur)
			if sErr == nil {
				if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
					return fmt.Errorf("%w: conflicting archive directory path %q", runtime.ErrInvalidArchive, cur)
				}
				continue
			}
			if !errors.Is(sErr, os.ErrNotExist) {
				return sErr
			}
			if mkErr := stageRoot.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return mkErr
			}
		}
		return nil
	}

	gz, err := gzip.NewReader(tarGzReader)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip stream: %w", runtime.ErrInvalidArchive, err)
	}

	tr := tar.NewReader(gz)
	var totalBytes int64
	entryCount := 0

	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			_ = gz.Close()
			return fmt.Errorf("%w: invalid tar stream: %w", runtime.ErrInvalidArchive, nextErr)
		}
		entryCount++
		if entryCount > runtime.MaxImportEntries {
			_ = gz.Close()
			return fmt.Errorf("%w: archive exceeds maximum entry count (%d)", runtime.ErrInvalidArchive, runtime.MaxImportEntries)
		}
		if strings.ContainsRune(hdr.Name, '\x00') || strings.ContainsRune(hdr.Name, '\\') {
			_ = gz.Close()
			return fmt.Errorf("%w: illegal path %q", runtime.ErrInvalidArchive, hdr.Name)
		}

		slashName := strings.TrimSuffix(strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./"), "/")
		if slashName == "" || slashName == "." {
			continue
		}
		if strings.HasPrefix(slashName, "/") {
			_ = gz.Close()
			return fmt.Errorf("%w: absolute path %q is not allowed", runtime.ErrInvalidArchive, hdr.Name)
		}
		for _, seg := range strings.Split(slashName, "/") {
			if seg == ".." || len(seg) > 255 {
				_ = gz.Close()
				return fmt.Errorf("%w: path traversal in %q", runtime.ErrInvalidArchive, hdr.Name)
			}
		}
		cleanRel := path.Clean(slashName)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
			_ = gz.Close()
			return fmt.Errorf("%w: illegal path %q", runtime.ErrInvalidArchive, hdr.Name)
		}
		base := path.Base(cleanRel)
		if strings.HasPrefix(base, ".harness-upload-") || strings.HasPrefix(base, ".dsh_fs_tmp_") {
			continue
		}

		// Safely skip non-regular, non-directory entries (symlinks, hardlinks, FIFOs, sockets, devices)
		// created by in-sandbox toolchains such as npm node_modules/.bin or python venv.
		if hdr.Typeflag != tar.TypeDir && hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := ensureStageDir(cleanRel); err != nil {
				_ = gz.Close()
				return err
			}
			continue
		}

		remaining := maxUncompressedBytes - totalBytes
		if hdr.Size < 0 || hdr.Size > remaining {
			_ = gz.Close()
			return fmt.Errorf("%w: uncompressed size exceeds limit", runtime.ErrInvalidArchive)
		}
		if parentRel := path.Dir(cleanRel); parentRel != "." {
			if err := ensureStageDir(parentRel); err != nil {
				_ = gz.Close()
				return err
			}
		}
		if existing, sErr := stageRoot.Lstat(cleanRel); sErr == nil && existing.IsDir() {
			_ = gz.Close()
			return fmt.Errorf("%w: conflicting file/directory entry %q", runtime.ErrInvalidArchive, cleanRel)
		}
		perm := os.FileMode(0o644)
		if hdr.Mode&0o111 != 0 {
			perm = 0o755
		}
		outFile, oErr := stageRoot.OpenFile(cleanRel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, perm)
		if oErr != nil {
			_ = gz.Close()
			return oErr
		}
		n, copyErr := io.Copy(outFile, io.LimitReader(tr, remaining+1))
		closeErr := outFile.Close()
		if copyErr != nil {
			_ = gz.Close()
			return fmt.Errorf("%w: read entry %q: %w", runtime.ErrInvalidArchive, hdr.Name, copyErr)
		}
		if closeErr != nil {
			_ = gz.Close()
			return closeErr
		}
		if n > remaining {
			_ = gz.Close()
			return fmt.Errorf("%w: uncompressed size exceeds limit", runtime.ErrInvalidArchive)
		}
		totalBytes += n
	}

	if err := gz.Close(); err != nil {
		return fmt.Errorf("%w: close gzip stream: %w", runtime.ErrInvalidArchive, err)
	}
	_ = stageRoot.Mkdir("default", 0o755)
	_ = stageRoot.Close()

	// Commit staged workspace into cleanDst while preserving cleanDst's directory inode (so container bind mounts stay live).
	dstRoot, err := os.OpenRoot(cleanDst)
	if err != nil {
		return err
	}
	if df, oErr := dstRoot.Open("."); oErr == nil {
		entries, _ := df.ReadDir(-1)
		_ = df.Close()
		for _, e := range entries {
			_ = dstRoot.RemoveAll(e.Name())
		}
	}
	_ = dstRoot.Close()

	stagedEntries, err := os.ReadDir(stageDir)
	if err != nil {
		return err
	}
	for _, se := range stagedEntries {
		if err := os.Rename(filepath.Join(stageDir, se.Name()), filepath.Join(cleanDst, se.Name())); err != nil {
			return err
		}
	}
	_ = os.MkdirAll(filepath.Join(cleanDst, "default"), 0o755)
	return nil
}

// buildSanitizedSandboxEnv strips all host control-plane and upstream API secrets from os.Environ()
// and overlays clean sandbox runtime environment variables.
func buildSanitizedSandboxEnv(sandboxID string, extra map[string]string) map[string]string {
	out := make(map[string]string, 16+len(extra))
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k := kv[:eq]
		v := kv[eq+1:]
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "HARNESS_CLOUD_") ||
			strings.HasPrefix(upper, "DSH_CLOUD_") ||
			strings.HasSuffix(upper, "_API_KEY") ||
			strings.HasSuffix(upper, "_SECRET") ||
			strings.HasSuffix(upper, "_TOKEN") ||
			strings.HasSuffix(upper, "_PASSWORD") {
			continue
		}
		switch k {
		case "PATH", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR":
			out[k] = v
		}
	}
	if out["PATH"] == "" {
		out["PATH"] = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	out["HOME"] = "/home/sandbox"
	out["TMPDIR"] = "/tmp"
	out["TERM"] = "xterm-256color"
	out["DSH_SANDBOX_ID"] = sandboxID
	for k, v := range extra {
		if validEnvNamePattern.MatchString(k) {
			out[k] = v
		}
	}
	return out
}
