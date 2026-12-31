package sandboxbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
)

// ContainerCommandSpec describes an invocation of the docker or podman CLI.
type ContainerCommandSpec struct {
	Binary         string
	Args           []string
	Stdin          []byte
	MaxOutputBytes int
}

// ContainerCommandOutput reports the captured stdout/stderr and exit code of a docker/podman CLI call.
type ContainerCommandOutput struct {
	ExitCode  int
	Stdout    string
	Stderr    string
	Truncated bool
}

// ContainerCommandRunner executes docker/podman CLI subcommands (injectable in unit tests when no local images exist).
type ContainerCommandRunner func(ctx context.Context, spec ContainerCommandSpec) (ContainerCommandOutput, error)

// ContainerBackendConfig configures ContainerSandboxBackend (Docker or Podman).
type ContainerBackendConfig struct {
	Binary            string // "docker" or "podman"
	Image             string
	DataDir           string
	HostDataDir       string // optional host path prefix when control plane runs inside a container
	NodeID            string
	SkillsDir         string
	PluginStoreDir    string
	CPUs              string // e.g. "1.0"
	Memory            string // e.g. "1024m"
	PidsLimit         int    // default 512
	ExtraBlockedPorts []int
	Runner            ContainerCommandRunner
}

type containerSandboxEntry struct {
	mu               sync.Mutex
	sandboxID        string
	containerName    string
	tenantID         string
	paused           bool
	warmSlotMode     bool
	sandboxDir       string
	workspaceSlotDir string
	hostWorkspaceDir string
	tmpDir           string
	artifactsDir     string
	runningExecs     int
}

// ContainerSandboxBackend orchestrates tool sandboxes via Docker or Podman CLI (`create/start/pause/unpause/rm/exec`)
// with `--cap-drop=ALL`, `--security-opt=no-new-privileges`, `:ro` `/opt/skills` & `/opt/dsh-plugin-store` mounts,
// and `dsh.cloud.role=tool-sandbox` labels (never colliding with `PodmanDriver.ListManaged`).
type ContainerSandboxBackend struct {
	cfg               ContainerBackendConfig
	binary            string
	pidsLimit         int
	runner            ContainerCommandRunner
	extraBlockedPorts map[int]struct{}

	mu        sync.RWMutex
	sandboxes map[string]*containerSandboxEntry
}

// NewContainerSandboxBackend constructs a Docker/Podman tool sandbox backend.
func NewContainerSandboxBackend(cfg ContainerBackendConfig) (*ContainerSandboxBackend, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("sandboxbroker: ContainerBackendConfig.DataDir is required")
	}
	bin := strings.TrimSpace(cfg.Binary)
	if bin == "" {
		bin = "docker"
	}
	if strings.TrimSpace(cfg.Image) == "" {
		cfg.Image = "harness-cloud-sandbox:latest"
	}
	pids := cfg.PidsLimit
	if pids <= 0 {
		pids = 512
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "sandboxes"), 0o700); err != nil {
		return nil, err
	}
	runner := cfg.Runner
	if runner == nil {
		runner = defaultContainerCommandRunner
	}
	extra := make(map[int]struct{}, len(cfg.ExtraBlockedPorts))
	for _, p := range cfg.ExtraBlockedPorts {
		if p > 0 {
			extra[p] = struct{}{}
		}
	}
	return &ContainerSandboxBackend{
		cfg:               cfg,
		binary:            bin,
		pidsLimit:         pids,
		runner:            runner,
		extraBlockedPorts: extra,
		sandboxes:         make(map[string]*containerSandboxEntry),
	}, nil
}

func (b *ContainerSandboxBackend) Name() string {
	if strings.Contains(strings.ToLower(b.binary), "podman") {
		return "podman"
	}
	return "docker"
}

