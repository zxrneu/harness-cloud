//go:build linux

package sandboxbroker

import (
	"bufio"
	"bytes"
	"context"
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

// LocalBackendConfig configures LocalProcessSandboxBackend.
type LocalBackendConfig struct {
	DataDir           string
	NodeID            string
	SkillsDir         string
	PluginStoreDir    string
	ExtraBlockedPorts []int
	ForceFallbackMode bool // optional test knob to exercise non-mountns fallback path explicitly
}

type localSandboxEntry struct {
	mu              sync.Mutex
	sandboxID       string
	tenantID        string
	paused          bool
	useMountNS      bool
	sandboxDir      string
	rootfsDir       string
	tmpDir          string
	artifactsDir    string
	homeDir         string
	workspaceDir    string
	skillsMountSrc  string
	pluginsMountSrc string
	initCmd         *exec.Cmd
	initPID         int
	runningExecs    int
	ownedPGIDs      map[int]struct{}
	ptys            map[string]*localLinuxPTYHandle
}

// LocalProcessSandboxBackend runs isolated local sandboxes using unprivileged Linux user+mount namespaces
// (unshare -Urm + nsenter + chroot) with read-only /opt/skills & /opt/dsh-plugin-store mounts, isolated
// /home/sandbox, /tmp, and /artifacts under <DataDir>/sandboxes/<sandboxId> (zero host /tmp touch),
// and automatic fallback when CLONE_NEWUSER is unavailable.
type LocalProcessSandboxBackend struct {
	cfg               LocalBackendConfig
	emptyROSkillsDir  string
	emptyROPluginsDir string
	extraBlockedPorts map[int]struct{}

	nsOnce      sync.Once
	nsSupported bool

	mu        sync.RWMutex
	sandboxes map[string]*localSandboxEntry
}

// NewLocalProcessSandboxBackend constructs a LocalProcessSandboxBackend rooted under cfg.DataDir/sandboxes.
func NewLocalProcessSandboxBackend(cfg LocalBackendConfig) (*LocalProcessSandboxBackend, error) {
	dataDir := strings.TrimSpace(cfg.DataDir)
	if dataDir == "" {
		return nil, errors.New("sandboxbroker: LocalBackendConfig.DataDir is required")
	}
	sandboxesRoot := filepath.Join(dataDir, "sandboxes")
	emptySkills := filepath.Join(sandboxesRoot, "_ro_empty_skills")
	emptyPlugins := filepath.Join(sandboxesRoot, "_ro_empty_plugins")
	for _, d := range []string{sandboxesRoot, emptySkills, emptyPlugins} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("sandboxbroker: create local sandbox root %s: %w", d, err)
		}
	}
	_ = os.Chmod(emptySkills, 0o555)
	_ = os.Chmod(emptyPlugins, 0o555)

	extra := make(map[int]struct{}, len(cfg.ExtraBlockedPorts))
	for _, p := range cfg.ExtraBlockedPorts {
		if p > 0 {
			extra[p] = struct{}{}
		}
	}
	return &LocalProcessSandboxBackend{
		cfg:               cfg,
		emptyROSkillsDir:  emptySkills,
		emptyROPluginsDir: emptyPlugins,
		extraBlockedPorts: extra,
		sandboxes:         make(map[string]*localSandboxEntry),
	}, nil
}

func (b *LocalProcessSandboxBackend) Name() string { return "local" }

func (b *LocalProcessSandboxBackend) supportsUserMountNS() bool {
	if b.cfg.ForceFallbackMode {
		return false
	}
	b.nsOnce.Do(func() {
		if _, err := exec.LookPath("unshare"); err != nil {
			return
		}
		if _, err := exec.LookPath("nsenter"); err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		probe := exec.CommandContext(ctx, "unshare", "-Urm", "/bin/sh", "-c", "true")
		if err := probe.Run(); err == nil {
			b.nsSupported = true
		}
	})
	return b.nsSupported
}

