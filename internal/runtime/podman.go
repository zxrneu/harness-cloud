package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// PodmanConfig configures the PodmanDriver.
type PodmanConfig struct {
	Binary       string
	Image        string
	DataDir      string
	DevRepoMount string // optional read-only host repository path mounted at /opt/dsh for dev
}

// PodmanDriver runs unmodified standard `dsh --profile web` inside isolated Podman containers.
type PodmanDriver struct {
	cfg PodmanConfig
}

// NewPodmanDriver constructs a Podman-backed RuntimeDriver.
func NewPodmanDriver(cfg PodmanConfig) *PodmanDriver {
	if cfg.Binary == "" {
		cfg.Binary = "podman"
	}
	return &PodmanDriver{cfg: cfg}
}

// Name returns "podman".
func (d *PodmanDriver) Name() string { return "podman" }

// EnsureVolume creates the tenant's persistent /home/dsh directory hierarchy with 0700 permissions.
func (d *PodmanDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	homeDir := filepath.Join(d.cfg.DataDir, "tenants", tenantID, "home")
	for _, sub := range []string{homeDir, filepath.Join(homeDir, ".dsh"), filepath.Join(homeDir, "workspaces", "default")} {
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return "", fmt.Errorf("podman: ensure tenant dir %s: %w", sub, err)
		}
	}
	return homeDir, nil
}

// Start launches an isolated Podman container for spec.TenantID and returns a loopback-only handle.
func (d *PodmanDriver) Start(ctx context.Context, spec StartSpec) (*InstanceHandle, error) {
	containerName := containerNameForTenant(spec.TenantID)
	// Clean up any stale exited container with the same deterministic name.
	_ = d.runPodman(ctx, "rm", "-f", containerName)

	// Wipe and recreate per-boot secret/llm directories so a container cannot plant
	// symlinks inside the :rw /run/dsh-cloud mount to overwrite host files on next boot.
	tenantSecretsRoot := filepath.Join(d.cfg.DataDir, "runtime-secrets", spec.TenantID)
	secretDir := filepath.Join(tenantSecretsRoot, "secret")
	if err := resetCleanDir(secretDir); err != nil {
		return nil, fmt.Errorf("podman: reset secret dir: %w", err)
	}
	secretHostFile := filepath.Join(secretDir, "gateway-secret")
	if err := writeFileNoFollow(secretHostFile, []byte(spec.GatewaySecret+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("podman: write secret file: %w", err)
	}

	llmDir := filepath.Join(tenantSecretsRoot, "llm")
	llmPatchContainerPath := ""
	if spec.LLMPatchFile != "" {
		if err := resetCleanDir(llmDir); err != nil {
			_ = os.RemoveAll(secretDir)
			return nil, fmt.Errorf("podman: reset llm patch dir: %w", err)
		}
		patchBytes, err := os.ReadFile(spec.LLMPatchFile)
		if err != nil {
			_ = os.RemoveAll(secretDir)
			return nil, fmt.Errorf("podman: read llm patch file: %w", err)
		}
		patchDest := filepath.Join(llmDir, "cloud-llm.patch.yml")
		if err := writeFileNoFollow(patchDest, patchBytes, 0o600); err != nil {
			_ = os.RemoveAll(secretDir)
			return nil, fmt.Errorf("podman: write llm patch file: %w", err)
		}
		llmPatchContainerPath = "/run/dsh-cloud-llm/cloud-llm.patch.yml"
	} else {
		_ = os.RemoveAll(llmDir)
	}

	hostPort, err := pickFreeLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("podman: allocate loopback port: %w", err)
	}

	cpuArg := fmt.Sprintf("%.2f", float64(spec.CPUMilli)/1000.0)
	memArg := fmt.Sprintf("%d", spec.MemoryBytes)

	args := []string{
		"run", "-d", "--rm",
		"--name", containerName,
		"--label", "dsh.cloud.managed=true",
		"--label", "dsh.cloud.tenant=" + spec.TenantID,
		"--label", fmt.Sprintf("dsh.cloud.port=%d", hostPort),
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=512",
		"--cpus", cpuArg,
		"--memory", memArg,
		"-p", fmt.Sprintf("127.0.0.1:%d:3080", hostPort),
		"-v", fmt.Sprintf("%s:/home/dsh:rw", spec.VolumePath),
		"-v", fmt.Sprintf("%s:/run/dsh-cloud:rw", secretDir),
		"-e", "HOME=/home/dsh",
		"-e", "DSH_HOME=/home/dsh/.dsh",
		"-e", "DSH_CLOUD_SECRET_FILE=/run/dsh-cloud/gateway-secret",
		"-e", "DSH_CLOUD_BIND_PORT=3080",
		"-e", "DSH_CLOUD_PUBLIC_URL=" + spec.PublicBaseURL,
		"-e", "DSH_CLOUD_TRUSTED_HOST=" + spec.TrustedAuthority,
		"-e", "DEEPSEEK_API_KEY=" + spec.LLMVirtualToken,
		"-e", "DEEPSEEK_BASE_URL=" + spec.LLMProxyBaseURL,
	}

	if llmPatchContainerPath != "" {
		args = append(args,
			"-v", fmt.Sprintf("%s:/run/dsh-cloud-llm:ro", llmDir),
			"-e", "DSH_CLOUD_LLM_PATCH="+llmPatchContainerPath,
		)
	}

	if spec.NodeMaxOldSpaceMB > 0 {
		args = append(args, "-e", fmt.Sprintf("DSH_CLOUD_NODE_MAX_OLD_SPACE_MB=%d", spec.NodeMaxOldSpaceMB))
	}

	if spec.Network.OutboundHTTPProxy != "" {
		noProxy := buildNoProxyValue(spec.LLMProxyBaseURL)
		args = append(args,
			"-e", "HTTP_PROXY="+spec.Network.OutboundHTTPProxy,
			"-e", "HTTPS_PROXY="+spec.Network.OutboundHTTPProxy,
			"-e", "NO_PROXY="+noProxy,
			"-e", "no_proxy="+noProxy,
		)
	}

	// Rootless Linux Podman uses isolated pasta user-mode networking (zero shared tenant bridge) + keep-id uid 1000.
	// `--map-host-loopback,169.254.1.2` maps `host.containers.internal` (169.254.1.2) directly to host loopback
	// so the host-side LLM proxy stays loopback-only (unlike `--map-gw`, which only maps the default gateway IP).
	// When using Docker (DSH_CLOUD_PODMAN_BIN=docker), map host.containers.internal via host-gateway and run as the
	// host UID:GID so bind-mounted 0700 tenant volumes remain writable.
	if runtime.GOOS == "linux" {
		if d.isDocker() {
			args = append(args,
				"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
				"--add-host=host.containers.internal:host-gateway",
			)
		} else {
			args = append(args, "--userns=keep-id:uid=1000,gid=1000", "--network=pasta:--map-host-loopback,169.254.1.2")
		}
	}

	if d.cfg.DevRepoMount != "" {
		args = append(args, "-v", fmt.Sprintf("%s:/opt/dsh:ro", d.cfg.DevRepoMount))
	}

	image := strings.TrimSpace(spec.ContainerImage)
	if image == "" {
		image = d.cfg.Image
	}
	args = append(args, image)

	out, err := d.runPodmanOutput(ctx, args...)
	if err != nil {
		_ = os.RemoveAll(secretDir)
		return nil, fmt.Errorf("podman: run container %s: %w", containerName, err)
	}
	runtimeID := strings.TrimSpace(out)
	addr := fmt.Sprintf("127.0.0.1:%d", hostPort)
	return newLoopbackHandle(runtimeID, addr), nil
}

