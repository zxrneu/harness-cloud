package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// RuntimeConfigFilename is the host-editable dynamic override JSON file inside DataDir.
const RuntimeConfigFilename = "runtime-config.json"

// DynamicOverrides holds optional runtime overrides persisted to <DataDir>/runtime-config.json.
// Nil pointer fields inherit the immutable startup CLI/environment baseline.
type DynamicOverrides struct {
	IdleTimeout           *string `json:"idleTimeout,omitempty"`
	IdleCheckInterval     *string `json:"idleCheckInterval,omitempty"`
	ScheduleWakeLead      *string `json:"scheduleWakeLead,omitempty"`
	ScheduleMinAwake      *string `json:"scheduleMinAwake,omitempty"`
	BootTimeout           *string `json:"bootTimeout,omitempty"`
	WakeHoldTimeout       *string `json:"wakeHoldTimeout,omitempty"`
	StopGracePeriod       *string `json:"stopGracePeriod,omitempty"`
	DefaultCPUMilli        *int    `json:"defaultCpuMilli,omitempty"`
	DefaultMemoryBytes     *int64  `json:"defaultMemoryBytes,omitempty"`
	NodeMaxOldSpacePercent *int    `json:"nodeMaxOldSpacePercent,omitempty"`
	DefaultDiskQuotaBytes  *int64  `json:"defaultDiskQuotaBytes,omitempty"`
	DefaultLLMTokenQuota   *int64  `json:"defaultLlmTokenQuota,omitempty"`
	MaxRunningInstances    *int    `json:"maxRunningInstances,omitempty"`
	MaxImportArchiveBytes  *int64  `json:"maxImportArchiveBytes,omitempty"`
	OutboundHTTPProxy      *string `json:"outboundHttpProxy,omitempty"`
	ContainerImage         *string `json:"containerImage,omitempty"`
	CubeSandboxTemplateID  *string `json:"cubeSandboxTemplateId,omitempty"`
	LLMProxyContainerHost  *string `json:"llmProxyContainerHost,omitempty"`
	AllowSelfRegistration *bool   `json:"allowSelfRegistration,omitempty"`
	WorkspaceShellEnabled *bool   `json:"workspaceShellEnabled,omitempty"`
	AllowUserLogs         *bool   `json:"allowUserLogs,omitempty"`
	SessionTTL            *string `json:"sessionTtl,omitempty"`
	RememberSessionTTL    *string `json:"rememberSessionTtl,omitempty"`
	OIDCIssuer            *string `json:"oidcIssuer,omitempty"`
	OIDCJWKSURL           *string `json:"oidcJwksUrl,omitempty"`
	UpstreamLLMBaseURL    *string `json:"upstreamLlmBaseUrl,omitempty"`
	MasterDeepSeekAPIKey  *string `json:"masterDeepSeekApiKey,omitempty"`
}

// RuntimeSnapshot captures the immutable startup baseline, active overrides, effective config, and file metadata.
type RuntimeSnapshot struct {
	Base       Config
	Overrides  DynamicOverrides
	Effective  Config
	FilePath   string
	FileExists bool
	UpdatedAt  time.Time
}

// RuntimeStore manages live runtime configuration backed by <DataDir>/runtime-config.json.
type RuntimeStore struct {
	base     Config
	filePath string

	// opMu serializes all disk writes, reloads, read-modify-write updates, and subscriber deliveries
	// so runtime-config.json and in-memory effective state can never diverge under concurrent requests.
	opMu       sync.Mutex
	mu         sync.RWMutex
	overrides  DynamicOverrides
	effective  Config
	fileExists bool
	updatedAt  time.Time
	listeners  []func(oldCfg, newCfg Config)
}

