package cubesandbox

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
)

const (
	metaManaged = "dsh.cloud.managed"
	metaTenant  = "dsh.cloud.tenant"
	metaNode    = "dsh.cloud.node"

	guestPort       = 3080
	guestUser       = "harness"
	guestHomeDir    = "/home/harness"
	guestWorkspace  = "/workspace"
	guestSecretPath = "/run/dsh-cloud/gateway-secret"
	guestLLMPatch   = "/run/dsh-cloud-llm/cloud-llm.patch.yml"
	guestPIDDir     = "/run/dsh-cloud-ctrl"
	guestPIDPath    = "/run/dsh-cloud-ctrl/dsh.pid"
	guestLogPath    = "/tmp/dsh-cloud-guest.log"
	guestEntrypoint = "/usr/local/bin/dsh-cloud-entrypoint"
)

type keepaliveEntry struct {
	cancel context.CancelFunc
}

// Config configures the CubeSandbox RuntimeDriver.
type Config struct {
	APIURL            string        // e.g. http://192.168.110.20:13000
	ProxyURL          string        // e.g. http://192.168.110.20:18080 or https://192.168.110.20:443
	APIKey            string        // optional; defaults to e2b_000000 when CubeAPI auth is disabled
	TemplateID        string        // CubeSandbox template ID containing dsh + entrypoint
	Domain            string        // CubeProxy domain suffix (default: cube.app)
	CACertPath        string        // optional PEM CA bundle for HTTPS CubeProxy/CubeAPI (e.g. mkcert rootCA.pem)
	Timeout           time.Duration // sandbox TTL per start/keepalive renewal (default: 30m)
	DataDir           string        // dsh-cloud data directory for local tenant->sandbox state mapping
	NodeID            string        // control plane node ID written into CubeSandbox metadata
	LLMProxyBaseURL   string        // optional node-level LLM proxy URL allowed in maintenance-created MicroVMs
	OutboundHTTPProxy string        // optional node-level outbound HTTP proxy allowed in maintenance-created MicroVMs
	FreezeMode        string        // "plan-a" (default: stop dsh before pause) or "plan-c" (hot-freeze live dsh in RAM)
	StalePauseMaxAge  time.Duration // Plan C+ threshold after which frozen snapshots are demoted to thin snapshots (default 2h)
}

// Driver implements runtime.RuntimeDriver (plus LogReader, VolumeDeleter, DiskUsageReader, HomeArchiver)
// backed by CubeSandbox MicroVMs using Plan A (cubecow writable layer + graceful dsh stop + Pause/Resume).
type Driver struct {
	cfg        Config
	api        *APIClient
	envd       *EnvdClient
	state      *stateStore
	rootCAs    *x509.CertPool
	proxyHost  string
	proxyIsTLS bool

	mu                       sync.Mutex
	defaultTemplateID        string
	defaultLLMProxyBaseURL   string
	defaultOutboundHTTPProxy string
	keepalives               map[string]*keepaliveEntry
	tenantLocks              map[string]*sync.Mutex
}

// NewDriver constructs a validated CubeSandbox RuntimeDriver.
func NewDriver(cfg Config) (*Driver, error) {
	if strings.TrimSpace(cfg.Domain) == "" {
		cfg.Domain = "cube.app"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Minute
	}
	if cfg.Timeout < 2*time.Minute {
		cfg.Timeout = 2 * time.Minute
	}
	if strings.TrimSpace(cfg.NodeID) == "" {
		cfg.NodeID = "node-local-1"
	}
	rootCAs, err := loadCertPool(cfg.CACertPath)
	if err != nil {
		return nil, err
	}
	apiClient, err := NewAPIClient(cfg.APIURL, cfg.APIKey, rootCAs)
	if err != nil {
		return nil, err
	}
	envdClient, err := NewEnvdClient(cfg.ProxyURL, cfg.Domain, rootCAs)
	if err != nil {
		return nil, err
	}
	proxyParsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.ProxyURL), "/"))
	if err != nil {
		return nil, err
	}
	proxyHost := proxyParsed.Host
	if _, _, splitErr := net.SplitHostPort(proxyHost); splitErr != nil {
		if proxyParsed.Scheme == "https" {
			proxyHost = net.JoinHostPort(proxyParsed.Hostname(), "443")
		} else {
			proxyHost = net.JoinHostPort(proxyParsed.Hostname(), "80")
		}
	}

	return &Driver{
		cfg:                      cfg,
		api:                      apiClient,
		envd:                     envdClient,
		state:                    newStateStore(cfg.DataDir),
		rootCAs:                  rootCAs,
		proxyHost:                proxyHost,
		proxyIsTLS:               proxyParsed.Scheme == "https",
		defaultTemplateID:        strings.TrimSpace(cfg.TemplateID),
		defaultLLMProxyBaseURL:   strings.TrimSpace(cfg.LLMProxyBaseURL),
		defaultOutboundHTTPProxy: strings.TrimSpace(cfg.OutboundHTTPProxy),
		keepalives:               make(map[string]*keepaliveEntry),
		tenantLocks:              make(map[string]*sync.Mutex),
	}, nil
}

