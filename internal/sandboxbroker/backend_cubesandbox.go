package sandboxbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/runtime/cubesandbox"
)

// CubeBackendConfig configures CubeSandboxBackend (MicroVM + envd :49983 Connect-RPC).
type CubeBackendConfig struct {
	API               *cubesandbox.APIClient
	Envd              *cubesandbox.EnvdClient
	TemplateID        string
	Domain            string
	User              string // default "user" or "root"
	NodeID            string
	HardTTL           time.Duration
	AllowOutCIDRs     []string
	DenyOutCIDRs      []string
	ExtraBlockedPorts []int
}

type cubeSandboxEntry struct {
	mu               sync.Mutex
	sandboxID        string
	cubeID           string
	domain           string
	envdToken        string
	tenantID         string
	hostWorkspaceDir string
	paused           bool
	runningExecs     int
}

// CubeSandboxBackend implements SandboxBackend over CubeAPI (create/pause/resume/timeout/delete)
// and CubeProxy/:49983 envd (/health, /files, /process.Process/Start Connect-RPC).
type CubeSandboxBackend struct {
	cfg               CubeBackendConfig
	user              string
	hardTTLSec        int
	netCfg            *cubesandbox.SandboxNetworkConfig
	extraBlockedPorts map[int]struct{}

	mu        sync.RWMutex
	sandboxes map[string]*cubeSandboxEntry
}

// NewCubeSandboxBackend constructs a CubeSandboxBackend reusing cubesandbox.APIClient and cubesandbox.EnvdClient.
func NewCubeSandboxBackend(cfg CubeBackendConfig) (*CubeSandboxBackend, error) {
	if cfg.API == nil || cfg.Envd == nil {
		return nil, errors.New("sandboxbroker: CubeBackendConfig requires non-nil API and Envd clients")
	}
	if strings.TrimSpace(cfg.TemplateID) == "" {
		cfg.TemplateID = "dsh-tool-sandbox"
	}
	user := strings.TrimSpace(cfg.User)
	if user == "" {
		user = "root"
	}
	ttlSec := int(cfg.HardTTL.Seconds())
	if ttlSec <= 0 {
		ttlSec = 1800
	}
	deny := cfg.DenyOutCIDRs
	if len(deny) == 0 {
		deny = []string{
			"10.0.0.0/8",
			"172.16.0.0/12",
			"192.168.0.0/16",
			"100.64.0.0/10",
			"169.254.0.0/16",
		}
	}
	netCfg := &cubesandbox.SandboxNetworkConfig{
		AllowOut: append([]string(nil), cfg.AllowOutCIDRs...),
		DenyOut:  append([]string(nil), deny...),
	}
	extra := make(map[int]struct{}, len(cfg.ExtraBlockedPorts))
	for _, p := range cfg.ExtraBlockedPorts {
		if p > 0 {
			extra[p] = struct{}{}
		}
	}
	return &CubeSandboxBackend{
		cfg:               cfg,
		user:              user,
		hardTTLSec:        ttlSec,
		netCfg:            netCfg,
		extraBlockedPorts: extra,
		sandboxes:         make(map[string]*cubeSandboxEntry),
	}, nil
}

func (b *CubeSandboxBackend) Name() string { return "cubesandbox" }

