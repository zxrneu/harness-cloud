package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultLLMProxyContainerHost is the default hostname containers use to reach the host LLM proxy.
const DefaultLLMProxyContainerHost = "host.containers.internal"

// Config holds validated runtime configuration for one dsh-cloud node.
type Config struct {
	ListenAddr             string
	LLMProxyListenAddr     string
	LLMProxyContainerHost  string
	PublicBaseURL          string
	DataDir                string
	NodeID                 string
	Driver                 string // "podman", "firecracker", "local", or "cubesandbox"
	PodmanBinary           string
	ContainerImage         string
	PiEnabled              bool
	PiRoamSharingEnabled   bool
	PiContainerImage       string
	DefaultWorkspace       string // "dsh", "pi-web", or "pi-roam"
	HostDataDir            string // optional host path mapped to DataDir when dsh-cloud runs inside a container
	ContainerNetwork       string // optional shared container network for sibling containers (skips loopback -p)
	CloudRoot              string // standalone dsh-cloud root containing images/ and guest-plugin/
	DevRepoMount           string // optional read-only host deepseek-harness repo root for fast local dev
	AuthSigningSecret      string
	AdminUsername          string
	AdminPassword          string
	AdminToken             string
	OIDCIssuer             string
	OIDCJWKSURL            string
	AllowSelfRegistration  bool
	WorkspaceShellEnabled  bool
	AllowUserLogs          bool
	SessionTTL             time.Duration
	RememberSessionTTL     time.Duration
	UpstreamLLMBaseURL     string
	MasterDeepSeekAPIKey   string
	OutboundHTTPProxy      string
	IdleTimeout            time.Duration
	IdleCheckInterval      time.Duration
	ScheduleWakeLead       time.Duration
	ScheduleMinAwake       time.Duration
	BootTimeout            time.Duration
	WakeHoldTimeout        time.Duration
	StopGracePeriod        time.Duration
	DefaultCPUMilli        int
	DefaultMemoryBytes     int64
	NodeMaxOldSpacePercent int
	DefaultDiskQuotaBytes  int64
	DefaultLLMTokenQuota   int64
	MaxRunningInstances    int
	MaxImportArchiveBytes  int64
	FirecrackerKernelPath  string
	FirecrackerRootfsPath  string
	FirecrackerJailerPath  string
	FirecrackerEnableSnap  bool
	CubeSandboxAPIURL      string
	CubeSandboxProxyURL    string
	CubeSandboxAPIKey      string
	CubeSandboxTemplateID  string
	CubeSandboxDomain      string
	CubeSandboxCACertPath  string
	CubeSandboxTimeout     time.Duration
}