// Stop gracefully sends SIGTERM to the tenant's container and removes any residual secret file.
func (d *PodmanDriver) Stop(ctx context.Context, tenantID string, runtimeID string, grace time.Duration) error {
	target := runtimeID
	if target == "" {
		target = containerNameForTenant(tenantID)
	}
	sec := int(grace.Seconds())
	if sec < 1 {
		sec = 1
	}
	err := d.runPodman(ctx, "stop", "--time", strconv.Itoa(sec), target)
	_ = os.RemoveAll(filepath.Join(d.cfg.DataDir, "runtime-secrets", tenantID, "secret"))
	if err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such container") {
		return fmt.Errorf("podman: stop %s: %w", target, err)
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
			endpoint := ""
			if port := labels["dsh.cloud.port"]; port != "" {
				endpoint = "http://127.0.0.1:" + port
			}
			result = append(result, ManagedInstance{
				TenantID:  tenant,
				RuntimeID: row.ID,
				Endpoint:  endpoint,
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
		port := row.Labels["dsh.cloud.port"]
		if tenant == "" {
			continue
		}
		endpoint := ""
		if port != "" {
			endpoint = "http://127.0.0.1:" + port
		}
		result = append(result, ManagedInstance{
			TenantID:  tenant,
			RuntimeID: row.ID,
			Endpoint:  endpoint,
		})
	}
	return result, nil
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

// ReadLogs returns the last tail lines of combined stdout/stderr from a running Podman or Docker container.
func (d *PodmanDriver) ReadLogs(ctx context.Context, tenantID string, runtimeID string, tail int) (string, error) {
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}
	target := strings.TrimSpace(runtimeID)
	if target == "" {
		target = containerNameForTenant(tenantID)
	}
	cmd := exec.CommandContext(ctx, d.cfg.Binary, "logs", "--timestamps", "--tail", strconv.Itoa(tail), target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		lower := strings.ToLower(string(out) + " " + err.Error())
		if strings.Contains(lower, "no such container") || strings.Contains(lower, "no container with name or id") {
			return "", nil
		}
		return "", fmt.Errorf("podman: logs %s: %w: %s", target, err, strings.TrimSpace(string(out)))
	}
	const maxLogBytes = 512 * 1024
	if len(out) > maxLogBytes {
		out = out[len(out)-maxLogBytes:]
	}
	return string(out), nil
}

func (d *PodmanDriver) runPodman(ctx context.Context, args ...string) error {
	_, err := d.runPodmanOutput(ctx, args...)
	return err
}

func (d *PodmanDriver) runPodmanOutput(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, d.cfg.Binary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func containerNameForTenant(tenantID string) string {
	return "dsh-cloud-" + tenantID
}

func buildNoProxyValue(llmProxyBaseURL string) string {
	entries := []string{"localhost", "127.0.0.1", "host.containers.internal"}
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

func resetCleanDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.MkdirAll(dir, 0o700)
}

func writeFileNoFollow(path string, data []byte, perm os.FileMode) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

func pickFreeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected listener address %T", ln.Addr())
	}
	return addr.Port, nil
}

func newLoopbackHandle(runtimeID, addr string) *InstanceHandle {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &InstanceHandle{
		RuntimeID: runtimeID,
		Endpoint:  "http://" + addr,
		Transport: transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr)
		},
	}
}
