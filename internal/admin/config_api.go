package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/httputil"
)

// StaticConfigView exposes read-only startup and node metadata (secrets strictly redacted).
type StaticConfigView struct {
	NodeID                string `json:"nodeId"`
	Driver                string `json:"driver"`
	ListenAddr            string `json:"listenAddr"`
	LLMProxyListenAddr    string `json:"llmProxyListenAddr"`
	PublicBaseURL         string `json:"publicBaseUrl"`
	IsPublicHTTPS         bool   `json:"isPublicHttps"`
	DataDir               string `json:"dataDir"`
	HostDataDir           string `json:"hostDataDir"`
	ContainerNetwork      string `json:"containerNetwork"`
	PodmanBinary          string `json:"podmanBinary"`
	CloudRoot             string `json:"cloudRoot"`
	DevRepoMount          string `json:"devRepoMount"`
	FirecrackerKernelPath string `json:"firecrackerKernelPath"`
	FirecrackerRootfsPath string `json:"firecrackerRootfsPath"`
	FirecrackerJailerPath string `json:"firecrackerJailerPath"`
	FirecrackerEnableSnap bool   `json:"firecrackerEnableSnap"`
	CubeSandboxAPIURL     string `json:"cubeSandboxApiUrl"`
	CubeSandboxProxyURL   string `json:"cubeSandboxProxyUrl"`
	CubeSandboxDomain     string `json:"cubeSandboxDomain"`
	CubeSandboxCACertPath string `json:"cubeSandboxCaCertPath"`
	CubeSandboxTimeout    string `json:"cubeSandboxTimeout"`
	HasCubeSandboxAPIKey  bool   `json:"hasCubeSandboxApiKey"`
	AdminUsername         string `json:"adminUsername"`
	HasAdminPassword      bool   `json:"hasAdminPassword"`
	HasAdminToken         bool   `json:"hasAdminToken"`
	HasAuthSigningSecret  bool   `json:"hasAuthSigningSecret"`
}

// DynamicConfigView exposes all 27 hot-reloadable fields with MasterDeepSeekAPIKey redacted.
type DynamicConfigView struct {
	IdleTimeout                 string `json:"idleTimeout"`
	IdleCheckInterval           string `json:"idleCheckInterval"`
	ScheduleWakeLead            string `json:"scheduleWakeLead"`
	ScheduleMinAwake            string `json:"scheduleMinAwake"`
	BootTimeout                 string `json:"bootTimeout"`
	WakeHoldTimeout             string `json:"wakeHoldTimeout"`
	StopGracePeriod             string `json:"stopGracePeriod"`
	DefaultCPUMilli             int    `json:"defaultCpuMilli"`
	DefaultMemoryBytes          int64  `json:"defaultMemoryBytes"`
	NodeMaxOldSpacePercent      int    `json:"nodeMaxOldSpacePercent"`
	DefaultDiskQuotaBytes       int64  `json:"defaultDiskQuotaBytes"`
	DefaultLLMTokenQuota        int64  `json:"defaultLlmTokenQuota"`
	MaxRunningInstances         int    `json:"maxRunningInstances"`
	MaxImportArchiveBytes       int64  `json:"maxImportArchiveBytes"`
	OutboundHTTPProxy           string `json:"outboundHttpProxy"`
	ContainerImage              string `json:"containerImage"`
	CubeSandboxTemplateID       string `json:"cubeSandboxTemplateId"`
	LLMProxyContainerHost       string `json:"llmProxyContainerHost"`
	AllowSelfRegistration       bool   `json:"allowSelfRegistration"`
	WorkspaceShellEnabled       bool   `json:"workspaceShellEnabled"`
	AllowUserLogs               bool   `json:"allowUserLogs"`
	SessionTTL                  string `json:"sessionTtl"`
	RememberSessionTTL          string `json:"rememberSessionTtl"`
	OIDCIssuer                  string `json:"oidcIssuer"`
	OIDCJWKSURL                 string `json:"oidcJwksUrl"`
	UpstreamLLMBaseURL          string `json:"upstreamLlmBaseUrl"`
	HasMasterDeepSeekAPIKey     bool   `json:"hasMasterDeepSeekApiKey"`
	MasterDeepSeekAPIKeyPreview string `json:"masterDeepSeekApiKeyPreview,omitempty"`
}