func (b *CubeSandboxBackend) createCubeInternal(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) (BackendSandboxInfo, error) {
	meta := map[string]string{
		"dsh.cloud.managed":    "true",
		"dsh.cloud.role":       "tool-sandbox",
		"dsh.cloud.sandbox_id": sandboxID,
	}
	if b.cfg.NodeID != "" {
		meta["dsh.cloud.node"] = b.cfg.NodeID
	}
	if tenantID != "" {
		meta["dsh.cloud.sandbox_tenant"] = tenantID
	}

	info, err := b.cfg.API.CreateSandbox(ctx, cubesandbox.CreateSandboxRequest{
		TemplateID: b.cfg.TemplateID,
		Timeout:    b.hardTTLSec,
		AutoPause:  true,
		Metadata:   meta,
		Network:    b.netCfg,
	})
	if err != nil {
		return BackendSandboxInfo{}, err
	}

	domain := strings.TrimSpace(info.Domain)
	if domain == "" {
		domain = b.cfg.Domain
	}
	if err := b.cfg.Envd.WaitReady(ctx, info.SandboxID, domain, info.EnvdAccessToken); err != nil {
		_ = b.cfg.API.DeleteSandbox(context.Background(), info.SandboxID)
		return BackendSandboxInfo{}, err
	}

	_, err = b.cfg.Envd.RunCommand(ctx, info.SandboxID, domain, info.EnvdAccessToken, cubesandbox.CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", "mkdir -p /workspace/default /artifacts /tmp"},
		User: b.user,
	})
	if err != nil {
		_ = b.cfg.API.DeleteSandbox(context.Background(), info.SandboxID)
		return BackendSandboxInfo{}, err
	}

	entry := &cubeSandboxEntry{
		sandboxID:        sandboxID,
		cubeID:           info.SandboxID,
		domain:           domain,
		envdToken:        info.EnvdAccessToken,
		tenantID:         tenantID,
		hostWorkspaceDir: hostWorkspaceDir,
	}
	b.mu.Lock()
	b.sandboxes[sandboxID] = entry
	b.mu.Unlock()

	if tenantID != "" && hostWorkspaceDir != "" {
		if err := b.pushWorkspaceToVM(ctx, entry, hostWorkspaceDir); err != nil {
			_ = b.Destroy(context.Background(), sandboxID)
			return BackendSandboxInfo{}, err
		}
	}

	return BackendSandboxInfo{
		SandboxID:        sandboxID,
		BackendRuntimeID: info.SandboxID,
		Endpoint:         domain,
		EnvdAccessToken:  info.EnvdAccessToken,
		ImageDigest:      "cubesandbox:" + b.cfg.TemplateID,
	}, nil
}

func (b *CubeSandboxBackend) CreateWarm(ctx context.Context, sandboxID string) (BackendSandboxInfo, error) {
	return b.createCubeInternal(ctx, sandboxID, "", "")
}

func (b *CubeSandboxBackend) CreateForTenant(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) (BackendSandboxInfo, error) {
	return b.createCubeInternal(ctx, sandboxID, tenantID, hostWorkspaceDir)
}

func (b *CubeSandboxBackend) getEntry(sandboxID string) (*cubeSandboxEntry, error) {
	b.mu.RLock()
	e, ok := b.sandboxes[sandboxID]
	b.mu.RUnlock()
	if !ok {
		return nil, ErrBackendSandboxMissing
	}
	return e, nil
}

func (b *CubeSandboxBackend) pushWorkspaceToVM(ctx context.Context, entry *cubeSandboxEntry, hostWorkspaceDir string) error {
	if err := os.MkdirAll(filepath.Join(hostWorkspaceDir, "default"), 0o755); err != nil {
		return err
	}
	var tarBuf bytes.Buffer
	err := runtime.ArchiveDir(hostWorkspaceDir, &tarBuf, func(slashRel string, info fs.FileInfo) bool {
		base := path.Base(slashRel)
		return strings.HasPrefix(base, ".harness-upload-") || strings.HasPrefix(base, ".dsh_fs_tmp_") || info.Mode()&os.ModeSymlink != 0
	})
	if err != nil {
		return err
	}
	if err := b.cfg.Envd.WriteFile(ctx, entry.cubeID, entry.domain, entry.envdToken, b.user, "/tmp/.dsh_ws_init.tar.gz", tarBuf.Bytes()); err != nil {
		return err
	}
	res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", "mkdir -p /workspace && tar -xzf /tmp/.dsh_ws_init.tar.gz -C /workspace && mkdir -p /workspace/default && rm -f /tmp/.dsh_ws_init.tar.gz"},
		User: b.user,
	})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox hydrate /workspace failed (%d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (b *CubeSandboxBackend) pullWorkspaceFromVM(ctx context.Context, entry *cubeSandboxEntry, hostWorkspaceDir string) error {
	if strings.TrimSpace(hostWorkspaceDir) == "" {
		return nil
	}
	res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", "tar -czf /tmp/.dsh_ws_sync.tar.gz -C /workspace ."},
		User: b.user,
	})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox archive /workspace failed (%d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	var tarBuf bytes.Buffer
	if err := b.cfg.Envd.ReadFile(ctx, entry.cubeID, entry.domain, entry.envdToken, b.user, "/tmp/.dsh_ws_sync.tar.gz", &tarBuf); err != nil {
		return err
	}
	_, _ = b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", "rm -f /tmp/.dsh_ws_sync.tar.gz"},
		User: b.user,
	})

	return extractWorkspaceTarGzSafely(hostWorkspaceDir, &tarBuf, 2<<30)
}

func (b *CubeSandboxBackend) BindTenant(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	if entry.tenantID != "" && entry.tenantID != tenantID {
		entry.mu.Unlock()
		return ErrTaintViolation
	}
	entry.tenantID = tenantID
	entry.hostWorkspaceDir = hostWorkspaceDir
	entry.mu.Unlock()

	return b.pushWorkspaceToVM(ctx, entry, hostWorkspaceDir)
}

