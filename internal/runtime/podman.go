package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const guestContainerUID = 1000
const guestContainerGID = 1000

// PodmanConfig configures the PodmanDriver.
type PodmanConfig struct {
	Binary           string
	Image            string
	PiImage          string
	SuperAgentImage  string
	NodeID           string // optional node identifier labeled on managed containers
	DataDir          string
	HostDataDir      string // optional host path corresponding to DataDir when dsh-cloud runs inside a container
	ContainerNetwork string // optional shared container network (dials <containerName>:3080 instead of loopback -p)
	DevRepoMount     string // optional read-only host repository path mounted at /opt/dsh for dev (DSH only)
}

// PodmanDriver runs isolated DSH or Pi Agent containers via Podman or Docker.
type PodmanDriver struct {
	cfg PodmanConfig

	// Injectable hooks for deterministic unit tests; zero values fall back to real OS/exec calls.
	goos               string
	getuid             func() int
	getgid             func() int
	getenv             func(string) string
	execCmd            func(ctx context.Context, combineStderr bool, name string, args ...string) (string, error)
	pickPort           func() (int, error)
	chown              func(path string, uid, gid int) error
	fchown             func(fd int, uid, gid int) error
	probePastaLoopback func(ctx context.Context) bool

	probeMu               sync.Mutex
	remoteRootlessKnown   bool
	remoteRootless        bool
	pastaMapLoopbackKnown bool
	pastaMapLoopback      bool
}

// NewPodmanDriver constructs a Podman-backed RuntimeDriver.
func NewPodmanDriver(cfg PodmanConfig) *PodmanDriver {
	if cfg.Binary == "" {
		cfg.Binary = "podman"
	}
	cfg.HostDataDir = strings.TrimSpace(cfg.HostDataDir)
	if cfg.HostDataDir != "" {
		cfg.HostDataDir = filepath.Clean(cfg.HostDataDir)
	}
	cfg.ContainerNetwork = strings.TrimSpace(cfg.ContainerNetwork)
	cfg.NodeID = strings.TrimSpace(cfg.NodeID)
	return &PodmanDriver{cfg: cfg}
}

// Name returns "podman".
func (d *PodmanDriver) Name() string { return "podman" }

// SupportsAgent reports whether PodmanDriver supports agentType ("dsh", "pi", and "superagent").
func (d *PodmanDriver) SupportsAgent(agentType string) bool {
	a := normalizeRuntimeAgent(agentType)
	return a == "dsh" || a == "pi" || a == "superagent"
}

// EnsureVolume creates the tenant's persistent DSH home and shared workspace hierarchy with 0700 permissions.
func (d *PodmanDriver) EnsureVolume(ctx context.Context, tenantID string, quotaBytes int64) (string, error) {
	return d.EnsureAgentVolume(ctx, tenantID, "dsh", quotaBytes)
}

// EnsureAgentVolume creates the tenant's persistent home directory for agentType
// ("dsh" -> home, "pi" -> pi-home, "superagent" -> superagent-home)
// along with the shared tenant workspaces directory (mounted as /workspace).
func (d *PodmanDriver) EnsureAgentVolume(_ context.Context, tenantID string, agentType string, _ int64) (string, error) {
	tenantDir := filepath.Join(d.cfg.DataDir, "tenants", tenantID)
	switch normalizeRuntimeAgent(agentType) {
	case "pi":
		return ensurePiTenantVolumeTree("podman", tenantDir, d.volumeChownFunc())
	case "superagent":
		return ensureSuperAgentTenantVolumeTree("podman", tenantDir, d.volumeChownFunc())
	default:
		return ensureTenantVolumeTree("podman", tenantDir, d.volumeChownFunc())
	}
}

// ResolveWorkspaceRoot ensures the tenant's shared /workspace host directory exists and returns its
// path along with the target container UID/GID when the control plane runs as root.
func (d *PodmanDriver) ResolveWorkspaceRoot(ctx context.Context, tenantID string) (string, int, int, error) {
	if _, err := d.EnsureAgentVolume(ctx, tenantID, "dsh", 0); err != nil {
		return "", -1, -1, err
	}
	wsDir := filepath.Join(d.cfg.DataDir, "tenants", tenantID, "workspaces")
	if d.uid() == 0 {
		return wsDir, guestContainerUID, guestContainerGID, nil
	}
	return wsDir, -1, -1, nil
}

type podmanStartMounts struct {
	secretDir             string // local path cleaned up on start failure
	llmDir                string // local llm patch/models path cleaned up on start failure
	volumeMountSrc        string
	workspaceMountSrc     string
	secretMountSrc        string
	llmMountSrc           string
	llmPatchContainerPath string
	piModelsContainerPath string
}