// SetDefaultTemplateID hot-updates the fallback template ID used for newly provisioned sandboxes.
func (d *Driver) SetDefaultTemplateID(id string) {
	d.mu.Lock()
	d.defaultTemplateID = strings.TrimSpace(id)
	d.mu.Unlock()
}

// SetNetworkPolicy hot-updates the baseline egress policy inputs used when creating MicroVMs
// during maintenance operations (such as ImportDshHome before a tenant's first boot).
func (d *Driver) SetNetworkPolicy(llmProxyBaseURL, outboundHTTPProxy string) {
	d.mu.Lock()
	d.defaultLLMProxyBaseURL = strings.TrimSpace(llmProxyBaseURL)
	d.defaultOutboundHTTPProxy = strings.TrimSpace(outboundHTTPProxy)
	d.mu.Unlock()
}

func (d *Driver) fallbackTemplateID() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.defaultTemplateID
}

// Name returns "cubesandbox".
func (d *Driver) Name() string { return "cubesandbox" }

// EnsureVolume prepares the local metadata directory and returns a logical URI without eagerly creating a MicroVM.
func (d *Driver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	if err := d.state.ensureDir(); err != nil {
		return "", fmt.Errorf("cubesandbox: ensure state dir: %w", err)
	}
	return "cubesandbox://" + tenantID, nil
}