func (b *CubeSandboxBackend) Pause(ctx context.Context, sandboxID string) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	hostWS := entry.hostWorkspaceDir
	cubeID := entry.cubeID
	entry.mu.Unlock()

	if hostWS != "" {
		if err := b.pullWorkspaceFromVM(ctx, entry, hostWS); err != nil {
			return err
		}
	}
	if err := b.cfg.API.PauseSandbox(ctx, cubeID); err != nil {
		if errors.Is(err, cubesandbox.ErrNotFound) {
			return ErrBackendSandboxMissing
		}
		return err
	}
	entry.mu.Lock()
	entry.paused = true
	entry.mu.Unlock()
	return nil
}

func (b *CubeSandboxBackend) Resume(ctx context.Context, sandboxID, hostWorkspaceDir string, hostWorkspaceDirty bool) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	if hostWorkspaceDir != "" {
		entry.hostWorkspaceDir = hostWorkspaceDir
	}
	cubeID := entry.cubeID
	hostWS := entry.hostWorkspaceDir
	entry.mu.Unlock()

	info, err := b.cfg.API.ResumeSandbox(ctx, cubeID, b.hardTTLSec)
	if err != nil {
		if errors.Is(err, cubesandbox.ErrNotFound) {
			return ErrBackendSandboxMissing
		}
		return err
	}
	entry.mu.Lock()
	if info.EnvdAccessToken != "" {
		entry.envdToken = info.EnvdAccessToken
	}
	if info.Domain != "" {
		entry.domain = info.Domain
	}
	domain := entry.domain
	tok := entry.envdToken
	entry.paused = false
	entry.mu.Unlock()

	if err := b.cfg.Envd.WaitReady(ctx, cubeID, domain, tok); err != nil {
		return err
	}
	if hostWorkspaceDirty && hostWS != "" {
		return b.pushWorkspaceToVM(ctx, entry, hostWS)
	}
	return nil
}

func (b *CubeSandboxBackend) Destroy(ctx context.Context, sandboxID string) error {
	b.mu.Lock()
	entry, ok := b.sandboxes[sandboxID]
	if ok {
		delete(b.sandboxes, sandboxID)
	}
	b.mu.Unlock()
	if !ok {
		return nil
	}
	entry.mu.Lock()
	paused := entry.paused
	hostWS := entry.hostWorkspaceDir
	cubeID := entry.cubeID
	entry.mu.Unlock()

	if !paused && hostWS != "" {
		_ = b.pullWorkspaceFromVM(ctx, entry, hostWS)
	}
	return b.cfg.API.DeleteSandbox(ctx, cubeID)
}

func (b *CubeSandboxBackend) RenewTTL(ctx context.Context, sandboxID string, ttl time.Duration) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	sec := int(ttl.Seconds())
	if sec <= 0 {
		sec = b.hardTTLSec
	}
	if err := b.cfg.API.SetTimeout(ctx, entry.cubeID, sec); err != nil {
		if errors.Is(err, cubesandbox.ErrNotFound) {
			return ErrBackendSandboxMissing
		}
		return err
	}
	return nil
}

func (b *CubeSandboxBackend) ListManaged(ctx context.Context) ([]ManagedBackendSandbox, error) {
	items, err := b.cfg.API.ListSandboxes(ctx, []string{"running", "paused"})
	if err != nil {
		return nil, err
	}
	out := make([]ManagedBackendSandbox, 0)
	for _, item := range items {
		if item.Metadata["dsh.cloud.managed"] != "true" || item.Metadata["dsh.cloud.role"] != "tool-sandbox" {
			continue
		}
		sbxID := item.Metadata["dsh.cloud.sandbox_id"]
		if sbxID == "" {
			sbxID = item.SandboxID
		}
		st := StateActive
		if item.Metadata["dsh.cloud.sandbox_tenant"] == "" {
			st = StateWarmPool
		}
		if strings.EqualFold(item.State, "paused") {
			st = StatePaused
		}
		out = append(out, ManagedBackendSandbox{
			SandboxID:        sbxID,
			BackendRuntimeID: item.SandboxID,
			TaintedTenantID:  item.Metadata["dsh.cloud.sandbox_tenant"],
			NodeID:           item.Metadata["dsh.cloud.node"],
			State:            st,
		})
	}
	return out, nil
}