func cleanupStartMounts(m podmanStartMounts) {
	if m.secretDir != "" {
		_ = os.RemoveAll(m.secretDir)
	}
	if m.llmDir != "" {
		_ = os.RemoveAll(m.llmDir)
	}
}

func isPortConflictError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "address already in use") ||
		strings.Contains(lower, "port is already allocated") ||
		strings.Contains(lower, "cannot assign requested address")
}

func isPastaMapLoopbackUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "map-host-loopback") &&
		(strings.Contains(lower, "unrecognized") || strings.Contains(lower, "unknown") || strings.Contains(lower, "invalid") || strings.Contains(lower, "pasta"))
}

// Start launches an isolated Podman or Docker container for (spec.TenantID, spec.AgentType) and returns a reachable handle.
func (d *PodmanDriver) Start(ctx context.Context, spec StartSpec) (*InstanceHandle, error) {
	agentType := normalizeRuntimeAgent(spec.AgentType)
	containerName := containerNameForTenantAgent(spec.TenantID, agentType)
	// Clean up any stale exited container with the same deterministic name.
	_ = d.runPodman(ctx, "rm", "-f", containerName)

	mounts, err := d.prepareStartMounts(spec, agentType)
	if err != nil {
		return nil, err
	}

	useSharedNet := d.cfg.ContainerNetwork != ""
	maxAttempts := 3
	if useSharedNet {
		maxAttempts = 1
	}

	var lastErr error
	pastaRetried := false
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var addr string
		var endpointLabel string
		var hostPort int
		if useSharedNet {
			addr = fmt.Sprintf("%s:3080", containerName)
			endpointLabel = "http://" + addr
		} else {
			hostPort, err = d.allocatePort()
			if err != nil {
				cleanupStartMounts(mounts)
				return nil, fmt.Errorf("podman: allocate loopback port: %w", err)
			}
			addr = fmt.Sprintf("127.0.0.1:%d", hostPort)
			endpointLabel = "http://" + addr
		}

		args := d.buildRunArgs(ctx, spec, agentType, containerName, mounts, endpointLabel, hostPort, useSharedNet)
		out, runErr := d.runPodmanOutput(ctx, args...)
		if runErr == nil {
			runtimeID := strings.TrimSpace(out)
			h := newTCPHandle(runtimeID, addr)
			h.GuestPort = 3080
			return h, nil
		}
		lastErr = runErr

		// If the caller context timed out or canceled while podman run was in flight, ensure
		// any container that finished starting on the daemon side is removed rather than leaked.
		if ctx.Err() != nil {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = d.runPodman(cleanCtx, "rm", "-f", containerName)
			cleanCancel()
			break
		}

		// Remote Podman daemons running older passt/pasta reject --map-host-loopback; cache
		// that capability result and retry immediately with plain --network=pasta.
		if !pastaRetried && isPastaMapLoopbackUnsupportedError(runErr) {
			pastaRetried = true
			d.probeMu.Lock()
			d.pastaMapLoopback = false
			d.pastaMapLoopbackKnown = true
			d.probeMu.Unlock()
			_ = d.runPodman(ctx, "rm", "-f", containerName)
			attempt--
			continue
		}

		// Retry ephemeral loopback port allocation if another process grabbed the port between
		// pickFreeLoopbackPort() and podman bind.
		if !useSharedNet && attempt+1 < maxAttempts && isPortConflictError(runErr) {
			_ = d.runPodman(ctx, "rm", "-f", containerName)
			continue
		}
		break
	}

	cleanupStartMounts(mounts)
	return nil, fmt.Errorf("podman: run container %s: %w", containerName, lastErr)
}

func (d *PodmanDriver) secretsRootFor(tenantID, agentType string) string {
	base := filepath.Join(d.cfg.DataDir, "runtime-secrets", tenantID)
	switch normalizeRuntimeAgent(agentType) {
	case "pi":
		return filepath.Join(base, "pi")
	case "superagent":
		return filepath.Join(base, "superagent")
	default:
		return base
	}
}