func defaultContainerCommandRunner(ctx context.Context, spec ContainerCommandSpec) (ContainerCommandOutput, error) {
	cmd := exec.CommandContext(ctx, spec.Binary, spec.Args...)
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	collector := newCappedOutputCollector(spec.MaxOutputBytes)
	outW := collector.Writer()
	errW := collector.Writer()
	cmd.Stdout = outW
	cmd.Stderr = errW

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return ContainerCommandOutput{}, err
		}
	}
	return ContainerCommandOutput{
		ExitCode:  exitCode,
		Stdout:    outW.String(),
		Stderr:    errW.String(),
		Truncated: collector.Truncated(),
	}, nil
}

func (b *ContainerSandboxBackend) toHostVolumeSource(localPath string) string {
	hostPrefix := strings.TrimSpace(b.cfg.HostDataDir)
	if hostPrefix == "" {
		return localPath
	}
	rel, err := filepath.Rel(b.cfg.DataDir, localPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return localPath
	}
	return filepath.Join(hostPrefix, rel)
}

func (b *ContainerSandboxBackend) createContainerInternal(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string, warm bool) (BackendSandboxInfo, error) {
	sbxDir := filepath.Join(b.cfg.DataDir, "sandboxes", sandboxID)
	slotDir := filepath.Join(sbxDir, "workspace-slot")
	tmpDir := filepath.Join(sbxDir, "tmp")
	artifactsDir := filepath.Join(sbxDir, "artifacts")

	for _, d := range []string{sbxDir, tmpDir, artifactsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return BackendSandboxInfo{}, err
		}
	}

	wsMountLocal := slotDir
	if !warm && hostWorkspaceDir != "" {
		if err := os.MkdirAll(filepath.Join(hostWorkspaceDir, "default"), 0o755); err != nil {
			return BackendSandboxInfo{}, err
		}
		wsMountLocal = hostWorkspaceDir
	} else {
		if err := os.MkdirAll(slotDir, 0o700); err != nil {
			return BackendSandboxInfo{}, err
		}
		_ = os.MkdirAll(filepath.Join(slotDir, "default"), 0o755)
	}

	containerName := "dsh-sbx-" + sandboxID
	args := []string{
		"create",
		"--name", containerName,
		"--label", "dsh.cloud.managed=true",
		"--label", "dsh.cloud.role=tool-sandbox",
		"--label", "dsh.cloud.sandbox_id=" + sandboxID,
	}
	if b.cfg.NodeID != "" {
		args = append(args, "--label", "dsh.cloud.node="+b.cfg.NodeID)
	}
	if tenantID != "" {
		args = append(args, "--label", "dsh.cloud.sandbox_tenant="+tenantID)
	}
	args = append(args,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		fmt.Sprintf("--pids-limit=%d", b.pidsLimit),
	)
	if b.cfg.CPUs != "" {
		args = append(args, "--cpus="+b.cfg.CPUs)
	}
	if b.cfg.Memory != "" {
		args = append(args, "--memory="+b.cfg.Memory, "--memory-swap="+b.cfg.Memory)
	}
	if b.Name() == "podman" && os.Geteuid() != 0 {
		args = append(args, "--userns=keep-id:uid=1000,gid=1000")
	} else {
		uid := os.Geteuid()
		gid := os.Getegid()
		if uid == 0 {
			uid, gid = 1000, 1000
		}
		args = append(args, fmt.Sprintf("--user=%d:%d", uid, gid))
		if b.Name() == "docker" {
			args = append(args, "--add-host=host.containers.internal:host-gateway")
		}
	}

	args = append(args,
		"-v", b.toHostVolumeSource(wsMountLocal)+":/workspace:rw",
		"-v", b.toHostVolumeSource(tmpDir)+":/tmp:rw",
		"-v", b.toHostVolumeSource(artifactsDir)+":/artifacts:rw",
	)
	if strings.TrimSpace(b.cfg.SkillsDir) != "" {
		args = append(args, "-v", b.toHostVolumeSource(b.cfg.SkillsDir)+":/opt/skills:ro")
	}
	if strings.TrimSpace(b.cfg.PluginStoreDir) != "" {
		args = append(args, "-v", b.toHostVolumeSource(b.cfg.PluginStoreDir)+":/opt/dsh-plugin-store:ro")
	}
	args = append(args,
		"-e", "HOME=/tmp",
		"-e", "TMPDIR=/tmp",
		"-e", "DSH_SANDBOX_ID="+sandboxID,
		"-w", "/workspace/default",
		b.cfg.Image,
		"/bin/sh", "-c", "mkdir -p /workspace/default && exec sleep 2147483647",
	)

	createOut, err := b.runner(ctx, ContainerCommandSpec{Binary: b.binary, Args: args})
	if err != nil || createOut.ExitCode != 0 {
		_ = os.RemoveAll(sbxDir)
		if err != nil {
			return BackendSandboxInfo{}, err
		}
		return BackendSandboxInfo{}, fmt.Errorf("%s create failed (%d): %s", b.binary, createOut.ExitCode, strings.TrimSpace(createOut.Stderr))
	}

	startOut, err := b.runner(ctx, ContainerCommandSpec{Binary: b.binary, Args: []string{"start", containerName}})
	if err != nil || startOut.ExitCode != 0 {
		_, _ = b.runner(context.Background(), ContainerCommandSpec{Binary: b.binary, Args: []string{"rm", "-f", containerName}})
		_ = os.RemoveAll(sbxDir)
		if err != nil {
			return BackendSandboxInfo{}, err
		}
		return BackendSandboxInfo{}, fmt.Errorf("%s start failed (%d): %s", b.binary, startOut.ExitCode, strings.TrimSpace(startOut.Stderr))
	}

	entry := &containerSandboxEntry{
		sandboxID:        sandboxID,
		containerName:    containerName,
		tenantID:         tenantID,
		warmSlotMode:     warm,
		sandboxDir:       sbxDir,
		workspaceSlotDir: slotDir,
		hostWorkspaceDir: hostWorkspaceDir,
		tmpDir:           tmpDir,
		artifactsDir:     artifactsDir,
	}
	b.mu.Lock()
	b.sandboxes[sandboxID] = entry
	b.mu.Unlock()

	return BackendSandboxInfo{
		SandboxID:        sandboxID,
		BackendRuntimeID: containerName,
		ImageDigest:      b.cfg.Image,
	}, nil
}

