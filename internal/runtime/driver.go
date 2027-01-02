package runtime

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

// ErrLogsUnsupported indicates the runtime driver does not support online log inspection.
var ErrLogsUnsupported = errors.New("runtime: logs are not supported by this driver")

// ErrInvalidArchive indicates a user-supplied $DSH_HOME archive failed format or security validation.
var ErrInvalidArchive = errors.New("runtime: invalid archive")

// ErrWorkspaceFilesUnsupported indicates the runtime driver does not expose direct host workspace file operations.
var ErrWorkspaceFilesUnsupported = errors.New("runtime: workspace file operations are not supported by this driver")

// NetworkPolicy defines the isolation boundary enforced around every tenant runtime instance.
type NetworkPolicy struct {
	AllowPublicInternet   bool
	BlockEastWest         bool
	BlockRFC1918          bool
	BlockCloudMetadata    bool // 169.254.169.254
	AllowHostLLMProxyPort int
	OutboundHTTPProxy     string
}

// DefaultNetworkPolicy allows public Internet egress while blocking tenant East-West, RFC1918, and IMDS.
func DefaultNetworkPolicy(llmProxyPort int, outboundProxy string) NetworkPolicy {
	return NetworkPolicy{
		AllowPublicInternet:   true,
		BlockEastWest:         true,
		BlockRFC1918:          true,
		BlockCloudMetadata:    true,
		AllowHostLLMProxyPort: llmProxyPort,
		OutboundHTTPProxy:     outboundProxy,
	}
}

// StartSpec describes all inputs required by a RuntimeDriver to launch one tenant's DSH or Pi instance.
type StartSpec struct {
	TenantID           string
	OwnerDisplayName   string // Resolved display name (DisplayName fallback TenantID) for guest identity sync (e.g. Pi Roam owner)
	AgentType          string // "dsh" (default) or "pi"
	VolumePath         string // Host path mounted as /home/harness (contains .dsh or .pi/.config)
	WorkspacePath      string // Host path mounted as /workspace (shared across DSH and Pi for the tenant)
	PublicBaseURL      string // e.g. https://cloud.example.com/u/alice/
	PiRoamPublicBase   string // Optional single-domain share base URL (e.g. https://cloud.example.com/r/alice) for Pi Roam invite links
	TrustedAuthority   string // e.g. cloud.example.com
	GatewaySecret      string // Per-boot 256-bit base64url secret passed via ephemeral file
	LLMVirtualToken    string // Per-boot dsh_vt_* token accepted only by the host LLM proxy
	LLMProxyBaseURL    string // Internal LLM proxy URL reachable from inside the instance
	LLMPatchFile       string // Optional host path of generated cloud-llm.patch.yml for DSH admin-managed LLMs
	PiModelsFile       string // Optional host path of generated models.json for Pi admin-managed LLMs
	DefaultLLMProvider string // Optional default managed provider ID for Pi first-run settings
	DefaultLLMModel    string // Optional default managed model ID for Pi first-run settings
	Network            NetworkPolicy
	ContainerImage     string // Optional runtime override for container-based drivers (defaults to driver config)
	CubeTemplateID     string // Optional runtime override for CubeSandbox driver (defaults to driver config)
	CPUMilli           int
	MemoryBytes        int64
	NodeMaxOldSpaceMB  int // Optional Node.js --max-old-space-size in MiB for the guest process (0 = auto)
	DiskQuotaBytes     int64
}

// ComputeNodeMaxOldSpaceMB converts a tenant memory limit and configured percentage (0 or 10..90)
// into a safe Node.js --max-old-space-size value in MiB. Returns 0 when disabled.
func ComputeNodeMaxOldSpaceMB(memoryBytes int64, percent int) int {
	if percent <= 0 || memoryBytes <= 0 {
		return 0
	}
	memMB := memoryBytes / (1024 * 1024)
	if memMB <= 0 {
		return 0
	}
	mb := (memMB * int64(percent)) / 100
	const minFloorMB = 256
	if mb < minFloorMB {
		if memMB >= minFloorMB {
			mb = minFloorMB
		} else {
			mb = memMB
		}
	}
	if mb > memMB {
		mb = memMB
	}
	return int(mb)
}