// Start creates or resumes the tenant's CubeSandbox MicroVM, injects fresh per-boot secrets and LLM config
// via envd, launches `dsh-cloud-entrypoint` as uid 1000, and starts a background TTL keepalive loop.
func (d *Driver) Start(ctx context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	templateID := strings.TrimSpace(spec.CubeTemplateID)
	if templateID == "" {
		templateID = d.fallbackTemplateID()
	}
	if templateID == "" {
		return nil, errors.New("cubesandbox: template ID is required")
	}

	unlock := d.lockTenant(spec.TenantID)
	defer unlock()

	netCfg := buildSandboxNetworkConfig(spec)
	st, err := d.ensureSandboxRunning(ctx, spec.TenantID, templateID, netCfg)
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if started {
			return
		}
		// Never leak a running 2 GiB sandbox if boot/injection fails mid-way.
		pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = d.api.PauseSandbox(pauseCtx, st.SandboxID)
		pauseCancel()
	}()

	if err := d.envd.WaitReady(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken); err != nil {
		return nil, err
	}

	// Plan C+ fast path: if DSH was hot-frozen in RAM and the LLM catalog patch hash and boot environment
	// fingerprint are unchanged, resume immediately without restarting Node.js + Cordis (sub-second wake!).
	if handle, resumed, hErr := d.tryHotResumePlanC(ctx, &st, spec); hErr != nil {
		return nil, hErr
	} else if resumed {
		started = true
		return handle, nil
	}

	// Ensure any stale dsh process from an unclean prior shutdown is stopped before rotating secrets.
	_ = d.stopGuestDSH(ctx, st, 2*time.Second)

	hasLLMPatch, patchHash, err := d.prepareAndInjectSecrets(ctx, st, spec)
	if err != nil {
		return nil, err
	}

	domain := d.effectiveDomain(st.Domain)
	upstreamHost := fmt.Sprintf("%d-%s.%s", guestPort, st.SandboxID, domain)
	envs := buildGuestEnvs(spec, domain, upstreamHost, hasLLMPatch)

	// Launch standard dsh-cloud-entrypoint detached in its own session/process group (PGID == PID)
	// as unprivileged user harness (uid 1000), returning the child PID (and /proc/<pid>/stat start time
	// parsed after the closing ')' of comm so spaces in process names cannot shift field offsets).
	launchCmd := fmt.Sprintf(
		": > %s && if command -v setsid >/dev/null 2>&1; then setsid %s </dev/null >>%s 2>&1 & else nohup %s </dev/null >>%s 2>&1 & fi; pid=$!; stat_line=$(cat \"/proc/$pid/stat\" 2>/dev/null || true); after=${stat_line##*) }; st=$(printf '%%s\\n' \"$after\" | awk '{print $20}'); printf '%%s %%s\\n' \"$pid\" \"$st\"",
		guestLogPath, guestEntrypoint, guestLogPath, guestEntrypoint, guestLogPath,
	)
	res, runErr := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", launchCmd},
		User: guestUser,
		Cwd:  guestWorkspace + "/default",
		Envs: envs,
	})
	if runErr != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("cubesandbox: launch dsh failed (exit=%d err=%v stderr=%s)", res.ExitCode, runErr, strings.TrimSpace(res.Stderr))
	}
	st.GuestPIDStartTime = ""
	if fields := strings.Fields(res.Stdout); len(fields) > 0 {
		if pid, pErr := strconv.Atoi(fields[0]); pErr == nil && pid > 1 {
			if wErr := d.envd.WriteFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, "root", guestPIDPath, []byte(strconv.Itoa(pid)+"\n")); wErr != nil {
				return nil, fmt.Errorf("cubesandbox: record guest pid: %w", wErr)
			}
			if len(fields) > 1 && isAllDigits(fields[1]) {
				st.GuestPIDStartTime = fields[1]
			}
		}
	}

	st.FrozenDSH = false
	st.PausedAt = time.Time{}
	st.CachedLLMPatchHash = patchHash
	st.CachedBootFingerprint = computeBootFingerprint(spec, domain, upstreamHost, hasLLMPatch)
	_ = d.state.Save(st)

	started = true
	d.startKeepalive(spec.TenantID, st.SandboxID)
	return d.buildGuestHandle(st.SandboxID, upstreamHost), nil
}