// NewRuntimeStore initializes a RuntimeStore over base and loads any existing runtime-config.json from DataDir.
func NewRuntimeStore(base Config) (*RuntimeStore, error) {
	filePath := filepath.Join(base.DataDir, RuntimeConfigFilename)
	s := &RuntimeStore{
		base:      base,
		filePath:  filePath,
		effective: base,
	}
	if _, err := s.ReloadFromDisk(); err != nil {
		return nil, err
	}
	return s, nil
}

// FilePath returns the absolute path to <DataDir>/runtime-config.json.
func (s *RuntimeStore) FilePath() string {
	return s.filePath
}

// Base returns the immutable startup CLI/environment configuration baseline.
func (s *RuntimeStore) Base() Config {
	return s.base
}

// Current returns the currently active effective configuration.
func (s *RuntimeStore) Current() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.effective
}

// Snapshot returns a consistent copy of baseline, overrides, effective config, and file metadata.
func (s *RuntimeStore) Snapshot() RuntimeSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return RuntimeSnapshot{
		Base:       s.base,
		Overrides:  s.overrides.Clone(),
		Effective:  s.effective,
		FilePath:   s.filePath,
		FileExists: s.fileExists,
		UpdatedAt:  s.updatedAt,
	}
}

// Subscribe registers a callback invoked after any successful Apply or ReloadFromDisk.
func (s *RuntimeStore) Subscribe(fn func(oldCfg, newCfg Config)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.listeners = append(s.listeners, fn)
	s.mu.Unlock()
}

// Apply validates next overrides against base, atomically writes runtime-config.json (0600),
// activates the new effective config in memory, and notifies all subscribers.
func (s *RuntimeStore) Apply(next DynamicOverrides) (Config, error) {
	_, after, err := s.Update(func(_ RuntimeSnapshot) (DynamicOverrides, error) {
		return next, nil
	})
	if err != nil {
		return Config{}, err
	}
	return after.Effective, nil
}

// Update performs a serialized atomic read-modify-write transition under opMu, writing runtime-config.json (0600),
// activating the new effective config, and notifying subscribers in exact commit order.
func (s *RuntimeStore) Update(mutate func(current RuntimeSnapshot) (DynamicOverrides, error)) (before RuntimeSnapshot, after RuntimeSnapshot, err error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	before = s.Snapshot()
	next, err := mutate(before)
	if err != nil {
		return before, RuntimeSnapshot{}, err
	}
	normalized, merged, err := MergeAndValidate(s.base, next)
	if err != nil {
		return before, RuntimeSnapshot{}, err
	}
	if err := writeOverridesAtomic(s.filePath, normalized); err != nil {
		return before, RuntimeSnapshot{}, err
	}

	now := time.Now().UTC()
	s.mu.Lock()
	oldCfg := s.effective
	s.overrides = normalized
	s.effective = merged
	s.fileExists = true
	s.updatedAt = now
	listeners := append([]func(Config, Config){}, s.listeners...)
	s.mu.Unlock()

	for _, fn := range listeners {
		fn(oldCfg, merged)
	}
	after = s.Snapshot()
	return before, after, nil
}

// ReloadFromDisk reads <DataDir>/runtime-config.json, validates it completely before mutating state,
// and applies it live. If the file does not exist, all fields revert cleanly to the startup baseline.
func (s *RuntimeStore) ReloadFromDisk() (Config, error) {
	_, after, err := s.ReloadFromDiskWithDiff()
	if err != nil {
		return Config{}, err
	}
	return after.Effective, nil
}