// InstanceHandle represents one running runtime instance reachable by the gateway and orchestrator.
type InstanceHandle struct {
	RuntimeID    string
	Endpoint     string // e.g. http://127.0.0.1:41234, http://192.168.110.20:18080, or vsock://1001:3080
	GuestPort    int    // Optional in-guest listening port when different from Endpoint's published host port (e.g. 3080 in Podman)
	UpstreamHost string // Optional Host authority sent to reverse proxies (e.g. 3080-<sandboxId>.cube.app)
	Transport    http.RoundTripper
	DialRaw      func(ctx context.Context) (net.Conn, error)
}

// ManagedInstance describes a container or MicroVM discovered during crash reconciliation.
type ManagedInstance struct {
	TenantID  string
	AgentType string
	RuntimeID string
	Endpoint  string
}

// RuntimeDriver abstracts container (Podman) and MicroVM (Firecracker) execution backends.
type RuntimeDriver interface {
	Name() string
	EnsureVolume(ctx context.Context, tenantID string, quotaBytes int64) (string, error)
	Start(ctx context.Context, spec StartSpec) (*InstanceHandle, error)
	Stop(ctx context.Context, tenantID string, runtimeID string, grace time.Duration) error
	ListManaged(ctx context.Context) ([]ManagedInstance, error)
}

// AgentVolumeEnsurer is optionally implemented by RuntimeDrivers that support multiple agent
// engines (such as "dsh" and "pi") with separate per-agent persistent home directories.
type AgentVolumeEnsurer interface {
	EnsureAgentVolume(ctx context.Context, tenantID string, agentType string, quotaBytes int64) (string, error)
	SupportsAgent(agentType string) bool
}

// MultiAgentDriver is optionally implemented by RuntimeDrivers that support agent-scoped
// container stop/secret cleanup and log inspection alongside AgentVolumeEnsurer.
type MultiAgentDriver interface {
	AgentVolumeEnsurer
	StopForAgent(ctx context.Context, tenantID string, agentType string, runtimeID string, grace time.Duration) error
	ReadLogsForAgent(ctx context.Context, tenantID string, agentType string, runtimeID string, tail int) (string, error)
}

// LogReader is an optional interface implemented by RuntimeDrivers that expose recent instance logs.
type LogReader interface {
	ReadLogs(ctx context.Context, tenantID string, runtimeID string, tail int) (string, error)
}

// DiskUsage summarizes a tenant's persistent workspace disk consumption.
type DiskUsage struct {
	UsedBytes int64
	FileCount int
	Exists    bool
}

// VolumeDeleter is optionally implemented by RuntimeDrivers whose persistent tenant storage
// resides outside the local <DataDir>/tenants directory (e.g. remote CubeSandbox MicroVMs).
type VolumeDeleter interface {
	DeleteVolume(ctx context.Context, tenantID string) error
}

// DiskUsageReader is optionally implemented by RuntimeDrivers whose persistent tenant storage
// cannot be walked directly on the control-plane host filesystem.
type DiskUsageReader interface {
	ComputeDiskUsage(ctx context.Context, tenantID string) (DiskUsage, error)
}

// HomeArchiver is optionally implemented by RuntimeDrivers that export/import $DSH_HOME archives
// remotely instead of reading/writing a local host directory.
type HomeArchiver interface {
	ExportDshHome(ctx context.Context, tenantID string, dst io.Writer) error
	ImportDshHome(ctx context.Context, tenantID string, src io.Reader, maxUncompressedBytes int64) error
}

// WorkspaceRootResolver is optionally implemented by RuntimeDrivers whose shared /workspace
// directory lives on the control-plane host filesystem (enabling sleep-safe file manager access).
// When chownUID >= 0 and chownGID >= 0, newly created files and directories should be chowned
// to match the unprivileged guest container user.
type WorkspaceRootResolver interface {
	ResolveWorkspaceRoot(ctx context.Context, tenantID string) (hostDir string, chownUID, chownGID int, err error)
}
