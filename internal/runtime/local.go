package runtime

import (
	"context"
	"fmt"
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

// LocalProcessDriver runs standard `dsh --profile web` as a per-tenant isolated host child process
// sharing the exact same RuntimeDriver contract as PodmanDriver and FirecrackerDriver.
type LocalProcessDriver struct {
	cfg   LocalConfig
	mu    sync.Mutex
	procs map[string]*exec.Cmd
}

// NewLocalProcessDriver constructs a host-process development RuntimeDriver.
func NewLocalProcessDriver(cfg LocalConfig) *LocalProcessDriver {
	if cfg.NodeBin == "" {
		cfg.NodeBin = "node"
	}
	return &LocalProcessDriver{
		cfg:   cfg,
		procs: make(map[string]*exec.Cmd),
	}
}

// Name returns "local".
func (d *LocalProcessDriver) Name() string { return "local" }

// EnsureVolume creates the tenant's isolated /home/dsh equivalent directory with 0700 permissions.
func (d *LocalProcessDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	homeDir := filepath.Join(d.cfg.DataDir, "tenants", tenantID, "home")
	for _, sub := range []string{homeDir, filepath.Join(homeDir, ".dsh"), filepath.Join(homeDir, "workspaces", "default")} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return "", fmt.Errorf("local: ensure tenant dir %s: %w", sub, err)
		}
	}
	return homeDir, nil
}

// Start spawns one standard `dsh --profile web --no-open` child process isolated to spec.VolumePath.
func (d *LocalProcessDriver) Start(_ context.Context, spec StartSpec) (*InstanceHandle, error) {
	secretDir := filepath.Join(d.cfg.DataDir, "runtime-secrets", spec.TenantID)
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		return nil, fmt.Errorf("local: create secret dir: %w", err)
	}
	secretFile := filepath.Join(secretDir, "gateway-secret")
	if err := os.WriteFile(secretFile, []byte(spec.GatewaySecret+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("local: write secret file: %w", err)
	}

	cloudRoot := d.cfg.CloudRoot
	if cloudRoot == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			cloudRoot = wd
		}
	}

	dshHome := filepath.Join(spec.VolumePath, ".dsh")
	profileScope := filepath.Join(dshHome, "profiles", "web", "node_modules", "@deepseek-ai")
	cloudGuestLink := filepath.Join(profileScope, "dsh-cloud-guest")
	cloudGuestSrc := filepath.Join(cloudRoot, "guest-plugin")
	if target, err := os.Readlink(cloudGuestLink); err != nil || target != cloudGuestSrc {
		_ = os.Remove(cloudGuestLink)
		if err := os.MkdirAll(profileScope, 0o700); err != nil {
			return nil, fmt.Errorf("local: create profile scope dir: %w", err)
		}
		if err := os.Symlink(cloudGuestSrc, cloudGuestLink); err != nil {
			return nil, fmt.Errorf("local: symlink cloud-guest: %w", err)
		}
	}

	port, err := pickFreeLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("local: allocate loopback port: %w", err)
	}

	binPath := filepath.Join(d.cfg.RepoRoot, "apps", "cli", "lib", "bin.js")
	patchPath := filepath.Join(cloudRoot, "images", "cloud-guest.patch.yml")
	defaultWorkspace := filepath.Join(spec.VolumePath, "workspaces", "default")

	cmdArgs := []string{
		binPath,
		"--profile", "web",
		"--patch", patchPath,
	}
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
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_ = os.Remove(secretFile)
		return nil, fmt.Errorf("local: spawn dsh web: %w", err)
	}

	runtimeID := fmt.Sprintf("local-%s-%d", spec.TenantID, cmd.Process.Pid)
	d.mu.Lock()
	d.procs[runtimeID] = cmd
	d.mu.Unlock()

	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		delete(d.procs, runtimeID)
		d.mu.Unlock()
	}()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	return newLoopbackHandle(runtimeID, addr), nil
}

// Stop sends SIGTERM to the local tenant child process and escalates to SIGKILL after grace.
func (d *LocalProcessDriver) Stop(_ context.Context, tenantID string, runtimeID string, grace time.Duration) error {
	_ = os.Remove(filepath.Join(d.cfg.DataDir, "runtime-secrets", tenantID, "gateway-secret"))
	d.mu.Lock()
	cmd, ok := d.procs[runtimeID]
	d.mu.Unlock()
	if !ok || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		_, stillRunning := d.procs[runtimeID]
		d.mu.Unlock()
		if !stillRunning {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return nil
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
			upper == "DEEPSEEK_API_KEY" ||
			upper == "DEEPSEEK_BASE_URL" ||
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