const localMountNSSetupScript = `
set -e
SBX_DIR="$1"
SKILLS_SRC="$2"
PLUGINS_SRC="$3"
WS_SRC="$4"
ROOTFS="$SBX_DIR/rootfs"

mount --make-rprivate / 2>/dev/null || true
mkdir -p "$ROOTFS"
mount --bind "$ROOTFS" "$ROOTFS"

for d in usr bin sbin lib lib32 lib64 libx32 etc; do
  if [ -L "/$d" ]; then
    ln -sfn "$(readlink "/$d")" "$ROOTFS/$d"
  elif [ -d "/$d" ]; then
    mkdir -p "$ROOTFS/$d"
    mount --rbind "/$d" "$ROOTFS/$d"
  fi
done

mkdir -p "$ROOTFS/dev" "$ROOTFS/proc" "$ROOTFS/sys" "$ROOTFS/run" "$ROOTFS/var"
mount --rbind /dev "$ROOTFS/dev"
mount --rbind /proc "$ROOTFS/proc"
if [ -d /sys ]; then
  mount --rbind /sys "$ROOTFS/sys" 2>/dev/null || true
fi

mkdir -p "$ROOTFS/opt"
if [ -d /opt ]; then
  for item in /opt/*; do
    [ -e "$item" ] || continue
    base="$(basename "$item")"
    if [ "$base" = "skills" ] || [ "$base" = "dsh-plugin-store" ]; then
      continue
    fi
    if [ -L "$item" ]; then
      ln -sfn "$(readlink "$item")" "$ROOTFS/opt/$base"
    elif [ -d "$item" ]; then
      mkdir -p "$ROOTFS/opt/$base"
      mount --rbind "$item" "$ROOTFS/opt/$base"
    fi
  done
fi

mkdir -p "$ROOTFS/opt/skills"
mount --bind "$SKILLS_SRC" "$ROOTFS/opt/skills"
mount -o remount,bind,ro "$ROOTFS/opt/skills"

mkdir -p "$ROOTFS/opt/dsh-plugin-store"
mount --bind "$PLUGINS_SRC" "$ROOTFS/opt/dsh-plugin-store"
mount -o remount,bind,ro "$ROOTFS/opt/dsh-plugin-store"

mkdir -p "$ROOTFS/home/sandbox" "$ROOTFS/tmp" "$ROOTFS/var/tmp" "$ROOTFS/artifacts" "$ROOTFS/workspace"
mount --bind "$SBX_DIR/home" "$ROOTFS/home/sandbox"
mount --bind "$SBX_DIR/tmp" "$ROOTFS/tmp"
mount --bind "$SBX_DIR/tmp" "$ROOTFS/var/tmp"
mount --bind "$SBX_DIR/artifacts" "$ROOTFS/artifacts"

if [ -n "$WS_SRC" ]; then
  mount --bind "$WS_SRC" "$ROOTFS/workspace"
fi

printf 'READY\n'
exec sleep 2147483647
`

func (b *LocalProcessSandboxBackend) resolveReadOnlySrc(configured, emptyFallback string) string {
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" {
		if info, err := os.Stat(trimmed); err == nil && info.IsDir() {
			return trimmed
		}
	}
	return emptyFallback
}