func (d *PodmanDriver) prepareStartMounts(spec StartSpec, agentType string) (podmanStartMounts, error) {
	// Wipe and recreate per-boot secret/llm directories so a container cannot plant
	// symlinks inside the :rw /run/dsh-cloud mount to overwrite host files on next boot.
	tenantSecretsRoot := d.secretsRootFor(spec.TenantID, agentType)
	secretDir := filepath.Join(tenantSecretsRoot, "secret")
	if err := resetCleanDir(secretDir); err != nil {
		return podmanStartMounts{}, fmt.Errorf("podman: reset secret dir: %w", err)
	}
	secretHostFile := filepath.Join(secretDir, "gateway-secret")
	if err := WriteFileNoFollow(secretHostFile, []byte(spec.GatewaySecret+"\n"), 0o600); err != nil {
		_ = os.RemoveAll(secretDir)
		return podmanStartMounts{}, fmt.Errorf("podman: write secret file: %w", err)
	}
	if d.uid() == 0 {
		_ = d.chownPath(secretDir, guestContainerUID, guestContainerGID)
		_ = d.chownPath(secretHostFile, guestContainerUID, guestContainerGID)
	}

	llmDir := filepath.Join(tenantSecretsRoot, "llm")
	llmPatchContainerPath := ""
	piModelsContainerPath := ""
	if agentType == "pi" {
		if spec.PiModelsFile != "" {
			if err := resetCleanDir(llmDir); err != nil {
				_ = os.RemoveAll(secretDir)
				return podmanStartMounts{}, fmt.Errorf("podman: reset pi llm dir: %w", err)
			}
			modelsBytes, err := os.ReadFile(spec.PiModelsFile)
			if err != nil {
				_ = os.RemoveAll(secretDir)
				return podmanStartMounts{}, fmt.Errorf("podman: read pi models file: %w", err)
			}
			modelsDest := filepath.Join(llmDir, "models.json")
			if err := WriteFileNoFollow(modelsDest, modelsBytes, 0o600); err != nil {
				_ = os.RemoveAll(secretDir)
				return podmanStartMounts{}, fmt.Errorf("podman: write pi models file: %w", err)
			}
			if d.uid() == 0 {
				_ = d.chownPath(llmDir, guestContainerUID, guestContainerGID)
				_ = d.chownPath(modelsDest, guestContainerUID, guestContainerGID)
			}
			piModelsContainerPath = "/run/dsh-cloud-llm/models.json"
		} else {
			_ = os.RemoveAll(llmDir)
		}
	} else if spec.LLMPatchFile != "" {
		if err := resetCleanDir(llmDir); err != nil {
			_ = os.RemoveAll(secretDir)
			return podmanStartMounts{}, fmt.Errorf("podman: reset llm patch dir: %w", err)
		}
		patchBytes, err := os.ReadFile(spec.LLMPatchFile)
		if err != nil {
			_ = os.RemoveAll(secretDir)
			return podmanStartMounts{}, fmt.Errorf("podman: read llm patch file: %w", err)
		}
		patchDest := filepath.Join(llmDir, "cloud-llm.patch.yml")
		if err := WriteFileNoFollow(patchDest, patchBytes, 0o600); err != nil {
			_ = os.RemoveAll(secretDir)
			return podmanStartMounts{}, fmt.Errorf("podman: write llm patch file: %w", err)
		}
		if d.uid() == 0 {
			_ = d.chownPath(llmDir, guestContainerUID, guestContainerGID)
			_ = d.chownPath(patchDest, guestContainerUID, guestContainerGID)
		}
		llmPatchContainerPath = "/run/dsh-cloud-llm/cloud-llm.patch.yml"
	} else {
		_ = os.RemoveAll(llmDir)
	}

	workspacePath := strings.TrimSpace(spec.WorkspacePath)
	if workspacePath == "" {
		if d.cfg.DataDir != "" && strings.TrimSpace(spec.TenantID) != "" {
			workspacePath = filepath.Join(d.cfg.DataDir, "tenants", spec.TenantID, "workspaces")
		} else if strings.TrimSpace(spec.VolumePath) != "" {
			workspacePath = filepath.Join(filepath.Dir(spec.VolumePath), "workspaces")
		}
	}
	if workspacePath != "" && filepath.Base(workspacePath) == "workspaces" {
		if _, err := ensureSharedWorkspaceTree("podman", filepath.Dir(workspacePath), d.volumeChownFunc()); err != nil {
			_ = os.RemoveAll(secretDir)
			return podmanStartMounts{}, err
		}
	}

	volumeMountSrc, err := d.translateMountPath(spec.VolumePath)
	if err != nil {
		_ = os.RemoveAll(secretDir)
		return podmanStartMounts{}, fmt.Errorf("podman: translate volume path: %w", err)
	}
	workspaceMountSrc, err := d.translateMountPath(workspacePath)
	if err != nil {
		_ = os.RemoveAll(secretDir)
		return podmanStartMounts{}, fmt.Errorf("podman: translate workspace path: %w", err)
	}
	secretMountSrc, err := d.translateMountPath(secretDir)
	if err != nil {
		_ = os.RemoveAll(secretDir)
		return podmanStartMounts{}, fmt.Errorf("podman: translate secret dir: %w", err)
	}
	llmMountSrc := ""
	if llmPatchContainerPath != "" || piModelsContainerPath != "" {
		llmMountSrc, err = d.translateMountPath(llmDir)
		if err != nil {
			_ = os.RemoveAll(secretDir)
			return podmanStartMounts{}, fmt.Errorf("podman: translate llm dir: %w", err)
		}
	}

	if d.uid() == 0 && strings.TrimSpace(spec.VolumePath) != "" {
		if agentType == "pi" {
			d.chownTreeNoFollow(filepath.Join(spec.VolumePath, ".pi"), guestContainerUID, guestContainerGID)
			d.chownTreeNoFollow(filepath.Join(spec.VolumePath, ".config"), guestContainerUID, guestContainerGID)
		} else {
			d.chownTreeNoFollow(filepath.Join(spec.VolumePath, ".dsh"), guestContainerUID, guestContainerGID)
		}
	}

	return podmanStartMounts{
		secretDir:             secretDir,
		llmDir:                llmDir,
		volumeMountSrc:        volumeMountSrc,
		workspaceMountSrc:     workspaceMountSrc,
		secretMountSrc:        secretMountSrc,
		llmMountSrc:           llmMountSrc,
		llmPatchContainerPath: llmPatchContainerPath,
		piModelsContainerPath: piModelsContainerPath,
	}, nil
}