// ReloadFromDiskWithDiff reloads runtime-config.json under opMu and returns before/after snapshots.
func (s *RuntimeStore) ReloadFromDiskWithDiff() (before RuntimeSnapshot, after RuntimeSnapshot, err error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	before = s.Snapshot()
	info, err := os.Stat(s.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.mu.Lock()
			oldCfg := s.effective
			changed := s.fileExists || s.overrides.Count() > 0
			s.overrides = DynamicOverrides{}
			s.effective = s.base
			s.fileExists = false
			s.updatedAt = time.Time{}
			listeners := append([]func(Config, Config){}, s.listeners...)
			s.mu.Unlock()
			if changed {
				for _, fn := range listeners {
					fn(oldCfg, s.base)
				}
			}
			return before, s.Snapshot(), nil
		}
		return before, RuntimeSnapshot{}, fmt.Errorf("config: stat %s: %w", s.filePath, err)
	}

	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		return before, RuntimeSnapshot{}, fmt.Errorf("config: read %s: %w", s.filePath, err)
	}

	var parsed DynamicOverrides
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 {
		// Gracefully ignore deprecated allowDevLogin key from older runtime-config.json files.
		trimmed = stripDeprecatedOverrideKeys(trimmed)
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&parsed); err != nil {
			return before, RuntimeSnapshot{}, fmt.Errorf("config: parse %s: %w", RuntimeConfigFilename, err)
		}
		// Reject trailing garbage after the root JSON object.
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return before, RuntimeSnapshot{}, fmt.Errorf("config: unexpected trailing content in %s", RuntimeConfigFilename)
		}
	}

	normalized, merged, err := MergeAndValidate(s.base, parsed)
	if err != nil {
		return before, RuntimeSnapshot{}, fmt.Errorf("config: validate %s: %w", RuntimeConfigFilename, err)
	}

	s.mu.Lock()
	oldCfg := s.effective
	s.overrides = normalized
	s.effective = merged
	s.fileExists = true
	s.updatedAt = info.ModTime().UTC()
	listeners := append([]func(Config, Config){}, s.listeners...)
	s.mu.Unlock()

	for _, fn := range listeners {
		fn(oldCfg, merged)
	}
	return before, s.Snapshot(), nil
}

