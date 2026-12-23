package cubesandbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
)

const (
	metaManaged = "dsh.cloud.managed"
	metaTenant  = "dsh.cloud.tenant"
	metaNode    = "dsh.cloud.node"

	guestPort       = 3080
	guestUser       = "dsh"
	guestSecretPath = "/run/dsh-cloud/gateway-secret"
	guestLLMPatch   = "/run/dsh-cloud-llm/cloud-llm.patch.yml"
	guestPIDPath    = "/run/dsh-cloud/dsh.pid"
	guestLogPath    = "/tmp/dsh-cloud-guest.log"
	guestEntrypoint = "/usr/local/bin/dsh-cloud-entrypoint"
)

// Config configures the CubeSandbox RuntimeDriver.
type Config struct {
	APIURL     string        // e.g. http://192.168.110.20:13000
	ProxyURL   string        // e.g. http://192.168.110.20:18080 or https://192.168.110.20:443
	APIKey     string        // optional; defaults to e2b_000000 when CubeAPI auth is disabled
	TemplateID string        // CubeSandbox template ID containing dsh + entrypoint
	Domain     string        // CubeProxy domain suffix (default: cube.app)
	CACertPath string        // optional PEM CA bundle for HTTPS CubeProxy/CubeAPI (e.g. mkcert rootCA.pem)
	Timeout    time.Duration // sandbox TTL per start/keepalive renewal (default: 30m)
	DataDir    string        // dsh-cloud data directory for local tenant->sandbox state mapping
	NodeID     string        // control plane node ID written into CubeSandbox metadata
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

	mu                sync.Mutex
	defaultTemplateID string
	keepalives        map[string]context.CancelFunc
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
		cfg:               cfg,
		api:               apiClient,
		envd:              envdClient,
		state:             newStateStore(cfg.DataDir),
		rootCAs:           rootCAs,
		proxyHost:         proxyHost,
		proxyIsTLS:        proxyParsed.Scheme == "https",
		defaultTemplateID: strings.TrimSpace(cfg.TemplateID),
		keepalives:        make(map[string]context.CancelFunc),
	}, nil
}