func (b *ContainerSandboxBackend) CreateWarm(ctx context.Context, sandboxID string) (BackendSandboxInfo, error) {
	return b.createContainerInternal(ctx, sandboxID, "", "", true)
}

func (b *ContainerSandboxBackend) CreateForTenant(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) (BackendSandboxInfo, error) {
	return b.createContainerInternal(ctx, sandboxID, tenantID, hostWorkspaceDir, false)
}

func (b *ContainerSandboxBackend) getEntry(sandboxID string) (*containerSandboxEntry, error) {
	b.mu.RLock()
	e, ok := b.sandboxes[sandboxID]
	b.mu.RUnlock()
	if !ok {
		return nil, ErrBackendSandboxMissing
	}
	return e, nil
}

func (b *ContainerSandboxBackend) BindTenant(_ context.Context, sandboxID, tenantID, hostWorkspaceDir string) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.tenantID != "" && entry.tenantID != tenantID {
		return ErrTaintViolation
	}
	entry.tenantID = tenantID
	entry.hostWorkspaceDir = hostWorkspaceDir
	if err := os.MkdirAll(filepath.Join(hostWorkspaceDir, "default"), 0o755); err != nil {
		return err
	}
	if entry.warmSlotMode {
		return syncDirTreeNoSymlinks(hostWorkspaceDir, entry.workspaceSlotDir)
	}
	return nil
}