// AdoptReconciledSandbox registers a reconciled MicroVM back into CubeSandboxBackend's live handle map.
func (b *CubeSandboxBackend) AdoptReconciledSandbox(sandboxID, cubeID, domain, envdToken, tenantID, hostWorkspaceDir string, paused bool) {
	if strings.TrimSpace(domain) == "" {
		domain = b.cfg.Domain
	}
	b.mu.Lock()
	b.sandboxes[sandboxID] = &cubeSandboxEntry{
		sandboxID:        sandboxID,
		cubeID:           cubeID,
		domain:           domain,
		envdToken:        envdToken,
		tenantID:         tenantID,
		hostWorkspaceDir: hostWorkspaceDir,
		paused:           paused,
	}
	b.mu.Unlock()
}

func (b *CubeSandboxBackend) Exec(ctx context.Context, sandboxID string, spec BackendExecSpec) (BackendExecResult, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendExecResult{}, err
	}
	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" {
		cwd = defaultVirtualCwd
	}

	stdinRemote := ""
	if len(spec.Stdin) > 0 {
		stdinRemote = "/tmp/.dsh_in_" + spec.ExecID
		if err := b.cfg.Envd.WriteFile(ctx, entry.cubeID, entry.domain, entry.envdToken, b.user, stdinRemote, spec.Stdin); err != nil {
			return BackendExecResult{}, err
		}
	}
	epRemote := "/tmp/.dsh_ep_" + spec.ExecID

	cmdName := spec.Cmd
	cmdArgs := append([]string(nil), spec.Args...)
	capturedMode := false
	if spec.CaptureShell {
		if shellBin, login, userScript, ok := IsShellCommand(cmdName, cmdArgs); ok {
			capturedMode = true
			wrapped := BuildCapturedShellScript(spec.Umask, userScript, epRemote)
			if path.Base(shellBin) == "bash" && login {
				cmdArgs = []string{"-lc", wrapped}
			} else {
				cmdArgs = []string{"-c", wrapped}
			}
		}
	}

	var wrapperArgs []string
	if stdinRemote != "" {
		inner := `exec < "$1"; rm -f "$1"; shift; exec "$@"`
		wrapperArgs = append([]string{"-c", inner, "dsh-cube", stdinRemote, cmdName}, cmdArgs...)
	} else {
		inner := `exec "$@"`
		wrapperArgs = append([]string{"-c", inner, "dsh-cube", cmdName}, cmdArgs...)
	}

	entry.mu.Lock()
	entry.runningExecs++
	cubeID := entry.cubeID
	domain := entry.domain
	tok := entry.envdToken
	entry.mu.Unlock()
	defer func() {
		entry.mu.Lock()
		if entry.runningExecs > 0 {
			entry.runningExecs--
		}
		entry.mu.Unlock()
	}()

	collector := newCappedOutputCollector(spec.MaxOutputBytes)
	outW := collector.Writer()
	errW := collector.Writer()

	var pidMu sync.Mutex
	remotePID := 0
	exitCode, runErr := b.cfg.Envd.StartProcessStream(
		ctx,
		cubeID,
		domain,
		tok,
		cubesandbox.CommandRequest{
			Cmd:  "setsid",
			Args: append([]string{"/bin/sh"}, wrapperArgs...),
			User: b.user,
			Cwd:  cwd,
			Envs: spec.Env,
		},
		func(pid int) {
			pidMu.Lock()
			remotePID = pid
			pidMu.Unlock()
		},
		outW,
		errW,
	)

	pidMu.Lock()
	finalPID := remotePID
	pidMu.Unlock()
	if finalPID <= 0 {
		finalPID = 1
	}

	if ctx.Err() != nil && finalPID > 1 {
		_ = b.KillProcessGroup(context.Background(), sandboxID, finalPID, 200*time.Millisecond)
	}

	res := BackendExecResult{
		PID:       finalPID,
		PGID:      finalPID,
		ExitCode:  exitCode,
		Stdout:    outW.String(),
		Stderr:    errW.String(),
		Truncated: collector.Truncated(),
	}

	if capturedMode {
		var epBuf bytes.Buffer
		if rErr := b.cfg.Envd.ReadFile(context.Background(), cubeID, domain, tok, b.user, epRemote, &epBuf); rErr == nil {
			res.CapturedCwd, res.CapturedUmask, res.CapturedEnv = ParseShellEpilogue(epBuf.Bytes())
		}
		_, _ = b.cfg.Envd.RunCommand(context.Background(), cubeID, domain, tok, cubesandbox.CommandRequest{
			Cmd:  "/bin/sh",
			Args: []string{"-c", "rm -f " + shellSingleQuote(epRemote)},
			User: b.user,
		})
	}
	if runErr != nil {
		return res, runErr
	}
	return res, nil
}