// SetDefaultTemplateID hot-updates the fallback template ID used for newly provisioned sandboxes.
func (d *Driver) SetDefaultTemplateID(id string) {
	d.mu.Lock()
	d.defaultTemplateID = strings.TrimSpace(id)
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

	// Ensure any stale dsh process from an unclean prior shutdown is stopped before rotating secrets.
	_ = d.stopGuestDSH(ctx, st, 2*time.Second)

	// Recreate /run/dsh-cloud and /run/dsh-cloud-llm cleanly to prevent symlink planting across boots.
	prepCmd := `set -eu
rm -rf /run/dsh-cloud /run/dsh-cloud-llm
mkdir -p /run/dsh-cloud /run/dsh-cloud-llm /home/dsh/.dsh /home/dsh/workspaces/default
chown 1000:1000 /run/dsh-cloud /run/dsh-cloud-llm /home/dsh /home/dsh/.dsh /home/dsh/workspaces /home/dsh/workspaces/default
chmod 0700 /run/dsh-cloud /run/dsh-cloud-llm
`
	if res, runErr := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", prepCmd},
		User: "root",
	}); runErr != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("cubesandbox: prepare runtime dirs failed (exit=%d err=%v stderr=%s)", res.ExitCode, runErr, strings.TrimSpace(res.Stderr))
	}

	// Inject ephemeral gateway secret via envd Files API (never exposed in CubeAPI metadata or envVars).
	if err := d.envd.WriteFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, guestSecretPath, []byte(spec.GatewaySecret+"\n")); err != nil {
		return nil, fmt.Errorf("cubesandbox: inject gateway secret: %w", err)
	}

	hasLLMPatch := false
	if spec.LLMPatchFile != "" {
		patchBytes, readErr := os.ReadFile(spec.LLMPatchFile)
		if readErr != nil {
			return nil, fmt.Errorf("cubesandbox: read llm patch file: %w", readErr)
		}
		if err := d.envd.WriteFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, guestLLMPatch, patchBytes); err != nil {
			return nil, fmt.Errorf("cubesandbox: inject llm patch: %w", err)
		}
		hasLLMPatch = true
	}

	// Tighten file permissions on injected secrets.
	chmodCmd := fmt.Sprintf("chmod 0600 %s && chown 1000:1000 %s", guestSecretPath, guestSecretPath)
	if hasLLMPatch {
		chmodCmd += fmt.Sprintf(" && chmod 0600 %s && chown 1000:1000 %s", guestLLMPatch, guestLLMPatch)
	}
	if res, runErr := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", chmodCmd},
		User: "root",
	}); runErr != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("cubesandbox: secure runtime secret perms failed (exit=%d err=%v stderr=%s)", res.ExitCode, runErr, strings.TrimSpace(res.Stderr))
	}

	domain := d.effectiveDomain(st.Domain)
	upstreamHost := fmt.Sprintf("%d-%s.%s", guestPort, st.SandboxID, domain)

	trustedHosts := []string{}
	if ta := strings.TrimSpace(spec.TrustedAuthority); ta != "" {
		trustedHosts = append(trustedHosts, ta)
	}
	trustedHosts = append(trustedHosts, upstreamHost)

	envs := map[string]string{
		"HOME":                   "/home/dsh",
		"DSH_HOME":               "/home/dsh/.dsh",
		"DSH_CLOUD_SECRET_FILE":  guestSecretPath,
		"DSH_CLOUD_BIND_PORT":    strconv.Itoa(guestPort),
		"DSH_CLOUD_PUBLIC_URL":   spec.PublicBaseURL,
		"DSH_CLOUD_TRUSTED_HOST": strings.Join(trustedHosts, ","),
		"DEEPSEEK_API_KEY":       spec.LLMVirtualToken,
		"DEEPSEEK_BASE_URL":      spec.LLMProxyBaseURL,
	}
	if hasLLMPatch {
		envs["DSH_CLOUD_LLM_PATCH"] = guestLLMPatch
	}
	if spec.NodeMaxOldSpaceMB > 0 {
		envs["DSH_CLOUD_NODE_MAX_OLD_SPACE_MB"] = strconv.Itoa(spec.NodeMaxOldSpaceMB)
	}
	if spec.Network.OutboundHTTPProxy != "" {
		noProxy := buildNoProxyValue(spec.LLMProxyBaseURL, domain)
		envs["HTTP_PROXY"] = spec.Network.OutboundHTTPProxy
		envs["HTTPS_PROXY"] = spec.Network.OutboundHTTPProxy
		envs["NO_PROXY"] = noProxy
		envs["no_proxy"] = noProxy
	}

	// Launch standard dsh-cloud-entrypoint detached in its own session/process group (PGID == PID)
	// as unprivileged user dsh (uid 1000) so envd exits cleanly while dsh keeps running, and Stop
	// can cleanly signal the entire process group before pausing.
	launchCmd := fmt.Sprintf(
		"rm -f %s && : > %s && if command -v setsid >/dev/null 2>&1; then setsid %s </dev/null >>%s 2>&1 & else nohup %s </dev/null >>%s 2>&1 & fi; echo $! > %s",
		guestPIDPath, guestLogPath, guestEntrypoint, guestLogPath, guestEntrypoint, guestLogPath, guestPIDPath,
	)
	if res, runErr := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", launchCmd},
		User: guestUser,
		Cwd:  "/home/dsh/workspaces/default",
		Envs: envs,
	}); runErr != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("cubesandbox: launch dsh failed (exit=%d err=%v stderr=%s)", res.ExitCode, runErr, strings.TrimSpace(res.Stderr))
	}

	started = true
	d.startKeepalive(spec.TenantID, st.SandboxID)
	return d.buildGuestHandle(st.SandboxID, upstreamHost), nil
}