// MergeAndValidate applies overrides onto base, normalizes values, and validates all dynamic invariants.
func MergeAndValidate(base Config, overrides DynamicOverrides) (DynamicOverrides, Config, error) {
	norm := overrides.Clone()
	merged := base

	if norm.IdleTimeout != nil {
		d, s, err := parsePositiveDuration("idleTimeout", *norm.IdleTimeout, time.Second)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.IdleTimeout = s
		merged.IdleTimeout = d
	}
	if norm.IdleCheckInterval != nil {
		d, s, err := parsePositiveDuration("idleCheckInterval", *norm.IdleCheckInterval, time.Second)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.IdleCheckInterval = s
		merged.IdleCheckInterval = d
	}
	if norm.ScheduleWakeLead != nil {
		d, s, err := parsePositiveDuration("scheduleWakeLead", *norm.ScheduleWakeLead, time.Second)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.ScheduleWakeLead = s
		merged.ScheduleWakeLead = d
	}
	if norm.ScheduleMinAwake != nil {
		d, s, err := parsePositiveDuration("scheduleMinAwake", *norm.ScheduleMinAwake, time.Second)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.ScheduleMinAwake = s
		merged.ScheduleMinAwake = d
	}
	if norm.BootTimeout != nil {
		d, s, err := parsePositiveDuration("bootTimeout", *norm.BootTimeout, time.Second)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.BootTimeout = s
		merged.BootTimeout = d
	}
	if norm.WakeHoldTimeout != nil {
		d, s, err := parsePositiveDuration("wakeHoldTimeout", *norm.WakeHoldTimeout, time.Second)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.WakeHoldTimeout = s
		merged.WakeHoldTimeout = d
	}
	if norm.StopGracePeriod != nil {
		d, s, err := parsePositiveDuration("stopGracePeriod", *norm.StopGracePeriod, time.Second)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.StopGracePeriod = s
		merged.StopGracePeriod = d
	}

	if norm.DefaultCPUMilli != nil {
		if *norm.DefaultCPUMilli < 100 || *norm.DefaultCPUMilli > 256000 {
			return DynamicOverrides{}, Config{}, errors.New("defaultCpuMilli must be between 100 and 256000 (0.1–256 vCPU)")
		}
		merged.DefaultCPUMilli = *norm.DefaultCPUMilli
	}
	if norm.DefaultMemoryBytes != nil {
		const minMem = 64 * 1024 * 1024
		if *norm.DefaultMemoryBytes < minMem {
			return DynamicOverrides{}, Config{}, errors.New("defaultMemoryBytes must be at least 64 MiB")
		}
		merged.DefaultMemoryBytes = *norm.DefaultMemoryBytes
	}
	if norm.NodeMaxOldSpacePercent != nil {
		pct := *norm.NodeMaxOldSpacePercent
		if pct != 0 && (pct < 10 || pct > 90) {
			return DynamicOverrides{}, Config{}, errors.New("nodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90")
		}
		merged.NodeMaxOldSpacePercent = pct
	}
	if norm.DefaultDiskQuotaBytes != nil {
		if *norm.DefaultDiskQuotaBytes < 0 {
			return DynamicOverrides{}, Config{}, errors.New("defaultDiskQuotaBytes must be >= 0")
		}
		merged.DefaultDiskQuotaBytes = *norm.DefaultDiskQuotaBytes
	}
	if norm.DefaultLLMTokenQuota != nil {
		if *norm.DefaultLLMTokenQuota < 0 {
			return DynamicOverrides{}, Config{}, errors.New("defaultLlmTokenQuota must be >= 0")
		}
		merged.DefaultLLMTokenQuota = *norm.DefaultLLMTokenQuota
	}
	if norm.MaxRunningInstances != nil {
		if *norm.MaxRunningInstances < 0 || *norm.MaxRunningInstances > 10000 {
			return DynamicOverrides{}, Config{}, errors.New("maxRunningInstances must be between 0 (unlimited) and 10000")
		}
		merged.MaxRunningInstances = *norm.MaxRunningInstances
	}
	if norm.MaxImportArchiveBytes != nil {
		const minImport = 1 * 1024 * 1024
		if *norm.MaxImportArchiveBytes < minImport {
			return DynamicOverrides{}, Config{}, errors.New("maxImportArchiveBytes must be at least 1 MiB")
		}
		merged.MaxImportArchiveBytes = *norm.MaxImportArchiveBytes
	}

	if norm.OutboundHTTPProxy != nil {
		v := strings.TrimSpace(*norm.OutboundHTTPProxy)
		if v != "" {
			u, err := url.Parse(v)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
				return DynamicOverrides{}, Config{}, fmt.Errorf("outboundHttpProxy must be empty or a valid http/https/socks5 URL")
			}
		}
		*norm.OutboundHTTPProxy = v
		merged.OutboundHTTPProxy = v
	}
	if norm.ContainerImage != nil {
		v := strings.TrimSpace(*norm.ContainerImage)
		if v == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("containerImage must be a non-empty OCI image reference without leading '-' or whitespace")
		}
		*norm.ContainerImage = v
		merged.ContainerImage = v
	}
	if norm.CubeSandboxTemplateID != nil {
		v := strings.TrimSpace(*norm.CubeSandboxTemplateID)
		if strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("cubeSandboxTemplateId must not start with '-' or contain whitespace")
		}
		if merged.Driver == "cubesandbox" && v == "" {
			return DynamicOverrides{}, Config{}, errors.New("cubeSandboxTemplateId must be non-empty when using cubesandbox driver")
		}
		*norm.CubeSandboxTemplateID = v
		merged.CubeSandboxTemplateID = v
	}
	if norm.LLMProxyContainerHost != nil {
		v := strings.TrimSpace(*norm.LLMProxyContainerHost)
		if v == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t\r\n/:") {
			return DynamicOverrides{}, Config{}, errors.New("llmProxyContainerHost must be a valid hostname without leading '-', scheme, or port")
		}
		*norm.LLMProxyContainerHost = v
		merged.LLMProxyContainerHost = v
	}

	if norm.AllowSelfRegistration != nil {
		merged.AllowSelfRegistration = *norm.AllowSelfRegistration
	}
	if norm.WorkspaceShellEnabled != nil {
		merged.WorkspaceShellEnabled = *norm.WorkspaceShellEnabled
	}
	if norm.AllowUserLogs != nil {
		merged.AllowUserLogs = *norm.AllowUserLogs
	}
	if norm.SessionTTL != nil {
		d, s, err := parsePositiveDuration("sessionTtl", *norm.SessionTTL, 5*time.Minute)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.SessionTTL = s
		merged.SessionTTL = d
	}
	if norm.RememberSessionTTL != nil {
		d, s, err := parsePositiveDuration("rememberSessionTtl", *norm.RememberSessionTTL, 5*time.Minute)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*norm.RememberSessionTTL = s
		merged.RememberSessionTTL = d
	}
	if merged.RememberSessionTTL < merged.SessionTTL {
		return DynamicOverrides{}, Config{}, errors.New("rememberSessionTtl must be >= sessionTtl")
	}
	if norm.OIDCIssuer != nil {
		v := strings.TrimSpace(*norm.OIDCIssuer)
		if strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("oidcIssuer must not contain whitespace")
		}
		*norm.OIDCIssuer = v
		merged.OIDCIssuer = v
	}
	if norm.OIDCJWKSURL != nil {
		v := strings.TrimSpace(*norm.OIDCJWKSURL)
		if v != "" {
			u, err := url.Parse(v)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return DynamicOverrides{}, Config{}, errors.New("oidcJwksUrl must be empty or a valid http:// or https:// URL")
			}
		}
		*norm.OIDCJWKSURL = v
		merged.OIDCJWKSURL = v
	}
	if norm.UpstreamLLMBaseURL != nil {
		v := strings.TrimRight(strings.TrimSpace(*norm.UpstreamLLMBaseURL), "/")
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return DynamicOverrides{}, Config{}, errors.New("upstreamLlmBaseUrl must be a valid http:// or https:// URL")
		}
		*norm.UpstreamLLMBaseURL = v
		merged.UpstreamLLMBaseURL = v
	}
	if norm.MasterDeepSeekAPIKey != nil {
		v := strings.TrimSpace(*norm.MasterDeepSeekAPIKey)
		*norm.MasterDeepSeekAPIKey = v
		merged.MasterDeepSeekAPIKey = v
	}

	return norm, merged, nil
}