func (b *LocalProcessSandboxBackend) createSandboxInternal(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) (BackendSandboxInfo, error) {
	sbxDir := filepath.Join(b.cfg.DataDir, "sandboxes", sandboxID)
	rootfsDir := filepath.Join(sbxDir, "rootfs")
	tmpDir := filepath.Join(sbxDir, "tmp")
	artifactsDir := filepath.Join(sbxDir, "artifacts")
	homeDir := filepath.Join(sbxDir, "home")

	for _, d := range []string{sbxDir, rootfsDir, tmpDir, artifactsDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return BackendSandboxInfo{}, err
		}
	}
	if hostWorkspaceDir != "" {
		if err := os.MkdirAll(filepath.Join(hostWorkspaceDir, "default"), 0o755); err != nil {
			return BackendSandboxInfo{}, err
		}
	}

	skillsSrc := b.resolveReadOnlySrc(b.cfg.SkillsDir, b.emptyROSkillsDir)
	pluginsSrc := b.resolveReadOnlySrc(b.cfg.PluginStoreDir, b.emptyROPluginsDir)

	entry := &localSandboxEntry{
		sandboxID:       sandboxID,
		tenantID:        tenantID,
		sandboxDir:      sbxDir,
		rootfsDir:       rootfsDir,
		tmpDir:          tmpDir,
		artifactsDir:    artifactsDir,
		homeDir:         homeDir,
		workspaceDir:    hostWorkspaceDir,
		skillsMountSrc:  skillsSrc,
		pluginsMountSrc: pluginsSrc,
		ownedPGIDs:      make(map[int]struct{}),
		ptys:            make(map[string]*localLinuxPTYHandle),
	}

	if b.supportsUserMountNS() {
		initCmd := exec.Command("unshare", "-Urm", "/bin/sh", "-ec", localMountNSSetupScript, "--", sbxDir, skillsSrc, pluginsSrc, hostWorkspaceDir)
		initCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		initCmd.Env = sortedEnvSlice(buildSanitizedSandboxEnv(sandboxID, nil))

		stdoutPipe, err := initCmd.StdoutPipe()
		if err != nil {
			return BackendSandboxInfo{}, err
		}
		stderrBuf := &lockedBytesBuffer{}
		initCmd.Stderr = stderrBuf

		if err := initCmd.Start(); err != nil {
			return BackendSandboxInfo{}, fmt.Errorf("local sandbox start mountns: %w", err)
		}

		readyCh := make(chan error, 1)
		go func() {
			br := bufio.NewReader(stdoutPipe)
			line, rErr := br.ReadString('\n')
			if rErr != nil {
				readyCh <- fmt.Errorf("mountns init failed: %v (%s)", rErr, strings.TrimSpace(stderrBuf.String()))
				return
			}
			if strings.TrimSpace(line) != "READY" {
				readyCh <- fmt.Errorf("unexpected mountns init line %q (%s)", line, strings.TrimSpace(stderrBuf.String()))
				return
			}
			readyCh <- nil
		}()

		select {
		case rErr := <-readyCh:
			if rErr != nil {
				killProcessGroupLinux(initCmd.Process.Pid, 50*time.Millisecond)
				_ = initCmd.Wait()
				_ = os.RemoveAll(sbxDir)
				return BackendSandboxInfo{}, rErr
			}
		case <-ctx.Done():
			killProcessGroupLinux(initCmd.Process.Pid, 50*time.Millisecond)
			_ = initCmd.Wait()
			_ = os.RemoveAll(sbxDir)
			return BackendSandboxInfo{}, ctx.Err()
		}

		entry.useMountNS = true
		entry.initCmd = initCmd
		entry.initPID = initCmd.Process.Pid
	}

	b.mu.Lock()
	b.sandboxes[sandboxID] = entry
	b.mu.Unlock()

	runtimeID := "local:" + sandboxID
	if entry.initPID > 0 {
		runtimeID = fmt.Sprintf("local-ns:%d", entry.initPID)
	}
	return BackendSandboxInfo{
		SandboxID:        sandboxID,
		BackendRuntimeID: runtimeID,
		ImageDigest:      "local-host-ns:v1",
	}, nil
}

func (b *LocalProcessSandboxBackend) CreateWarm(ctx context.Context, sandboxID string) (BackendSandboxInfo, error) {
	return b.createSandboxInternal(ctx, sandboxID, "", "")
}

func (b *LocalProcessSandboxBackend) CreateForTenant(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) (BackendSandboxInfo, error) {
	return b.createSandboxInternal(ctx, sandboxID, tenantID, hostWorkspaceDir)
}

func (b *LocalProcessSandboxBackend) getEntry(sandboxID string) (*localSandboxEntry, error) {
	b.mu.RLock()
	entry, ok := b.sandboxes[sandboxID]
	b.mu.RUnlock()
	if !ok {
		return nil, ErrBackendSandboxMissing
	}
	return entry, nil
}