func (b *CubeSandboxBackend) KillProcessGroup(ctx context.Context, sandboxID string, pgid int, grace time.Duration) error {
	if pgid <= 1 {
		return ErrInvalidSandboxPath
	}
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	if grace <= 0 {
		grace = 200 * time.Millisecond
	}
	sec := fmt.Sprintf("%.2f", grace.Seconds())
	script := fmt.Sprintf("kill -TERM -%d 2>/dev/null || kill -TERM %d 2>/dev/null || true; sleep %s; kill -KILL -%d 2>/dev/null || kill -KILL %d 2>/dev/null || true", pgid, pgid, sec, pgid, pgid)
	_, err = b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", script},
		User: b.user,
	})
	return err
}

func (b *CubeSandboxBackend) OpenPTY(_ context.Context, _ string, _ PTYOpenSpec) (PTYHandle, error) {
	return nil, errors.New("cubesandbox: interactive raw PTY requires envd stream terminal")
}

func (b *CubeSandboxBackend) InspectActivity(_ context.Context, sandboxID string) (BackendActivity, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendActivity{}, err
	}
	entry.mu.Lock()
	running := entry.runningExecs
	entry.mu.Unlock()
	return BackendActivity{
		RunningExecs: running,
		PTY: PTYActivitySnapshot{
			Terminals: make([]TerminalActivityItem, 0),
		},
	}, nil
}