func (d *PodmanDriver) buildRunArgs(ctx context.Context, spec StartSpec, agentType, containerName string, mounts podmanStartMounts, endpointLabel string, hostPort int, useSharedNet bool) []string {
	cpuArg := fmt.Sprintf("%.2f", float64(spec.CPUMilli)/1000.0)
	memArg := fmt.Sprintf("%d", spec.MemoryBytes)

	args := []string{
		"run", "-d", "--rm",
		"--name", containerName,
		"--label", "dsh.cloud.managed=true",
		"--label", "dsh.cloud.tenant=" + spec.TenantID,
		"--label", "dsh.cloud.agent=" + agentType,
		"--label", "dsh.cloud.endpoint=" + endpointLabel,
	}
	if d.cfg.NodeID != "" {
		args = append(args, "--label", "dsh.cloud.node="+d.cfg.NodeID)
	}
	if !useSharedNet {
		args = append(args, "--label", fmt.Sprintf("dsh.cloud.port=%d", hostPort))
	}

	args = append(args,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=512",
		"--cpus", cpuArg,
		"--memory", memArg,
	)
	if spec.MemoryBytes > 0 {
		args = append(args, "--memory-swap", memArg)
	}
	if useSharedNet {
		args = append(args, "--network", d.cfg.ContainerNetwork)
	} else {
		args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:3080", hostPort))
	}

	args = append(args,
		"-v", fmt.Sprintf("%s:/home/harness:rw", mounts.volumeMountSrc),
		"-v", fmt.Sprintf("%s:/workspace:rw", mounts.workspaceMountSrc),
		"-v", fmt.Sprintf("%s:/run/dsh-cloud:rw", mounts.secretMountSrc),
		"-e", "HOME=/home/harness",
		"-e", "DSH_CLOUD_SECRET_FILE=/run/dsh-cloud/gateway-secret",
		"-e", "DSH_CLOUD_BIND_PORT=3080",
		"-e", "DSH_CLOUD_PUBLIC_URL="+spec.PublicBaseURL,
		"-e", "DSH_CLOUD_TRUSTED_HOST="+spec.TrustedAuthority,
		"-e", "DEEPSEEK_API_KEY="+spec.LLMVirtualToken,
		"-e", "DEEPSEEK_BASE_URL="+spec.LLMProxyBaseURL,
	)

	if agentType == "pi" {
		ownerName := strings.TrimSpace(spec.OwnerDisplayName)
		if ownerName == "" {
			ownerName = spec.TenantID
		}
		args = append(args,
			"--hostname", containerHostnameForTenantAgent(spec.TenantID, agentType),
			"-e", "PI_CODING_AGENT_DIR=/home/harness/.pi/agent",
			"-e", "PI_CLOUD_WORKSPACE_DIR=/workspace/default",
			"-e", "DSH_CLOUD_OWNER_NAME="+ownerName,
		)
		if roamPub := strings.TrimSpace(spec.PiRoamPublicBase); roamPub != "" {
			args = append(args, "-e", "DSH_CLOUD_ROAM_PUBLIC_BASE="+roamPub)
		}
		if mounts.piModelsContainerPath != "" {
			args = append(args,
				"-v", fmt.Sprintf("%s:/run/dsh-cloud-llm:ro", mounts.llmMountSrc),
				"-e", "DSH_CLOUD_LLM_MODELS_JSON="+mounts.piModelsContainerPath,
			)
		}
		if strings.TrimSpace(spec.DefaultLLMProvider) != "" {
			args = append(args, "-e", "DSH_CLOUD_DEFAULT_PROVIDER="+strings.TrimSpace(spec.DefaultLLMProvider))
		}
		if strings.TrimSpace(spec.DefaultLLMModel) != "" {
			args = append(args, "-e", "DSH_CLOUD_DEFAULT_MODEL="+strings.TrimSpace(spec.DefaultLLMModel))
		}
	} else {
		args = append(args,
			"-e", "DSH_HOME=/home/harness/.dsh",
			"-e", "DSH_CLOUD_DEFAULT_WORKSPACE=/workspace/default",
		)
		if agentType == "superagent" {
			args = append(args,
				"--hostname", containerHostnameForTenantAgent(spec.TenantID, agentType),
				"-e", "DSH_CLOUD_PROFILE=superagent",
				"-e", "DSH_CLOUD_PATCH=/opt/dsh-cloud/images/superagent-guest.patch.yml",
				"-e", "DSH_SUPERAGENT_STATE_DIR=/home/harness/.dsh/superagent-state",
				"-e", "DSH_CLOUD_BROWSER_BRIDGE_DISABLED=1",
			)
		}
		if mounts.llmPatchContainerPath != "" {
			args = append(args,
				"-v", fmt.Sprintf("%s:/run/dsh-cloud-llm:ro", mounts.llmMountSrc),
				"-e", "DSH_CLOUD_LLM_PATCH="+mounts.llmPatchContainerPath,
			)
		}
	}

	if spec.NodeMaxOldSpaceMB > 0 {
		args = append(args, "-e", fmt.Sprintf("DSH_CLOUD_NODE_MAX_OLD_SPACE_MB=%d", spec.NodeMaxOldSpaceMB))
	}

	if spec.Network.OutboundHTTPProxy != "" {
		noProxy := BuildNoProxyValue(spec.LLMProxyBaseURL)
		args = append(args,
			"-e", "HTTP_PROXY="+spec.Network.OutboundHTTPProxy,
			"-e", "HTTPS_PROXY="+spec.Network.OutboundHTTPProxy,
			"-e", "NO_PROXY="+noProxy,
			"-e", "no_proxy="+noProxy,
		)
	}

	args = d.appendLinuxRunArgs(ctx, args, useSharedNet)

	if agentType != "pi" && d.cfg.DevRepoMount != "" {
		args = append(args, "-v", fmt.Sprintf("%s:/opt/dsh:ro", d.cfg.DevRepoMount))
	}

	image := strings.TrimSpace(spec.ContainerImage)
	if image == "" {
		switch agentType {
		case "pi":
			image = strings.TrimSpace(d.cfg.PiImage)
			if image == "" {
				image = "localhost/harness-cloud-pi:latest"
			}
		case "superagent":
			image = strings.TrimSpace(d.cfg.SuperAgentImage)
			if image == "" {
				image = "localhost/harness-cloud-superagent:latest"
			}
		default:
			image = strings.TrimSpace(d.cfg.Image)
		}
	}
	return append(args, image)
}

