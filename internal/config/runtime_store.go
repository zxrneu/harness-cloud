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
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// RuntimeConfigFilename is the host-editable dynamic override JSON file inside DataDir.
const RuntimeConfigFilename = "runtime-config.json"

// DynamicOverrides holds optional runtime overrides persisted to <DataDir>/runtime-config.json.
// Nil pointer fields inherit the immutable startup CLI/environment baseline.
type DynamicOverrides struct {
	IdleTimeout                *string `json:"idleTimeout,omitempty"`
	IdleCheckInterval          *string `json:"idleCheckInterval,omitempty"`
	ScheduleWakeLead           *string `json:"scheduleWakeLead,omitempty"`
	ScheduleMinAwake           *string `json:"scheduleMinAwake,omitempty"`
	BootTimeout                *string `json:"bootTimeout,omitempty"`
	WakeHoldTimeout            *string `json:"wakeHoldTimeout,omitempty"`
	StopGracePeriod            *string `json:"stopGracePeriod,omitempty"`
	DefaultCPUMilli            *int    `json:"defaultCpuMilli,omitempty"`
	DefaultMemoryBytes         *int64  `json:"defaultMemoryBytes,omitempty"`
	NodeMaxOldSpacePercent     *int    `json:"nodeMaxOldSpacePercent,omitempty"`
	DefaultDiskQuotaBytes      *int64  `json:"defaultDiskQuotaBytes,omitempty"`
	DefaultLLMTokenQuota       *int64  `json:"defaultLlmTokenQuota,omitempty"`
	MaxRunningInstances        *int    `json:"maxRunningInstances,omitempty"`
	MaxImportArchiveBytes      *int64  `json:"maxImportArchiveBytes,omitempty"`
	OutboundHTTPProxy          *string `json:"outboundHttpProxy,omitempty"`
	ContainerImage             *string `json:"containerImage,omitempty"`
	PiEnabled                  *bool   `json:"piEnabled,omitempty"`
	PiRoamSharingEnabled       *bool   `json:"piRoamSharingEnabled,omitempty"`
	PiContainerImage           *string `json:"piContainerImage,omitempty"`
	SuperAgentEnabled          *bool   `json:"superAgentEnabled,omitempty"`
	SuperAgentContainerImage   *string `json:"superAgentContainerImage,omitempty"`
	SuperAgentCPUMilli         *int    `json:"superAgentCpuMilli,omitempty"`
	SuperAgentMemoryBytes      *int64  `json:"superAgentMemoryBytes,omitempty"`
	SuperAgentMaxKeepAlive     *int    `json:"superAgentMaxKeepAlive,omitempty"`
	SuperAgentWebhookMinAwake  *string `json:"superAgentWebhookMinAwake,omitempty"`
	DefaultWorkspace           *string `json:"defaultWorkspace,omitempty"`
	CubeSandboxTemplateID      *string `json:"cubeSandboxTemplateId,omitempty"`
	LLMProxyContainerHost      *string `json:"llmProxyContainerHost,omitempty"`
	LLMProxyAllowAllPaths      *bool   `json:"llmProxyAllowAllPaths,omitempty"`
	AllowSelfRegistration      *bool   `json:"allowSelfRegistration,omitempty"`
	WorkspaceShellEnabled      *bool   `json:"workspaceShellEnabled,omitempty"`
	AllowUserLogs              *bool   `json:"allowUserLogs,omitempty"`
	PreviewBaseDomain          *string `json:"previewBaseDomain,omitempty"`
	PreviewPathFallbackEnabled *bool   `json:"previewPathFallbackEnabled,omitempty"`
	PreviewSharingEnabled      *bool   `json:"previewSharingEnabled,omitempty"`
	MaxWorkspaceUploadBytes    *int64  `json:"maxWorkspaceUploadBytes,omitempty"`
	SessionTTL                 *string `json:"sessionTtl,omitempty"`
	RememberSessionTTL         *string `json:"rememberSessionTtl,omitempty"`
	OIDCIssuer                 *string `json:"oidcIssuer,omitempty"`
	OIDCJWKSURL                *string `json:"oidcJwksUrl,omitempty"`
	OIDCAudience               *string `json:"oidcAudience,omitempty"`
	UpstreamLLMBaseURL         *string `json:"upstreamLlmBaseUrl,omitempty"`
	MasterDeepSeekAPIKey       *string `json:"masterDeepSeekApiKey,omitempty"`
}

type overrideFieldKind uint8

