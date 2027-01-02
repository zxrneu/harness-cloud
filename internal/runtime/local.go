package runtime

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// LocalConfig configures LocalProcessDriver for macOS/host development without Linux native container addons.
type LocalConfig struct {
	DataDir   string
	RepoRoot  string // path to unmodified deepseek-harness repository
	CloudRoot string // path to standalone dsh-cloud repository containing images/ and guest-plugin/
	NodeBin   string
}

type localProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// LocalProcessDriver runs standard `dsh --profile web` as a per-tenant isolated host child process
// sharing the exact same RuntimeDriver contract as PodmanDriver and FirecrackerDriver.
type LocalProcessDriver struct {
	cfg   LocalConfig
	mu    sync.Mutex
	procs map[string]*localProc
	logs  map[string]*logRingBuffer
}

// NewLocalProcessDriver constructs a host-process development RuntimeDriver.
func NewLocalProcessDriver(cfg LocalConfig) *LocalProcessDriver {
	if cfg.NodeBin == "" {
		cfg.NodeBin = "node"
	}
	return &LocalProcessDriver{
		cfg:   cfg,
		procs: make(map[string]*localProc),
		logs:  make(map[string]*logRingBuffer),
	}
}

// Name returns "local".
func (d *LocalProcessDriver) Name() string { return "local" }

// EnsureVolume creates the tenant's isolated home and shared workspace directories with 0700 permissions.
func (d *LocalProcessDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	tenantDir := filepath.Join(d.cfg.DataDir, "tenants", tenantID)
	return ensureTenantVolumeTree("local", tenantDir, nil)
}

// ResolveWorkspaceRoot ensures the tenant's shared /workspace host directory exists for sleep-safe file access.
func (d *LocalProcessDriver) ResolveWorkspaceRoot(ctx context.Context, tenantID string) (string, int, int, error) {
	if _, err := d.EnsureVolume(ctx, tenantID, 0); err != nil {
		return "", -1, -1, err
	}
	return filepath.Join(d.cfg.DataDir, "tenants", tenantID, "workspaces"), -1, -1, nil
}

