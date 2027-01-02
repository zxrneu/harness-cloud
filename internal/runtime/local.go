package runtime

import (
	"bytes"
	"context"
	"encoding/json"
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
	DataDir            string
	RepoRoot           string // path to unmodified deepseek-harness repository
	CloudRoot          string // path to standalone dsh-cloud repository containing images/ and guest-plugin/
	SuperAgentRepoRoot string // optional local path to built dsh-superagent plugin checkout
	NodeBin            string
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

// SupportsAgent reports whether LocalProcessDriver supports agentType ("dsh" and "superagent").
func (d *LocalProcessDriver) SupportsAgent(agentType string) bool {
	a := normalizeRuntimeAgent(agentType)
	return a == "dsh" || a == "superagent"
}

// EnsureVolume creates the tenant's isolated home and shared workspace directories with 0700 permissions.
func (d *LocalProcessDriver) EnsureVolume(ctx context.Context, tenantID string, quotaBytes int64) (string, error) {
	return d.EnsureAgentVolume(ctx, tenantID, "dsh", quotaBytes)
}

// EnsureAgentVolume creates the tenant's isolated home directory for agentType ("dsh" -> home, "superagent" -> superagent-home)
// along with the shared tenant workspaces directory.
func (d *LocalProcessDriver) EnsureAgentVolume(_ context.Context, tenantID string, agentType string, _ int64) (string, error) {
	tenantDir := filepath.Join(d.cfg.DataDir, "tenants", tenantID)
	switch normalizeRuntimeAgent(agentType) {
	case "superagent":
		return ensureSuperAgentTenantVolumeTree("local", tenantDir, nil)
	case "pi":
		return "", fmt.Errorf("local: unsupported agent type %q", agentType)
	default:
		return ensureTenantVolumeTree("local", tenantDir, nil)
	}
}

func (d *LocalProcessDriver) secretDirFor(tenantID, agentType string) string {
	base := filepath.Join(d.cfg.DataDir, "runtime-secrets", tenantID)
	if normalizeRuntimeAgent(agentType) == "superagent" {
		return filepath.Join(base, "superagent", "secret")
	}
	return filepath.Join(base, "secret")
}

func localLogKey(tenantID, agentType string) string {
	if normalizeRuntimeAgent(agentType) == "superagent" {
		return tenantID + ":superagent"
	}
	return tenantID
}

// ResolveWorkspaceRoot ensures the tenant's shared /workspace host directory exists for sleep-safe file access.
func (d *LocalProcessDriver) ResolveWorkspaceRoot(ctx context.Context, tenantID string) (string, int, int, error) {
	if _, err := d.EnsureVolume(ctx, tenantID, 0); err != nil {
		return "", -1, -1, err
	}
	return filepath.Join(d.cfg.DataDir, "tenants", tenantID, "workspaces"), -1, -1, nil
}

// Start spawns one standard `dsh --profile web|superagent --no-open` child process isolated to spec.VolumePath.
func (d *LocalProcessDriver) Start(_ context.Context, spec StartSpec) (*InstanceHandle, error) {
	agentType := normalizeRuntimeAgent(spec.AgentType)
	if !d.SupportsAgent(agentType) {
		return nil, fmt.Errorf("local: unsupported agent type %q", spec.AgentType)
	}
	profileName := "web"
	if agentType == "superagent" {
		profileName = "superagent"
	}

	secretDir := d.secretDirFor(spec.TenantID, agentType)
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
	profileScope, err := ensureContainedDirPath(spec.VolumePath, ".dsh", "profiles", profileName, "node_modules", "@deepseek-ai")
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
	browserBridgeAvailable := false
	if agentType != "superagent" {
		browserBridgeSrc := filepath.Join(cloudRoot, "dsh-browser-bridge")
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
	} else {
		saSrc := strings.TrimSpace(d.cfg.SuperAgentRepoRoot)
		if saSrc == "" {
			candidate := filepath.Join(cloudRoot, "superagent-bundle")
			if fi, statErr := os.Stat(filepath.Join(candidate, "package.json")); statErr == nil && !fi.IsDir() {
				saSrc = candidate
			}
		}
		if saSrc != "" {
			if fi, statErr := os.Stat(saSrc); statErr == nil && fi.IsDir() {
				profileDir := filepath.Join(dshHome, "profiles", profileName)
				saNodeModules := filepath.Join(profileDir, "node_modules")
				if mkErr := os.MkdirAll(saNodeModules, 0o700); mkErr != nil {
					_ = os.RemoveAll(secretDir)
					return nil, fmt.Errorf("local: create superagent node_modules: %w", mkErr)
				}
				saLink := filepath.Join(saNodeModules, "dsh-superagent")
				if target, err := os.Readlink(saLink); err != nil || target != saSrc {
					_ = os.RemoveAll(saLink)
					if err := os.Symlink(saSrc, saLink); err != nil {
						_ = os.RemoveAll(secretDir)
						return nil, fmt.Errorf("local: symlink dsh-superagent: %w", err)
					}
				}
				// Ensure runtime ESM imports of @deepseek-ai/* resolve from the host DSH checkout.
				repoScope := filepath.Join(d.cfg.RepoRoot, "node_modules", "@deepseek-ai")
				if rfi, rErr := os.Stat(repoScope); rErr == nil && rfi.IsDir() {
					bundleScope := filepath.Join(saSrc, "node_modules", "@deepseek-ai")
					if _, lErr := os.Lstat(bundleScope); os.IsNotExist(lErr) {
						_ = os.MkdirAll(filepath.Dir(bundleScope), 0o755)
						_ = os.Symlink(repoScope, bundleScope)
					}
				}
				bootstrapLocalSuperAgentProfile(d.cfg.RepoRoot, profileDir, saSrc)
			}
		}
	}

	port, err := pickFreeLoopbackPort()
	if err != nil {
		_ = os.RemoveAll(secretDir)
		return nil, fmt.Errorf("local: allocate loopback port: %w", err)
	}

	binPath := filepath.Join(d.cfg.RepoRoot, "apps", "cli", "lib", "bin.js")
	patchPath := filepath.Join(cloudRoot, "images", "cloud-guest.patch.yml")
	if agentType == "superagent" {
		patchPath = filepath.Join(cloudRoot, "images", "superagent-guest.patch.yml")
	}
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
		"--profile", profileName,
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
	if agentType == "superagent" {
		stateDir := filepath.Join(dshHome, "superagent-state")
		_ = os.MkdirAll(stateDir, 0o700)
		ghShim, glabShim, larkShim, larkBotDir, connectorDir := ensureLocalSuperAgentShims(spec.VolumePath)
		cmd.Env = append(cmd.Env,
			"DSH_SUPERAGENT_STATE_DIR="+stateDir,
			"DSH_SUPERAGENT_ALLOW_NON_LOOPBACK=1",
			"DSH_SUPERAGENT_DEFAULT_GH_CLI="+ghShim,
			"DSH_SUPERAGENT_DEFAULT_GLAB_CLI="+glabShim,
			"DSH_SUPERAGENT_DEFAULT_LARK_CLI="+larkShim,
			"DSH_SUPERAGENT_LARK_BOT_DIR="+larkBotDir,
			"DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR="+connectorDir,
			"DSH_CLOUD_BROWSER_BRIDGE_DISABLED=1",
		)
	} else if !browserBridgeAvailable {
		cmd.Env = append(cmd.Env, "DSH_CLOUD_BROWSER_BRIDGE_DISABLED=1")
	}
	ringBuf := newLogRingBuffer(1000, 256*1024)
	d.mu.Lock()
	d.logs[localLogKey(spec.TenantID, agentType)] = ringBuf
	d.mu.Unlock()

	logWriter := io.MultiWriter(os.Stderr, ringBuf)
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter

	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(secretDir)
		return nil, fmt.Errorf("local: spawn dsh %s: %w", profileName, err)
	}

	runtimeID := fmt.Sprintf("local-%s-%s-%d", spec.TenantID, agentType, cmd.Process.Pid)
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
	h := newTCPHandle(runtimeID, addr)
	h.GuestPort = port
	return h, nil
}