// OverriddenMap reports which dynamic config keys are currently overridden.
func (o DynamicOverrides) OverriddenMap() map[string]bool {
	return map[string]bool{
		"idleTimeout":           o.IdleTimeout != nil,
		"idleCheckInterval":     o.IdleCheckInterval != nil,
		"scheduleWakeLead":      o.ScheduleWakeLead != nil,
		"scheduleMinAwake":      o.ScheduleMinAwake != nil,
		"bootTimeout":           o.BootTimeout != nil,
		"wakeHoldTimeout":       o.WakeHoldTimeout != nil,
		"stopGracePeriod":       o.StopGracePeriod != nil,
		"defaultCpuMilli":        o.DefaultCPUMilli != nil,
		"defaultMemoryBytes":     o.DefaultMemoryBytes != nil,
		"nodeMaxOldSpacePercent": o.NodeMaxOldSpacePercent != nil,
		"defaultDiskQuotaBytes":  o.DefaultDiskQuotaBytes != nil,
		"defaultLlmTokenQuota":   o.DefaultLLMTokenQuota != nil,
		"maxRunningInstances":    o.MaxRunningInstances != nil,
		"maxImportArchiveBytes":  o.MaxImportArchiveBytes != nil,
		"outboundHttpProxy":      o.OutboundHTTPProxy != nil,
		"containerImage":         o.ContainerImage != nil,
		"cubeSandboxTemplateId":  o.CubeSandboxTemplateID != nil,
		"llmProxyContainerHost":  o.LLMProxyContainerHost != nil,
		"allowSelfRegistration": o.AllowSelfRegistration != nil,
		"workspaceShellEnabled": o.WorkspaceShellEnabled != nil,
		"allowUserLogs":         o.AllowUserLogs != nil,
		"sessionTtl":            o.SessionTTL != nil,
		"rememberSessionTtl":    o.RememberSessionTTL != nil,
		"oidcIssuer":            o.OIDCIssuer != nil,
		"oidcJwksUrl":           o.OIDCJWKSURL != nil,
		"upstreamLlmBaseUrl":    o.UpstreamLLMBaseURL != nil,
		"masterDeepSeekApiKey":  o.MasterDeepSeekAPIKey != nil,
	}
}