const (
	overrideString overrideFieldKind = iota + 1
	overrideDuration
	overrideInt
	overrideInt64
	overrideBool
)

type overrideFieldMeta struct {
	key       string
	index     int
	kind      overrideFieldKind
	typeLabel string
}

var (
	stringPtrType = reflect.TypeOf((*string)(nil))
	intPtrType    = reflect.TypeOf((*int)(nil))
	int64PtrType  = reflect.TypeOf((*int64)(nil))
	boolPtrType   = reflect.TypeOf((*bool)(nil))

	durationOverrideKeys = map[string]bool{
		"idleTimeout":               true,
		"idleCheckInterval":         true,
		"scheduleWakeLead":          true,
		"scheduleMinAwake":          true,
		"bootTimeout":               true,
		"wakeHoldTimeout":           true,
		"stopGracePeriod":           true,
		"superAgentWebhookMinAwake": true,
		"sessionTtl":                true,
		"rememberSessionTtl":        true,
	}

	overrideFields     []overrideFieldMeta
	overrideFieldByKey map[string]overrideFieldMeta
)

func init() {
	t := reflect.TypeOf(DynamicOverrides{})
	overrideFields = make([]overrideFieldMeta, 0, t.NumField())
	overrideFieldByKey = make(map[string]overrideFieldMeta, t.NumField())

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			panic(fmt.Sprintf("config: DynamicOverrides field %q must be exported", f.Name))
		}
		key, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if key == "" || key == "-" {
			panic(fmt.Sprintf("config: DynamicOverrides field %q missing json tag", f.Name))
		}
		if _, dup := overrideFieldByKey[key]; dup {
			panic(fmt.Sprintf("config: duplicate DynamicOverrides json key %q", key))
		}

		var kind overrideFieldKind
		var label string
		switch f.Type {
		case stringPtrType:
			if durationOverrideKeys[key] {
				kind = overrideDuration
				label = "a duration string"
			} else {
				kind = overrideString
				label = "a string"
			}
		case intPtrType:
			kind = overrideInt
			label = "an integer"
		case int64PtrType:
			kind = overrideInt64
			label = "an integer"
		case boolPtrType:
			kind = overrideBool
			label = "a boolean"
		default:
			panic(fmt.Sprintf("config: DynamicOverrides field %q has unsupported type %s", f.Name, f.Type))
		}

		meta := overrideFieldMeta{
			key:       key,
			index:     i,
			kind:      kind,
			typeLabel: label,
		}
		overrideFields = append(overrideFields, meta)
		overrideFieldByKey[key] = meta
	}

	for key := range durationOverrideKeys {
		meta, ok := overrideFieldByKey[key]
		if !ok || meta.kind != overrideDuration {
			panic(fmt.Sprintf("config: durationOverrideKeys entry %q does not match a *string field on DynamicOverrides", key))
		}
	}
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
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		var rawObj map[string]json.RawMessage
		if err := dec.Decode(&rawObj); err != nil {
			return before, RuntimeSnapshot{}, fmt.Errorf("config: parse %s: %w", RuntimeConfigFilename, err)
		}
		if rawObj == nil {
			return before, RuntimeSnapshot{}, fmt.Errorf("config: parse %s: root JSON value must be an object", RuntimeConfigFilename)
		}
		// Reject trailing garbage after the root JSON object.
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			return before, RuntimeSnapshot{}, fmt.Errorf("config: unexpected trailing content in %s", RuntimeConfigFilename)
		}
		// Gracefully ignore deprecated allowDevLogin key from older runtime-config.json files.
		delete(rawObj, "allowDevLogin")
		for k, v := range rawObj {
			if err := parsed.SetFieldJSON(k, v); err != nil {
				return before, RuntimeSnapshot{}, fmt.Errorf("config: parse %s: %w", RuntimeConfigFilename, err)
			}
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

	durationSpecs := []struct {
		name string
		min  time.Duration
		src  *string
		dst  *time.Duration
	}{
		{"idleTimeout", time.Second, norm.IdleTimeout, &merged.IdleTimeout},
		{"idleCheckInterval", time.Second, norm.IdleCheckInterval, &merged.IdleCheckInterval},
		{"scheduleWakeLead", time.Second, norm.ScheduleWakeLead, &merged.ScheduleWakeLead},
		{"scheduleMinAwake", time.Second, norm.ScheduleMinAwake, &merged.ScheduleMinAwake},
		{"bootTimeout", time.Second, norm.BootTimeout, &merged.BootTimeout},
		{"wakeHoldTimeout", time.Second, norm.WakeHoldTimeout, &merged.WakeHoldTimeout},
		{"stopGracePeriod", time.Second, norm.StopGracePeriod, &merged.StopGracePeriod},
		{"superAgentWebhookMinAwake", 10 * time.Second, norm.SuperAgentWebhookMinAwake, &merged.SuperAgentWebhookMinAwake},
		{"sessionTtl", 5 * time.Minute, norm.SessionTTL, &merged.SessionTTL},
		{"rememberSessionTtl", 5 * time.Minute, norm.RememberSessionTTL, &merged.RememberSessionTTL},
	}
	for _, spec := range durationSpecs {
		if spec.src == nil {
			continue
		}
		d, canonical, err := parsePositiveDuration(spec.name, *spec.src, spec.min)
		if err != nil {
			return DynamicOverrides{}, Config{}, err
		}
		*spec.src = canonical
		*spec.dst = d
	}
	if merged.RememberSessionTTL < merged.SessionTTL {
		return DynamicOverrides{}, Config{}, errors.New("rememberSessionTtl must be >= sessionTtl")
	}

	if err := applyRange(norm.DefaultCPUMilli, &merged.DefaultCPUMilli, 100, 256000, "defaultCpuMilli must be between 100 and 256000 (0.1–256 vCPU)"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if err := applyMin(norm.DefaultMemoryBytes, &merged.DefaultMemoryBytes, 64*1024*1024, "defaultMemoryBytes must be at least 64 MiB"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if norm.NodeMaxOldSpacePercent != nil {
		pct := *norm.NodeMaxOldSpacePercent
		if pct != 0 && (pct < 10 || pct > 90) {
			return DynamicOverrides{}, Config{}, errors.New("nodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90")
		}
		merged.NodeMaxOldSpacePercent = pct
	}
	if err := applyMin(norm.DefaultDiskQuotaBytes, &merged.DefaultDiskQuotaBytes, 0, "defaultDiskQuotaBytes must be >= 0"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if err := applyMin(norm.DefaultLLMTokenQuota, &merged.DefaultLLMTokenQuota, 0, "defaultLlmTokenQuota must be >= 0"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if err := applyRange(norm.MaxRunningInstances, &merged.MaxRunningInstances, 0, 10000, "maxRunningInstances must be between 0 (unlimited) and 10000"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if err := applyMin(norm.MaxImportArchiveBytes, &merged.MaxImportArchiveBytes, 1*1024*1024, "maxImportArchiveBytes must be at least 1 MiB"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}

	if err := applyURL(norm.OutboundHTTPProxy, &merged.OutboundHTTPProxy, true, false, []string{"http", "https", "socks5", "socks5h"}, "outboundHttpProxy must be empty or a valid http/https/socks5 URL"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if norm.ContainerImage != nil {
		v := strings.TrimSpace(*norm.ContainerImage)
		if v == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("containerImage must be a non-empty OCI image reference without leading '-' or whitespace")
		}
		*norm.ContainerImage = v
		merged.ContainerImage = v
	}
	applyBool(norm.PiEnabled, &merged.PiEnabled)
	applyBool(norm.PiRoamSharingEnabled, &merged.PiRoamSharingEnabled)
	if norm.PiContainerImage != nil {
		v := strings.TrimSpace(*norm.PiContainerImage)
		if v == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("piContainerImage must be a non-empty OCI image reference without leading '-' or whitespace")
		}
		*norm.PiContainerImage = v
		merged.PiContainerImage = v
	}
	applyBool(norm.SuperAgentEnabled, &merged.SuperAgentEnabled)
	if norm.SuperAgentContainerImage != nil {
		v := strings.TrimSpace(*norm.SuperAgentContainerImage)
		if v == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("superAgentContainerImage must be a non-empty OCI image reference without leading '-' or whitespace")
		}
		*norm.SuperAgentContainerImage = v
		merged.SuperAgentContainerImage = v
	}
	if norm.SuperAgentCPUMilli != nil {
		v := *norm.SuperAgentCPUMilli
		if v != 0 && (v < 100 || v > 256000) {
			return DynamicOverrides{}, Config{}, errors.New("superAgentCpuMilli must be 0 (inherit) or between 100 and 256000 (0.1–256 vCPU)")
		}
		merged.SuperAgentCPUMilli = v
	}
	if norm.SuperAgentMemoryBytes != nil {
		v := *norm.SuperAgentMemoryBytes
		if v != 0 && v < 64*1024*1024 {
			return DynamicOverrides{}, Config{}, errors.New("superAgentMemoryBytes must be 0 (inherit) or at least 64 MiB")
		}
		merged.SuperAgentMemoryBytes = v
	}
	if err := applyRange(norm.SuperAgentMaxKeepAlive, &merged.SuperAgentMaxKeepAlive, 0, 10000, "superAgentMaxKeepAlive must be between 0 (unlimited) and 10000"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if norm.DefaultWorkspace != nil {
		v := strings.ToLower(strings.TrimSpace(*norm.DefaultWorkspace))
		if v != "dsh" && v != "pi-web" && v != "pi-roam" && v != "superagent" {
			return DynamicOverrides{}, Config{}, errors.New("defaultWorkspace must be one of dsh, pi-web, pi-roam, or superagent")
		}
		*norm.DefaultWorkspace = v
		merged.DefaultWorkspace = v
	}
	if merged.DefaultWorkspace == "pi-web" || merged.DefaultWorkspace == "pi-roam" {
		if !merged.PiEnabled {
			return DynamicOverrides{}, Config{}, errors.New("defaultWorkspace requires piEnabled=true when set to pi-web or pi-roam")
		}
		if merged.Driver != "podman" {
			return DynamicOverrides{}, Config{}, errors.New("defaultWorkspace requires driver=podman when set to pi-web or pi-roam")
		}
	}
	if merged.DefaultWorkspace == "superagent" {
		if !merged.SuperAgentEnabled {
			return DynamicOverrides{}, Config{}, errors.New("defaultWorkspace requires superAgentEnabled=true when set to superagent")
		}
		if merged.Driver != "podman" && merged.Driver != "local" {
			return DynamicOverrides{}, Config{}, errors.New("defaultWorkspace requires driver=podman or local when set to superagent")
		}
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
	applyBool(norm.LLMProxyAllowAllPaths, &merged.LLMProxyAllowAllPaths)

	applyBool(norm.AllowSelfRegistration, &merged.AllowSelfRegistration)
	applyBool(norm.WorkspaceShellEnabled, &merged.WorkspaceShellEnabled)
	applyBool(norm.AllowUserLogs, &merged.AllowUserLogs)
	if norm.PreviewBaseDomain != nil {
		v, err := NormalizePreviewBaseDomain(*norm.PreviewBaseDomain)
		if err != nil {
			return DynamicOverrides{}, Config{}, fmt.Errorf("previewBaseDomain: %w", err)
		}
		*norm.PreviewBaseDomain = v
		merged.PreviewBaseDomain = v
	}
	applyBool(norm.PreviewPathFallbackEnabled, &merged.PreviewPathFallbackEnabled)
	applyBool(norm.PreviewSharingEnabled, &merged.PreviewSharingEnabled)
	if err := applyRange(norm.MaxWorkspaceUploadBytes, &merged.MaxWorkspaceUploadBytes, 1*1024*1024, 2*1024*1024*1024, "maxWorkspaceUploadBytes must be between 1 MiB and 2 GiB"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}

	if norm.OIDCIssuer != nil {
		v := strings.TrimSpace(*norm.OIDCIssuer)
		if strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("oidcIssuer must not contain whitespace")
		}
		*norm.OIDCIssuer = v
		merged.OIDCIssuer = v
	}
	if err := applyURL(norm.OIDCJWKSURL, &merged.OIDCJWKSURL, true, false, []string{"http", "https"}, "oidcJwksUrl must be empty or a valid http:// or https:// URL"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if norm.OIDCAudience != nil {
		v := strings.TrimSpace(*norm.OIDCAudience)
		if strings.ContainsAny(v, " \t\r\n") {
			return DynamicOverrides{}, Config{}, errors.New("oidcAudience must not contain whitespace")
		}
		*norm.OIDCAudience = v
		merged.OIDCAudience = v
	}
	if err := applyURL(norm.UpstreamLLMBaseURL, &merged.UpstreamLLMBaseURL, false, true, []string{"http", "https"}, "upstreamLlmBaseUrl must be a valid http:// or https:// URL"); err != nil {
		return DynamicOverrides{}, Config{}, err
	}
	if norm.MasterDeepSeekAPIKey != nil {
		v := strings.TrimSpace(*norm.MasterDeepSeekAPIKey)
		*norm.MasterDeepSeekAPIKey = v
		merged.MasterDeepSeekAPIKey = v
	}

	return norm, merged, nil
}

func applyRange[T ~int | ~int64](src *T, dst *T, min, max T, errMsg string) error {
	if src == nil {
		return nil
	}
	if *src < min || *src > max {
		return errors.New(errMsg)
	}
	*dst = *src
	return nil
}

func applyMin[T ~int | ~int64](src *T, dst *T, min T, errMsg string) error {
	if src == nil {
		return nil
	}
	if *src < min {
		return errors.New(errMsg)
	}
	*dst = *src
	return nil
}

func applyURL(src *string, dst *string, allowEmpty, trimTrailingSlash bool, schemes []string, errMsg string) error {
	if src == nil {
		return nil
	}
	v := strings.TrimSpace(*src)
	if trimTrailingSlash {
		v = strings.TrimRight(v, "/")
	}
	if v != "" || !allowEmpty {
		u, err := url.Parse(v)
		if err != nil || u.Hostname() == "" || !slices.Contains(schemes, u.Scheme) {
			return errors.New(errMsg)
		}
	}
	*src = v
	*dst = v
	return nil
}

func applyBool(src *bool, dst *bool) {
	if src != nil {
		*dst = *src
	}
}

// OverriddenMap reports which dynamic config keys are currently overridden.
func (o DynamicOverrides) OverriddenMap() map[string]bool {
	v := reflect.ValueOf(o)
	out := make(map[string]bool, len(overrideFields))
	for _, f := range overrideFields {
		out[f.key] = !v.Field(f.index).IsNil()
	}
	return out
}

// Count returns how many dynamic fields are currently overridden.
func (o DynamicOverrides) Count() int {
	v := reflect.ValueOf(o)
	n := 0
	for _, f := range overrideFields {
		if !v.Field(f.index).IsNil() {
			n++
		}
	}
	return n
}

// Clone returns a deep copy of DynamicOverrides so callers cannot mutate internal pointers.
func (o DynamicOverrides) Clone() DynamicOverrides {
	src := reflect.ValueOf(o)
	var out DynamicOverrides
	dst := reflect.ValueOf(&out).Elem()
	for _, f := range overrideFields {
		sf := src.Field(f.index)
		if sf.IsNil() {
			continue
		}
		df := dst.Field(f.index)
		switch f.kind {
		case overrideString, overrideDuration:
			df.Set(reflect.ValueOf(clonePtr(sf.Interface().(*string))))
		case overrideInt:
			df.Set(reflect.ValueOf(clonePtr(sf.Interface().(*int))))
		case overrideInt64:
			df.Set(reflect.ValueOf(clonePtr(sf.Interface().(*int64))))
		case overrideBool:
			df.Set(reflect.ValueOf(clonePtr(sf.Interface().(*bool))))
		}
	}
	return out
}

// ClearField clears one named override field back to nil (inherit startup default).
// Returns false if the field name is unknown.
func (o *DynamicOverrides) ClearField(name string) bool {
	if o == nil {
		return false
	}
	meta, ok := overrideFieldByKey[name]
	if !ok {
		return false
	}
	field := reflect.ValueOf(o).Elem().Field(meta.index)
	field.Set(reflect.Zero(field.Type()))
	return true
}

// SetFieldJSON decodes a single JSON value into the named dynamic override field.
// A JSON null value clears the override back to nil (inheriting the startup baseline).
func (o *DynamicOverrides) SetFieldJSON(name string, raw []byte) error {
	if o == nil {
		return errors.New("dynamic overrides target is nil")
	}
	meta, ok := overrideFieldByKey[name]
	if !ok {
		return fmt.Errorf("unknown dynamic config field %q", name)
	}
	trimmed := bytes.TrimSpace(raw)
	field := reflect.ValueOf(o).Elem().Field(meta.index)
	if bytes.Equal(trimmed, []byte("null")) {
		field.Set(reflect.Zero(field.Type()))
		return nil
	}

	var ptr any
	var err error
	switch meta.kind {
	case overrideString, overrideDuration:
		ptr, err = unmarshalOverridePtr[string](trimmed, meta.key, meta.typeLabel)
	case overrideInt:
		ptr, err = unmarshalOverridePtr[int](trimmed, meta.key, meta.typeLabel)
	case overrideInt64:
		ptr, err = unmarshalOverridePtr[int64](trimmed, meta.key, meta.typeLabel)
	case overrideBool:
		ptr, err = unmarshalOverridePtr[bool](trimmed, meta.key, meta.typeLabel)
	}
	if err != nil {
		return err
	}
	field.Set(reflect.ValueOf(ptr))
	return nil
}

func unmarshalOverridePtr[T any](raw []byte, field, label string) (*T, error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%s must be %s", field, label)
	}
	return &v, nil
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
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	success = true
	return nil
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