func (b *LocalProcessSandboxBackend) BindTenant(ctx context.Context, sandboxID, tenantID, hostWorkspaceDir string) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(hostWorkspaceDir, "default"), 0o755); err != nil {
		return err
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()

	if entry.tenantID != "" && entry.tenantID != tenantID {
		return ErrTaintViolation
	}
	entry.tenantID = tenantID
	entry.workspaceDir = hostWorkspaceDir

	if entry.useMountNS {
		wsMountTarget := filepath.Join(entry.rootfsDir, "workspace")
		bindCmd := exec.CommandContext(
			ctx,
			"nsenter",
			"--preserve-credentials",
			"-U", "-m",
			"-t", strconv.Itoa(entry.initPID),
			"--",
			"mount", "--bind", hostWorkspaceDir, wsMountTarget,
		)
		var stderr bytes.Buffer
		bindCmd.Stderr = &stderr
		if err := bindCmd.Run(); err != nil {
			return fmt.Errorf("local sandbox bind /workspace: %w (%s)", err, strings.TrimSpace(stderr.String()))
		}
	}
	return nil
}

func (e *localSandboxEntry) procMatcherLocked() sandboxProcMatcher {
	owned := make(map[int]struct{}, len(e.ownedPGIDs))
	for pgid := range e.ownedPGIDs {
		owned[pgid] = struct{}{}
	}
	exclude := map[int]struct{}{os.Getpid(): {}}
	var pidNS, mntNS string
	if e.useMountNS && e.initPID > 1 {
		exclude[e.initPID] = struct{}{}
		if ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", e.initPID)); err == nil {
			if hostNS, hErr := os.Readlink("/proc/self/ns/pid"); hErr != nil || ns != hostNS {
				pidNS = ns
			}
		}
		if ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", e.initPID)); err == nil {
			if hostNS, hErr := os.Readlink("/proc/self/ns/mnt"); hErr != nil || ns != hostNS {
				mntNS = ns
			}
		}
	}
	return sandboxProcMatcher{
		sandboxID:   e.sandboxID,
		pidNS:       pidNS,
		mntNS:       mntNS,
		ownedPGIDs:  owned,
		excludePIDs: exclude,
	}
}

func (b *LocalProcessSandboxBackend) Pause(_ context.Context, sandboxID string) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	ptys := make([]*localLinuxPTYHandle, 0, len(entry.ptys))
	for _, p := range entry.ptys {
		ptys = append(ptys, p)
	}
	matcher := entry.procMatcherLocked()
	entry.paused = true
	entry.mu.Unlock()

	// Close idle PTYs on Pause and freeze any lingering background sandbox processes with SIGSTOP.
	for _, p := range ptys {
		_ = p.Close()
	}
	for _, pid := range findSandboxOwnedPIDsLinux(matcher) {
		_ = syscall.Kill(pid, syscall.SIGSTOP)
	}
	return nil
}

func (b *LocalProcessSandboxBackend) Resume(_ context.Context, sandboxID, hostWorkspaceDir string, _ bool) error {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	if entry.useMountNS && entry.initPID > 1 {
		if err := syscall.Kill(entry.initPID, 0); errors.Is(err, syscall.ESRCH) {
			entry.mu.Unlock()
			return ErrBackendSandboxMissing
		}
	}
	if hostWorkspaceDir != "" {
		entry.workspaceDir = hostWorkspaceDir
		_ = os.MkdirAll(filepath.Join(hostWorkspaceDir, "default"), 0o755)
	}
	matcher := entry.procMatcherLocked()
	entry.paused = false
	entry.mu.Unlock()

	for _, pid := range findSandboxOwnedPIDsLinux(matcher) {
		_ = syscall.Kill(pid, syscall.SIGCONT)
	}
	return nil
}

