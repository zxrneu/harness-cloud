package sandboxbroker

import (
	"context"
	"errors"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// SandboxState represents the runtime lifecycle state of a tool sandbox.
type SandboxState string

const (
	StateNone      SandboxState = "none"
	StateWarmPool  SandboxState = "warm_pool"
	StateActive    SandboxState = "active"
	StatePaused    SandboxState = "paused"
	StateDestroyed SandboxState = "destroyed"
)

// DefaultStateDriftNotice is emitted once when a previously Destroyed session sandbox is cold-rebuilt on next tool lease.
const DefaultStateDriftNotice = "Sandbox was cold-rebuilt after extended inactivity: /workspace files are preserved, while /tmp, in-memory state, and prior background processes were reset."

var (
	ErrBrokerShuttingDown         = errors.New("sandboxbroker: broker is shutting down")
	ErrMaxRunningSandboxesReached = errors.New("sandboxbroker: global max running sandboxes limit reached")
	ErrMaxPerTenantReached        = errors.New("sandboxbroker: per-tenant active sandbox limit reached")
	ErrTaintViolation             = errors.New("sandboxbroker: cross-tenant taint violation")
	ErrLeaseNotFound              = errors.New("sandboxbroker: lease not found or expired")
	ErrLeaseTenantMismatch        = errors.New("sandboxbroker: lease belongs to another tenant")
	ErrSandboxNotActive           = errors.New("sandboxbroker: sandbox is not active")
	ErrInvalidSandboxPath         = errors.New("sandboxbroker: invalid or disallowed sandbox path")
	ErrSymlinkDisallowed          = errors.New("sandboxbroker: symlink is not allowed")
	ErrReadOnlySandboxMount       = errors.New("sandboxbroker: read-only mount cannot be modified")
	ErrProtectedSandboxPath       = errors.New("sandboxbroker: protected sandbox root cannot be removed or moved")
	ErrDisallowedPreviewPort      = errors.New("sandboxbroker: preview port is outside allowed range")
	ErrBackendSandboxMissing      = errors.New("sandboxbroker: underlying sandbox instance no longer exists")
	ErrFSNotFound                 = errors.New("sandboxbroker: path not found")
	ErrFSAlreadyExists            = errors.New("sandboxbroker: destination already exists")
	ErrFSVersionMismatch          = errors.New("sandboxbroker: stale file version")
	ErrFSNotRegular               = errors.New("sandboxbroker: target is not a regular file")
	ErrFSNotDirectory             = errors.New("sandboxbroker: target is not a directory")
	ErrFSTooLarge                 = errors.New("sandboxbroker: file exceeds max bytes limit")
	ErrDiskQuotaExceeded          = errors.New("sandboxbroker: write exceeds tenant disk quota")
)

// BrokerConfig holds hot-reloadable SandboxBroker lifecycle, pool, capacity, and mount parameters.
type BrokerConfig struct {
	DataDir                  string
	NodeID                   string
	WarmPoolSize             int           // default 2 (0 disables pre-warming)
	HotWindow                time.Duration // default 75s (>= 50ms valid)
	DestroyTTL               time.Duration // default 2h (>= 100ms valid)
	HardTTL                  time.Duration // default 30m (keepalive renews every HardTTL/3)
	MaxRunningSandboxes      int           // default 32 -> 503 SERVICE_UNAVAILABLE when full of active tenants
	MaxPerTenant             int           // default 2  -> 429 RATE_LIMITED when tenant active sandboxes >= MaxPerTenant
	SkillsDir                string        // mounted :ro at /opt/skills
	PluginStoreDir           string        // mounted :ro at /opt/dsh-plugin-store
	EgressProxyBaseURL       string        // e.g. http://127.0.0.1:18091
	DefaultLeaseTTL          time.Duration // default 300s
	ExtraBlockedPreviewPorts []int         // control-plane public/internal listen ports blocked against loopback SSRF
	ChownUID                 int           // -1 disables chown
	ChownGID                 int           // -1 disables chown
}

// SandboxStore is satisfied directly by *store.Store (SQLite Schema v6).
type SandboxStore interface {
	UpsertSandbox(ctx context.Context, rec store.SandboxRecord) (store.SandboxRecord, error)
	GetSandbox(ctx context.Context, sandboxID string) (store.SandboxRecord, error)
	ListSandboxes(ctx context.Context, stateFilter store.SandboxState) ([]store.SandboxRecord, error)
	DeleteSandbox(ctx context.Context, sandboxID string) error
}

// Lease represents an active scoped Tool Lease pinning a tenant's sandbox in StateActive.
type Lease struct {
	LeaseID     string
	TenantID    string
	SessionID   string
	SandboxID   string
	Scopes      []string
	EgressToken string
	IssuedAt    time.Time
	ExpiresAt   time.Time
}

// AcquireRequest matches POST /internal/sandbox/v1/leases/acquire request payload (PROJECT.md § 2).
type AcquireRequest struct {
	TenantID   string        `json:"tenantId"`
	SessionID  string        `json:"sessionId"`
	Scopes     []string      `json:"scopes"`
	TTLSeconds int           `json:"ttlSeconds"`
	TTL        time.Duration `json:"-"` // optional sub-second override for deterministic Go unit tests
}

// AcquireResponse matches POST /internal/sandbox/v1/leases/acquire response payload verbatim (PROJECT.md § 2).
type AcquireResponse struct {
	LeaseID           string `json:"leaseId"`
	SandboxID         string `json:"sandboxId"`
	State             string `json:"state"`
	FromWarmPool      bool   `json:"fromWarmPool"`
	ResumedFromPaused bool   `json:"resumedFromPaused"`
	ColdRebuilt       bool   `json:"coldRebuilt"`
	StateDriftNotice  string `json:"stateDriftNotice"`
	EgressToken       string `json:"egressToken"`
	ImageDigest       string `json:"imageDigest"`
	SkillManifestHash string `json:"skillManifestHash"`
	ExpiresAt         string `json:"expiresAt"`
}

// RenewRequest matches POST /internal/sandbox/v1/leases/renew request payload (PROJECT.md § 2).
type RenewRequest struct {
	LeaseID    string        `json:"leaseId"`
	TTLSeconds int           `json:"ttlSeconds,omitempty"`
	TTL        time.Duration `json:"-"`
}

// RenewResponse matches POST /internal/sandbox/v1/leases/renew response payload verbatim (PROJECT.md § 2).
type RenewResponse struct {
	LeaseID   string `json:"leaseId"`
	ExpiresAt string `json:"expiresAt"`
}

// ReleaseRequest matches POST /internal/sandbox/v1/leases/release request payload (PROJECT.md § 2).
type ReleaseRequest struct {
	LeaseID string `json:"leaseId"`
}

// ReleaseResponse matches POST /internal/sandbox/v1/leases/release response payload verbatim (PROJECT.md § 2).
type ReleaseResponse struct {
	Released     bool   `json:"released"`
	ActiveLeases int    `json:"activeLeases"`
	SandboxState string `json:"sandboxState"`
}

// SandboxStateSnapshot matches GET /internal/sandbox/v1/state response payload verbatim (PROJECT.md § 2).
type SandboxStateSnapshot struct {
	HasSandbox                  bool   `json:"hasSandbox"`
	SandboxID                   string `json:"sandboxId"`
	State                       string `json:"state"`
	TaintedTenantID             string `json:"taintedTenantId"`
	ActiveLeases                int    `json:"activeLeases"`
	CanUseHostWorkspaceFastPath bool   `json:"canUseHostWorkspaceFastPath"`
}

// ExecRequest matches POST /internal/sandbox/v1/exec request payload verbatim (PROJECT.md § 2).
type ExecRequest struct {
	LeaseID        string            `json:"leaseId"`
	TenantID       string            `json:"tenantId"`
	SessionID      string            `json:"sessionId"`
	Cmd            string            `json:"cmd"`
	Args           []string          `json:"args"`
	VirtualCwd     string            `json:"virtualCwd"`
	Env            map[string]string `json:"env"`
	StdinBase64    string            `json:"stdinBase64"`
	TimeoutMs      int               `json:"timeoutMs"`
	MaxOutputBytes int               `json:"maxOutputBytes"`
}

// ExecResponse matches POST /internal/sandbox/v1/exec response payload verbatim (PROJECT.md § 2).
type ExecResponse struct {
	PID               int                             `json:"pid"`
	PGID              int                             `json:"pgid"`
	ExitCode          int                             `json:"exitCode"`
	Stdout            string                          `json:"stdout"`
	Stderr            string                          `json:"stderr"`
	Truncated         bool                            `json:"truncated"`
	EffectiveCwd      string                          `json:"effectiveCwd"`
	PromotedArtifacts []artifactstore.PromoteResponse `json:"promotedArtifacts"`
}

// KillRequest matches POST /internal/sandbox/v1/kill request payload verbatim (PROJECT.md § 2).
type KillRequest struct {
	LeaseID  string `json:"leaseId"`
	TenantID string `json:"tenantId,omitempty"`
	PGID     int    `json:"pgid"`
	GraceMs  int    `json:"graceMs"`
}

// KillResponse matches POST /internal/sandbox/v1/kill response payload verbatim (PROJECT.md § 2).
type KillResponse struct {
	Killed bool `json:"killed"`
}

// TerminalActivityItem describes one open remote PTY terminal and whether it is idle or busy.
type TerminalActivityItem struct {
	ID             string `json:"id"`
	State          string `json:"state"` // "idle" | "busy"
	ForegroundPGID int    `json:"foregroundPgid"`
}

// PTYActivitySnapshot matches GET /internal/sandbox/v1/pty/activity response payload verbatim (PROJECT.md § 2).
type PTYActivitySnapshot struct {
	RunningTerminals int                    `json:"runningTerminals"`
	BusyTerminals    int                    `json:"busyTerminals"`
	Terminals        []TerminalActivityItem `json:"terminals"`
}

// DiscoveredPort describes one active listening app port inside a tenant's sandbox.
type DiscoveredPort struct {
	Port    int    `json:"port"`
	Address string `json:"address"`
	Process string `json:"process,omitempty"`
	Command string `json:"command,omitempty"`
}

// PortsSnapshot matches GET /internal/sandbox/v1/ports response payload.
type PortsSnapshot struct {
	Ports []DiscoveredPort `json:"ports"`
}

// AdminSandboxView summarizes one managed sandbox for GET /cloud-api/v1/admin/sandboxes (PROJECT.md § 4).
type AdminSandboxView struct {
	SandboxID         string     `json:"sandboxId"`
	Backend           string     `json:"backend"`
	RuntimeID         string     `json:"runtimeId,omitempty"`
	State             string     `json:"state"`
	TaintedTenantID   string     `json:"taintedTenantId,omitempty"`
	SessionID         string     `json:"sessionId,omitempty"`
	ActiveLeases      int        `json:"activeLeases"`
	BusyJobs          int        `json:"busyJobs"`
	RunningTerminals  int        `json:"runningTerminals"`
	BusyTerminals     int        `json:"busyTerminals"`
	ImageDigest       string     `json:"imageDigest,omitempty"`
	SkillManifestHash string     `json:"skillManifestHash,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
	PausedAt          *time.Time `json:"pausedAt,omitempty"`
	DestroyedAt       *time.Time `json:"destroyedAt,omitempty"`
}

// AdminSandboxesSnapshot matches GET /cloud-api/v1/admin/sandboxes response payload verbatim (PROJECT.md § 4).
type AdminSandboxesSnapshot struct {
	WarmPoolCount  int                `json:"warmPoolCount"`
	ActiveCount    int                `json:"activeCount"`
	PausedCount    int                `json:"pausedCount"`
	DestroyedCount int                `json:"destroyedCount"`
	Sandboxes      []AdminSandboxView `json:"sandboxes"`
}