func (d *PodmanDriver) appendLinuxRunArgs(ctx context.Context, args []string, useSharedNet bool) []string {
	// Linux user-mapping and networking configuration:
	// - Docker: run as non-root host UID:GID (or 1000:1000 when control plane itself runs as uid 0 in a container)
	//   and map host.containers.internal via host-gateway.
	// - Rootless Podman (local or remote rootless podman.sock): --userns=keep-id:uid=1000,gid=1000, plus isolated
	//   pasta networking (--map-host-loopback,169.254.1.2) unless a shared ContainerNetwork is configured.
	// - Rootful Podman (remote /run/podman/podman.sock or local root): --userns=keep-id and pasta are rootless-only,
	//   so run as unprivileged 1000:1000. Podman natively populates host.containers.internal on its bridge without
	//   Docker's --add-host=...:host-gateway (which fails in Podman when host_containers_internal_ip is unset).
	if d.targetOS() != "linux" {
		return args
	}
	if d.isDocker() {
		runUID, runGID := d.uid(), d.gid()
		if runUID == 0 {
			runUID, runGID = guestContainerUID, guestContainerGID
		}
		return append(args,
			"--user", fmt.Sprintf("%d:%d", runUID, runGID),
			"--add-host=host.containers.internal:host-gateway",
		)
	}
	if d.isRootlessPodman(ctx) {
		args = append(args, "--userns=keep-id:uid=1000,gid=1000")
		if !useSharedNet {
			if d.supportsPastaMapHostLoopback(ctx) {
				args = append(args, "--network=pasta:--map-host-loopback,169.254.1.2")
			} else {
				args = append(args, "--network=pasta")
			}
		}
		return args
	}
	return append(args, "--user", fmt.Sprintf("%d:%d", guestContainerUID, guestContainerGID))
}