// AdminConfigResponse is returned by GET/PUT /cloud-api/v1/admin/config and /reload, /reset.
type AdminConfigResponse struct {
	FilePath                string            `json:"filePath"`
	FileExists              bool              `json:"fileExists"`
	UpdatedAt               *time.Time        `json:"updatedAt,omitempty"`
	RunningInstances        int               `json:"runningInstances"`
	Static                  StaticConfigView  `json:"static"`
	Dynamic                 DynamicConfigView `json:"dynamic"`
	Defaults                DynamicConfigView `json:"defaults"`
	OverriddenFields        map[string]bool   `json:"overriddenFields"`
	RequiresInstanceRefresh bool              `json:"requiresInstanceRefresh,omitempty"`
	AffectedContainerFields []string          `json:"affectedContainerFields,omitempty"`
}

type updateConfigRequest struct {
	Overrides                  map[string]json.RawMessage `json:"overrides"`
	MasterDeepSeekAPIKeyAction string                     `json:"masterDeepSeekApiKeyAction,omitempty"` // "" | "keep" | "set" | "clear" | "reset"
	MasterDeepSeekAPIKey       string                     `json:"masterDeepSeekApiKey,omitempty"`
}

type resetConfigRequest struct {
	All    bool     `json:"all"`
	Fields []string `json:"fields"`
}