func (b *LocalProcessSandboxBackend) Destroy(_ context.Context, sandboxID string) error {
	b.mu.Lock()
	entry, ok := b.sandboxes[sandboxID]
	if ok {
		delete(b.sandboxes, sandboxID)
	}
	b.mu.Unlock()
	if !ok {
		return os.RemoveAll(filepath.Join(b.cfg.DataDir, "sandboxes", sandboxID))
	}

	entry.mu.Lock()
	ptys := make([]*localLinuxPTYHandle, 0, len(entry.ptys))
	for _, p := range entry.ptys {
		ptys = append(ptys, p)
	}
	ownedPGIDs := make(map[int]struct{}, len(entry.ownedPGIDs))
	for pgid := range entry.ownedPGIDs {
		ownedPGIDs[pgid] = struct{}{}
	}
	initCmd := entry.initCmd
	initPID := entry.initPID
	matcher := entry.procMatcherLocked()
	sbxDir := entry.sandboxDir
	entry.mu.Unlock()

	for _, p := range ptys {
		_ = p.Close()
	}
	for pgid := range ownedPGIDs {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	for _, pid := range findSandboxOwnedPIDsLinux(matcher) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	if initPID > 1 {
		_ = syscall.Kill(-initPID, syscall.SIGKILL)
		_ = syscall.Kill(initPID, syscall.SIGKILL)
	}
	if initCmd != nil {
		_ = initCmd.Wait()
	}
	// Remove ephemeral per-sandbox tmp/artifacts/home/rootfs while leaving <DataDir>/tenants/<tenantId>/workspaces intact!
	makeSandboxTreeWritableForCleanup(sbxDir)
	_ = os.RemoveAll(sbxDir)
	return nil
}

type lockedBytesBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBytesBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBytesBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func makeSandboxTreeWritableForCleanup(sbxDir string) {
	for _, sub := range []string{"tmp", "artifacts", "home"} {
		_ = filepath.WalkDir(filepath.Join(sbxDir, sub), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	}
}

func (b *LocalProcessSandboxBackend) RenewTTL(_ context.Context, sandboxID string, _ time.Duration) error {
	_, err := b.getEntry(sandboxID)
	return err
}

func (b *LocalProcessSandboxBackend) ListManaged(_ context.Context) ([]ManagedBackendSandbox, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]ManagedBackendSandbox, 0, len(b.sandboxes))
	for _, e := range b.sandboxes {
		e.mu.Lock()
		st := StateActive
		if e.tenantID == "" {
			st = StateWarmPool
		} else if e.paused {
			st = StatePaused
		}
		rtID := "local:" + e.sandboxID
		if e.initPID > 0 {
			rtID = fmt.Sprintf("local-ns:%d", e.initPID)
		}
		out = append(out, ManagedBackendSandbox{
			SandboxID:        e.sandboxID,
			BackendRuntimeID: rtID,
			TaintedTenantID:  e.tenantID,
			NodeID:           b.cfg.NodeID,
			State:            st,
		})
		e.mu.Unlock()
	}
	return out, nil
}

func (b *LocalProcessSandboxBackend) mountsMap(entry *localSandboxEntry) map[string]string {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return map[string]string{
		"/workspace":            entry.workspaceDir,
		"/tmp":                  entry.tmpDir,
		"/artifacts":            entry.artifactsDir,
		"/opt/skills":           entry.skillsMountSrc,
		"/opt/dsh-plugin-store": entry.pluginsMountSrc,
	}
}

func (b *LocalProcessSandboxBackend) translateVirtualPathFallback(entry *localSandboxEntry, virtualPath string) string {
	mounts := b.mountsMap(entry)
	mountRoot, rel, _, _, err := NormalizeSandboxVirtualPath(virtualPath)
	if err != nil {
		return entry.workspaceDir
	}
	hostBase := mounts[mountRoot]
	if hostBase == "" {
		return entry.workspaceDir
	}
	if rel == "." {
		return hostBase
	}
	return filepath.Join(hostBase, filepath.FromSlash(rel))
}