// Stop gracefully sends SIGTERM to the tenant's DSH container and removes its residual secret file.
func (d *PodmanDriver) Stop(ctx context.Context, tenantID string, runtimeID string, grace time.Duration) error {
	return d.StopForAgent(ctx, tenantID, "dsh", runtimeID, grace)
}

// StopForAgent gracefully sends SIGTERM to the tenant's agent-specific container and removes only
// that agent's residual secret/llm directories (preventing cross-agent secret races between DSH and Pi).
func (d *PodmanDriver) StopForAgent(ctx context.Context, tenantID string, agentType string, runtimeID string, grace time.Duration) error {
	agent := normalizeRuntimeAgent(agentType)
	target := strings.TrimSpace(runtimeID)
	if target == "" {
		target = containerNameForTenantAgent(tenantID, agent)
	}
	sec := int(grace.Seconds())
	if sec < 1 {
		sec = 1
	}
	err := d.runPodman(ctx, "stop", "--time", strconv.Itoa(sec), target)
	secretsRoot := d.secretsRootFor(tenantID, agent)
	_ = os.RemoveAll(filepath.Join(secretsRoot, "secret"))
	_ = os.RemoveAll(filepath.Join(secretsRoot, "llm"))
	if err != nil {
		lower := strings.ToLower(err.Error())
		if !strings.Contains(lower, "no such container") && !strings.Contains(lower, "no container with name or id") {
			return fmt.Errorf("podman: stop %s: %w", target, err)
		}
	}
	return nil
}

type podmanPSRow struct {
	ID     string            `json:"Id"`
	Labels map[string]string `json:"Labels"`
}

type dockerPSRow struct {
	ID     string `json:"ID"`
	Labels string `json:"Labels"`
}

func (d *PodmanDriver) isDocker() bool {
	base := strings.ToLower(filepath.Base(d.cfg.Binary))
	return base == "docker" || base == "docker.exe"
}

func (d *PodmanDriver) isPodmanRemoteBinary() bool {
	base := strings.ToLower(filepath.Base(d.cfg.Binary))
	return base == "podman-remote" || base == "podman-remote.exe"
}

func (d *PodmanDriver) isRemotePodman() bool {
	if d.isDocker() {
		return false
	}
	return d.isPodmanRemoteBinary() || strings.TrimSpace(d.env("CONTAINER_HOST")) != ""
}

func (d *PodmanDriver) isRootlessPodman(ctx context.Context) bool {
	if !d.isRemotePodman() {
		return d.uid() != 0
	}
	d.probeMu.Lock()
	if d.remoteRootlessKnown {
		val := d.remoteRootless
		d.probeMu.Unlock()
		return val
	}
	d.probeMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := d.runPodmanOutput(probeCtx, "info", "--format", "{{.Host.Security.Rootless}}")
	if err != nil {
		return d.uid() != 0
	}
	trimmed := strings.ToLower(strings.TrimSpace(out))
	if trimmed == "true" || trimmed == "false" {
		val := trimmed == "true"
		d.probeMu.Lock()
		d.remoteRootless = val
		d.remoteRootlessKnown = true
		d.probeMu.Unlock()
		return val
	}
	return d.uid() != 0
}

// supportsPastaMapHostLoopback reports whether the pasta binary accepts
// `--map-host-loopback`. Older passt packages (such as Ubuntu 24.04's 20240220
// build) reject that option, so rootless Podman falls back to `--network=pasta`.
// For remote Podman daemons (where local pasta is unrelated), this defaults to true
// until a remote run failure caches false.
func (d *PodmanDriver) supportsPastaMapHostLoopback(ctx context.Context) bool {
	d.probeMu.Lock()
	if d.pastaMapLoopbackKnown {
		val := d.pastaMapLoopback
		d.probeMu.Unlock()
		return val
	}
	d.probeMu.Unlock()

	if d.isRemotePodman() {
		return true
	}

	supported := true
	if d.probePastaLoopback != nil {
		supported = d.probePastaLoopback(ctx)
	} else if _, err := exec.LookPath("pasta"); err == nil {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(probeCtx, "pasta", "--help").CombinedOutput()
		if err == nil && len(out) > 0 {
			supported = strings.Contains(string(out), "--map-host-loopback")
		}
	}

	d.probeMu.Lock()
	d.pastaMapLoopback = supported
	d.pastaMapLoopbackKnown = true
	d.probeMu.Unlock()
	return supported
}