// Count returns how many dynamic fields are currently overridden.
func (o DynamicOverrides) Count() int {
	n := 0
	for _, v := range o.OverriddenMap() {
		if v {
			n++
		}
	}
	return n
}

// Clone returns a deep copy of DynamicOverrides so callers cannot mutate internal pointers.
func (o DynamicOverrides) Clone() DynamicOverrides {
	return DynamicOverrides{
		IdleTimeout:           cloneStrPtr(o.IdleTimeout),
		IdleCheckInterval:     cloneStrPtr(o.IdleCheckInterval),
		ScheduleWakeLead:      cloneStrPtr(o.ScheduleWakeLead),
		ScheduleMinAwake:      cloneStrPtr(o.ScheduleMinAwake),
		BootTimeout:           cloneStrPtr(o.BootTimeout),
		WakeHoldTimeout:       cloneStrPtr(o.WakeHoldTimeout),
		StopGracePeriod:       cloneStrPtr(o.StopGracePeriod),
		DefaultCPUMilli:        cloneIntPtr(o.DefaultCPUMilli),
		DefaultMemoryBytes:     cloneInt64Ptr(o.DefaultMemoryBytes),
		NodeMaxOldSpacePercent: cloneIntPtr(o.NodeMaxOldSpacePercent),
		DefaultDiskQuotaBytes:  cloneInt64Ptr(o.DefaultDiskQuotaBytes),
		DefaultLLMTokenQuota:   cloneInt64Ptr(o.DefaultLLMTokenQuota),
		MaxRunningInstances:    cloneIntPtr(o.MaxRunningInstances),
		MaxImportArchiveBytes:  cloneInt64Ptr(o.MaxImportArchiveBytes),
		OutboundHTTPProxy:      cloneStrPtr(o.OutboundHTTPProxy),
		ContainerImage:         cloneStrPtr(o.ContainerImage),
		CubeSandboxTemplateID:  cloneStrPtr(o.CubeSandboxTemplateID),
		LLMProxyContainerHost:  cloneStrPtr(o.LLMProxyContainerHost),
		AllowSelfRegistration: cloneBoolPtr(o.AllowSelfRegistration),
		WorkspaceShellEnabled: cloneBoolPtr(o.WorkspaceShellEnabled),
		AllowUserLogs:         cloneBoolPtr(o.AllowUserLogs),
		SessionTTL:            cloneStrPtr(o.SessionTTL),
		RememberSessionTTL:    cloneStrPtr(o.RememberSessionTTL),
		OIDCIssuer:            cloneStrPtr(o.OIDCIssuer),
		OIDCJWKSURL:           cloneStrPtr(o.OIDCJWKSURL),
		UpstreamLLMBaseURL:    cloneStrPtr(o.UpstreamLLMBaseURL),
		MasterDeepSeekAPIKey:  cloneStrPtr(o.MasterDeepSeekAPIKey),
	}
}

