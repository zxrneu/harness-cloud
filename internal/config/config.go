package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultLLMProxyContainerHost is the default hostname containers use to reach the host LLM proxy.
const DefaultLLMProxyContainerHost = "host.containers.internal"

// Config holds validated runtime configuration for one harness-cloud node.
type Config struct {
	ListenAddr                 string
	LLMProxyListenAddr         string
	LLMProxyContainerHost      string
	LLMProxyAllowAllPaths      bool
	PublicBaseURL              string
	TrustedProxies             []string // optional CIDR/IP list of trusted reverse proxies for ClientIP resolution
	LogLevel                   string   // "debug", "info", "warn", or "error"
	DataDir                    string
	NodeID                     string
	Driver                     string // "podman", "firecracker", "local", or "cubesandbox"
	PodmanBinary               string
	ContainerImage             string
	PiEnabled                  bool
	PiRoamSharingEnabled       bool
	PiContainerImage           string
	DefaultWorkspace           string // "dsh", "pi-web", or "pi-roam"
	HostDataDir                string // optional host path mapped to DataDir when harness-cloud runs inside a container
	ContainerNetwork           string // optional shared container network for sibling containers (skips loopback -p)
	CloudRoot                  string // standalone harness-cloud root containing images/ and guest-plugin/
	DevRepoMount               string // optional read-only host deepseek-harness repo root for fast local dev
	AuthSigningSecret          string
	AdminUsername              string
	AdminPassword              string
	AdminToken                 string
	OIDCIssuer                 string
	OIDCJWKSURL                string
	OIDCAudience               string
	AllowSelfRegistration      bool
	WorkspaceShellEnabled      bool
	AllowUserLogs              bool
	PreviewBaseDomain          string // optional wildcard preview base domain (e.g. preview.example.com)
	PreviewPathFallbackEnabled bool   // same-origin /u/<tenant>/p/[pi/]<port>/ fallback when no wildcard domain is configured (default true)
	PreviewSharingEnabled      bool   // allow tenants to mint time-limited preview share links (default false)
	MaxWorkspaceUploadBytes    int64  // per-file upload size cap for /cloud-api/v1/me/files/upload (default 256 MiB)
	SessionTTL                 time.Duration
	RememberSessionTTL         time.Duration
	UpstreamLLMBaseURL         string
	MasterDeepSeekAPIKey       string
	OutboundHTTPProxy          string
	IdleTimeout                time.Duration
	IdleCheckInterval          time.Duration
	ScheduleWakeLead           time.Duration
	ScheduleMinAwake           time.Duration
	BootTimeout                time.Duration
	WakeHoldTimeout            time.Duration
	StopGracePeriod            time.Duration
	DefaultCPUMilli            int
	DefaultMemoryBytes         int64
	NodeMaxOldSpacePercent     int
	DefaultDiskQuotaBytes      int64
	DefaultLLMTokenQuota       int64
	MaxRunningInstances        int
	MaxImportArchiveBytes      int64
	FirecrackerKernelPath      string
	FirecrackerRootfsPath      string
	FirecrackerJailerPath      string
	FirecrackerEnableSnap      bool
	CubeSandboxAPIURL          string
	CubeSandboxProxyURL        string
	CubeSandboxAPIKey          string
	CubeSandboxTemplateID      string
	CubeSandboxDomain          string
	CubeSandboxCACertPath      string
	CubeSandboxTimeout         time.Duration
	CubeSandboxFreezeMode      string        // "plan-a" (default, stop dsh then pause) or "plan-c" (hot-freeze dsh in RAM + fast resume)
	CubeSandboxStalePauseAge   time.Duration // Plan C+ demotion threshold to thin snapshot (default 2h)
	SandboxMode                string        // "off" (default legacy), "slim-host" (Solution 1), or "multitenant" (Solution 2)
	SandboxBackend             string        // "local" (default), "podman", or "cubesandbox"
	SandboxWarmPoolSize        int           // pre-warmed untainted sandboxes (default 2)
	SandboxHotWindow           time.Duration // post-lease active hot window before Pause (default 75s)
	SandboxDestroyTTL          time.Duration // Paused -> Destroyed retention window (default 2h)
	SandboxMaxRunning          int           // global concurrent active sandboxes cap (default 32)
	SandboxMaxPerTenant        int           // per-tenant active sandboxes cap (default 2)
	SandboxImage               string        // OCI image for tool sandboxes (Solution 1/2)
	SandboxCubeTemplateID      string        // CubeSandbox template ID for tool sandboxes
	SandboxSkillsDir           string        // host dir mounted :ro at /opt/skills inside sandboxes
	SandboxPluginStoreDir      string        // host dir mounted :ro at /opt/dsh-plugin-store inside sandboxes
	MultiTenantHostURL         string        // Solution 2 resident multi-tenant DSH Host upstream URL
	MultiTenantHMACSecret      string        // Solution 2 shared HMAC secret for gateway/broker/egress auth

	// envParseErrors collects any malformed HARNESS_CLOUD_* / DSH_CLOUD_* environment variables
	// seen during Default() so Validate() fails fast instead of silently falling back.
	envParseErrors []string
}