func (b *ContainerSandboxBackend) Pause(ctx context.Context, sandboxID string) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	warmSlot := entry.warmSlotMode
	slotDir := entry.workspaceSlotDir
	hostWS := entry.hostWorkspaceDir
	cname := entry.containerName
	entry.mu.Unlock()

	out, err := b.runner(ctx, ContainerCommandSpec{Binary: b.binary, Args: []string{"pause", cname}})
	if err != nil {
		return err
	}
	if out.ExitCode != 0 && !strings.Contains(strings.ToLower(out.Stderr), "already paused") {
		return fmt.Errorf("%s pause failed (%d): %s", b.binary, out.ExitCode, strings.TrimSpace(out.Stderr))
	}
	if warmSlot && hostWS != "" {
		if err := syncDirTreeNoSymlinks(slotDir, hostWS); err != nil {
			return err
		}
	}
	entry.mu.Lock()
	entry.paused = true
	entry.mu.Unlock()
	return nil
}

func (b *ContainerSandboxBackend) Resume(ctx context.Context, sandboxID, hostWorkspaceDir string, hostWorkspaceDirty bool) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	if hostWorkspaceDir != "" {
		entry.hostWorkspaceDir = hostWorkspaceDir
	}
	warmSlot := entry.warmSlotMode
	slotDir := entry.workspaceSlotDir
	hostWS := entry.hostWorkspaceDir
	cname := entry.containerName
	entry.mu.Unlock()

	if warmSlot && hostWorkspaceDirty && hostWS != "" {
		if err := syncDirTreeNoSymlinks(hostWS, slotDir); err != nil {
			return err
		}
	}
	out, err := b.runner(ctx, ContainerCommandSpec{Binary: b.binary, Args: []string{"unpause", cname}})
	if err != nil {
		return err
	}
	if out.ExitCode != 0 {
		lower := strings.ToLower(out.Stderr)
		if strings.Contains(lower, "no such container") || strings.Contains(lower, "not found") {
			return ErrBackendSandboxMissing
		}
		if !strings.Contains(lower, "is not paused") {
			return fmt.Errorf("%s unpause failed (%d): %s", b.binary, out.ExitCode, strings.TrimSpace(out.Stderr))
		}
	}
	entry.mu.Lock()
	entry.paused = false
	entry.mu.Unlock()
	return nil
}

func (b *ContainerSandboxBackend) Destroy(ctx context.Context, sandboxID string) error {
	b.mu.Lock()
	entry, ok := b.sandboxes[sandboxID]
	if ok {
		delete(b.sandboxes, sandboxID)
	}
	b.mu.Unlock()

	cname := "dsh-sbx-" + sandboxID
	sbxDir := filepath.Join(b.cfg.DataDir, "sandboxes", sandboxID)
	if ok {
		entry.mu.Lock()
		cname = entry.containerName
		sbxDir = entry.sandboxDir
		if entry.warmSlotMode && entry.hostWorkspaceDir != "" && !entry.paused {
			_ = syncDirTreeNoSymlinks(entry.workspaceSlotDir, entry.hostWorkspaceDir)
		}
		entry.mu.Unlock()
	}
	_, _ = b.runner(ctx, ContainerCommandSpec{Binary: b.binary, Args: []string{"rm", "-f", cname}})
	_ = os.RemoveAll(sbxDir)
	return nil
}

func (b *ContainerSandboxBackend) RenewTTL(_ context.Context, sandboxID string, _ time.Duration) error {
	_, err := b.getEntry(sandboxID)
	return err
}