func (b *LocalProcessSandboxBackend) Exec(ctx context.Context, sandboxID string, spec BackendExecSpec) (BackendExecResult, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendExecResult{}, err
	}

	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" || !strings.HasPrefix(cwd, "/") {
		cwd = defaultVirtualCwd
	}

	epilogueRel := ".dsh_ep_" + spec.ExecID
	epilogueVirtual := "/tmp/" + epilogueRel
	epilogueHost := filepath.Join(entry.tmpDir, epilogueRel)

	cmdName := spec.Cmd
	cmdArgs := append([]string(nil), spec.Args...)
	capturedMode := false
	if spec.CaptureShell {
		if shellBin, login, userScript, ok := IsShellCommand(cmdName, cmdArgs); ok {
			capturedMode = true
			epPath := epilogueVirtual
			if !entry.useMountNS {
				epPath = epilogueHost
			}
			wrapped := BuildCapturedShellScript(spec.Umask, userScript, epPath)
			base := path.Base(shellBin)
			if base == "bash" {
				if login {
					cmdArgs = []string{"-lc", wrapped}
				} else {
					cmdArgs = []string{"--noprofile", "--norc", "-c", wrapped}
				}
			} else {
				cmdArgs = []string{"-c", wrapped}
			}
		}
	}

	envMap := buildSanitizedSandboxEnv(sandboxID, spec.Env)
	if spec.ExecID != "" {
		envMap["DSH_EXEC_ID"] = spec.ExecID
	}
	if entry.useMountNS {
		envMap["DSH_SANDBOX_WORKSPACE_DIR"] = defaultVirtualCwd
		envMap["DSH_SANDBOX_ARTIFACTS_DIR"] = "/artifacts"
		envMap["DSH_SANDBOX_SKILLS_DIR"] = "/opt/skills"
		envMap["DSH_SANDBOX_TMP_DIR"] = "/tmp"
	} else {
		envMap["HOME"] = entry.homeDir
		envMap["TMPDIR"] = entry.tmpDir
		envMap["DSH_SANDBOX_WORKSPACE_DIR"] = b.translateVirtualPathFallback(entry, defaultVirtualCwd)
		envMap["DSH_SANDBOX_ARTIFACTS_DIR"] = entry.artifactsDir
		envMap["DSH_SANDBOX_SKILLS_DIR"] = entry.skillsMountSrc
		envMap["DSH_SANDBOX_TMP_DIR"] = entry.tmpDir
	}

	var cmd *exec.Cmd
	if entry.useMountNS {
		// Launch inside the sandbox's pre-warmed mount namespace + chroot via execve chain so setsid PGID == cmd.Process.Pid.
		innerWrapper := `cd "$1" && shift && exec "$@"`
		nsArgs := []string{
			"--preserve-credentials",
			"-U", "-m",
			"-t", strconv.Itoa(entry.initPID),
			"--",
			"chroot", entry.rootfsDir,
			"/bin/sh", "-c", innerWrapper, "dsh-exec", cwd, cmdName,
		}
		nsArgs = append(nsArgs, cmdArgs...)
		cmd = exec.Command("nsenter", nsArgs...)
	} else {
		cmd = exec.Command(cmdName, cmdArgs...)
		hostCwd := b.translateVirtualPathFallback(entry, cwd)
		_ = os.MkdirAll(hostCwd, 0o755)
		cmd.Dir = hostCwd
	}

	cmd.Env = sortedEnvSlice(envMap)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return BackendExecResult{}, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return BackendExecResult{}, err
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	entry.mu.Lock()
	if entry.paused {
		entry.mu.Unlock()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return BackendExecResult{}, ErrSandboxNotActive
	}
	entry.runningExecs++
	entry.mu.Unlock()

	defer func() {
		entry.mu.Lock()
		if entry.runningExecs > 0 {
			entry.runningExecs--
		}
		entry.mu.Unlock()
	}()

	if err := cmd.Start(); err != nil {
		_ = stdoutW.Close()
		_ = stderrW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return BackendExecResult{}, fmt.Errorf("local sandbox exec start: %w", err)
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()

	pid := cmd.Process.Pid
	pgid := pid // setsid leader => PGID == PID

	entry.mu.Lock()
	entry.ownedPGIDs[pgid] = struct{}{}
	entry.mu.Unlock()

	collector := newCappedOutputCollector(spec.MaxOutputBytes)
	outWriter := collector.Writer()
	errWriter := collector.Writer()

	var readerWG sync.WaitGroup
	readerWG.Add(2)
	go func() {
		defer readerWG.Done()
		_, _ = io.Copy(outWriter, stdoutR)
	}()
	go func() {
		defer readerWG.Done()
		_, _ = io.Copy(errWriter, stderrR)
	}()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var waitErr error
	cancelled := false
	select {
	case waitErr = <-waitDone:
	case <-ctx.Done():
		cancelled = true
		entry.mu.Lock()
		matcher := entry.procMatcherLocked()
		entry.mu.Unlock()
		killSandboxExecProcessesLinux(matcher, pgid, spec.ExecID, 200*time.Millisecond)
		closeTimer := time.AfterFunc(150*time.Millisecond, func() {
			_ = stdoutR.Close()
			_ = stderrR.Close()
		})
		waitErr = <-waitDone
		closeTimer.Stop()
	}

	// Wait for pipes to drain buffered output before closing read ends; bound wait if detached child kept FD open.
	drainDone := make(chan struct{})
	go func() {
		readerWG.Wait()
		close(drainDone)
	}()
	select {
	case <-drainDone:
	case <-time.After(150 * time.Millisecond):
		_ = stdoutR.Close()
		_ = stderrR.Close()
		<-drainDone
	}
	_ = stdoutR.Close()
	_ = stderrR.Close()

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				exitCode = 128 + int(ws.Signal())
			} else {
				exitCode = exitErr.ExitCode()
			}
		} else {
			exitCode = 1
		}
	}
	if cancelled && exitCode == 0 {
		exitCode = 137
	}

	res := BackendExecResult{
		PID:       pid,
		PGID:      pgid,
		ExitCode:  exitCode,
		Stdout:    outWriter.String(),
		Stderr:    errWriter.String(),
		Truncated: collector.Truncated(),
	}

	if capturedMode {
		if rawEp, rErr := os.ReadFile(epilogueHost); rErr == nil {
			cCwd, cUmask, cEnv := ParseShellEpilogue(rawEp)
			if !entry.useMountNS && entry.workspaceDir != "" && strings.HasPrefix(cCwd, entry.workspaceDir) {
				rel := strings.TrimPrefix(cCwd, entry.workspaceDir)
				cCwd = path.Clean("/workspace/" + filepath.ToSlash(rel))
			}
			res.CapturedCwd = cCwd
			res.CapturedUmask = cUmask
			res.CapturedEnv = cEnv
		}
		_ = os.Remove(epilogueHost)
	}

	if cancelled {
		return res, ctx.Err()
	}
	return res, nil
}