func (d *Driver) prepareAndInjectSecrets(ctx context.Context, st TenantState, spec runtime.StartSpec) (bool, string, error) {
	// Recreate runtime secret and root-owned control directories cleanly; use `chown -h` so
	// symlinks planted inside persistent tenant volumes cannot be followed to root-owned files.
	prepCmd := fmt.Sprintf(`set -eu
rm -rf /run/dsh-cloud /run/dsh-cloud-llm %s
mkdir -p /run/dsh-cloud /run/dsh-cloud-llm %s /home/harness/.dsh /workspace/default
chown -h 0:0 %s
chmod 0700 %s
chown -h 1000:1000 /run/dsh-cloud /run/dsh-cloud-llm /home/harness /home/harness/.dsh /workspace /workspace/default
chmod 0700 /run/dsh-cloud /run/dsh-cloud-llm
`, guestPIDDir, guestPIDDir, guestPIDDir, guestPIDDir)
	if res, runErr := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", prepCmd},
		User: "root",
	}); runErr != nil || res.ExitCode != 0 {
		return false, "", fmt.Errorf("cubesandbox: prepare runtime dirs failed (exit=%d err=%v stderr=%s)", res.ExitCode, runErr, strings.TrimSpace(res.Stderr))
	}

	// Inject ephemeral gateway secret via envd Files API (never exposed in CubeAPI metadata or envVars).
	if err := d.envd.WriteFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, guestSecretPath, []byte(spec.GatewaySecret+"\n")); err != nil {
		return false, "", fmt.Errorf("cubesandbox: inject gateway secret: %w", err)
	}

	hasLLMPatch := false
	patchHash := ""
	if strings.TrimSpace(spec.LLMPatchFile) != "" {
		patchBytes, readErr := os.ReadFile(strings.TrimSpace(spec.LLMPatchFile))
		if readErr != nil {
			return false, "", fmt.Errorf("cubesandbox: read llm patch file: %w", readErr)
		}
		if err := d.envd.WriteFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, guestLLMPatch, patchBytes); err != nil {
			return false, "", fmt.Errorf("cubesandbox: inject llm patch: %w", err)
		}
		hasLLMPatch = true
		patchHash = hashBytes(patchBytes)
	}

	// Tighten file permissions on injected secrets without following symlinks.
	chmodCmd := fmt.Sprintf("[ ! -L %s ] && chmod 0600 %s && chown -h 1000:1000 %s", guestSecretPath, guestSecretPath, guestSecretPath)
	if hasLLMPatch {
		chmodCmd += fmt.Sprintf(" && [ ! -L %s ] && chmod 0600 %s && chown -h 1000:1000 %s", guestLLMPatch, guestLLMPatch, guestLLMPatch)
	}
	if res, runErr := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", chmodCmd},
		User: "root",
	}); runErr != nil || res.ExitCode != 0 {
		return false, "", fmt.Errorf("cubesandbox: secure runtime secret perms failed (exit=%d err=%v stderr=%s)", res.ExitCode, runErr, strings.TrimSpace(res.Stderr))
	}

	return hasLLMPatch, patchHash, nil
}

func buildGuestEnvs(spec runtime.StartSpec, domain, upstreamHost string, hasLLMPatch bool) map[string]string {
	trustedHosts := []string{}
	if ta := strings.TrimSpace(spec.TrustedAuthority); ta != "" {
		trustedHosts = append(trustedHosts, ta)
	}
	trustedHosts = append(trustedHosts, upstreamHost)

	envs := map[string]string{
		"HOME":                        guestHomeDir,
		"DSH_HOME":                    guestHomeDir + "/.dsh",
		"DSH_CLOUD_DEFAULT_WORKSPACE": guestWorkspace + "/default",
		"DSH_CLOUD_SECRET_FILE":       guestSecretPath,
		"DSH_CLOUD_BIND_PORT":         strconv.Itoa(guestPort),
		"DSH_CLOUD_PUBLIC_URL":        spec.PublicBaseURL,
		"DSH_CLOUD_TRUSTED_HOST":      strings.Join(trustedHosts, ","),
		"DEEPSEEK_API_KEY":            spec.LLMVirtualToken,
		"DEEPSEEK_BASE_URL":           spec.LLMProxyBaseURL,
	}
	if hasLLMPatch {
		envs["DSH_CLOUD_LLM_PATCH"] = guestLLMPatch
	}
	if spec.NodeMaxOldSpaceMB > 0 {
		envs["DSH_CLOUD_NODE_MAX_OLD_SPACE_MB"] = strconv.Itoa(spec.NodeMaxOldSpaceMB)
	}
	if spec.Network.OutboundHTTPProxy != "" {
		var extraNoProxy []string
		if suffix := strings.TrimLeft(strings.TrimSpace(domain), "."); suffix != "" {
			extraNoProxy = append(extraNoProxy, "."+suffix)
		}
		noProxy := runtime.BuildNoProxyValue(spec.LLMProxyBaseURL, extraNoProxy...)
		envs["HTTP_PROXY"] = spec.Network.OutboundHTTPProxy
		envs["HTTPS_PROXY"] = spec.Network.OutboundHTTPProxy
		envs["NO_PROXY"] = noProxy
		envs["no_proxy"] = noProxy
	}
	return envs
}