// Stop gracefully shuts down dsh inside the MicroVM, cleans runtime secrets, caches disk usage,
// and pauses the CubeSandbox MicroVM so /home/dsh persists in CubeCoW while releasing all RAM/vCPU.
func (d *Driver) Stop(ctx context.Context, tenantID string, runtimeID string, grace time.Duration) error {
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
	if waitErr := d.envd.WaitReady(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken); waitErr == nil {
		_ = d.stopGuestDSH(ctx, st, grace)
		if usage, uErr := d.measureLiveDiskUsage(ctx, st); uErr == nil {
			st.LastDiskUsage = &DiskUsageCache{
				UsedBytes:  usage.UsedBytes,
				FileCount:  usage.FileCount,
				Exists:     usage.Exists,
				RecordedAt: time.Now().UTC(),
			}
			_ = d.state.Save(st)
		}
	}

	if err := d.api.PauseSandbox(ctx, st.SandboxID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return fmt.Errorf("cubesandbox: pause sandbox %s: %w", st.SandboxID, err)
	}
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

// ComputeDiskUsage reports live /home/dsh disk consumption when running, or the cached pre-pause value when paused.
func (d *Driver) ComputeDiskUsage(ctx context.Context, tenantID string) (runtime.DiskUsage, error) {
	st, ok, err := d.resolveTenantState(ctx, tenantID, "")
	if err != nil {
		return runtime.DiskUsage{}, err
	}
	if !ok || st.SandboxID == "" {
		return runtime.DiskUsage{Exists: false}, nil
	}

	info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
	if errors.Is(getErr, ErrNotFound) {
		return runtime.DiskUsage{Exists: false}, nil
	}
	if getErr == nil && strings.EqualFold(info.State, "running") {
		backfillStateFromInfo(&st, info)
		usage, mErr := d.measureLiveDiskUsage(ctx, st)
		if mErr != nil {
			return runtime.DiskUsage{}, mErr
		}
		st.LastDiskUsage = &DiskUsageCache{
			UsedBytes:  usage.UsedBytes,
			FileCount:  usage.FileCount,
			Exists:     usage.Exists,
			RecordedAt: time.Now().UTC(),
		}
		_ = d.state.Save(st)
		return usage, nil
	}

	if st.LastDiskUsage != nil {
		return runtime.DiskUsage{
			UsedBytes: st.LastDiskUsage.UsedBytes,
			FileCount: st.LastDiskUsage.FileCount,
			Exists:    st.LastDiskUsage.Exists,
		}, nil
	}
	// Sandbox exists (paused) but no cached measurement yet.
	return runtime.DiskUsage{Exists: true}, nil
}

// ExportDshHome temporarily resumes the quiesced sandbox (without launching dsh), archives /home/dsh/.dsh
// excluding cache/ and node_modules/, streams it via envd GET /files, and pauses the sandbox again.
func (d *Driver) ExportDshHome(ctx context.Context, tenantID string, dst io.Writer) error {
	st, cleanup, err := d.withMaintenanceSandbox(ctx, tenantID, false)
	if err != nil {
		return err
	}
	defer cleanup()

	if st.SandboxID == "" {
		// Tenant has never booted; emit an empty valid tar.gz archive.
		return writeEmptyTarGz(dst)
	}

	const tmpArchive = "/tmp/dsh-home-export.tar.gz"
	// Export only regular files and directories (skipping symlinks, sockets, FIFOs, cache/, and node_modules/)
	// so the archive matches portal's local exporter and round-trips cleanly through ImportDshHome.
	exportScript := fmt.Sprintf(`set -eu
mkdir -p /home/dsh/.dsh
rm -f %s
cd /home/dsh/.dsh
LIST=$(mktemp /tmp/dsh-export-list-XXXXXX)
trap 'rm -f "$LIST"' EXIT
find . \
  \( -path './cache' -o -path './cache/*' -o -name 'node_modules' \) -prune \
  -o \( -type f -o -type d \) ! -path '.' -print > "$LIST"
if [ -s "$LIST" ]; then
  tar -czf %s --no-recursion -T "$LIST"
else
  tar -czf %s -T /dev/null
fi
`, tmpArchive, tmpArchive, tmpArchive)

	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", exportScript},
		User: guestUser,
	})
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox: export .dsh failed (exit=%d err=%v stderr=%s)", res.ExitCode, err, strings.TrimSpace(res.Stderr))
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = d.envd.RunCommand(cleanCtx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
			Cmd:  "/bin/sh",
			Args: []string{"-c", "rm -f " + tmpArchive},
			User: guestUser,
		})
	}()

	return d.envd.ReadFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, tmpArchive, dst)
}