// Default returns safe local-development defaults overridden by HARNESS_CLOUD_* (or legacy DSH_CLOUD_*) environment variables.
func Default() Config {
	defaultDataDir := resolveDefaultDataDir()
	var parseErrs []string
	recordErr := func(errMsg string) {
		if errMsg != "" {
			parseErrs = append(parseErrs, errMsg)
		}
	}
	return Config{
		ListenAddr:                 cloudEnvOr("LISTEN", "127.0.0.1:8090"),
		LLMProxyListenAddr:         cloudEnvOr("LLM_PROXY_LISTEN", "127.0.0.1:18091"),
		LLMProxyContainerHost:      cloudEnvOr("LLM_PROXY_CONTAINER_HOST", DefaultLLMProxyContainerHost),
		LLMProxyAllowAllPaths:      cloudEnvBool("LLM_PROXY_ALLOW_ALL_PATHS", false, recordErr),
		PublicBaseURL:              cloudEnvOr("PUBLIC_URL", "http://127.0.0.1:8090"),
		TrustedProxies:             parseCSVEnv(cloudEnv("TRUSTED_PROXIES")),
		LogLevel:                   cloudEnvOr("LOG_LEVEL", "info"),
		DataDir:                    cloudEnvOr("DATA_DIR", defaultDataDir),
		NodeID:                     cloudEnvOr("NODE_ID", "node-local-1"),
		Driver:                     cloudEnvOr("DRIVER", "podman"),
		PodmanBinary:               cloudEnvOr("PODMAN_BIN", "podman"),
		ContainerImage:             cloudEnvOr("IMAGE", "localhost/harness-cloud-dsh:latest"),
		PiEnabled:                  cloudEnvBool("PI_ENABLED", true, recordErr),
		PiRoamSharingEnabled:       cloudEnvBool("PI_ROAM_SHARING_ENABLED", false, recordErr),
		PiContainerImage:           cloudEnvOr("PI_IMAGE", "localhost/harness-cloud-pi:latest"),
		DefaultWorkspace:           cloudEnvOr("DEFAULT_WORKSPACE", "dsh"),
		HostDataDir:                strings.TrimSpace(cloudEnv("HOST_DATA_DIR")),
		ContainerNetwork:           strings.TrimSpace(cloudEnv("CONTAINER_NETWORK")),
		CloudRoot:                  cloudEnv("ROOT"),
		DevRepoMount:               cloudEnv("DEV_REPO_MOUNT"),
		AuthSigningSecret:          cloudEnv("AUTH_SECRET"),
		AdminUsername:              cloudEnvOr("ADMIN_USERNAME", "admin"),
		AdminPassword:              strings.TrimSpace(cloudEnv("ADMIN_PASSWORD")),
		AdminToken:                 strings.TrimSpace(cloudEnv("ADMIN_TOKEN")),
		OIDCIssuer:                 cloudEnv("OIDC_ISSUER"),
		OIDCJWKSURL:                cloudEnv("OIDC_JWKS_URL"),
		OIDCAudience:               strings.TrimSpace(cloudEnv("OIDC_AUDIENCE")),
		AllowSelfRegistration:      cloudEnvBool("ALLOW_SELF_REGISTRATION", true, recordErr),
		WorkspaceShellEnabled:      cloudEnvBool("WORKSPACE_SHELL_ENABLED", true, recordErr),
		AllowUserLogs:              cloudEnvBool("ALLOW_USER_LOGS", true, recordErr),
		PreviewBaseDomain:          strings.TrimSpace(cloudEnv("PREVIEW_BASE_DOMAIN")),
		PreviewPathFallbackEnabled: cloudEnvBool("PREVIEW_PATH_FALLBACK_ENABLED", true, recordErr),
		PreviewSharingEnabled:      cloudEnvBool("PREVIEW_SHARING_ENABLED", false, recordErr),
		MaxWorkspaceUploadBytes:    cloudEnvInt64("MAX_WORKSPACE_UPLOAD_BYTES", 256*1024*1024, recordErr),
		SessionTTL:                 cloudEnvDuration("SESSION_TTL", 24*time.Hour, recordErr),
		RememberSessionTTL:         cloudEnvDuration("REMEMBER_SESSION_TTL", 168*time.Hour, recordErr),
		UpstreamLLMBaseURL:         cloudEnvOr("UPSTREAM_LLM_URL", "https://api.deepseek.com"),
		MasterDeepSeekAPIKey:       os.Getenv("DEEPSEEK_API_KEY"),
		OutboundHTTPProxy:          cloudEnv("OUTBOUND_HTTP_PROXY"),
		IdleTimeout:                cloudEnvDuration("IDLE_TIMEOUT", 10*time.Minute, recordErr),
		IdleCheckInterval:          cloudEnvDuration("IDLE_CHECK_INTERVAL", 15*time.Second, recordErr),
		ScheduleWakeLead:           cloudEnvDuration("SCHEDULE_WAKE_LEAD", 15*time.Second, recordErr),
		ScheduleMinAwake:           cloudEnvDuration("SCHEDULE_MIN_AWAKE", 2*time.Minute, recordErr),
		BootTimeout:                cloudEnvDuration("BOOT_TIMEOUT", 45*time.Second, recordErr),
		WakeHoldTimeout:            cloudEnvDuration("WAKE_HOLD_TIMEOUT", 25*time.Second, recordErr),
		StopGracePeriod:            cloudEnvDuration("STOP_GRACE", 10*time.Second, recordErr),
		DefaultCPUMilli:            cloudEnvInt("CPU_MILLI", 2000, recordErr),
		DefaultMemoryBytes:         cloudEnvInt64("MEMORY_BYTES", 2*1024*1024*1024, recordErr),
		NodeMaxOldSpacePercent:     cloudEnvInt("NODE_MAX_OLD_SPACE_PERCENT", 50, recordErr),
		DefaultDiskQuotaBytes:      cloudEnvInt64("DISK_QUOTA_BYTES", 20*1024*1024*1024, recordErr),
		DefaultLLMTokenQuota:       cloudEnvInt64("LLM_TOKEN_QUOTA", 0, recordErr), // 0 = unlimited unless configured
		MaxRunningInstances:        cloudEnvInt("MAX_RUNNING_INSTANCES", 0, recordErr),
		MaxImportArchiveBytes:      cloudEnvInt64("MAX_IMPORT_BYTES", 512*1024*1024, recordErr),
		FirecrackerKernelPath:      cloudEnv("FC_KERNEL"),
		FirecrackerRootfsPath:      cloudEnv("FC_ROOTFS"),
		FirecrackerJailerPath:      cloudEnv("FC_JAILER"),
		FirecrackerEnableSnap:      cloudEnvBool("FC_SNAPSHOT", false, recordErr),
		CubeSandboxAPIURL:          strings.TrimSpace(cloudEnv("CUBE_API_URL")),
		CubeSandboxProxyURL:        strings.TrimSpace(cloudEnv("CUBE_PROXY_URL")),
		CubeSandboxAPIKey:          cloudEnvOr("CUBE_API_KEY", "e2b_000000"),
		CubeSandboxTemplateID:      strings.TrimSpace(cloudEnv("CUBE_TEMPLATE_ID")),
		CubeSandboxDomain:          cloudEnvOr("CUBE_DOMAIN", "cube.app"),
		CubeSandboxCACertPath:      strings.TrimSpace(cloudEnv("CUBE_CA_CERT")),
		CubeSandboxTimeout:         cloudEnvDuration("CUBE_TIMEOUT", 30*time.Minute, recordErr),
		CubeSandboxFreezeMode:      strings.ToLower(strings.TrimSpace(cloudEnvOr("CUBE_FREEZE_MODE", "plan-a"))),
		CubeSandboxStalePauseAge:   cloudEnvDuration("CUBE_STALE_PAUSE_AGE", 2*time.Hour, recordErr),
		SandboxMode:                strings.ToLower(strings.TrimSpace(cloudEnvOr("SANDBOX_MODE", "off"))),
		SandboxBackend:             strings.ToLower(strings.TrimSpace(cloudEnvOr("SANDBOX_BACKEND", "local"))),
		SandboxWarmPoolSize:        cloudEnvInt("SANDBOX_WARM_POOL_SIZE", 2, recordErr),
		SandboxHotWindow:           cloudEnvDuration("SANDBOX_HOT_WINDOW", 75*time.Second, recordErr),
		SandboxDestroyTTL:          cloudEnvDuration("SANDBOX_DESTROY_TTL", 2*time.Hour, recordErr),
		SandboxMaxRunning:          cloudEnvInt("SANDBOX_MAX_RUNNING", 32, recordErr),
		SandboxMaxPerTenant:        cloudEnvInt("SANDBOX_MAX_PER_TENANT", 2, recordErr),
		SandboxImage:               cloudEnvOr("SANDBOX_IMAGE", "localhost/harness-cloud-sandbox:latest"),
		SandboxCubeTemplateID:      strings.TrimSpace(cloudEnv("SANDBOX_CUBE_TEMPLATE_ID")),
		SandboxSkillsDir:           strings.TrimSpace(cloudEnv("SANDBOX_SKILLS_DIR")),
		SandboxPluginStoreDir:      strings.TrimSpace(cloudEnv("SANDBOX_PLUGIN_STORE_DIR")),
		MultiTenantHostURL:         strings.TrimSpace(cloudEnv("MULTITENANT_HOST_URL")),
		MultiTenantHMACSecret:      strings.TrimSpace(cloudEnv("MULTITENANT_HMAC_SECRET")),
		envParseErrors:             parseErrs,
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
	if len(c.envParseErrors) > 0 {
		return fmt.Errorf("config: invalid environment variable(s): %s", strings.Join(c.envParseErrors, "; "))
	}
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("config: ListenAddr is required")
	}
	if strings.TrimSpace(c.LLMProxyListenAddr) != "" {
		if _, _, err := net.SplitHostPort(strings.TrimSpace(c.LLMProxyListenAddr)); err != nil {
			return fmt.Errorf("config: invalid LLMProxyListenAddr %q: %w", c.LLMProxyListenAddr, err)
		}
	}
	c.LLMProxyContainerHost = strings.TrimSpace(c.LLMProxyContainerHost)
	if c.LLMProxyContainerHost != "" && (strings.HasPrefix(c.LLMProxyContainerHost, "-") || strings.ContainsAny(c.LLMProxyContainerHost, " \t\r\n/:")) {
		return fmt.Errorf("config: invalid LLMProxyContainerHost %q", c.LLMProxyContainerHost)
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

	rawPublic := strings.TrimSpace(c.PublicBaseURL)
	parsedPublic, err := url.Parse(strings.TrimRight(rawPublic, "/"))
	if err != nil || (parsedPublic.Scheme != "http" && parsedPublic.Scheme != "https") || parsedPublic.Host == "" {
		return fmt.Errorf("config: invalid PublicBaseURL %q", c.PublicBaseURL)
	}
	if parsedPublic.User != nil || (parsedPublic.Path != "" && parsedPublic.Path != "/") || parsedPublic.RawQuery != "" || parsedPublic.Fragment != "" {
		return fmt.Errorf("config: PublicBaseURL %q must not contain userinfo, path, query, or fragment", c.PublicBaseURL)
	}
	c.PublicBaseURL = parsedPublic.Scheme + "://" + parsedPublic.Host

	if len(c.TrustedProxies) > 0 {
		normalized := make([]string, 0, len(c.TrustedProxies))
		for _, raw := range c.TrustedProxies {
			entry := strings.TrimSpace(raw)
			if entry == "" {
				continue
			}
			prefix, err := ParseTrustedProxyPrefix(entry)
			if err != nil {
				return fmt.Errorf("config: invalid TrustedProxies entry %q: %w", entry, err)
			}
			normalized = append(normalized, prefix.String())
		}
		c.TrustedProxies = normalized
	}

	c.LogLevel = strings.ToLower(strings.TrimSpace(c.LogLevel))
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: unsupported LogLevel %q (expected debug, info, warn, or error)", c.LogLevel)
	}

	if c.Driver != "podman" && c.Driver != "firecracker" && c.Driver != "local" && c.Driver != "cubesandbox" {
		return fmt.Errorf("config: unsupported driver %q (expected podman, firecracker, local, or cubesandbox)", c.Driver)
	}
	c.ContainerImage = strings.TrimSpace(c.ContainerImage)
	if c.ContainerImage != "" && (strings.HasPrefix(c.ContainerImage, "-") || strings.ContainsAny(c.ContainerImage, " \t\r\n")) {
		return fmt.Errorf("config: invalid ContainerImage %q", c.ContainerImage)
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
	if c.DefaultWorkspace != "dsh" {
		if !c.PiEnabled {
			return fmt.Errorf("config: DefaultWorkspace %q requires PiEnabled=true", c.DefaultWorkspace)
		}
		if c.Driver != "podman" {
			return fmt.Errorf("config: DefaultWorkspace %q requires Driver=podman (current driver=%q)", c.DefaultWorkspace, c.Driver)
		}
	}

	c.OutboundHTTPProxy = strings.TrimSpace(c.OutboundHTTPProxy)
	if c.OutboundHTTPProxy != "" {
		u, err := url.Parse(c.OutboundHTTPProxy)
		if err != nil || u.Hostname() == "" || !slices.Contains([]string{"http", "https", "socks5", "socks5h"}, u.Scheme) {
			return fmt.Errorf("config: invalid OutboundHTTPProxy %q", c.OutboundHTTPProxy)
		}
	}

	c.OIDCIssuer = strings.TrimSpace(c.OIDCIssuer)
	if strings.ContainsAny(c.OIDCIssuer, " \t\r\n") {
		return fmt.Errorf("config: invalid OIDCIssuer %q (must not contain whitespace)", c.OIDCIssuer)
	}
	c.OIDCAudience = strings.TrimSpace(c.OIDCAudience)
	if strings.ContainsAny(c.OIDCAudience, " \t\r\n") {
		return fmt.Errorf("config: invalid OIDCAudience %q (must not contain whitespace)", c.OIDCAudience)
	}
	c.OIDCJWKSURL = strings.TrimSpace(c.OIDCJWKSURL)
	if c.OIDCJWKSURL != "" {
		u, err := url.Parse(c.OIDCJWKSURL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("config: invalid OIDCJWKSURL %q", c.OIDCJWKSURL)
		}
	}

	c.UpstreamLLMBaseURL = strings.TrimRight(strings.TrimSpace(c.UpstreamLLMBaseURL), "/")
	if c.UpstreamLLMBaseURL != "" {
		u, err := url.Parse(c.UpstreamLLMBaseURL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("config: invalid UpstreamLLMBaseURL %q", c.UpstreamLLMBaseURL)
		}
	}

	if c.MaxRunningInstances < 0 || c.MaxRunningInstances > 10000 {
		return errors.New("config: MaxRunningInstances must be between 0 and 10000")
	}
	c.CubeSandboxAPIURL = strings.TrimRight(strings.TrimSpace(c.CubeSandboxAPIURL), "/")
	c.CubeSandboxProxyURL = strings.TrimRight(strings.TrimSpace(c.CubeSandboxProxyURL), "/")
	c.CubeSandboxTemplateID = strings.TrimSpace(c.CubeSandboxTemplateID)
	if strings.HasPrefix(c.CubeSandboxTemplateID, "-") || strings.ContainsAny(c.CubeSandboxTemplateID, " \t\r\n") {
		return fmt.Errorf("config: invalid CubeSandboxTemplateID %q", c.CubeSandboxTemplateID)
	}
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
	if c.IdleCheckInterval <= 0 {
		return errors.New("config: IdleCheckInterval must be positive")
	}
	if c.ScheduleWakeLead <= 0 {
		return errors.New("config: ScheduleWakeLead must be positive")
	}
	if c.ScheduleMinAwake <= 0 {
		return errors.New("config: ScheduleMinAwake must be positive")
	}
	if c.BootTimeout <= 0 {
		return errors.New("config: BootTimeout must be positive")
	}
	if c.WakeHoldTimeout <= 0 {
		return errors.New("config: WakeHoldTimeout must be positive")
	}
	if c.StopGracePeriod <= 0 {
		return errors.New("config: StopGracePeriod must be positive")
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
	if c.DefaultCPUMilli < 100 || c.DefaultCPUMilli > 256000 {
		return errors.New("config: DefaultCPUMilli must be between 100 and 256000")
	}
	if c.DefaultMemoryBytes < 64*1024*1024 {
		return errors.New("config: DefaultMemoryBytes must be at least 64 MiB")
	}
	if c.DefaultDiskQuotaBytes < 0 {
		return errors.New("config: DefaultDiskQuotaBytes must be >= 0")
	}
	if c.DefaultLLMTokenQuota < 0 {
		return errors.New("config: DefaultLLMTokenQuota must be >= 0")
	}
	if c.MaxImportArchiveBytes != 0 && c.MaxImportArchiveBytes < 1*1024*1024 {
		return errors.New("config: MaxImportArchiveBytes must be at least 1 MiB")
	}
	if c.MaxWorkspaceUploadBytes == 0 {
		c.MaxWorkspaceUploadBytes = 256 * 1024 * 1024
	}
	if c.MaxWorkspaceUploadBytes < 1*1024*1024 || c.MaxWorkspaceUploadBytes > 2*1024*1024*1024 {
		return errors.New("config: MaxWorkspaceUploadBytes must be between 1 MiB and 2 GiB")
	}
	normPreviewDomain, err := NormalizePreviewBaseDomain(c.PreviewBaseDomain)
	if err != nil {
		return fmt.Errorf("config: invalid PreviewBaseDomain %q: %w", c.PreviewBaseDomain, err)
	}
	c.PreviewBaseDomain = normPreviewDomain
	if c.NodeMaxOldSpacePercent != 0 && (c.NodeMaxOldSpacePercent < 10 || c.NodeMaxOldSpacePercent > 90) {
		return errors.New("config: NodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90")
	}
	return nil
}

// NormalizePreviewBaseDomain validates and normalizes an optional DNS suffix used for wildcard
// preview subdomains (e.g. "preview.example.com" or "localhost"). Empty input returns "", nil.
func NormalizePreviewBaseDomain(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, " \t\r\n/:*?@") || strings.HasPrefix(s, ".") {
		return "", errors.New("must be a bare DNS domain without scheme, port, path, or wildcard")
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return "", errors.New("IP addresses cannot be used as a wildcard preview domain")
	}
	if len(s) > 200 {
		return "", errors.New("domain is too long")
	}
	labels := strings.Split(s, ".")
	if len(labels) == 1 && labels[0] != "localhost" {
		return "", errors.New("must contain at least two DNS labels (or be \"localhost\")")
	}
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 {
			return "", fmt.Errorf("invalid DNS label %q", lbl)
		}
		if lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return "", fmt.Errorf("invalid DNS label %q", lbl)
		}
		for i := 0; i < len(lbl); i++ {
			ch := lbl[i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-') {
				return "", fmt.Errorf("invalid character %q in DNS label %q", ch, lbl)
			}
		}
	}
	return s, nil
}