// Stop gracefully shuts down dsh inside the MicroVM, cleans runtime secrets, caches disk usage,
// and pauses the CubeSandbox MicroVM so /home/harness and /workspace persist in CubeCoW while releasing all RAM/vCPU.
func (d *Driver) Stop(ctx context.Context, tenantID string, runtimeID string, grace time.Duration) error {
	unlock := d.lockTenant(tenantID)
	defer unlock()

	d.stopKeepalive(tenantID)

	st, ok, err := d.resolveTenantState(ctx, tenantID, runtimeID)
	if err != nil {
		return err
	}
	if !ok || st.SandboxID == "" {
		return nil
	}

	info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
	if errors.Is(getErr, ErrNotFound) {
		return nil
	}
	if getErr == nil {
		backfillStateFromInfo(&st, info)
		if strings.EqualFold(info.State, "paused") {
			return nil
		}
	}

	// Best-effort graceful dsh teardown, secret wipe, and disk usage snapshot before pause.
	// Bound WaitReady tightly so a hung/unreachable guest envd cannot starve PauseSandbox.
	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	waitErr := d.envd.WaitReady(waitCtx, st.SandboxID, st.Domain, st.EnvdAccessToken)
	waitCancel()
	if waitErr == nil {
		if !d.isPlanC() {
			_ = d.stopGuestDSH(ctx, st, grace)
		}
		if usage, uErr := d.measureLiveDiskUsage(ctx, st); uErr == nil {
			d.saveDiskUsageCache(&st, usage)
		}
	}

	if err := d.api.PauseSandbox(ctx, st.SandboxID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return fmt.Errorf("cubesandbox: pause sandbox %s: %w", st.SandboxID, err)
	}
	st.FrozenDSH = d.isPlanC() && waitErr == nil
	st.PausedAt = time.Now().UTC()
	_ = d.state.Save(st)
	return nil
}

// ListManaged discovers running dsh-cloud-managed sandboxes owned by this node for startup reconciliation.
// ReconcileOnStartup invokes Stop on each returned instance, which cleanly stops dsh and pauses (never deletes) them.
func (d *Driver) ListManaged(ctx context.Context) ([]runtime.ManagedInstance, error) {
	sandboxes, err := d.api.ListSandboxes(ctx, []string{"running"})
	if err != nil {
		return nil, fmt.Errorf("cubesandbox: list managed sandboxes: %w", err)
	}
	var out []runtime.ManagedInstance
	for _, sb := range sandboxes {
		if sb.Metadata[metaManaged] != "true" {
			continue
		}
		if node := strings.TrimSpace(sb.Metadata[metaNode]); node != "" && node != d.cfg.NodeID {
			continue
		}
		tenantID := strings.TrimSpace(sb.Metadata[metaTenant])
		if tenantID == "" {
			continue
		}
		out = append(out, runtime.ManagedInstance{
			TenantID:  tenantID,
			RuntimeID: sb.SandboxID,
			Endpoint:  strings.TrimRight(strings.TrimSpace(d.cfg.ProxyURL), "/"),
		})
	}
	return out, nil
}

// ReadLogs returns the last tail lines of /tmp/dsh-cloud-guest.log from a running CubeSandbox instance.
func (d *Driver) ReadLogs(ctx context.Context, tenantID string, runtimeID string, tail int) (string, error) {
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	st, ok, err := d.resolveTenantState(ctx, tenantID, runtimeID)
	if err != nil || !ok || st.SandboxID == "" {
		return "", err
	}
	info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
	if errors.Is(getErr, ErrNotFound) || (getErr == nil && !strings.EqualFold(info.State, "running")) {
		return "", nil
	}
	if getErr == nil {
		backfillStateFromInfo(&st, info)
	}

	cmd := fmt.Sprintf("if [ -f %s ]; then tail -n %d %s; fi", guestLogPath, tail, guestLogPath)
	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", cmd},
		User: guestUser,
	})
	if err != nil {
		return "", fmt.Errorf("cubesandbox: read logs for %s: %w", tenantID, err)
	}
	out := res.Stdout
	const maxLogBytes = 512 * 1024
	if len(out) > maxLogBytes {
		out = out[len(out)-maxLogBytes:]
	}
	return out, nil
}