// Start spawns one standard `dsh --profile web --no-open` child process isolated to spec.VolumePath.
func (d *LocalProcessDriver) Start(_ context.Context, spec StartSpec) (*InstanceHandle, error) {
	secretDir := filepath.Join(d.cfg.DataDir, "runtime-secrets", spec.TenantID, "secret")
	if err := resetCleanDir(secretDir); err != nil {
		return nil, fmt.Errorf("local: reset secret dir: %w", err)
	}
	secretFile := filepath.Join(secretDir, "gateway-secret")
	if err := WriteFileNoFollow(secretFile, []byte(spec.GatewaySecret+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("local: write secret file: %w", err)
	}

	cloudRoot := d.cfg.CloudRoot
	if cloudRoot == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			cloudRoot = wd
		}
	}

	dshHome := filepath.Join(spec.VolumePath, ".dsh")
	profileScope, err := ensureContainedDirPath(spec.VolumePath, ".dsh", "profiles", "web", "node_modules", "@deepseek-ai")
	if err != nil {
		_ = os.RemoveAll(secretDir)
		return nil, fmt.Errorf("local: verify profile scope dir: %w", err)
	}
	cloudGuestLink := filepath.Join(profileScope, "dsh-cloud-guest")
	cloudGuestSrc := filepath.Join(cloudRoot, "guest-plugin")
	if target, err := os.Readlink(cloudGuestLink); err != nil || target != cloudGuestSrc {
		_ = os.RemoveAll(cloudGuestLink)
		if err := os.Symlink(cloudGuestSrc, cloudGuestLink); err != nil {
			_ = os.RemoveAll(secretDir)
			return nil, fmt.Errorf("local: symlink cloud-guest: %w", err)
		}
	}
	browserBridgeSrc := filepath.Join(cloudRoot, "dsh-browser-bridge")
	browserBridgeAvailable := false
	if fi, statErr := os.Stat(filepath.Join(browserBridgeSrc, "package.json")); statErr == nil && !fi.IsDir() {
		browserBridgeAvailable = true
		profileNodeModules := filepath.Dir(profileScope)
		browserBridgeLink := filepath.Join(profileNodeModules, "dsh-browser-bridge")
		if target, err := os.Readlink(browserBridgeLink); err != nil || target != browserBridgeSrc {
			_ = os.RemoveAll(browserBridgeLink)
			if err := os.Symlink(browserBridgeSrc, browserBridgeLink); err != nil {
				_ = os.RemoveAll(secretDir)
				return nil, fmt.Errorf("local: symlink browser-bridge: %w", err)
			}
		}
		legacyBrowserBridgeLink := filepath.Join(profileScope, "dsh-browser-bridge")
		if lfi, lErr := os.Lstat(legacyBrowserBridgeLink); lErr == nil && lfi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(legacyBrowserBridgeLink)
		}
	}

	port, err := pickFreeLoopbackPort()
	if err != nil {
		_ = os.RemoveAll(secretDir)
		return nil, fmt.Errorf("local: allocate loopback port: %w", err)
	}

	binPath := filepath.Join(d.cfg.RepoRoot, "apps", "cli", "lib", "bin.js")
	patchPath := filepath.Join(cloudRoot, "images", "cloud-guest.patch.yml")
	workspaceRoot := strings.TrimSpace(spec.WorkspacePath)
	if workspaceRoot == "" {
		if d.cfg.DataDir != "" && strings.TrimSpace(spec.TenantID) != "" {
			workspaceRoot = filepath.Join(d.cfg.DataDir, "tenants", spec.TenantID, "workspaces")
		} else {
			workspaceRoot = filepath.Join(filepath.Dir(spec.VolumePath), "workspaces")
		}
	}
	defaultWorkspace := filepath.Join(workspaceRoot, "default")

	cmdArgs := make([]string, 0, 14)
	if spec.NodeMaxOldSpaceMB > 0 {
		cmdArgs = append(cmdArgs, fmt.Sprintf("--max-old-space-size=%d", spec.NodeMaxOldSpaceMB))
	}
	cmdArgs = append(cmdArgs,
		binPath,
		"--profile", "web",
		"--patch", patchPath,
	)
	if spec.LLMPatchFile != "" {
		cmdArgs = append(cmdArgs, "--patch", spec.LLMPatchFile)
	}
	cmdArgs = append(cmdArgs,
		"--no-open",
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--public-url", spec.PublicBaseURL,
		"--trusted-host", spec.TrustedAuthority,
	)
	cmd := exec.Command(d.cfg.NodeBin, cmdArgs...)
	cmd.Dir = defaultWorkspace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(filteredHostEnv(os.Environ()),
		"HOME="+spec.VolumePath,
		"DSH_HOME="+dshHome,
		"DSH_CLOUD_SECRET_FILE="+secretFile,
		"DEEPSEEK_API_KEY="+spec.LLMVirtualToken,
		"DEEPSEEK_BASE_URL="+spec.LLMProxyBaseURL,
	)
	if !browserBridgeAvailable {
		cmd.Env = append(cmd.Env, "DSH_CLOUD_BROWSER_BRIDGE_DISABLED=1")
	}
	ringBuf := newLogRingBuffer(1000, 256*1024)
	d.mu.Lock()
	d.logs[spec.TenantID] = ringBuf
	d.mu.Unlock()

	logWriter := io.MultiWriter(os.Stderr, ringBuf)
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter

	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(secretDir)
		return nil, fmt.Errorf("local: spawn dsh web: %w", err)
	}

	runtimeID := fmt.Sprintf("local-%s-%d", spec.TenantID, cmd.Process.Pid)
	lp := &localProc{cmd: cmd, done: make(chan struct{})}
	d.mu.Lock()
	d.procs[runtimeID] = lp
	d.mu.Unlock()

	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		delete(d.procs, runtimeID)
		d.mu.Unlock()
		close(lp.done)
	}()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	return newTCPHandle(runtimeID, addr), nil
}