// ImportDshHome validates the incoming Desktop-compatible .dsh tar.gz archive on the control plane,
// uploads it to the quiesced sandbox via envd, atomically swaps /home/dsh/.dsh, and re-pauses the sandbox.
func (d *Driver) ImportDshHome(ctx context.Context, tenantID string, src io.Reader, maxUncompressedBytes int64) error {
	verifiedArchive, err := validateAndBufferTarGz(src, maxUncompressedBytes)
	if err != nil {
		return err
	}

	st, cleanup, err := d.withMaintenanceSandbox(ctx, tenantID, true)
	if err != nil {
		return err
	}
	defer cleanup()

	const tmpArchive = "/tmp/dsh-home-import.tar.gz"
	if err := d.envd.WriteFile(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, guestUser, tmpArchive, verifiedArchive); err != nil {
		return fmt.Errorf("cubesandbox: upload import archive: %w", err)
	}

	importScript := fmt.Sprintf(`set -eu
umask 077
STAGE=$(mktemp -d /home/dsh/.dsh-import-XXXXXX)
cleanup() { rm -rf "$STAGE" %s; }
trap cleanup EXIT
tar --no-same-owner --no-same-permissions -xzf %s -C "$STAGE"
chmod 0700 "$STAGE"
BACKUP="/home/dsh/.dsh.bak.$$"
HAD_BACKUP=0
if [ -d /home/dsh/.dsh ]; then
  mv /home/dsh/.dsh "$BACKUP"
  HAD_BACKUP=1
fi
if ! mv "$STAGE" /home/dsh/.dsh; then
  if [ "$HAD_BACKUP" = "1" ]; then
    mv "$BACKUP" /home/dsh/.dsh || true
  fi
  exit 1
fi
rm -rf "$BACKUP"
`, tmpArchive, tmpArchive)

	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", importScript},
		User: guestUser,
	})
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("cubesandbox: apply imported .dsh failed (exit=%d err=%v stderr=%s)", res.ExitCode, err, strings.TrimSpace(res.Stderr))
	}

	if usage, uErr := d.measureLiveDiskUsage(ctx, st); uErr == nil {
		st.LastDiskUsage = &DiskUsageCache{
			UsedBytes:  usage.UsedBytes,
			FileCount:  usage.FileCount,
			Exists:     usage.Exists,
			RecordedAt: time.Now().UTC(),
		}
		_ = d.state.Save(st)
	}
	return nil
}