func bootstrapLocalSuperAgentProfile(repoRoot, profileDir, superagentSrc string) {
	pkgName := "dsh-superagent"
	pkgVersion := ""
	if raw, err := os.ReadFile(filepath.Join(superagentSrc, "package.json")); err == nil {
		var meta struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}
		if json.Unmarshal(raw, &meta) == nil {
			if strings.TrimSpace(meta.Name) != "" {
				pkgName = strings.TrimSpace(meta.Name)
			}
			pkgVersion = strings.TrimSpace(meta.Version)
		}
	}

	_ = os.MkdirAll(profileDir, 0o700)
	profilePkgPath := filepath.Join(profileDir, "package.json")
	profilePkg := map[string]any{
		"name":    "dsh-profile-superagent",
		"private": true,
	}
	if raw, err := os.ReadFile(profilePkgPath); err == nil {
		var existing map[string]any
		if json.Unmarshal(raw, &existing) == nil && existing != nil {
			profilePkg = existing
		}
	}
	deps, _ := profilePkg["dependencies"].(map[string]any)
	if deps == nil {
		deps = map[string]any{}
	}
	deps[pkgName] = "link:" + superagentSrc
	profilePkg["dependencies"] = deps

	dshCfg, _ := profilePkg["dsh"].(map[string]any)
	if dshCfg == nil {
		dshCfg = map[string]any{}
	}
	profCfg, _ := dshCfg["profile"].(map[string]any)
	if profCfg == nil {
		profCfg = map[string]any{}
	}
	rawBundles, _ := profCfg["bundles"].([]any)
	hasBundle := false
	for _, item := range rawBundles {
		if s, ok := item.(string); ok && s == pkgName {
			hasBundle = true
			break
		}
	}
	if !hasBundle {
		rawBundles = append(rawBundles, pkgName)
	}
	profCfg["bundles"] = rawBundles
	dshCfg["profile"] = profCfg
	profilePkg["dsh"] = dshCfg
	if encoded, err := json.MarshalIndent(profilePkg, "", "  "); err == nil {
		_ = os.WriteFile(profilePkgPath, append(encoded, '\n'), 0o600)
	}

	if pkgVersion != "" && repoRoot != "" {
		if cliRaw, err := os.ReadFile(filepath.Join(repoRoot, "apps", "cli", "package.json")); err == nil {
			var cliMeta struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(cliRaw, &cliMeta) == nil && strings.TrimSpace(cliMeta.Version) != "" {
				compatPath := filepath.Join(profileDir, "compatibility.json")
				compat := map[string][]string{}
				if existingRaw, rErr := os.ReadFile(compatPath); rErr == nil {
					_ = json.Unmarshal(existingRaw, &compat)
				}
				key := pkgName + "@" + pkgVersion
				found := false
				for _, v := range compat[key] {
					if v == cliMeta.Version {
						found = true
						break
					}
				}
				if !found {
					compat[key] = append(compat[key], cliMeta.Version)
					if encoded, mErr := json.MarshalIndent(compat, "", "  "); mErr == nil {
						_ = os.WriteFile(compatPath, append(encoded, '\n'), 0o600)
					}
				}
			}
		}
	}
}