// DeleteVolume permanently destroys the tenant's CubeSandbox MicroVM and local state mapping.
func (d *Driver) DeleteVolume(ctx context.Context, tenantID string) error {
	unlock := d.lockTenant(tenantID)
	defer unlock()

	d.stopKeepalive(tenantID)

	st, ok, err := d.resolveTenantState(ctx, tenantID, "")
	if err != nil {
		return err
	}
	if ok && st.SandboxID != "" {
		if delErr := d.api.DeleteSandbox(ctx, st.SandboxID); delErr != nil {
			return fmt.Errorf("cubesandbox: delete sandbox %s: %w", st.SandboxID, delErr)
		}
	}
	return d.state.Delete(tenantID)
}

func (d *Driver) ensureSandboxRunning(ctx context.Context, tenantID, templateID string, netCfg *SandboxNetworkConfig) (TenantState, error) {
	st, ok, err := d.resolveTenantState(ctx, tenantID, "")
	if err != nil {
		return TenantState{}, err
	}

	if ok && st.SandboxID != "" {
		info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
		if getErr == nil {
			syncStateFromInfo(&st, info)
			if strings.EqualFold(info.State, "paused") {
				resumed, rErr := d.api.ResumeSandbox(ctx, st.SandboxID, d.timeoutSeconds())
				if rErr != nil {
					return TenantState{}, fmt.Errorf("cubesandbox: resume sandbox %s: %w", st.SandboxID, rErr)
				}
				syncStateFromInfo(&st, resumed)
			} else {
				_ = d.api.SetTimeout(ctx, st.SandboxID, d.timeoutSeconds())
			}
			if saveErr := d.state.Save(st); saveErr != nil {
				return TenantState{}, saveErr
			}
			return st, nil
		}
		if !errors.Is(getErr, ErrNotFound) {
			return TenantState{}, getErr
		}
		// Previously recorded sandbox was externally deleted; fall through to create a fresh one.
	}

	created, err := d.api.CreateSandbox(ctx, CreateSandboxRequest{
		TemplateID: templateID,
		Timeout:    d.timeoutSeconds(),
		AutoPause:  true,
		Metadata: map[string]string{
			metaManaged: "true",
			metaTenant:  tenantID,
			metaNode:    d.cfg.NodeID,
		},
		Network: netCfg,
	})
	if err != nil {
		return TenantState{}, fmt.Errorf("cubesandbox: create sandbox for %s: %w", tenantID, err)
	}

	st = TenantState{
		TenantID:        tenantID,
		SandboxID:       created.SandboxID,
		TemplateID:      templateID,
		Domain:          d.effectiveDomain(created.Domain),
		EnvdAccessToken: created.EnvdAccessToken,
	}
	if err := d.state.Save(st); err != nil {
		return TenantState{}, err
	}
	return st, nil
}

func (d *Driver) resolveTenantState(ctx context.Context, tenantID, runtimeID string) (TenantState, bool, error) {
	st, ok, err := d.state.Get(tenantID)
	if err != nil {
		return TenantState{}, false, err
	}
	if ok && st.SandboxID != "" {
		return st, true, nil
	}
	if strings.TrimSpace(runtimeID) != "" {
		return TenantState{
			TenantID:  tenantID,
			SandboxID: strings.TrimSpace(runtimeID),
			Domain:    d.cfg.Domain,
		}, true, nil
	}

	// Fallback: rediscover existing running or paused sandbox by tenant metadata on CubeAPI.
	sandboxes, listErr := d.api.ListSandboxes(ctx, []string{"running", "paused"})
	if listErr != nil {
		return TenantState{}, false, fmt.Errorf("cubesandbox: list sandboxes: %w", listErr)
	}
	for _, sb := range sandboxes {
		if sb.Metadata[metaManaged] != "true" || sb.Metadata[metaTenant] != tenantID {
			continue
		}
		if node := strings.TrimSpace(sb.Metadata[metaNode]); node != "" && node != d.cfg.NodeID {
			continue
		}
		recovered := TenantState{
			TenantID:        tenantID,
			SandboxID:       sb.SandboxID,
			TemplateID:      sb.TemplateID,
			Domain:          d.effectiveDomain(sb.Domain),
			EnvdAccessToken: sb.EnvdAccessToken,
		}
		_ = d.state.Save(recovered)
		return recovered, true, nil
	}
	return TenantState{}, false, nil
}