// Stop sends SIGTERM to the local tenant child process and escalates to SIGKILL after grace,
// awaiting process exit briefly after SIGKILL so quiesced operations do not race with teardown.
func (d *LocalProcessDriver) Stop(_ context.Context, tenantID string, runtimeID string, grace time.Duration) error {
	_ = os.RemoveAll(filepath.Join(d.cfg.DataDir, "runtime-secrets", tenantID, "secret"))
	d.mu.Lock()
	lp, ok := d.procs[runtimeID]
	d.mu.Unlock()
	if !ok || lp.cmd.Process == nil {
		return nil
	}
	pid := lp.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if grace > 0 {
		timer := time.NewTimer(grace)
		select {
		case <-lp.done:
			timer.Stop()
			return nil
		case <-timer.C:
		}
	} else {
		select {
		case <-lp.done:
			return nil
		default:
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	killTimer := time.NewTimer(2 * time.Second)
	defer killTimer.Stop()
	select {
	case <-lp.done:
	case <-killTimer.C:
	}
	return nil
}

// ensureContainedDirPath creates each subdirectory segment under root while verifying that
// no intermediate path component is a symlink escaping root.
func ensureContainedDirPath(root string, segments ...string) (string, error) {
	cur := filepath.Clean(root)
	for _, seg := range segments {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("refusing symlink path component %s", cur)
			}
			if !fi.IsDir() {
				return "", fmt.Errorf("expected directory at %s", cur)
			}
			continue
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		if err := os.Mkdir(cur, 0o700); err != nil {
			return "", err
		}
	}
	return cur, nil
}

// filteredHostEnv strips control-plane secrets and overrides before inheriting host environment variables.
func filteredHostEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "DSH_CLOUD_") ||
			strings.HasPrefix(upper, "HARNESS_CLOUD_") ||
			upper == "DEEPSEEK_API_KEY" ||
			upper == "DEEPSEEK_BASE_URL" ||
			upper == "OPENAI_API_KEY" ||
			upper == "ANTHROPIC_API_KEY" ||
			upper == "GEMINI_API_KEY" ||
			upper == "HOME" ||
			upper == "DSH_HOME" {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// ListManaged returns no externally persisted local processes across daemon restarts.
func (d *LocalProcessDriver) ListManaged(_ context.Context) ([]ManagedInstance, error) {
	return nil, nil
}

// ReadLogs returns up to tail recent lines captured from the tenant's local child process.
func (d *LocalProcessDriver) ReadLogs(_ context.Context, tenantID string, _ string, tail int) (string, error) {
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	d.mu.Lock()
	buf := d.logs[tenantID]
	d.mu.Unlock()
	if buf == nil {
		return "", nil
	}
	return buf.Tail(tail), nil
}

// ClearLogs drops any buffered in-memory log lines for tenantID.
func (d *LocalProcessDriver) ClearLogs(tenantID string) {
	d.mu.Lock()
	delete(d.logs, tenantID)
	d.mu.Unlock()
}

type logRingBuffer struct {
	mu         sync.Mutex
	maxLines   int
	maxBytes   int
	lines      []string
	totalBytes int
	partial    bytes.Buffer
}

func newLogRingBuffer(maxLines, maxBytes int) *logRingBuffer {
	if maxLines <= 0 {
		maxLines = 1000
	}
	if maxBytes <= 0 {
		maxBytes = 256 * 1024
	}
	return &logRingBuffer{
		maxLines: maxLines,
		maxBytes: maxBytes,
		lines:    make([]string, 0, 64),
	}
}

func (b *logRingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	const maxLineBytes = 16 * 1024
	n := len(p)
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if idx < 0 {
			if b.partial.Len()+len(p) > maxLineBytes {
				remaining := maxLineBytes - b.partial.Len()
				if remaining > 0 {
					b.partial.Write(p[:remaining])
				}
				b.appendLineLocked(strings.TrimRight(b.partial.String(), "\r"))
				b.partial.Reset()
			} else {
				b.partial.Write(p)
			}
			break
		}
		chunk := p[:idx]
		if b.partial.Len()+len(chunk) > maxLineBytes {
			remaining := maxLineBytes - b.partial.Len()
			if remaining > 0 {
				b.partial.Write(chunk[:remaining])
			}
		} else {
			b.partial.Write(chunk)
		}
		line := strings.TrimRight(b.partial.String(), "\r")
		b.partial.Reset()
		b.appendLineLocked(line)
		p = p[idx+1:]
	}
	return n, nil
}

func (b *logRingBuffer) appendLineLocked(line string) {
	entry := time.Now().UTC().Format(time.RFC3339) + " " + line
	b.lines = append(b.lines, entry)
	b.totalBytes += len(entry) + 1
	for len(b.lines) > b.maxLines || (len(b.lines) > 1 && b.totalBytes > b.maxBytes) {
		b.totalBytes -= len(b.lines[0]) + 1
		b.lines = b.lines[1:]
	}
}

func (b *logRingBuffer) Tail(n int) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	total := len(b.lines)
	hasPartial := b.partial.Len() > 0
	if total == 0 && !hasPartial {
		return ""
	}
	out := make([]string, 0, total+1)
	out = append(out, b.lines...)
	if hasPartial {
		out = append(out, time.Now().UTC().Format(time.RFC3339)+" "+strings.TrimRight(b.partial.String(), "\r"))
	}
	if n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	return strings.Join(out, "\n")
}