func (d *Driver) withMaintenanceSandbox(ctx context.Context, tenantID string, createIfMissing bool) (TenantState, func(), error) {
	noop := func() {}
	st, ok, err := d.resolveTenantState(ctx, tenantID, "")
	if err != nil {
		return TenantState{}, noop, err
	}
	if !ok || st.SandboxID == "" {
		if !createIfMissing {
			return TenantState{}, noop, nil
		}
		tplID := d.fallbackTemplateID()
		if tplID == "" {
			return TenantState{}, noop, errors.New("cubesandbox: template ID is required to initialize tenant volume")
		}
		st, err = d.ensureSandboxRunning(ctx, tenantID, tplID, nil)
		if err != nil {
			return TenantState{}, noop, err
		}
	} else {
		info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
		if errors.Is(getErr, ErrNotFound) {
			if !createIfMissing {
				return TenantState{}, noop, nil
			}
			st, err = d.ensureSandboxRunning(ctx, tenantID, d.fallbackTemplateID(), nil)
			if err != nil {
				return TenantState{}, noop, err
			}
		} else if getErr != nil {
			return TenantState{}, noop, getErr
		} else if strings.EqualFold(info.State, "paused") {
			resumed, rErr := d.api.ResumeSandbox(ctx, st.SandboxID, d.timeoutSeconds())
			if rErr != nil {
				return TenantState{}, noop, fmt.Errorf("cubesandbox: resume for maintenance: %w", rErr)
			}
			if resumed.Domain != "" {
				st.Domain = resumed.Domain
			}
			if resumed.EnvdAccessToken != "" {
				st.EnvdAccessToken = resumed.EnvdAccessToken
			}
			_ = d.state.Save(st)
		}
	}

	if err := d.envd.WaitReady(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken); err != nil {
		pauseCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = d.api.PauseSandbox(pauseCtx, st.SandboxID)
		cancel()
		return TenantState{}, noop, err
	}

	cleanup := func() {
		pauseCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = d.api.PauseSandbox(pauseCtx, st.SandboxID)
	}
	return st, cleanup, nil
}