func (d *PodmanDriver) buildCmdArgs(args ...string) []string {
	if !d.isDocker() && !d.isPodmanRemoteBinary() && strings.TrimSpace(d.env("CONTAINER_HOST")) != "" {
		if len(args) == 0 || args[0] != "--remote" {
			out := make([]string, 0, len(args)+1)
			out = append(out, "--remote")
			out = append(out, args...)
			return out
		}
	}
	return args
}

func (d *PodmanDriver) translateMountPath(localPath string) (string, error) {
	if d.cfg.HostDataDir == "" {
		return localPath, nil
	}
	if d.cfg.DataDir == "" {
		return "", fmt.Errorf("DataDir is required when HostDataDir is set")
	}
	cleanData := filepath.Clean(d.cfg.DataDir)
	cleanLocal := filepath.Clean(localPath)
	rel, err := filepath.Rel(cleanData, cleanLocal)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes DataDir %q", localPath, d.cfg.DataDir)
	}
	if rel == "." {
		return d.cfg.HostDataDir, nil
	}
	return filepath.Join(d.cfg.HostDataDir, rel), nil
}

// ListManaged discovers running dsh-cloud Podman or Docker containers for startup reconciliation.
func (d *PodmanDriver) ListManaged(ctx context.Context) ([]ManagedInstance, error) {
	out, err := d.runPodmanOutput(ctx, "ps", "--filter", "label=dsh.cloud.managed=true", "--format", "json")
	if err != nil {
		return nil, fmt.Errorf("podman: list managed: %w", err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil, nil
	}
	if d.isDocker() && !strings.HasPrefix(trimmed, "[") {
		var result []ManagedInstance
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var row dockerPSRow
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				return nil, fmt.Errorf("docker: parse ps json: %w", err)
			}
			labels := parseDockerLabels(row.Labels)
			tenant := labels["dsh.cloud.tenant"]
			if tenant == "" {
				continue
			}
			result = append(result, ManagedInstance{
				TenantID:  tenant,
				AgentType: normalizeRuntimeAgent(labels["dsh.cloud.agent"]),
				RuntimeID: row.ID,
				Endpoint:  endpointFromLabels(labels),
			})
		}
		return result, nil
	}
	var rows []podmanPSRow
	if err := json.Unmarshal([]byte(trimmed), &rows); err != nil {
		return nil, fmt.Errorf("podman: parse ps json: %w", err)
	}
	result := make([]ManagedInstance, 0, len(rows))
	for _, row := range rows {
		tenant := row.Labels["dsh.cloud.tenant"]
		if tenant == "" {
			continue
		}
		result = append(result, ManagedInstance{
			TenantID:  tenant,
			AgentType: normalizeRuntimeAgent(row.Labels["dsh.cloud.agent"]),
			RuntimeID: row.ID,
			Endpoint:  endpointFromLabels(row.Labels),
		})
	}
	return result, nil
}

func endpointFromLabels(labels map[string]string) string {
	if ep := strings.TrimSpace(labels["dsh.cloud.endpoint"]); ep != "" {
		return ep
	}
	if port := strings.TrimSpace(labels["dsh.cloud.port"]); port != "" {
		return "http://127.0.0.1:" + port
	}
	return ""
}

func parseDockerLabels(raw string) map[string]string {
	labels := make(map[string]string)
	for _, item := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if ok && k != "" {
			labels[k] = v
		}
	}
	return labels
}

// ReadLogs returns the last tail lines of combined stdout/stderr from a running Podman or Docker DSH container.
func (d *PodmanDriver) ReadLogs(ctx context.Context, tenantID string, runtimeID string, tail int) (string, error) {
	return d.ReadLogsForAgent(ctx, tenantID, "dsh", runtimeID, tail)
}

// ReadLogsForAgent returns the last tail lines of combined stdout/stderr from a tenant's agent-specific container.
func (d *PodmanDriver) ReadLogsForAgent(ctx context.Context, tenantID string, agentType string, runtimeID string, tail int) (string, error) {
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	agent := normalizeRuntimeAgent(agentType)
	target := strings.TrimSpace(runtimeID)
	if target == "" {
		target = containerNameForTenantAgent(tenantID, agent)
	}
	cmdArgs := d.buildCmdArgs("logs", "--timestamps", "--tail", strconv.Itoa(tail), target)
	out, err := d.invokeCommand(ctx, true, d.cfg.Binary, cmdArgs...)
	if err != nil {
		lower := strings.ToLower(out + " " + err.Error())
		if strings.Contains(lower, "no such container") || strings.Contains(lower, "no container with name or id") {
			return "", nil
		}
		return "", fmt.Errorf("podman: logs %s: %w: %s", target, err, strings.TrimSpace(out))
	}
	const maxLogBytes = 512 * 1024
	if len(out) > maxLogBytes {
		out = out[len(out)-maxLogBytes:]
	}
	return out, nil
}