func (b *CubeSandboxBackend) FS(ctx context.Context, sandboxID string, req BackendFSRequest) (BackendFSResult, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendFSResult{}, err
	}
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

	statRemote := func(mRoot, rPath, target string, allowLeafSymlink bool) (FSEntryMetadata, error) {
		qTarget := shellSingleQuote(target)
		qRoot := shellSingleQuote(mRoot)
		parentRel := ""
		if rPath != "" && rPath != "." {
			if p := path.Dir(rPath); p != "." && p != "/" {
				parentRel = p
			}
		}
		qParentRel := shellSingleQuote(parentRel)

		// Walk every prefix component from mRoot first: if mRoot or any intermediate parent directory is a symlink,
		// exit 43 -> ErrSymlinkDisallowed (403 FORBIDDEN), even for FSOpLstat or non-existent leaf writes!
		script := fmt.Sprintf(`
cur=%s
if [ -L "$cur" ]; then exit 43; fi
if [ -n %s ]; then
  OLD_IFS="$IFS"
  IFS="/"
  for seg in %s; do
    [ -n "$seg" ] || continue
    [ "$seg" = "." ] && continue
    cur="$cur/$seg"
    if [ -L "$cur" ]; then exit 43; fi
  done
  IFS="$OLD_IFS"
fi
if [ -L %s ]; then printf 'symlink|0|0\n'; elif [ -d %s ]; then printf 'directory|0|0\n'; elif [ -f %s ]; then sz=$(wc -c < %s); printf 'file|%%s|0\n' "$sz"; elif [ -e %s ]; then printf 'other|0|0\n'; else exit 44; fi
`, qRoot, qParentRel, qParentRel, qTarget, qTarget, qTarget, qTarget, qTarget)

		res, rErr := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
			Cmd: "/bin/sh", Args: []string{"-c", script}, User: b.user,
		})
		if rErr != nil {
			return FSEntryMetadata{}, rErr
		}
		if res.ExitCode == 43 {
			return FSEntryMetadata{}, ErrSymlinkDisallowed
		}
		if res.ExitCode == 44 {
			return FSEntryMetadata{}, ErrFSNotFound
		}
		if res.ExitCode != 0 {
			return FSEntryMetadata{}, fmt.Errorf("cubesandbox stat %s failed: %s", target, res.Stderr)
		}
		parts := strings.Split(strings.TrimSpace(res.Stdout), "|")
		typ := parts[0]
		var sz int64
		if len(parts) > 1 {
			sz, _ = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		}
		if typ == "symlink" && !allowLeafSymlink {
			return FSEntryMetadata{}, ErrSymlinkDisallowed
		}
		name := path.Base(target)
		ext := ""
		if typ == "file" {
			ext = strings.ToLower(path.Ext(name))
		}
		return FSEntryMetadata{
			Name:      name,
			Path:      target,
			Type:      typ,
			IsDir:     typ == "directory",
			IsSymlink: typ == "symlink",
			Size:      sz,
			Version:   fmt.Sprintf("v1:%x:%s", sz, typ),
			ModTime:   time.Now().UTC(),
			Ext:       ext,
		}, nil
	}

	switch req.Op {
	case FSOpLstat:
		meta, err := statRemote(mountRoot, relPath, cleanAbs, true)
		if err != nil {
			return BackendFSResult{}, err
		}
		return BackendFSResult{Entry: &meta}, nil
	case FSOpStat:
		meta, err := statRemote(mountRoot, relPath, cleanAbs, false)
		if err != nil {
			return BackendFSResult{}, err
		}
		return BackendFSResult{Entry: &meta}, nil
	case FSOpRead:
		meta, err := statRemote(mountRoot, relPath, cleanAbs, false)
		if err != nil {
			return BackendFSResult{}, err
		}
		if meta.Type != "file" {
			return BackendFSResult{}, ErrFSNotRegular
		}
		if req.MaxBytes > 0 && meta.Size > req.MaxBytes && req.Length <= 0 {
			return BackendFSResult{}, ErrFSTooLarge
		}
		var buf bytes.Buffer
		if err := b.cfg.Envd.ReadFile(ctx, entry.cubeID, entry.domain, entry.envdToken, b.user, cleanAbs, &buf); err != nil {
			return BackendFSResult{}, err
		}
		data := buf.Bytes()
		if req.Offset > 0 {
			if req.Offset >= int64(len(data)) {
				data = nil
			} else {
				data = data[req.Offset:]
			}
		}
		if req.Length > 0 && int64(len(data)) > req.Length {
			data = data[:req.Length]
		}
		if req.MaxBytes > 0 && int64(len(data)) > req.MaxBytes {
			return BackendFSResult{}, ErrFSTooLarge
		}
		return BackendFSResult{Entry: &meta, Content: data}, nil
	case FSOpWrite:
		if relPath == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		existing, sErr := statRemote(mountRoot, relPath, cleanAbs, false)
		if errors.Is(sErr, ErrSymlinkDisallowed) {
			return BackendFSResult{}, ErrSymlinkDisallowed
		}
		if sErr != nil && !errors.Is(sErr, ErrFSNotFound) {
			return BackendFSResult{}, sErr
		}
		if sErr == nil {
			if existing.IsDir {
				return BackendFSResult{}, ErrFSNotRegular
			}
			if req.IfAbsent {
				return BackendFSResult{}, ErrFSAlreadyExists
			}
			if req.IfVersion != "" && existing.Version != req.IfVersion {
				return BackendFSResult{}, ErrFSVersionMismatch
			}
		} else if req.IfVersion != "" {
			return BackendFSResult{}, ErrFSVersionMismatch
		}
		if parentRel := path.Dir(relPath); parentRel != "." {
			parentAbs := mountRoot + "/" + parentRel
			pMeta, pErr := statRemote(mountRoot, parentRel, parentAbs, false)
			if errors.Is(pErr, ErrSymlinkDisallowed) {
				return BackendFSResult{}, ErrSymlinkDisallowed
			}
			if pErr == nil && !pMeta.IsDir {
				return BackendFSResult{}, ErrFSNotDirectory
			}
			if errors.Is(pErr, ErrFSNotFound) && !req.CreateParents {
				return BackendFSResult{}, ErrFSNotFound
			}
		}
		if err := b.cfg.Envd.WriteFile(ctx, entry.cubeID, entry.domain, entry.envdToken, b.user, cleanAbs, req.Content); err != nil {
			return BackendFSResult{}, err
		}
		meta, err := statRemote(mountRoot, relPath, cleanAbs, false)
		if err != nil {
			return BackendFSResult{}, err
		}
		return BackendFSResult{Entry: &meta}, nil
	case FSOpMkdir:
		existing, sErr := statRemote(mountRoot, relPath, cleanAbs, false)
		if errors.Is(sErr, ErrSymlinkDisallowed) {
			return BackendFSResult{}, ErrSymlinkDisallowed
		}
		if sErr == nil {
			if !existing.IsDir || !req.Recursive {
				return BackendFSResult{}, ErrFSAlreadyExists
			}
			return BackendFSResult{Entry: &existing}, nil
		}
		flag := "-p"
		if !req.Recursive {
			flag = ""
		}
		script := "mkdir " + flag + " " + shellSingleQuote(cleanAbs)
		res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
			Cmd: "/bin/sh", Args: []string{"-c", script}, User: b.user,
		})
		if err != nil || res.ExitCode != 0 {
			return BackendFSResult{}, fmt.Errorf("cubesandbox mkdir failed: %v %s", err, res.Stderr)
		}
		meta, mErr := statRemote(mountRoot, relPath, cleanAbs, false)
		if mErr != nil {
			return BackendFSResult{}, mErr
		}
		return BackendFSResult{Entry: &meta}, nil
	case FSOpRemove:
		if isProtectedSandboxMountPath(cleanAbs) || relPath == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		if _, err := statRemote(mountRoot, relPath, cleanAbs, false); err != nil {
			return BackendFSResult{}, err
		}
		rmCmd := "rm -f " + shellSingleQuote(cleanAbs)
		if req.Recursive {
			rmCmd = "rm -rf " + shellSingleQuote(cleanAbs)
		}
		res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
			Cmd: "/bin/sh", Args: []string{"-c", rmCmd}, User: b.user,
		})
		if err != nil || res.ExitCode != 0 {
			return BackendFSResult{}, fmt.Errorf("cubesandbox remove failed: %v %s", err, res.Stderr)
		}
		return BackendFSResult{}, nil
	case FSOpMove:
		if isProtectedSandboxMountPath(cleanAbs) || relPath == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		dstMount, dstRel, dstClean, dstRO, err := NormalizeSandboxVirtualPath(req.DestPath)
		if err != nil {
			return BackendFSResult{}, err
		}
		if dstRO {
			return BackendFSResult{}, ErrReadOnlySandboxMount
		}
		if isProtectedSandboxMountPath(dstClean) || dstRel == "." {
			return BackendFSResult{}, ErrProtectedSandboxPath
		}
		if strings.HasPrefix(dstClean, cleanAbs+"/") {
			return BackendFSResult{}, ErrInvalidSandboxPath
		}
		if _, err := statRemote(mountRoot, relPath, cleanAbs, false); err != nil {
			return BackendFSResult{}, err
		}
		if _, dstErr := statRemote(dstMount, dstRel, dstClean, false); errors.Is(dstErr, ErrSymlinkDisallowed) {
			return BackendFSResult{}, ErrSymlinkDisallowed
		} else if dstErr == nil && !req.Overwrite {
			return BackendFSResult{}, ErrFSAlreadyExists
		}
		script := fmt.Sprintf("mkdir -p %s && mv %s %s", shellSingleQuote(path.Dir(dstClean)), shellSingleQuote(cleanAbs), shellSingleQuote(dstClean))
		res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
			Cmd: "/bin/sh", Args: []string{"-c", script}, User: b.user,
		})
		if err != nil || res.ExitCode != 0 {
			return BackendFSResult{}, fmt.Errorf("cubesandbox move failed: %v %s", err, res.Stderr)
		}
		meta, mErr := statRemote(dstMount, dstRel, dstClean, false)
		if mErr != nil {
			return BackendFSResult{}, mErr
		}
		return BackendFSResult{Entry: &meta}, nil
	case FSOpList:
		meta, err := statRemote(mountRoot, relPath, cleanAbs, false)
		if err != nil {
			return BackendFSResult{}, err
		}
		if !meta.IsDir {
			return BackendFSResult{}, ErrFSNotDirectory
		}
		q := shellSingleQuote(cleanAbs)
		script := fmt.Sprintf(`for f in %s/* %s/.[!.]*; do [ -e "$f" ] || [ -L "$f" ] || continue; b=$(basename "$f"); if [ -L "$f" ]; then printf 'symlink|0|%%s\n' "$b"; elif [ -d "$f" ]; then printf 'directory|0|%%s\n' "$b"; elif [ -f "$f" ]; then sz=$(wc -c < "$f"); printf 'file|%%s|%%s\n' "$sz" "$b"; fi; done`, q, q)
		res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
			Cmd: "/bin/sh", Args: []string{"-c", script}, User: b.user,
		})
		if err != nil {
			return BackendFSResult{}, err
		}
		entries := make([]FSEntryMetadata, 0)
		for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, "|", 3)
			if len(parts) != 3 {
				continue
			}
			typ, szStr, name := parts[0], parts[1], parts[2]
			sz, _ := strconv.ParseInt(szStr, 10, 64)
			childPath := cleanAbs + "/" + name
			ext := ""
			if typ == "file" {
				ext = strings.ToLower(path.Ext(name))
			}
			entries = append(entries, FSEntryMetadata{
				Name:      name,
				Path:      childPath,
				Type:      typ,
				IsDir:     typ == "directory",
				IsSymlink: typ == "symlink",
				Size:      sz,
				Version:   fmt.Sprintf("v1:%x:%s", sz, typ),
				ModTime:   time.Now().UTC(),
				Ext:       ext,
			})
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].IsDir != entries[j].IsDir {
				return entries[i].IsDir
			}
			return entries[i].Name < entries[j].Name
		})
		return BackendFSResult{Entries: entries}, nil
	default:
		return BackendFSResult{}, ErrInvalidSandboxPath
	}
}