func (b *ContainerSandboxBackend) ListManaged(ctx context.Context) ([]ManagedBackendSandbox, error) {
	out, err := b.runner(ctx, ContainerCommandSpec{
		Binary: b.binary,
		Args: []string{
			"ps", "-a",
			"--filter", "label=dsh.cloud.managed=true",
			"--filter", "label=dsh.cloud.role=tool-sandbox",
			"--format", "{{json .}}",
		},
	})
	if err != nil {
		return nil, err
	}
	if out.ExitCode != 0 {
		return nil, fmt.Errorf("%s ps failed: %s", b.binary, strings.TrimSpace(out.Stderr))
	}

	var managed []ManagedBackendSandbox
	rawTrim := strings.TrimSpace(out.Stdout)
	if rawTrim == "" {
		return managed, nil
	}

	parseEntry := func(m map[string]any) {
		var labels map[string]string
		switch lv := m["Labels"].(type) {
		case map[string]any:
			labels = make(map[string]string, len(lv))
			for k, v := range lv {
				labels[k] = fmt.Sprint(v)
			}
		case string:
			labels = make(map[string]string)
			for _, kv := range strings.Split(lv, ",") {
				k, v, ok := strings.Cut(kv, "=")
				if ok {
					labels[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
		}
		if labels["dsh.cloud.role"] != "tool-sandbox" {
			return
		}
		sbxID := labels["dsh.cloud.sandbox_id"]
		if sbxID == "" {
			return
		}
		stateRaw := strings.ToLower(fmt.Sprint(m["State"]))
		statusRaw := strings.ToLower(fmt.Sprint(m["Status"]))
		st := StateActive
		if labels["dsh.cloud.sandbox_tenant"] == "" {
			st = StateWarmPool
		}
		if strings.Contains(stateRaw, "paused") || strings.Contains(statusRaw, "paused") {
			st = StatePaused
		}
		managed = append(managed, ManagedBackendSandbox{
			SandboxID:        sbxID,
			BackendRuntimeID: "dsh-sbx-" + sbxID,
			TaintedTenantID:  labels["dsh.cloud.sandbox_tenant"],
			NodeID:           labels["dsh.cloud.node"],
			State:            st,
		})
	}

	if strings.HasPrefix(rawTrim, "[") {
		var arr []map[string]any
		if err := json.Unmarshal([]byte(rawTrim), &arr); err == nil {
			for _, item := range arr {
				parseEntry(item)
			}
			return managed, nil
		}
	}
	for _, line := range strings.Split(rawTrim, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var item map[string]any
		if err := json.Unmarshal([]byte(line), &item); err == nil {
			parseEntry(item)
		}
	}
	return managed, nil
}

// AdoptReconciledSandbox registers a surviving Docker/Podman tool-sandbox container discovered during startup Reconcile
// back into ContainerSandboxBackend's live handle map, restoring warmSlotMode from the on-disk workspace-slot directory.
func (b *ContainerSandboxBackend) AdoptReconciledSandbox(sandboxID, containerName, tenantID, hostWorkspaceDir string, paused bool) {
	if strings.TrimSpace(containerName) == "" {
		containerName = "dsh-sbx-" + sandboxID
	}
	sbxDir := filepath.Join(b.cfg.DataDir, "sandboxes", sandboxID)
	slotDir := filepath.Join(sbxDir, "workspace-slot")
	tmpDir := filepath.Join(sbxDir, "tmp")
	artifactsDir := filepath.Join(sbxDir, "artifacts")
	_ = os.MkdirAll(tmpDir, 0o700)
	_ = os.MkdirAll(artifactsDir, 0o700)

	warmSlot := false
	if fi, err := os.Lstat(slotDir); err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
		warmSlot = true
	}

	b.mu.Lock()
	b.sandboxes[sandboxID] = &containerSandboxEntry{
		sandboxID:        sandboxID,
		containerName:    containerName,
		tenantID:         tenantID,
		paused:           paused,
		warmSlotMode:     warmSlot,
		sandboxDir:       sbxDir,
		workspaceSlotDir: slotDir,
		hostWorkspaceDir: hostWorkspaceDir,
		tmpDir:           tmpDir,
		artifactsDir:     artifactsDir,
	}
	b.mu.Unlock()
}

func (b *ContainerSandboxBackend) Exec(ctx context.Context, sandboxID string, spec BackendExecSpec) (BackendExecResult, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendExecResult{}, err
	}
	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" || !strings.HasPrefix(cwd, "/") {
		cwd = defaultVirtualCwd
	}

	pgidFileRel := ".dsh_pgid_" + spec.ExecID
	epilogueRel := ".dsh_ep_" + spec.ExecID
	pgidHost := filepath.Join(entry.tmpDir, pgidFileRel)
	epilogueHost := filepath.Join(entry.tmpDir, epilogueRel)
	defer func() {
		_ = os.Remove(pgidHost)
		_ = os.Remove(epilogueHost)
	}()

	cmdName := spec.Cmd
	cmdArgs := append([]string(nil), spec.Args...)
	capturedMode := false
	if spec.CaptureShell {
		if shellBin, login, userScript, ok := IsShellCommand(cmdName, cmdArgs); ok {
			capturedMode = true
			wrapped := BuildCapturedShellScript(spec.Umask, userScript, "/tmp/"+epilogueRel)
			if path.Base(shellBin) == "bash" && login {
				cmdArgs = []string{"-lc", wrapped}
			} else {
				cmdArgs = []string{"-c", wrapped}
			}
		}
	}

	execArgs := []string{"exec", "-i", "-w", cwd}
	for _, kv := range sortedEnvSlice(spec.Env) {
		execArgs = append(execArgs, "-e", kv)
	}
	inner := `printf '%s\n' "$$" > "/tmp/` + pgidFileRel + `" && exec "$@"`
	execArgs = append(execArgs, entry.containerName, "setsid", "/bin/sh", "-c", inner, "dsh-cexec", cmdName)
	execArgs = append(execArgs, cmdArgs...)

	entry.mu.Lock()
	entry.runningExecs++
	entry.mu.Unlock()
	defer func() {
		entry.mu.Lock()
		if entry.runningExecs > 0 {
			entry.runningExecs--
		}
		entry.mu.Unlock()
	}()

	out, runErr := b.runner(ctx, ContainerCommandSpec{
		Binary:         b.binary,
		Args:           execArgs,
		Stdin:          spec.Stdin,
		MaxOutputBytes: spec.MaxOutputBytes,
	})

	innerPGID := 1
	if rawPGID, rErr := os.ReadFile(pgidHost); rErr == nil {
		if parsed, pErr := strconv.Atoi(strings.TrimSpace(string(rawPGID))); pErr == nil && parsed > 0 {
			innerPGID = parsed
		}
	}

	if ctx.Err() != nil && innerPGID > 1 {
		_ = b.KillProcessGroup(context.Background(), sandboxID, innerPGID, 200*time.Millisecond)
	}

	res := BackendExecResult{
		PID:       innerPGID,
		PGID:      innerPGID,
		ExitCode:  out.ExitCode,
		Stdout:    out.Stdout,
		Stderr:    out.Stderr,
		Truncated: out.Truncated,
	}
	if capturedMode {
		if rawEp, rErr := os.ReadFile(epilogueHost); rErr == nil {
			res.CapturedCwd, res.CapturedUmask, res.CapturedEnv = ParseShellEpilogue(rawEp)
		}
	}
	if runErr != nil {
		return res, runErr
	}
	return res, nil
}

