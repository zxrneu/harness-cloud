package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ErrFirecrackerPhase2Pending marks the Phase 1 FirecrackerDriver boundary before KVM VMM activation.
var ErrFirecrackerPhase2Pending = errors.New("firecracker: VMM launch is scheduled for Phase 2 on Linux KVM hosts; use --driver podman for Phase 1")

// FirecrackerConfig configures the Firecracker MicroVM RuntimeDriver (Phase 2 Linux KVM target).
type FirecrackerConfig struct {
	DataDir             string
	KernelImagePath     string
	RootfsImagePath     string
	JailerBinary        string
	VsockCIDBase        uint32
	EnableSnapshotState bool
}

// FirecrackerDriver implements the RuntimeDriver contract for hardware-isolated Firecracker MicroVMs.
// Phase 1 provides volume path layout, virtio-vsock HTTP/WebSocket handshake dialing, and nftables
// egress rule generation; Phase 2 wires the Firecracker REST Unix socket and optional VM snapshots.
type FirecrackerDriver struct {
	cfg FirecrackerConfig
}

// NewFirecrackerDriver constructs a Firecracker MicroVM driver skeleton.
func NewFirecrackerDriver(cfg FirecrackerConfig) *FirecrackerDriver {
	if cfg.VsockCIDBase == 0 {
		cfg.VsockCIDBase = 1000
	}
	return &FirecrackerDriver{cfg: cfg}
}

// Name returns "firecracker".
func (d *FirecrackerDriver) Name() string { return "firecracker" }

// EnsureVolume prepares the per-tenant directory and returns the sparse ext4 block image path.
func (d *FirecrackerDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	volDir := filepath.Join(d.cfg.DataDir, "tenants", tenantID)
	if err := os.MkdirAll(volDir, 0o700); err != nil {
		return "", fmt.Errorf("firecracker: ensure tenant volume dir: %w", err)
	}
	return filepath.Join(volDir, "home.ext4"), nil
}

// Start validates Linux KVM prerequisites and returns ErrFirecrackerPhase2Pending in Phase 1.
func (d *FirecrackerDriver) Start(_ context.Context, spec StartSpec) (*InstanceHandle, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("firecracker: requires linux/kvm (current OS: %s): %w", runtime.GOOS, ErrFirecrackerPhase2Pending)
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return nil, fmt.Errorf("firecracker: /dev/kvm unavailable (%v): %w", err, ErrFirecrackerPhase2Pending)
	}
	if d.cfg.KernelImagePath == "" || d.cfg.RootfsImagePath == "" {
		return nil, fmt.Errorf("firecracker: kernel and rootfs paths are required for tenant %s: %w", spec.TenantID, ErrFirecrackerPhase2Pending)
	}
	return nil, ErrFirecrackerPhase2Pending
}

// Stop is a no-op stub in Phase 1 until Phase 2 VMM process supervision is active.
func (d *FirecrackerDriver) Stop(_ context.Context, _ string, _ string, _ time.Duration) error {
	return nil
}

// ListManaged returns no managed MicroVMs in Phase 1.
func (d *FirecrackerDriver) ListManaged(_ context.Context) ([]ManagedInstance, error) {
	return nil, nil
}

// DialFirecrackerVsock connects to a Firecracker host-side vsock Unix socket and performs the
// Firecracker hybrid-vsock "CONNECT <guestPort>\n" -> "OK <localPort>\n" handshake.
func DialFirecrackerVsock(ctx context.Context, udsPath string, guestPort uint32) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", udsPath)
	if err != nil {
		return nil, fmt.Errorf("firecracker vsock dial %s: %w", udsPath, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", guestPort); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("firecracker vsock handshake write: %w", err)
	}
	// Read the single handshake line byte-by-byte so no guest payload bytes after '\n' are over-read.
	var lineBuf [64]byte
	n := 0
	for n < len(lineBuf) {
		if _, err := conn.Read(lineBuf[n : n+1]); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("firecracker vsock handshake read: %w", err)
		}
		if lineBuf[n] == '\n' {
			n++
			break
		}
		n++
	}
	line := string(lineBuf[:n])
	if !strings.HasPrefix(line, "OK ") || !strings.HasSuffix(line, "\n") {
		_ = conn.Close()
		return nil, fmt.Errorf("firecracker vsock handshake rejected: %q", strings.TrimSpace(line))
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// BuildTapIsolationRules renders the nftables ruleset blocking East-West, RFC1918, and IMDS
// while allowing public Internet egress and the dedicated host LLM proxy endpoint.
func BuildTapIsolationRules(tapIface string, hostGatewayIP string, policy NetworkPolicy) []string {
	rules := []string{
		fmt.Sprintf("iifname %q ct state established,related accept", tapIface),
	}
	if policy.AllowHostLLMProxyPort > 0 && hostGatewayIP != "" {
		rules = append(rules, fmt.Sprintf("iifname %q ip daddr %s tcp dport %d accept", tapIface, hostGatewayIP, policy.AllowHostLLMProxyPort))
	}
	if policy.BlockCloudMetadata {
		rules = append(rules, fmt.Sprintf("iifname %q ip daddr 169.254.169.254 drop", tapIface))
	}
	if policy.BlockRFC1918 || policy.BlockEastWest {
		rules = append(rules,
			fmt.Sprintf("iifname %q ip daddr 10.0.0.0/8 drop", tapIface),
			fmt.Sprintf("iifname %q ip daddr 172.16.0.0/12 drop", tapIface),
			fmt.Sprintf("iifname %q ip daddr 192.168.0.0/16 drop", tapIface),
			fmt.Sprintf("iifname %q ip daddr 127.0.0.0/8 drop", tapIface),
		)
	}
	if policy.AllowPublicInternet {
		rules = append(rules, fmt.Sprintf("iifname %q accept", tapIface))
	} else {
		rules = append(rules, fmt.Sprintf("iifname %q drop", tapIface))
	}
	return rules
}
