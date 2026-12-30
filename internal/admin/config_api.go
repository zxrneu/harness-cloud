package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/httputil"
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

// DynamicConfigView exposes all 33 hot-reloadable fields with MasterDeepSeekAPIKey redacted.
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
	PiEnabled                   bool   `json:"piEnabled"`
	PiRoamSharingEnabled        bool   `json:"piRoamSharingEnabled"`
	PiContainerImage            string `json:"piContainerImage"`
	SuperAgentEnabled           bool   `json:"superAgentEnabled"`
	SuperAgentContainerImage    string `json:"superAgentContainerImage"`
	SuperAgentCPUMilli          int    `json:"superAgentCpuMilli"`
	SuperAgentMemoryBytes       int64  `json:"superAgentMemoryBytes"`
	SuperAgentMaxKeepAlive      int    `json:"superAgentMaxKeepAlive"`
	SuperAgentWebhookMinAwake   string `json:"superAgentWebhookMinAwake"`
	DefaultWorkspace            string `json:"defaultWorkspace"`
	CubeSandboxTemplateID       string `json:"cubeSandboxTemplateId"`
	LLMProxyContainerHost       string `json:"llmProxyContainerHost"`
	LLMProxyAllowAllPaths       bool   `json:"llmProxyAllowAllPaths"`
	AllowSelfRegistration       bool   `json:"allowSelfRegistration"`
	WorkspaceShellEnabled       bool   `json:"workspaceShellEnabled"`
	AllowUserLogs               bool   `json:"allowUserLogs"`
	PreviewBaseDomain           string `json:"previewBaseDomain"`
	PreviewPathFallbackEnabled  bool   `json:"previewPathFallbackEnabled"`
	PreviewSharingEnabled       bool   `json:"previewSharingEnabled"`
	MaxWorkspaceUploadBytes     int64  `json:"maxWorkspaceUploadBytes"`
	SessionTTL                  string `json:"sessionTtl"`
	RememberSessionTTL          string `json:"rememberSessionTtl"`
	OIDCIssuer                  string `json:"oidcIssuer"`
	OIDCJWKSURL                 string `json:"oidcJwksUrl"`
	OIDCAudience                string `json:"oidcAudience"`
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

func writeConfigStoreError(w http.ResponseWriter, err error) {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
}

func (h *Handler) handleGetAdminConfig(w http.ResponseWriter, _ *http.Request) {
	snap := h.runtimeCfg.Snapshot()
	httputil.WriteJSON(w, http.StatusOK, h.buildConfigResponse(snap, nil))
}

func (h *Handler) handleUpdateAdminConfig(w http.ResponseWriter, r *http.Request) {
	var req updateConfigRequest
	if err := httputil.DecodeJSON(w, r, 256<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}

	keyAction := strings.ToLower(strings.TrimSpace(req.MasterDeepSeekAPIKeyAction))
	switch keyAction {
	case "", "keep", "set", "clear", "reset":
	default:
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, fmt.Sprintf("unsupported masterDeepSeekApiKeyAction %q", req.MasterDeepSeekAPIKeyAction))
		return
	}
	if keyAction == "set" && strings.TrimSpace(req.MasterDeepSeekAPIKey) == "" {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "masterDeepSeekApiKey must be non-empty when action is set")
		return
	}

	before, after, err := h.runtimeCfg.Update(func(cur config.RuntimeSnapshot) (config.DynamicOverrides, error) {
		next := cur.Overrides.Clone()
		newKeySupplied := false
		for key, raw := range req.Overrides {
			if err := next.SetFieldJSON(key, raw); err != nil {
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
		writeConfigStoreError(w, err)
		return
	}

	affected := diffContainerFields(before.Effective, after.Effective)
	httputil.WriteJSON(w, http.StatusOK, h.buildConfigResponse(after, affected))
}

func (h *Handler) handleAdminConfigReload(w http.ResponseWriter, _ *http.Request) {
	before, after, err := h.runtimeCfg.ReloadFromDiskWithDiff()
	if err != nil {
		writeConfigStoreError(w, err)
		return
	}
	affected := diffContainerFields(before.Effective, after.Effective)
	httputil.WriteJSON(w, http.StatusOK, h.buildConfigResponse(after, affected))
}

func (h *Handler) handleAdminConfigReset(w http.ResponseWriter, r *http.Request) {
	var req resetConfigRequest
	if err := httputil.DecodeJSON(w, r, 64<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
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
		writeConfigStoreError(w, err)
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
		PiEnabled:                   c.PiEnabled,
		PiRoamSharingEnabled:        c.PiRoamSharingEnabled,
		PiContainerImage:            c.PiContainerImage,
		SuperAgentEnabled:           c.SuperAgentEnabled,
		SuperAgentContainerImage:    c.SuperAgentContainerImage,
		SuperAgentCPUMilli:          c.SuperAgentCPUMilli,
		SuperAgentMemoryBytes:       c.SuperAgentMemoryBytes,
		SuperAgentMaxKeepAlive:      c.SuperAgentMaxKeepAlive,
		SuperAgentWebhookMinAwake:   config.FormatDuration(c.SuperAgentWebhookMinAwake),
		DefaultWorkspace:            c.DefaultWorkspace,
		CubeSandboxTemplateID:       c.CubeSandboxTemplateID,
		LLMProxyContainerHost:       c.LLMProxyContainerHost,
		LLMProxyAllowAllPaths:       c.LLMProxyAllowAllPaths,
		AllowSelfRegistration:       c.AllowSelfRegistration,
		WorkspaceShellEnabled:       c.WorkspaceShellEnabled,
		AllowUserLogs:               c.AllowUserLogs,
		PreviewBaseDomain:           c.PreviewBaseDomain,
		PreviewPathFallbackEnabled:  c.PreviewPathFallbackEnabled,
		PreviewSharingEnabled:       c.PreviewSharingEnabled,
		MaxWorkspaceUploadBytes:     c.MaxWorkspaceUploadBytes,
		SessionTTL:                  config.FormatDuration(c.SessionTTL),
		RememberSessionTTL:          config.FormatDuration(c.RememberSessionTTL),
		OIDCIssuer:                  c.OIDCIssuer,
		OIDCJWKSURL:                 c.OIDCJWKSURL,
		OIDCAudience:                c.OIDCAudience,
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
	if oldCfg.PiContainerImage != newCfg.PiContainerImage {
		affected = append(affected, "piContainerImage")
	}
	if oldCfg.SuperAgentContainerImage != newCfg.SuperAgentContainerImage {
		affected = append(affected, "superAgentContainerImage")
	}
	if oldCfg.SuperAgentCPUMilli != newCfg.SuperAgentCPUMilli {
		affected = append(affected, "superAgentCpuMilli")
	}
	if oldCfg.SuperAgentMemoryBytes != newCfg.SuperAgentMemoryBytes {
		affected = append(affected, "superAgentMemoryBytes")
	}
	if oldCfg.LLMProxyContainerHost != newCfg.LLMProxyContainerHost {
		affected = append(affected, "llmProxyContainerHost")
	}
	return affected
}