func (b *ContainerSandboxBackend) KillProcessGroup(ctx context.Context, sandboxID string, pgid int, grace time.Duration) error {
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
	killScript := fmt.Sprintf("kill -TERM -%d 2>/dev/null || true; sleep %s; kill -KILL -%d 2>/dev/null || true", pgid, sec, pgid)
	_, err = b.runner(ctx, ContainerCommandSpec{
		Binary: b.binary,
		Args:   []string{"exec", entry.containerName, "/bin/sh", "-c", killScript},
	})
	return err
}

func (b *ContainerSandboxBackend) OpenPTY(_ context.Context, sandboxID string, spec PTYOpenSpec) (PTYHandle, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" {
		cwd = defaultVirtualCwd
	}
	shellBin := strings.TrimSpace(spec.Shell)
	if shellBin == "" {
		shellBin = "/bin/bash"
	}
	args := []string{"exec", "-it", "-w", cwd, "-e", "TERM=xterm-256color"}
	for _, kv := range sortedEnvSlice(spec.Env) {
		args = append(args, "-e", kv)
	}
	args = append(args, entry.containerName, shellBin, "-i")
	cmd := exec.Command(b.binary, args...)
	ptyID := spec.PTYID
	if ptyID == "" {
		ptyID = "pty_1"
	}
	return startLocalLinuxPTY(ptyID, cmd, spec.Cols, spec.Rows, nil)
}