func ensureLocalSuperAgentShims(homeDir string) (ghShim, glabShim, larkShim, larkBotDir, connectorDir string) {
	binDir := filepath.Join(homeDir, ".local", "bin")
	ghCfgDir := filepath.Join(homeDir, ".config", "gh-agent")
	glabCfgDir := filepath.Join(homeDir, ".config", "glab-agent")
	larkBotDir = filepath.Join(homeDir, ".lark-cli-dsh-superagent")
	connectorDir = filepath.Join(homeDir, ".lark-cli")
	for _, dir := range []string{binDir, ghCfgDir, glabCfgDir, larkBotDir} {
		_ = os.MkdirAll(dir, 0o700)
	}
	writeShim := func(name, script string) string {
		p := filepath.Join(binDir, name)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			_ = os.WriteFile(p, []byte(script), 0o755)
		}
		return p
	}
	ghShim = writeShim("gh-agent", "#!/bin/sh\nexport GH_CONFIG_DIR=\"$HOME/.config/gh-agent\"\nexec gh \"$@\"\n")
	glabShim = writeShim("glab-agent", "#!/bin/sh\nexport GLAB_CONFIG_DIR=\"$HOME/.config/glab-agent\"\nexec glab \"$@\"\n")
	larkShim = writeShim("lark-bot", "#!/bin/sh\nexport LARKSUITE_CLI_CONFIG_DIR=\"$HOME/.lark-cli-dsh-superagent\"\nexec lark-cli \"$@\"\n")
	return ghShim, glabShim, larkShim, larkBotDir, connectorDir
}

// Stop sends SIGTERM to the local tenant's DSH child process and escalates to SIGKILL after grace.
func (d *LocalProcessDriver) Stop(ctx context.Context, tenantID string, runtimeID string, grace time.Duration) error {
	return d.StopForAgent(ctx, tenantID, "dsh", runtimeID, grace)
}

// StopForAgent sends SIGTERM to the local tenant's agent-specific child process and cleans up its secret directory.
func (d *LocalProcessDriver) StopForAgent(_ context.Context, tenantID string, agentType string, runtimeID string, grace time.Duration) error {
	_ = os.RemoveAll(d.secretDirFor(tenantID, agentType))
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

// ReadLogs returns up to tail recent lines captured from the tenant's local DSH child process.
func (d *LocalProcessDriver) ReadLogs(ctx context.Context, tenantID string, runtimeID string, tail int) (string, error) {
	return d.ReadLogsForAgent(ctx, tenantID, "dsh", runtimeID, tail)
}

// ReadLogsForAgent returns up to tail recent lines captured from the tenant's agent-specific local child process.
func (d *LocalProcessDriver) ReadLogsForAgent(_ context.Context, tenantID string, agentType string, _ string, tail int) (string, error) {
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	d.mu.Lock()
	buf := d.logs[localLogKey(tenantID, agentType)]
	d.mu.Unlock()
	if buf == nil {
		return "", nil
	}
	return buf.Tail(tail), nil
}

// ClearLogs drops any buffered in-memory log lines for tenantID (both DSH and Super-agent).
func (d *LocalProcessDriver) ClearLogs(tenantID string) {
	d.mu.Lock()
	delete(d.logs, tenantID)
	delete(d.logs, localLogKey(tenantID, "superagent"))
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