func (b *CubeSandboxBackend) ArtifactSource(_ context.Context, sandboxID string) (artifactstore.ArtifactSource, io.Closer, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, nil, err
	}
	src := artifactstore.FuncArtifactSource{
		StatFn: func(ctx context.Context, relPath string) (artifactstore.ArtifactSourceInfo, error) {
			remotePath := "/artifacts/" + strings.TrimPrefix(relPath, "/")
			q := shellSingleQuote(remotePath)
			// Walk every prefix segment inside /artifacts to reject symlinked directories as well as symlinked files!
			script := fmt.Sprintf(`
cur="/artifacts"
OLD_IFS="$IFS"
IFS="/"
for seg in %s; do
  [ -n "$seg" ] || continue
  cur="$cur/$seg"
  if [ -L "$cur" ]; then printf 'symlink|0\n'; exit 0; fi
done
IFS="$OLD_IFS"
if [ ! -e %s ]; then exit 44; fi
if [ -d %s ]; then printf 'dir|0\n'; exit 0; fi
if [ -f %s ]; then sz=$(wc -c < %s); printf 'reg|%%s\n' "$sz"; exit 0; fi
printf 'other|0\n'
`, shellSingleQuote(strings.TrimPrefix(relPath, "/")), q, q, q, q)
			res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
				Cmd: "/bin/sh", Args: []string{"-c", script}, User: b.user,
			})
			if err != nil {
				return artifactstore.ArtifactSourceInfo{}, err
			}
			if res.ExitCode == 44 {
				return artifactstore.ArtifactSourceInfo{}, artifactstore.ErrArtifactNotFound
			}
			kind, szStr, _ := strings.Cut(strings.TrimSpace(res.Stdout), "|")
			sz, _ := strconv.ParseInt(strings.TrimSpace(szStr), 10, 64)
			switch kind {
			case "symlink":
				return artifactstore.ArtifactSourceInfo{IsSymlink: true}, nil
			case "dir":
				return artifactstore.ArtifactSourceInfo{IsDir: true}, nil
			case "reg":
				return artifactstore.ArtifactSourceInfo{Size: sz, IsRegular: true}, nil
			default:
				return artifactstore.ArtifactSourceInfo{}, nil
			}
		},
		OpenFn: func(ctx context.Context, relPath string) (io.ReadCloser, error) {
			remotePath := "/artifacts/" + strings.TrimPrefix(relPath, "/")
			var buf bytes.Buffer
			if err := b.cfg.Envd.ReadFile(ctx, entry.cubeID, entry.domain, entry.envdToken, b.user, remotePath, &buf); err != nil {
				return nil, err
			}
			return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
		},
	}
	return src, io.NopCloser(strings.NewReader("")), nil
}