func (b *ContainerSandboxBackend) InspectActivity(_ context.Context, sandboxID string) (BackendActivity, error) {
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

func (b *ContainerSandboxBackend) mountsMap(entry *containerSandboxEntry) map[string]string {
	entry.mu.Lock()
	ws := entry.hostWorkspaceDir
	if entry.warmSlotMode || ws == "" {
		ws = entry.workspaceSlotDir
	}
	entry.mu.Unlock()
	return map[string]string{
		"/workspace":            ws,
		"/tmp":                  entry.tmpDir,
		"/artifacts":            entry.artifactsDir,
		"/opt/skills":           b.cfg.SkillsDir,
		"/opt/dsh-plugin-store": b.cfg.PluginStoreDir,
	}
}

func (b *ContainerSandboxBackend) FS(_ context.Context, sandboxID string, req BackendFSRequest) (BackendFSResult, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendFSResult{}, err
	}
	return execHostMountFS(b.mountsMap(entry), req)
}

func (b *ContainerSandboxBackend) ArtifactSource(_ context.Context, sandboxID string) (artifactstore.ArtifactSource, io.Closer, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, nil, err
	}
	src, err := artifactstore.NewHostDirSource(entry.artifactsDir)
	if err != nil {
		return nil, nil, err
	}
	return src, src, nil
}

func (b *ContainerSandboxBackend) ListArtifactCandidates(_ context.Context, sandboxID string) ([]string, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	return listRegularArtifactSandboxPaths(entry.artifactsDir)
}

func (b *ContainerSandboxBackend) DiscoverPorts(ctx context.Context, sandboxID string) ([]DiscoveredPort, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	out, err := b.runner(ctx, ContainerCommandSpec{
		Binary: b.binary,
		Args:   []string{"exec", entry.containerName, "/bin/sh", "-c", "cat /proc/net/tcp /proc/net/tcp6 2>/dev/null || true"},
	})
	if err != nil || out.ExitCode != 0 {
		return make([]DiscoveredPort, 0), nil
	}
	return parseRawProcNetListenPorts(out.Stdout, b.extraBlockedPorts), nil
}

func (b *ContainerSandboxBackend) DialPort(_ context.Context, sandboxID string, port int) (net.Conn, string, error) {
	if !ValidateSandboxPreviewPort(port, b.extraBlockedPorts) {
		return nil, "", ErrDisallowedPreviewPort
	}
	if _, err := b.getEntry(sandboxID); err != nil {
		return nil, "", err
	}
	return nil, "", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
}

func parseRawProcNetListenPorts(raw string, extraBlocked map[int]struct{}) []DiscoveredPort {
	seen := make(map[int]struct{})
	out := make([]DiscoveredPort, 0)
	for _, line := range strings.Split(raw, "\n") {
		cols := strings.Fields(line)
		if len(cols) < 4 || cols[3] != "0A" {
			continue
		}
		addrHex, portHex, ok := strings.Cut(cols[1], ":")
		if !ok {
			continue
		}
		p64, err := strconv.ParseInt(portHex, 16, 32)
		if err != nil {
			continue
		}
		port := int(p64)
		if !ValidateSandboxPreviewPort(port, extraBlocked) {
			continue
		}
		if _, dup := seen[port]; dup {
			continue
		}
		seen[port] = struct{}{}
		out = append(out, DiscoveredPort{
			Port:    port,
			Address: decodeProcNetHexIP(addrHex, len(addrHex) == 32),
		})
	}
	return out
}