func (b *LocalProcessSandboxBackend) KillProcessGroup(_ context.Context, sandboxID string, pgid int, grace time.Duration) error {
	if pgid <= 1 {
		return ErrInvalidSandboxPath
	}
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return err
	}
	entry.mu.Lock()
	_, owned := entry.ownedPGIDs[pgid]
	rootfs := ""
	if entry.useMountNS {
		rootfs = entry.rootfsDir
	}
	entry.mu.Unlock()

	if !owned && rootfs != "" {
		if target, rErr := os.Readlink(fmt.Sprintf("/proc/%d/root", pgid)); rErr == nil && filepath.Clean(target) == filepath.Clean(rootfs) {
			owned = true
		}
	}
	if !owned {
		return ErrLeaseTenantMismatch
	}
	killProcessGroupLinux(pgid, grace)
	return nil
}

func (b *LocalProcessSandboxBackend) OpenPTY(_ context.Context, sandboxID string, spec PTYOpenSpec) (PTYHandle, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" || !strings.HasPrefix(cwd, "/") {
		cwd = defaultVirtualCwd
	}
	shellBin := strings.TrimSpace(spec.Shell)
	if shellBin == "" {
		shellBin = "/bin/bash"
	}
	termType := strings.TrimSpace(spec.Term)
	if termType == "" {
		termType = "xterm-256color"
	}

	envMap := buildSanitizedSandboxEnv(sandboxID, spec.Env)
	envMap["TERM"] = termType
	envMap["PS1"] = `\u@\h:\w\$ `
	if !entry.useMountNS {
		envMap["HOME"] = entry.homeDir
		envMap["TMPDIR"] = entry.tmpDir
	}

	var shellArgs []string
	if path.Base(shellBin) == "bash" {
		shellArgs = []string{"--noprofile", "--norc", "-i"}
	} else {
		shellArgs = []string{"-i"}
	}

	var cmd *exec.Cmd
	if entry.useMountNS {
		innerWrapper := `cd "$1" 2>/dev/null || cd /workspace/default 2>/dev/null || cd /; shift; exec "$@"`
		nsArgs := []string{
			"--preserve-credentials",
			"-U", "-m",
			"-t", strconv.Itoa(entry.initPID),
			"--",
			"chroot", entry.rootfsDir,
			"/bin/sh", "-c", innerWrapper, "dsh-pty", cwd, shellBin,
		}
		nsArgs = append(nsArgs, shellArgs...)
		cmd = exec.Command("nsenter", nsArgs...)
	} else {
		cmd = exec.Command(shellBin, shellArgs...)
		hostCwd := b.translateVirtualPathFallback(entry, cwd)
		_ = os.MkdirAll(hostCwd, 0o755)
		cmd.Dir = hostCwd
	}
	cmd.Env = sortedEnvSlice(envMap)

	ptyID := strings.TrimSpace(spec.PTYID)
	if ptyID == "" {
		ptyID = "pty_1"
	}

	handle, err := startLocalLinuxPTY(ptyID, cmd, spec.Cols, spec.Rows, func() {
		entry.mu.Lock()
		delete(entry.ptys, ptyID)
		entry.mu.Unlock()
	})
	if err != nil {
		return nil, err
	}

	entry.mu.Lock()
	entry.ptys[ptyID] = handle
	entry.ownedPGIDs[handle.PID()] = struct{}{}
	entry.mu.Unlock()

	return handle, nil
}