func (d *Driver) ensureSandboxRunning(ctx context.Context, tenantID, templateID string, netCfg *SandboxNetworkConfig) (TenantState, error) {
	st, ok, err := d.resolveTenantState(ctx, tenantID, "")
	if err != nil {
		return TenantState{}, err
	}

	if ok && st.SandboxID != "" {
		info, getErr := d.api.GetSandbox(ctx, st.SandboxID)
		if getErr == nil {
			if info.Domain != "" {
				st.Domain = info.Domain
			}
			if info.EnvdAccessToken != "" {
				st.EnvdAccessToken = info.EnvdAccessToken
			}
			if strings.EqualFold(info.State, "paused") {
				resumed, rErr := d.api.ResumeSandbox(ctx, st.SandboxID, d.timeoutSeconds())
				if rErr != nil {
					return TenantState{}, fmt.Errorf("cubesandbox: resume sandbox %s: %w", st.SandboxID, rErr)
				}
				if resumed.Domain != "" {
					st.Domain = resumed.Domain
				}
				if resumed.EnvdAccessToken != "" {
					st.EnvdAccessToken = resumed.EnvdAccessToken
				}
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
		return TenantState{}, false, nil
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
if [ -f %s ]; then
  PID=$(cat %s 2>/dev/null || true)
fi
if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then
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
rm -rf /run/dsh-cloud/* /run/dsh-cloud-llm/*
`, guestPIDPath, guestPIDPath, graceSec)

	_, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", stopScript},
		User: "root",
	})
	return err
}

func (d *Driver) measureLiveDiskUsage(ctx context.Context, st TenantState) (runtime.DiskUsage, error) {
	script := `if [ ! -d /home/dsh ]; then echo "0 0 0"; exit 0; fi
BYTES=$(du -sb /home/dsh 2>/dev/null | awk '{print $1}')
FILES=$(find /home/dsh -type f 2>/dev/null | wc -l)
echo "1 ${BYTES:-0} ${FILES:-0}"
`
	res, err := d.envd.RunCommand(ctx, st.SandboxID, st.Domain, st.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", script},
		User: guestUser,
	})
	if err != nil {
		return runtime.DiskUsage{}, fmt.Errorf("cubesandbox: measure disk usage: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) < 3 {
		return runtime.DiskUsage{Exists: true}, nil
	}
	exists := fields[0] == "1"
	used, _ := strconv.ParseInt(fields[1], 10, 64)
	files, _ := strconv.Atoi(fields[2])
	return runtime.DiskUsage{
		UsedBytes: used,
		FileCount: files,
		Exists:    exists,
	}, nil
}

func (d *Driver) startKeepalive(tenantID, sandboxID string) {
	d.mu.Lock()
	if prev, exists := d.keepalives[tenantID]; exists {
		prev()
	}
	kaCtx, cancel := context.WithCancel(context.Background())
	d.keepalives[tenantID] = cancel
	d.mu.Unlock()

	interval := d.cfg.Timeout / 3
	if interval < 30*time.Second {
		interval = 30 * time.Second
	}
	timeoutSec := d.timeoutSeconds()

	go func() {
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
	if cancel, exists := d.keepalives[tenantID]; exists {
		cancel()
		delete(d.keepalives, tenantID)
	}
	d.mu.Unlock()
}

func (d *Driver) buildGuestHandle(sandboxID, upstreamHost string) *runtime.InstanceHandle {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	proxyHost := d.proxyHost
	var tlsCfg *tls.Config
	if d.proxyIsTLS {
		tlsCfg = &tls.Config{
			ServerName: stripPort(upstreamHost),
			RootCAs:    d.rootCAs,
			MinVersion: tls.VersionTLS12,
		}
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, proxyHost)
		},
		TLSClientConfig:       tlsCfg,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	dialRaw := func(ctx context.Context) (net.Conn, error) {
		rawConn, err := dialer.DialContext(ctx, "tcp", proxyHost)
		if err != nil {
			return nil, err
		}
		if tlsCfg == nil {
			return rawConn, nil
		}
		tlsConn := tls.Client(rawConn, tlsCfg.Clone())
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	return &runtime.InstanceHandle{
		RuntimeID:    sandboxID,
		Endpoint:     strings.TrimRight(strings.TrimSpace(d.cfg.ProxyURL), "/"),
		UpstreamHost: upstreamHost,
		Transport:    transport,
		DialRaw:      dialRaw,
	}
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

func buildNoProxyValue(llmProxyBaseURL, domain string) string {
	entries := []string{"localhost", "127.0.0.1", "host.containers.internal"}
	if domain != "" {
		entries = append(entries, "."+strings.TrimPrefix(domain, "."))
	}
	if u, err := url.Parse(strings.TrimSpace(llmProxyBaseURL)); err == nil {
		if host := strings.TrimSpace(u.Hostname()); host != "" {
			seen := false
			for _, e := range entries {
				if strings.EqualFold(e, host) {
					seen = true
					break
				}
			}
			if !seen {
				entries = append(entries, host)
			}
		}
	}
	return strings.Join(entries, ",")
}

// buildSandboxNetworkConfig builds a least-privilege CubeSandbox egress policy that blocks RFC1918
// and link-local/IMDS ranges while punching explicit /32 holes for the host LLM proxy and optional
// outbound HTTP proxy (verified against CubeSandbox v0.8.0 where allowOut overrides denyOut).
func buildSandboxNetworkConfig(spec runtime.StartSpec) *SandboxNetworkConfig {
	var allow []string
	addHostIP := func(rawURL string) {
		u, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil {
			return
		}
		host := strings.TrimSpace(u.Hostname())
		if host == "" {
			return
		}
		ip := net.ParseIP(host)
		if ip == nil {
			if addrs, rErr := net.LookupIP(host); rErr == nil {
				for _, a := range addrs {
					if v4 := a.To4(); v4 != nil {
						ip = v4
						break
					}
				}
			}
		}
		if ip == nil {
			return
		}
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() {
			return
		}
		cidr := v4.String() + "/32"
		for _, existing := range allow {
			if existing == cidr {
				return
			}
		}
		allow = append(allow, cidr)
	}
	addHostIP(spec.LLMProxyBaseURL)
	addHostIP(spec.Network.OutboundHTTPProxy)

	var deny []string
	if spec.Network.BlockRFC1918 || spec.Network.BlockEastWest {
		deny = append(deny, "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
	}
	if spec.Network.BlockCloudMetadata {
		deny = append(deny, "169.254.0.0/16")
	}
	if len(allow) == 0 && len(deny) == 0 {
		return nil
	}
	return &SandboxNetworkConfig{
		AllowOut: allow,
		DenyOut:  deny,
	}
}