func (b *CubeSandboxBackend) ListArtifactCandidates(ctx context.Context, sandboxID string) ([]string, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", "find /artifacts -type f 2>/dev/null || true"},
		User: b.user,
	})
	if err != nil || res.ExitCode != 0 {
		return nil, nil
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "/artifacts/") {
			out = append(out, trimmed)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (b *CubeSandboxBackend) DiscoverPorts(ctx context.Context, sandboxID string) ([]DiscoveredPort, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	res, err := b.cfg.Envd.RunCommand(ctx, entry.cubeID, entry.domain, entry.envdToken, cubesandbox.CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", "cat /proc/net/tcp /proc/net/tcp6 2>/dev/null || true"},
		User: b.user,
	})
	if err != nil || res.ExitCode != 0 {
		return make([]DiscoveredPort, 0), nil
	}
	return parseRawProcNetListenPorts(res.Stdout, b.extraBlockedPorts), nil
}

func (b *CubeSandboxBackend) DialPort(ctx context.Context, sandboxID string, port int) (net.Conn, string, error) {
	if !ValidateSandboxPreviewPort(port, b.extraBlockedPorts) {
		return nil, "", ErrDisallowedPreviewPort
	}
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, "", err
	}
	conn, host, err := b.cfg.Envd.DialPort(ctx, entry.cubeID, entry.domain, port)
	if err != nil {
		return nil, "", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}
	return conn, host, nil
}