func (h *Handler) handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if h.runtimeCfg == nil {
		http.Error(w, "runtime configuration store is not enabled", http.StatusNotImplemented)
		return
	}
	switch r.Method {
	case http.MethodGet:
		snap := h.runtimeCfg.Snapshot()
		httputil.WriteJSON(w, http.StatusOK, h.buildConfigResponse(snap, nil))
	case http.MethodPut:
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h.handleUpdateAdminConfig(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleUpdateAdminConfig(w http.ResponseWriter, r *http.Request) {
	var req updateConfigRequest
	if err := httputil.DecodeJSON(w, r, 256<<10, &req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	keyAction := strings.ToLower(strings.TrimSpace(req.MasterDeepSeekAPIKeyAction))
	switch keyAction {
	case "", "keep", "set", "clear", "reset":
	default:
		http.Error(w, fmt.Sprintf("unsupported masterDeepSeekApiKeyAction %q", req.MasterDeepSeekAPIKeyAction), http.StatusBadRequest)
		return
	}
	if keyAction == "set" && strings.TrimSpace(req.MasterDeepSeekAPIKey) == "" {
		http.Error(w, "masterDeepSeekApiKey must be non-empty when action is set", http.StatusBadRequest)
		return
	}

	before, after, err := h.runtimeCfg.Update(func(cur config.RuntimeSnapshot) (config.DynamicOverrides, error) {
		next := cur.Overrides.Clone()
		newKeySupplied := false
		for key, raw := range req.Overrides {
			trimmed := bytes.TrimSpace(raw)
			if bytes.Equal(trimmed, []byte("null")) {
				if !next.ClearField(key) {
					return config.DynamicOverrides{}, fmt.Errorf("unknown dynamic config field %q", key)
				}
				continue
			}
			if err := applyRawOverride(&next, key, trimmed); err != nil {
				return config.DynamicOverrides{}, err
			}
			if key == "masterDeepSeekApiKey" && next.MasterDeepSeekAPIKey != nil && strings.TrimSpace(*next.MasterDeepSeekAPIKey) != "" {
				newKeySupplied = true
			}
		}

		switch keyAction {
		case "set":
			val := strings.TrimSpace(req.MasterDeepSeekAPIKey)
			next.MasterDeepSeekAPIKey = &val
			newKeySupplied = true
		case "clear":
			empty := ""
			next.MasterDeepSeekAPIKey = &empty
			newKeySupplied = false
		case "reset":
			next.MasterDeepSeekAPIKey = nil
			newKeySupplied = false
		}

		// Prevent exfiltrating a host/stored masterDeepSeekApiKey to a different upstreamLlmBaseUrl origin,
		// including two-step attacks (clear + change URL, then reset key back to startup baseline).
		_, previewMerged, err := config.MergeAndValidate(cur.Base, next)
		if err != nil {
			return config.DynamicOverrides{}, err
		}
		if err := validateMasterKeyOrigin(cur, next, previewMerged, newKeySupplied); err != nil {
			return config.DynamicOverrides{}, err
		}
		return next, nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	affected := diffContainerFields(before.Effective, after.Effective)
	httputil.WriteJSON(w, http.StatusOK, h.buildConfigResponse(after, affected))
}

func (h *Handler) handleAdminConfigReload(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	if h.runtimeCfg == nil {
		http.Error(w, "runtime configuration store is not enabled", http.StatusNotImplemented)
		return
	}

	before, after, err := h.runtimeCfg.ReloadFromDiskWithDiff()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	affected := diffContainerFields(before.Effective, after.Effective)
	httputil.WriteJSON(w, http.StatusOK, h.buildConfigResponse(after, affected))
}

func (h *Handler) handleAdminConfigReset(w http.ResponseWriter, r *http.Request) {
	if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-site request rejected", http.StatusForbidden)
		return
	}
	if h.runtimeCfg == nil {
		http.Error(w, "runtime configuration store is not enabled", http.StatusNotImplemented)
		return
	}

	var req resetConfigRequest
	if err := httputil.DecodeJSON(w, r, 64<<10, &req); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	before, after, err := h.runtimeCfg.Update(func(cur config.RuntimeSnapshot) (config.DynamicOverrides, error) {
		if req.All {
			return config.DynamicOverrides{}, nil
		}
		if len(req.Fields) == 0 {
			return config.DynamicOverrides{}, fmt.Errorf("specify all=true or a non-empty fields list")
		}
		next := cur.Overrides.Clone()
		for _, field := range req.Fields {
			if !next.ClearField(field) {
				return config.DynamicOverrides{}, fmt.Errorf("unknown dynamic config field %q", field)
			}
		}
		_, previewMerged, err := config.MergeAndValidate(cur.Base, next)
		if err != nil {
			return config.DynamicOverrides{}, err
		}
		if err := validateMasterKeyOrigin(cur, next, previewMerged, false); err != nil {
			return config.DynamicOverrides{}, err
		}
		return next, nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	affected := diffContainerFields(before.Effective, after.Effective)
	httputil.WriteJSON(w, http.StatusOK, h.buildConfigResponse(after, affected))
}

func (h *Handler) buildConfigResponse(snap config.RuntimeSnapshot, affected []string) AdminConfigResponse {
	running := 0
	if h.manager != nil {
		running = h.manager.RunningCount()
	}
	var updatedPtr *time.Time
	if !snap.UpdatedAt.IsZero() {
		t := snap.UpdatedAt
		updatedPtr = &t
	}
	return AdminConfigResponse{
		FilePath:                snap.FilePath,
		FileExists:              snap.FileExists,
		UpdatedAt:               updatedPtr,
		RunningInstances:        running,
		Static:                  toStaticConfigView(snap.Base),
		Dynamic:                 toDynamicConfigView(snap.Effective),
		Defaults:                toDynamicConfigView(snap.Base),
		OverriddenFields:        snap.Overrides.OverriddenMap(),
		RequiresInstanceRefresh: len(affected) > 0 && running > 0,
		AffectedContainerFields: affected,
	}
}

func toStaticConfigView(c config.Config) StaticConfigView {
	return StaticConfigView{
		NodeID:                c.NodeID,
		Driver:                c.Driver,
		ListenAddr:            c.ListenAddr,
		LLMProxyListenAddr:    c.LLMProxyListenAddr,
		PublicBaseURL:         c.PublicBaseURL,
		IsPublicHTTPS:         c.IsPublicHTTPS(),
		DataDir:               c.DataDir,
		HostDataDir:           c.HostDataDir,
		ContainerNetwork:      c.ContainerNetwork,
		PodmanBinary:          c.PodmanBinary,
		CloudRoot:             c.CloudRoot,
		DevRepoMount:          c.DevRepoMount,
		FirecrackerKernelPath: c.FirecrackerKernelPath,
		FirecrackerRootfsPath: c.FirecrackerRootfsPath,
		FirecrackerJailerPath: c.FirecrackerJailerPath,
		FirecrackerEnableSnap: c.FirecrackerEnableSnap,
		CubeSandboxAPIURL:     c.CubeSandboxAPIURL,
		CubeSandboxProxyURL:   c.CubeSandboxProxyURL,
		CubeSandboxDomain:     c.CubeSandboxDomain,
		CubeSandboxCACertPath: c.CubeSandboxCACertPath,
		CubeSandboxTimeout:    config.FormatDuration(c.CubeSandboxTimeout),
		HasCubeSandboxAPIKey:  c.CubeSandboxAPIKey != "",
		AdminUsername:         c.AdminUsername,
		HasAdminPassword:      c.AdminPassword != "",
		HasAdminToken:         c.AdminToken != "",
		HasAuthSigningSecret:  c.AuthSigningSecret != "",
	}
}

func toDynamicConfigView(c config.Config) DynamicConfigView {
	return DynamicConfigView{
		IdleTimeout:                 config.FormatDuration(c.IdleTimeout),
		IdleCheckInterval:           config.FormatDuration(c.IdleCheckInterval),
		ScheduleWakeLead:            config.FormatDuration(c.ScheduleWakeLead),
		ScheduleMinAwake:            config.FormatDuration(c.ScheduleMinAwake),
		BootTimeout:                 config.FormatDuration(c.BootTimeout),
		WakeHoldTimeout:             config.FormatDuration(c.WakeHoldTimeout),
		StopGracePeriod:             config.FormatDuration(c.StopGracePeriod),
		DefaultCPUMilli:             c.DefaultCPUMilli,
		DefaultMemoryBytes:          c.DefaultMemoryBytes,
		NodeMaxOldSpacePercent:      c.NodeMaxOldSpacePercent,
		DefaultDiskQuotaBytes:       c.DefaultDiskQuotaBytes,
		DefaultLLMTokenQuota:        c.DefaultLLMTokenQuota,
		MaxRunningInstances:         c.MaxRunningInstances,
		MaxImportArchiveBytes:       c.MaxImportArchiveBytes,
		OutboundHTTPProxy:           c.OutboundHTTPProxy,
		ContainerImage:              c.ContainerImage,
		CubeSandboxTemplateID:       c.CubeSandboxTemplateID,
		LLMProxyContainerHost:       c.LLMProxyContainerHost,
		AllowSelfRegistration:       c.AllowSelfRegistration,
		WorkspaceShellEnabled:       c.WorkspaceShellEnabled,
		AllowUserLogs:               c.AllowUserLogs,
		SessionTTL:                  config.FormatDuration(c.SessionTTL),
		RememberSessionTTL:          config.FormatDuration(c.RememberSessionTTL),
		OIDCIssuer:                  c.OIDCIssuer,
		OIDCJWKSURL:                 c.OIDCJWKSURL,
		UpstreamLLMBaseURL:          c.UpstreamLLMBaseURL,
		HasMasterDeepSeekAPIKey:     c.MasterDeepSeekAPIKey != "",
		MasterDeepSeekAPIKeyPreview: maskAPIKey(c.MasterDeepSeekAPIKey),
	}
}

func validateMasterKeyOrigin(cur config.RuntimeSnapshot, next config.DynamicOverrides, previewMerged config.Config, newKeySupplied bool) error {
	if previewMerged.MasterDeepSeekAPIKey == "" || newKeySupplied {
		return nil
	}
	// If the effective key falls back to the startup baseline secret, the effective upstream URL
	// MUST stay on the startup baseline's origin.
	if next.MasterDeepSeekAPIKey == nil && !httputil.SameOriginURL(previewMerged.UpstreamLLMBaseURL, cur.Base.UpstreamLLMBaseURL) {
		return fmt.Errorf("cannot pair baseline masterDeepSeekApiKey with a different upstreamLlmBaseUrl origin; reset upstreamLlmBaseUrl or provide a new masterDeepSeekApiKey")
	}
	// If an existing effective key is preserved without supplying a new key, the upstream URL origin cannot change.
	if cur.Effective.MasterDeepSeekAPIKey != "" &&
		previewMerged.MasterDeepSeekAPIKey == cur.Effective.MasterDeepSeekAPIKey &&
		!httputil.SameOriginURL(previewMerged.UpstreamLLMBaseURL, cur.Effective.UpstreamLLMBaseURL) {
		return fmt.Errorf("changing upstreamLlmBaseUrl origin requires providing a new masterDeepSeekApiKey or clearing it")
	}
	return nil
}

func diffContainerFields(oldCfg, newCfg config.Config) []string {
	var affected []string
	if oldCfg.DefaultCPUMilli != newCfg.DefaultCPUMilli {
		affected = append(affected, "defaultCpuMilli")
	}
	if oldCfg.DefaultMemoryBytes != newCfg.DefaultMemoryBytes {
		affected = append(affected, "defaultMemoryBytes")
	}
	if oldCfg.NodeMaxOldSpacePercent != newCfg.NodeMaxOldSpacePercent {
		affected = append(affected, "nodeMaxOldSpacePercent")
	}
	if oldCfg.OutboundHTTPProxy != newCfg.OutboundHTTPProxy {
		affected = append(affected, "outboundHttpProxy")
	}
	if oldCfg.ContainerImage != newCfg.ContainerImage {
		affected = append(affected, "containerImage")
	}
	if oldCfg.LLMProxyContainerHost != newCfg.LLMProxyContainerHost {
		affected = append(affected, "llmProxyContainerHost")
	}
	return affected
}

func applyRawOverride(dst *config.DynamicOverrides, key string, raw []byte) error {
	switch key {
	case "idleTimeout":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("idleTimeout must be a duration string")
		}
		dst.IdleTimeout = &v
	case "idleCheckInterval":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("idleCheckInterval must be a duration string")
		}
		dst.IdleCheckInterval = &v
	case "scheduleWakeLead":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("scheduleWakeLead must be a duration string")
		}
		dst.ScheduleWakeLead = &v
	case "scheduleMinAwake":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("scheduleMinAwake must be a duration string")
		}
		dst.ScheduleMinAwake = &v
	case "bootTimeout":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("bootTimeout must be a duration string")
		}
		dst.BootTimeout = &v
	case "wakeHoldTimeout":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("wakeHoldTimeout must be a duration string")
		}
		dst.WakeHoldTimeout = &v
	case "stopGracePeriod":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("stopGracePeriod must be a duration string")
		}
		dst.StopGracePeriod = &v
	case "defaultCpuMilli":
		var v int
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("defaultCpuMilli must be an integer")
		}
		dst.DefaultCPUMilli = &v
	case "defaultMemoryBytes":
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("defaultMemoryBytes must be an integer")
		}
		dst.DefaultMemoryBytes = &v
	case "nodeMaxOldSpacePercent":
		var v int
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("nodeMaxOldSpacePercent must be an integer")
		}
		dst.NodeMaxOldSpacePercent = &v
	case "defaultDiskQuotaBytes":
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("defaultDiskQuotaBytes must be an integer")
		}
		dst.DefaultDiskQuotaBytes = &v
	case "defaultLlmTokenQuota":
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("defaultLlmTokenQuota must be an integer")
		}
		dst.DefaultLLMTokenQuota = &v
	case "maxRunningInstances":
		var v int
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("maxRunningInstances must be an integer")
		}
		dst.MaxRunningInstances = &v
	case "maxImportArchiveBytes":
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("maxImportArchiveBytes must be an integer")
		}
		dst.MaxImportArchiveBytes = &v
	case "outboundHttpProxy":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("outboundHttpProxy must be a string")
		}
		dst.OutboundHTTPProxy = &v
	case "containerImage":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("containerImage must be a string")
		}
		dst.ContainerImage = &v
	case "cubeSandboxTemplateId":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("cubeSandboxTemplateId must be a string")
		}
		dst.CubeSandboxTemplateID = &v
	case "llmProxyContainerHost":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("llmProxyContainerHost must be a string")
		}
		dst.LLMProxyContainerHost = &v
	case "allowSelfRegistration":
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("allowSelfRegistration must be a boolean")
		}
		dst.AllowSelfRegistration = &v
	case "workspaceShellEnabled":
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("workspaceShellEnabled must be a boolean")
		}
		dst.WorkspaceShellEnabled = &v
	case "allowUserLogs":
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("allowUserLogs must be a boolean")
		}
		dst.AllowUserLogs = &v
	case "sessionTtl":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("sessionTtl must be a duration string")
		}
		dst.SessionTTL = &v
	case "rememberSessionTtl":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("rememberSessionTtl must be a duration string")
		}
		dst.RememberSessionTTL = &v
	case "oidcIssuer":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("oidcIssuer must be a string")
		}
		dst.OIDCIssuer = &v
	case "oidcJwksUrl":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("oidcJwksUrl must be a string")
		}
		dst.OIDCJWKSURL = &v
	case "upstreamLlmBaseUrl":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("upstreamLlmBaseUrl must be a string")
		}
		dst.UpstreamLLMBaseURL = &v
	case "masterDeepSeekApiKey":
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("masterDeepSeekApiKey must be a string")
		}
		dst.MasterDeepSeekAPIKey = &v
	default:
		return fmt.Errorf("unknown dynamic config field %q", key)
	}
	return nil
}