// Default returns safe local-development defaults overridden by HARNESS_CLOUD_* (or legacy DSH_CLOUD_*) environment variables.
func Default() Config {
	defaultDataDir := resolveDefaultDataDir()
	return Config{
		ListenAddr:             cloudEnvOr("LISTEN", "127.0.0.1:8090"),
		LLMProxyListenAddr:     cloudEnvOr("LLM_PROXY_LISTEN", "127.0.0.1:18091"),
		LLMProxyContainerHost:  cloudEnvOr("LLM_PROXY_CONTAINER_HOST", DefaultLLMProxyContainerHost),
		PublicBaseURL:          cloudEnvOr("PUBLIC_URL", "http://127.0.0.1:8090"),
		DataDir:                cloudEnvOr("DATA_DIR", defaultDataDir),
		NodeID:                 cloudEnvOr("NODE_ID", "node-local-1"),
		Driver:                 cloudEnvOr("DRIVER", "podman"),
		PodmanBinary:           cloudEnvOr("PODMAN_BIN", "podman"),
		ContainerImage:         cloudEnvOr("IMAGE", "localhost/harness-cloud-dsh:latest"),
		PiEnabled:              cloudEnvBool("PI_ENABLED", true),
		PiRoamSharingEnabled:   cloudEnvBool("PI_ROAM_SHARING_ENABLED", true),
		PiContainerImage:       cloudEnvOr("PI_IMAGE", "localhost/harness-cloud-pi:latest"),
		DefaultWorkspace:       cloudEnvOr("DEFAULT_WORKSPACE", "dsh"),
		HostDataDir:            strings.TrimSpace(cloudEnv("HOST_DATA_DIR")),
		ContainerNetwork:       strings.TrimSpace(cloudEnv("CONTAINER_NETWORK")),
		CloudRoot:              cloudEnv("ROOT"),
		DevRepoMount:           cloudEnv("DEV_REPO_MOUNT"),
		AuthSigningSecret:      cloudEnv("AUTH_SECRET"),
		AdminUsername:          cloudEnvOr("ADMIN_USERNAME", "admin"),
		AdminPassword:          strings.TrimSpace(cloudEnv("ADMIN_PASSWORD")),
		AdminToken:             strings.TrimSpace(cloudEnv("ADMIN_TOKEN")),
		OIDCIssuer:             cloudEnv("OIDC_ISSUER"),
		OIDCJWKSURL:            cloudEnv("OIDC_JWKS_URL"),
		AllowSelfRegistration:  cloudEnvBool("ALLOW_SELF_REGISTRATION", true),
		WorkspaceShellEnabled:  cloudEnvBool("WORKSPACE_SHELL_ENABLED", true),
		AllowUserLogs:          cloudEnvBool("ALLOW_USER_LOGS", true),
		SessionTTL:             cloudEnvDuration("SESSION_TTL", 24*time.Hour),
		RememberSessionTTL:     cloudEnvDuration("REMEMBER_SESSION_TTL", 168*time.Hour),
		UpstreamLLMBaseURL:     cloudEnvOr("UPSTREAM_LLM_URL", "https://api.deepseek.com"),
		MasterDeepSeekAPIKey:   os.Getenv("DEEPSEEK_API_KEY"),
		OutboundHTTPProxy:      cloudEnv("OUTBOUND_HTTP_PROXY"),
		IdleTimeout:            cloudEnvDuration("IDLE_TIMEOUT", 10*time.Minute),
		IdleCheckInterval:      cloudEnvDuration("IDLE_CHECK_INTERVAL", 15*time.Second),
		ScheduleWakeLead:       cloudEnvDuration("SCHEDULE_WAKE_LEAD", 15*time.Second),
		ScheduleMinAwake:       cloudEnvDuration("SCHEDULE_MIN_AWAKE", 2*time.Minute),
		BootTimeout:            cloudEnvDuration("BOOT_TIMEOUT", 45*time.Second),
		WakeHoldTimeout:        cloudEnvDuration("WAKE_HOLD_TIMEOUT", 25*time.Second),
		StopGracePeriod:        cloudEnvDuration("STOP_GRACE", 10*time.Second),
		DefaultCPUMilli:        cloudEnvInt("CPU_MILLI", 2000),
		DefaultMemoryBytes:     cloudEnvInt64("MEMORY_BYTES", 2*1024*1024*1024),
		NodeMaxOldSpacePercent: cloudEnvInt("NODE_MAX_OLD_SPACE_PERCENT", 50),
		DefaultDiskQuotaBytes:  cloudEnvInt64("DISK_QUOTA_BYTES", 20*1024*1024*1024),
		DefaultLLMTokenQuota:   cloudEnvInt64("LLM_TOKEN_QUOTA", 0), // 0 = unlimited unless configured
		MaxRunningInstances:    cloudEnvInt("MAX_RUNNING_INSTANCES", 0),
		MaxImportArchiveBytes:  cloudEnvInt64("MAX_IMPORT_BYTES", 512*1024*1024),
		FirecrackerKernelPath:  cloudEnv("FC_KERNEL"),
		FirecrackerRootfsPath:  cloudEnv("FC_ROOTFS"),
		FirecrackerJailerPath:  cloudEnv("FC_JAILER"),
		FirecrackerEnableSnap:  cloudEnvBool("FC_SNAPSHOT", false),
		CubeSandboxAPIURL:      strings.TrimSpace(cloudEnv("CUBE_API_URL")),
		CubeSandboxProxyURL:    strings.TrimSpace(cloudEnv("CUBE_PROXY_URL")),
		CubeSandboxAPIKey:      cloudEnvOr("CUBE_API_KEY", "e2b_000000"),
		CubeSandboxTemplateID:  strings.TrimSpace(cloudEnv("CUBE_TEMPLATE_ID")),
		CubeSandboxDomain:      cloudEnvOr("CUBE_DOMAIN", "cube.app"),
		CubeSandboxCACertPath:  strings.TrimSpace(cloudEnv("CUBE_CA_CERT")),
		CubeSandboxTimeout:     cloudEnvDuration("CUBE_TIMEOUT", 30*time.Minute),
	}
}