// ClearField clears one named override field back to nil (inherit startup default).
// Returns false if the field name is unknown.
func (o *DynamicOverrides) ClearField(name string) bool {
	switch name {
	case "idleTimeout":
		o.IdleTimeout = nil
	case "idleCheckInterval":
		o.IdleCheckInterval = nil
	case "scheduleWakeLead":
		o.ScheduleWakeLead = nil
	case "scheduleMinAwake":
		o.ScheduleMinAwake = nil
	case "bootTimeout":
		o.BootTimeout = nil
	case "wakeHoldTimeout":
		o.WakeHoldTimeout = nil
	case "stopGracePeriod":
		o.StopGracePeriod = nil
	case "defaultCpuMilli":
		o.DefaultCPUMilli = nil
	case "defaultMemoryBytes":
		o.DefaultMemoryBytes = nil
	case "nodeMaxOldSpacePercent":
		o.NodeMaxOldSpacePercent = nil
	case "defaultDiskQuotaBytes":
		o.DefaultDiskQuotaBytes = nil
	case "defaultLlmTokenQuota":
		o.DefaultLLMTokenQuota = nil
	case "maxRunningInstances":
		o.MaxRunningInstances = nil
	case "maxImportArchiveBytes":
		o.MaxImportArchiveBytes = nil
	case "outboundHttpProxy":
		o.OutboundHTTPProxy = nil
	case "containerImage":
		o.ContainerImage = nil
	case "cubeSandboxTemplateId":
		o.CubeSandboxTemplateID = nil
	case "llmProxyContainerHost":
		o.LLMProxyContainerHost = nil
	case "allowSelfRegistration":
		o.AllowSelfRegistration = nil
	case "workspaceShellEnabled":
		o.WorkspaceShellEnabled = nil
	case "allowUserLogs":
		o.AllowUserLogs = nil
	case "sessionTtl":
		o.SessionTTL = nil
	case "rememberSessionTtl":
		o.RememberSessionTTL = nil
	case "oidcIssuer":
		o.OIDCIssuer = nil
	case "oidcJwksUrl":
		o.OIDCJWKSURL = nil
	case "upstreamLlmBaseUrl":
		o.UpstreamLLMBaseURL = nil
	case "masterDeepSeekApiKey":
		o.MasterDeepSeekAPIKey = nil
	default:
		return false
	}
	return true
}

// FormatDuration returns a compact Go duration string (e.g. "20m", "1h", "15s") for display and JSON output.
func FormatDuration(d time.Duration) string {
	if d <= 0 {
		return d.String()
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int64(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int64(d/time.Minute))
	}
	if d%time.Second == 0 {
		return fmt.Sprintf("%ds", int64(d/time.Second))
	}
	return d.String()
}

func parsePositiveDuration(field, raw string, minVal time.Duration) (time.Duration, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, "", fmt.Errorf("%s must be a valid Go duration (e.g. 20m, 15s)", field)
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, "", fmt.Errorf("%s invalid duration %q: %w", field, trimmed, err)
	}
	if d < minVal {
		return 0, "", fmt.Errorf("%s must be at least %s", field, FormatDuration(minVal))
	}
	return d, FormatDuration(d), nil
}

func writeOverridesAtomic(path string, overrides DynamicOverrides) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create data dir: %w", err)
	}
	encoded, err := json.MarshalIndent(overrides, "", "  ")
	if err != nil {
		return fmt.Errorf("config: encode runtime overrides: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(dir, ".runtime-config-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("config: replace %s: %w", RuntimeConfigFilename, err)
	}
	_ = os.Chmod(path, 0o600)
	success = true
	return nil
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// stripDeprecatedOverrideKeys removes legacy allowDevLogin from a single JSON object while
// leaving malformed JSON or trailing tokens intact for the strict decoder to reject.
func stripDeprecatedOverrideKeys(raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return raw
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return raw
	}
	if _, hasLegacy := obj["allowDevLogin"]; !hasLegacy {
		return raw
	}
	delete(obj, "allowDevLogin")
	cleaned, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return cleaned
}