func (b *LocalProcessSandboxBackend) InspectActivity(_ context.Context, sandboxID string) (BackendActivity, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendActivity{}, err
	}
	entry.mu.Lock()
	runningExecs := entry.runningExecs
	ptys := make([]*localLinuxPTYHandle, 0, len(entry.ptys))
	for _, p := range entry.ptys {
		ptys = append(ptys, p)
	}
	entry.mu.Unlock()

	items := make([]TerminalActivityItem, 0, len(ptys))
	busyCount := 0
	for _, p := range ptys {
		item := p.Inspect()
		if item.State == "busy" {
			busyCount++
		}
		items = append(items, item)
	}
	return BackendActivity{
		RunningExecs: runningExecs,
		PTY: PTYActivitySnapshot{
			RunningTerminals: len(items),
			BusyTerminals:    busyCount,
			Terminals:        items,
		},
	}, nil
}

func (b *LocalProcessSandboxBackend) FS(_ context.Context, sandboxID string, req BackendFSRequest) (BackendFSResult, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return BackendFSResult{}, err
	}
	return execHostMountFS(b.mountsMap(entry), req)
}

func (b *LocalProcessSandboxBackend) ArtifactSource(_ context.Context, sandboxID string) (artifactstore.ArtifactSource, io.Closer, error) {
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

func (b *LocalProcessSandboxBackend) ListArtifactCandidates(_ context.Context, sandboxID string) ([]string, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	return listRegularArtifactSandboxPaths(entry.artifactsDir)
}

func (b *LocalProcessSandboxBackend) DiscoverPorts(_ context.Context, sandboxID string) ([]DiscoveredPort, error) {
	entry, err := b.getEntry(sandboxID)
	if err != nil {
		return nil, err
	}
	entry.mu.Lock()
	matcher := entry.procMatcherLocked()
	entry.mu.Unlock()

	return discoverSandboxPortsLinux(matcher, b.extraBlockedPorts), nil
}

func (b *LocalProcessSandboxBackend) DialPort(ctx context.Context, sandboxID string, port int) (net.Conn, string, error) {
	if !ValidateSandboxPreviewPort(port, b.extraBlockedPorts) {
		return nil, "", ErrDisallowedPreviewPort
	}
	discovered, err := b.DiscoverPorts(ctx, sandboxID)
	if err != nil {
		return nil, "", err
	}
	ownedBySandbox := false
	for _, dp := range discovered {
		if dp.Port == port {
			ownedBySandbox = true
			break
		}
	}
	if !ownedBySandbox {
		return nil, "", &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: syscall.ECONNREFUSED,
		}
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	addrV4 := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := dialer.DialContext(ctx, "tcp", addrV4)
	if err != nil {
		addrV6 := fmt.Sprintf("[::1]:%d", port)
		if conn6, err6 := dialer.DialContext(ctx, "tcp", addrV6); err6 == nil {
			return conn6, fmt.Sprintf("localhost:%d", port), nil
		}
		return nil, "", err
	}
	return conn, fmt.Sprintf("localhost:%d", port), nil
}