func resolveDefaultDataDir() string {
	newDir := filepath.Join(os.TempDir(), "harness-cloud-data")
	legacyDir := filepath.Join(os.TempDir(), "dsh-cloud-data")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		newDir = filepath.Join(home, ".harness-cloud-data")
		legacyDir = filepath.Join(home, ".dsh-cloud-data")
	}
	if _, err := os.Stat(newDir); os.IsNotExist(err) {
		if _, legErr := os.Stat(legacyDir); legErr == nil {
			return legacyDir
		}
	}
	return newDir
}

// Validate checks configuration invariants and normalizes URLs and secrets.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("config: ListenAddr is required")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("config: DataDir is required")
	}
	absData, err := filepath.Abs(c.DataDir)
	if err != nil {
		return fmt.Errorf("config: invalid DataDir: %w", err)
	}
	c.DataDir = absData

	c.HostDataDir = strings.TrimSpace(c.HostDataDir)
	if c.HostDataDir != "" {
		if !filepath.IsAbs(c.HostDataDir) {
			return fmt.Errorf("config: HostDataDir %q must be an absolute path", c.HostDataDir)
		}
		c.HostDataDir = filepath.Clean(c.HostDataDir)
	}

	c.ContainerNetwork = strings.TrimSpace(c.ContainerNetwork)
	if c.ContainerNetwork != "" {
		if strings.HasPrefix(c.ContainerNetwork, "-") || strings.ContainsAny(c.ContainerNetwork, " \t\r\n") {
			return fmt.Errorf("config: invalid ContainerNetwork %q (must not start with '-' or contain whitespace)", c.ContainerNetwork)
		}
	}

	parsedPublic, err := url.Parse(strings.TrimRight(c.PublicBaseURL, "/"))
	if err != nil || (parsedPublic.Scheme != "http" && parsedPublic.Scheme != "https") || parsedPublic.Host == "" {
		return fmt.Errorf("config: invalid PublicBaseURL %q", c.PublicBaseURL)
	}
	c.PublicBaseURL = parsedPublic.Scheme + "://" + parsedPublic.Host

	if c.Driver != "podman" && c.Driver != "firecracker" && c.Driver != "local" && c.Driver != "cubesandbox" {
		return fmt.Errorf("config: unsupported driver %q (expected podman, firecracker, local, or cubesandbox)", c.Driver)
	}
	c.PiContainerImage = strings.TrimSpace(c.PiContainerImage)
	if c.PiContainerImage != "" && (strings.HasPrefix(c.PiContainerImage, "-") || strings.ContainsAny(c.PiContainerImage, " \t\r\n")) {
		return fmt.Errorf("config: invalid PiContainerImage %q", c.PiContainerImage)
	}
	c.DefaultWorkspace = strings.ToLower(strings.TrimSpace(c.DefaultWorkspace))
	if c.DefaultWorkspace == "" {
		c.DefaultWorkspace = "dsh"
	}
	if c.DefaultWorkspace != "dsh" && c.DefaultWorkspace != "pi-web" && c.DefaultWorkspace != "pi-roam" {
		return fmt.Errorf("config: unsupported DefaultWorkspace %q (expected dsh, pi-web, or pi-roam)", c.DefaultWorkspace)
	}
	if !c.PiEnabled && c.DefaultWorkspace != "dsh" {
		return fmt.Errorf("config: DefaultWorkspace %q requires PiEnabled=true", c.DefaultWorkspace)
	}
	if c.MaxRunningInstances < 0 {
		return errors.New("config: MaxRunningInstances must be >= 0")
	}
	c.CubeSandboxAPIURL = strings.TrimRight(strings.TrimSpace(c.CubeSandboxAPIURL), "/")
	c.CubeSandboxProxyURL = strings.TrimRight(strings.TrimSpace(c.CubeSandboxProxyURL), "/")
	c.CubeSandboxTemplateID = strings.TrimSpace(c.CubeSandboxTemplateID)
	c.CubeSandboxDomain = strings.TrimSpace(c.CubeSandboxDomain)
	if c.CubeSandboxDomain == "" {
		c.CubeSandboxDomain = "cube.app"
	}
	c.CubeSandboxCACertPath = strings.TrimSpace(c.CubeSandboxCACertPath)
	if c.CubeSandboxTimeout <= 0 {
		c.CubeSandboxTimeout = 30 * time.Minute
	}
	if c.Driver == "cubesandbox" {
		if u, err := url.Parse(c.CubeSandboxAPIURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("config: invalid CubeSandboxAPIURL %q (required for --driver cubesandbox)", c.CubeSandboxAPIURL)
		}
		if u, err := url.Parse(c.CubeSandboxProxyURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("config: invalid CubeSandboxProxyURL %q (required for --driver cubesandbox)", c.CubeSandboxProxyURL)
		}
		if c.CubeSandboxTemplateID == "" {
			return errors.New("config: CubeSandboxTemplateID is required for --driver cubesandbox")
		}
		if c.CubeSandboxTimeout < 2*time.Minute {
			return errors.New("config: CubeSandboxTimeout must be at least 2m")
		}
	}
	if c.IdleTimeout <= 0 {
		return errors.New("config: IdleTimeout must be positive")
	}
	if c.BootTimeout <= 0 {
		return errors.New("config: BootTimeout must be positive")
	}
	if c.SessionTTL < 5*time.Minute {
		return errors.New("config: SessionTTL must be at least 5m")
	}
	if c.RememberSessionTTL < c.SessionTTL {
		return errors.New("config: RememberSessionTTL must be >= SessionTTL")
	}
	if c.AuthSigningSecret == "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return fmt.Errorf("config: generate ephemeral auth secret: %w", err)
		}
		c.AuthSigningSecret = base64.RawURLEncoding.EncodeToString(buf)
	}
	if c.DefaultCPUMilli <= 0 || c.DefaultMemoryBytes <= 0 {
		return errors.New("config: DefaultCPUMilli and DefaultMemoryBytes must be positive")
	}
	if c.NodeMaxOldSpacePercent != 0 && (c.NodeMaxOldSpacePercent < 10 || c.NodeMaxOldSpacePercent > 90) {
		return errors.New("config: NodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90")
	}
	return nil
}