func (d *PodmanDriver) runPodman(ctx context.Context, args ...string) error {
	_, err := d.runPodmanOutput(ctx, args...)
	return err
}

func (d *PodmanDriver) runPodmanOutput(ctx context.Context, args ...string) (string, error) {
	cmdArgs := d.buildCmdArgs(args...)
	return d.invokeCommand(ctx, false, d.cfg.Binary, cmdArgs...)
}

func (d *PodmanDriver) invokeCommand(ctx context.Context, combineStderr bool, name string, args ...string) (string, error) {
	if d.execCmd != nil {
		return d.execCmd(ctx, combineStderr, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if combineStderr {
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func (d *PodmanDriver) targetOS() string {
	if d.goos != "" {
		return d.goos
	}
	return runtime.GOOS
}

func (d *PodmanDriver) uid() int {
	if d.getuid != nil {
		return d.getuid()
	}
	return os.Getuid()
}

func (d *PodmanDriver) gid() int {
	if d.getgid != nil {
		return d.getgid()
	}
	return os.Getgid()
}

func (d *PodmanDriver) env(key string) string {
	if d.getenv != nil {
		return d.getenv(key)
	}
	return os.Getenv(key)
}

func (d *PodmanDriver) allocatePort() (int, error) {
	if d.pickPort != nil {
		return d.pickPort()
	}
	return pickFreeLoopbackPort()
}

func (d *PodmanDriver) chownPath(path string, uid, gid int) error {
	if d.chown != nil {
		return d.chown(path, uid, gid)
	}
	return os.Chown(path, uid, gid)
}

func (d *PodmanDriver) lchownPath(path string, uid, gid int) error {
	if d.chown != nil {
		return d.chown(path, uid, gid)
	}
	return os.Lchown(path, uid, gid)
}

func (d *PodmanDriver) volumeChownFunc() volumeDirChownFunc {
	if d.uid() != 0 {
		return nil
	}
	return func(fd int, path string) {
		_ = d.chownVolumeDir(fd, path, guestContainerUID, guestContainerGID)
	}
}

func (d *PodmanDriver) chownVolumeDir(fd int, path string, uid, gid int) error {
	if fd >= 0 {
		if d.fchown != nil {
			return d.fchown(fd, uid, gid)
		}
		if d.chown != nil {
			return d.chown(path, uid, gid)
		}
		return fchownDirFD(fd, uid, gid)
	}
	return d.lchownPath(path, uid, gid)
}

// chownTreeNoFollow recursively adjusts ownership of root and every non-symlink file or directory
// beneath it so unprivileged 1000:1000 containers can read imported $DSH_HOME files when dsh-cloud
// itself runs as UID 0. Symlinks are never followed or chowned.
func (d *PodmanDriver) chownTreeNoFollow(root string, uid, gid int) {
	fi, err := os.Lstat(root)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return
	}
	_ = d.lchownPath(root, uid, gid)
	if !fi.IsDir() {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		d.chownTreeNoFollow(filepath.Join(root, entry.Name()), uid, gid)
	}
}

func containerNameForTenant(tenantID string) string {
	return "dsh-cloud-" + tenantID
}

func containerNameForTenantAgent(tenantID, agentType string) string {
	switch normalizeRuntimeAgent(agentType) {
	case "pi":
		return "dsh-cloud-" + tenantID + "-pi"
	case "superagent":
		return "dsh-cloud-" + tenantID + "-superagent"
	default:
		return containerNameForTenant(tenantID)
	}
}

// containerHostnameForTenantAgent returns a readable RFC-1123 container hostname (<= 63 chars)
// for a tenant's Pi or Super-agent container (e.g. "alice-pi", "alice-sa").
func containerHostnameForTenantAgent(tenantID, agentType string) string {
	suffix := ""
	switch normalizeRuntimeAgent(agentType) {
	case "pi":
		suffix = "-pi"
	case "superagent":
		suffix = "-sa"
	}
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(tenantID)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteByte('-')
		}
	}
	prefix := strings.Trim(b.String(), "-")
	maxPrefix := 63 - len(suffix)
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	if prefix == "" {
		switch suffix {
		case "-pi":
			return "pi-tenant"
		case "-sa":
			return "sa-tenant"
		default:
			return "tenant"
		}
	}
	return prefix + suffix
}

func normalizeRuntimeAgent(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pi":
		return "pi"
	case "superagent":
		return "superagent"
	default:
		return "dsh"
	}
}