func (d *Driver) stopGuestDSH(ctx context.Context, st TenantState, grace time.Duration) error {
	graceSec := int(grace.Seconds())
	if graceSec < 1 {
		graceSec = 1
	}
	if graceSec > 60 {
		graceSec = 60
	}
	stopScript := fmt.Sprintf(`set -u
PID=""
if [ -f %s ] && [ ! -L %s ]; then
  PID=$(cat %s 2>/dev/null || true)
fi
case "$PID" in
  ''|*[!0-9]*) PID="" ;;
esac
if [ -n "$PID" ] && [ "$PID" -gt 1 ] && kill -0 "$PID" 2>/dev/null; then
  kill -TERM -- -"$PID" 2>/dev/null || kill -TERM "$PID" 2>/dev/null || true
  i=0
  MAX=$((%d * 10))
  while [ "$i" -lt "$MAX" ]; do
    if ! kill -0 "$PID" 2>/dev/null; then
      break
    fi
    sleep 0.1
    i=$((i + 1))
  done
  if kill -0 "$PID" 2>/dev/null; then
    kill -KILL -- -"$PID" 2>/dev/null || kill -KILL "$PID" 2>/dev/null || true
  fi
fi
rm -rf /run/dsh-cloud/* /run/dsh-cloud-llm/* %s
`, guestPIDPath, guestPIDPath, guestPIDPath, graceSec, guestPIDPath)

	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", stopScript},
		User: "root",
	})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox: stop guest dsh failed (exit=%d stderr=%s)", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (d *Driver) startKeepalive(tenantID, sandboxID string) {
	kaCtx, cancel := context.WithCancel(context.Background())
	entry := &keepaliveEntry{cancel: cancel}
	d.mu.Lock()
	if prev, exists := d.keepalives[tenantID]; exists {
		prev.cancel()
	}
	d.keepalives[tenantID] = entry
	d.mu.Unlock()

	interval := d.cfg.Timeout / 3
	if interval < 30*time.Second {
		interval = 30 * time.Second
	}
	timeoutSec := d.timeoutSeconds()

	go func() {
		defer func() {
			cancel()
			d.mu.Lock()
			if d.keepalives[tenantID] == entry {
				delete(d.keepalives, tenantID)
			}
			d.mu.Unlock()
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-kaCtx.Done():
				return
			case <-ticker.C:
				reqCtx, reqCancel := context.WithTimeout(kaCtx, 10*time.Second)
				err := d.api.SetTimeout(reqCtx, sandboxID, timeoutSec)
				reqCancel()
				if errors.Is(err, ErrNotFound) {
					return
				}
			}
		}
	}()
}

func (d *Driver) stopKeepalive(tenantID string) {
	d.mu.Lock()
	if entry, exists := d.keepalives[tenantID]; exists {
		entry.cancel()
		delete(d.keepalives, tenantID)
	}
	d.mu.Unlock()
}

func (d *Driver) timeoutSeconds() int {
	sec := int(d.cfg.Timeout.Seconds())
	if sec < 120 {
		return 120
	}
	return sec
}

func (d *Driver) effectiveDomain(dom string) string {
	if trimmed := strings.TrimSpace(dom); trimmed != "" {
		return trimmed
	}
	return d.cfg.Domain
}

func backfillStateFromInfo(st *TenantState, info SandboxInfo) {
	if st == nil {
		return
	}
	if strings.TrimSpace(st.Domain) == "" && strings.TrimSpace(info.Domain) != "" {
		st.Domain = strings.TrimSpace(info.Domain)
	}
	if strings.TrimSpace(st.EnvdAccessToken) == "" && strings.TrimSpace(info.EnvdAccessToken) != "" {
		st.EnvdAccessToken = strings.TrimSpace(info.EnvdAccessToken)
	}
}

func syncStateFromInfo(st *TenantState, info SandboxInfo) {
	if st == nil {
		return
	}
	if info.Domain != "" {
		st.Domain = info.Domain
	}
	if info.EnvdAccessToken != "" {
		st.EnvdAccessToken = info.EnvdAccessToken
	}
}