// PublicAuthority returns the host[:port] authority of PublicBaseURL for DSH --trusted-host.
func (c Config) PublicAuthority() string {
	u, err := url.Parse(c.PublicBaseURL)
	if err != nil {
		return ""
	}
	return u.Host
}

// IsPublicHTTPS reports whether the external gateway leg serves HTTPS.
func (c Config) IsPublicHTTPS() bool {
	return strings.HasPrefix(c.PublicBaseURL, "https://")
}

func cloudEnv(suffix string) string {
	if v := os.Getenv("HARNESS_CLOUD_" + suffix); strings.TrimSpace(v) != "" {
		return v
	}
	return os.Getenv("DSH_CLOUD_" + suffix)
}

func cloudEnvOr(suffix, fallback string) string {
	if v := strings.TrimSpace(cloudEnv(suffix)); v != "" {
		return v
	}
	return fallback
}

func cloudEnvBool(suffix string, fallback bool) bool {
	v := strings.TrimSpace(cloudEnv(suffix))
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return parsed
}

func cloudEnvInt(suffix string, fallback int) int {
	v := strings.TrimSpace(cloudEnv(suffix))
	if v == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return parsed
}

func cloudEnvInt64(suffix string, fallback int64) int64 {
	v := strings.TrimSpace(cloudEnv(suffix))
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func cloudEnvDuration(suffix string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(cloudEnv(suffix))
	if v == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return parsed
}