// ParseTrustedProxyPrefix parses a single IP address (converted to /32 or /128) or CIDR prefix.
func ParseTrustedProxyPrefix(raw string) (netip.Prefix, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Prefix{}, errors.New("empty proxy entry")
	}
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		return p.Masked(), nil
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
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

func cloudEnvWithName(suffix string) (val string, envName string) {
	if v := os.Getenv("HARNESS_CLOUD_" + suffix); strings.TrimSpace(v) != "" {
		return v, "HARNESS_CLOUD_" + suffix
	}
	if v := os.Getenv("DSH_CLOUD_" + suffix); strings.TrimSpace(v) != "" {
		return v, "DSH_CLOUD_" + suffix
	}
	return "", ""
}

func cloudEnv(suffix string) string {
	v, _ := cloudEnvWithName(suffix)
	return v
}

func cloudEnvOr(suffix, fallback string) string {
	if v := strings.TrimSpace(cloudEnv(suffix)); v != "" {
		return v
	}
	return fallback
}

func parseCSVEnv(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloudEnvBool(suffix string, fallback bool, onErr func(string)) bool {
	raw, name := cloudEnvWithName(suffix)
	v := strings.TrimSpace(raw)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		if onErr != nil {
			onErr(fmt.Sprintf("%s=%q (expected boolean)", name, v))
		}
		return fallback
	}
	return parsed
}

func cloudEnvInt(suffix string, fallback int, onErr func(string)) int {
	raw, name := cloudEnvWithName(suffix)
	v := strings.TrimSpace(raw)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		if onErr != nil {
			onErr(fmt.Sprintf("%s=%q (expected integer)", name, v))
		}
		return fallback
	}
	return parsed
}

func cloudEnvInt64(suffix string, fallback int64, onErr func(string)) int64 {
	raw, name := cloudEnvWithName(suffix)
	v := strings.TrimSpace(raw)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		if onErr != nil {
			onErr(fmt.Sprintf("%s=%q (expected int64)", name, v))
		}
		return fallback
	}
	return parsed
}

func cloudEnvDuration(suffix string, fallback time.Duration, onErr func(string)) time.Duration {
	raw, name := cloudEnvWithName(suffix)
	v := strings.TrimSpace(raw)
	if v == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(v)
	if err != nil {
		if onErr != nil {
			onErr(fmt.Sprintf("%s=%q (expected Go duration, e.g. 10m)", name, v))
		}
		return fallback
	}
	return parsed
}
