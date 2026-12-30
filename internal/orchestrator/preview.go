package orchestrator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// GuestPortsPath is the secret-authenticated port discovery endpoint served by guest-plugin / pi-guest-shim.
	GuestPortsPath = "/_dsh_cloud/ports"
	// GuestPortProxyPrefix is the secret-authenticated HTTP port proxy prefix served by guest-plugin / pi-guest-shim.
	GuestPortProxyPrefix = "/_dsh_cloud/port/"
	// GuestPortWSPath is the secret-authenticated WebSocket port proxy upgrade path served by guest-plugin / pi-guest-shim.
	GuestPortWSPath = "/_dsh_cloud/port-ws"
	// PreviewPortHeader carries the target loopback port to GuestPortWSPath.
	PreviewPortHeader = "x-dsh-cloud-preview-port"
	// PreviewPathHeader carries the target request URI path+query to GuestPortWSPath.
	PreviewPathHeader = "x-dsh-cloud-preview-path"
	// PreviewErrorHeader is returned by guest port proxies on upstream connection refusal.
	PreviewErrorHeader = "x-harness-preview-error"
)

// PreviewMode describes how preview URLs are routed for the current node configuration.
type PreviewMode string

const (
	PreviewModeSubdomain      PreviewMode = "subdomain"
	PreviewModeLocalSubdomain PreviewMode = "local_subdomain"
	PreviewModePathFallback   PreviewMode = "path_fallback"
	PreviewModeUnconfigured   PreviewMode = "unconfigured"
)

// ErrInvalidPreviewPort indicates a port outside 1024..65535 or reserved by platform internals.
var ErrInvalidPreviewPort = errors.New("preview port must be between 1024 and 65535 and not a reserved system port")

// ErrPreviewSharingDisabled indicates administrator configuration forbids creating/using preview share links.
var ErrPreviewSharingDisabled = errors.New("preview sharing is disabled by administrator configuration")

// DiscoveredPort describes a listening TCP port reported by a running guest instance.
type DiscoveredPort struct {
	Port    int    `json:"port"`
	Address string `json:"address"`
	Process string `json:"process,omitempty"`
	Command string `json:"command,omitempty"`
}

// PreviewURLResolution describes the resolved preview route for one (tenant, agent, port).
type PreviewURLResolution struct {
	Mode              PreviewMode `json:"mode"`
	PreviewBaseDomain string      `json:"previewBaseDomain,omitempty"`
	PreviewHost       string      `json:"previewHost,omitempty"`
	PreviewURL        string      `json:"previewUrl,omitempty"`
	OpenURL           string      `json:"openUrl,omitempty"`
	PathFallbackURL   string      `json:"pathFallbackUrl,omitempty"`
}

// ValidatePreviewPort enforces user-application port bounds and blocks internal platform ports.
func ValidatePreviewPort(port int) error {
	if port < 1024 || port > 65535 {
		return ErrInvalidPreviewPort
	}
	switch port {
	case 3080, 30141, 8799, 49983:
		return ErrInvalidPreviewPort
	default:
		return nil
	}
}

// ParsePreviewShareTTL maps allowed TTL tokens ("1h", "24h", "7d") to a time.Duration.
func ParsePreviewShareTTL(raw string) (time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1h":
		return time.Hour, nil
	case "24h", "1d":
		return 24 * time.Hour, nil
	case "7d", "168h":
		return 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("invalid ttl %q (expected 1h, 24h, or 7d)", raw)
	}
}

// HashPreviewShareToken returns the hex SHA-256 hash stored in preview_shares.token_hash.
func HashPreviewShareToken(rawToken string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(rawToken)))
	return hex.EncodeToString(sum[:])
}

// PreviewSubdomainLabel returns the single DNS label `p<port>-<agent>-<slug>`.
func PreviewSubdomainLabel(port int, agent store.AgentType, slug string) string {
	a := store.NormalizeAgentTypeOrDefault(string(agent))
	return fmt.Sprintf("p%d-%s-%s", port, string(a), strings.ToLower(strings.TrimSpace(slug)))
}

// EffectivePreviewBaseDomain returns the active wildcard subdomain suffix and mode
// (configured PreviewBaseDomain, or automatic "localhost" for local deployments).
func (m *Manager) EffectivePreviewBaseDomain() (baseDomain string, mode PreviewMode) {
	cfg := m.config()
	if cfg.PreviewBaseDomain != "" {
		return cfg.PreviewBaseDomain, PreviewModeSubdomain
	}
	if u, err := url.Parse(cfg.PublicBaseURL); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return "localhost", PreviewModeLocalSubdomain
		}
	}
	if cfg.PreviewPathFallbackEnabled {
		return "", PreviewModePathFallback
	}
	return "", PreviewModeUnconfigured
}

// ResolvePreviewURL computes the preview URL, owner launch URL, and optional path-fallback URL for (tenant, agent, port).
func (m *Manager) ResolvePreviewURL(tenantID, previewSlug string, agent store.AgentType, port int) PreviewURLResolution {
	cfg := m.config()
	a := store.NormalizeAgentTypeOrDefault(string(agent))
	baseDomain, mode := m.EffectivePreviewBaseDomain()

	scheme := "http"
	portSuffix := ""
	if u, err := url.Parse(cfg.PublicBaseURL); err == nil {
		if u.Scheme == "https" {
			scheme = "https"
		}
		if p := u.Port(); p != "" {
			if !((scheme == "http" && p == "80") || (scheme == "https" && p == "443")) {
				portSuffix = ":" + p
			}
		}
	}

	pathPrefix := fmt.Sprintf("/u/%s/p/%d/", tenantID, port)
	if a == store.AgentPi {
		pathPrefix = fmt.Sprintf("/u/%s/p/pi/%d/", tenantID, port)
	} else if a == store.AgentSuperAgent {
		pathPrefix = fmt.Sprintf("/u/%s/p/superagent/%d/", tenantID, port)
	}

	res := PreviewURLResolution{
		Mode:              mode,
		PreviewBaseDomain: baseDomain,
	}
	if cfg.PreviewPathFallbackEnabled {
		res.PathFallbackURL = cfg.PublicBaseURL + pathPrefix
	}

	switch mode {
	case PreviewModeSubdomain, PreviewModeLocalSubdomain:
		if previewSlug == "" {
			previewSlug = store.GeneratePreviewSlug(tenantID, 0)
		}
		label := PreviewSubdomainLabel(port, a, previewSlug)
		previewHost := label + "." + baseDomain + portSuffix
		res.PreviewHost = previewHost
		res.PreviewURL = scheme + "://" + previewHost + "/"
		res.OpenURL = fmt.Sprintf("/preview/open?agent=%s&port=%d", url.QueryEscape(string(a)), port)
	case PreviewModePathFallback:
		res.PreviewURL = cfg.PublicBaseURL + pathPrefix
		res.OpenURL = pathPrefix
	}
	return res
}

// BuildPreviewShareURL builds the external guest entry URL for a newly created share token.
func (m *Manager) BuildPreviewShareURL(tenantID, previewSlug string, agent store.AgentType, port int, rawToken string) (string, PreviewMode, error) {
	resolved := m.ResolvePreviewURL(tenantID, previewSlug, agent, port)
	switch resolved.Mode {
	case PreviewModeSubdomain, PreviewModeLocalSubdomain:
		return strings.TrimRight(resolved.PreviewURL, "/") + "/_harness_preview_share?token=" + url.QueryEscape(rawToken), resolved.Mode, nil
	case PreviewModePathFallback:
		return strings.TrimRight(resolved.PreviewURL, "/") + "/_harness_preview_share?token=" + url.QueryEscape(rawToken), resolved.Mode, nil
	default:
		return "", PreviewModeUnconfigured, errors.New("preview routing is not configured (set --preview-base-domain or enable previewPathFallbackEnabled)")
	}
}

// GetTenantPreviewSlug returns the tenant's durable DNS-safe preview_slug, ensuring a tenant row exists.
func (m *Manager) GetTenantPreviewSlug(ctx context.Context, tenantID string) (string, error) {
	rec, err := m.EnsureTenantRecordForAgent(ctx, tenantID, store.AgentDSH)
	if err != nil {
		return "", err
	}
	if rec.PreviewSlug == "" {
		return store.GeneratePreviewSlug(tenantID, 0), nil
	}
	return rec.PreviewSlug, nil
}

// LookupTenantByPreviewSlug resolves a preview subdomain slug back to its tenant record.
func (m *Manager) LookupTenantByPreviewSlug(ctx context.Context, slug string) (store.TenantRecord, error) {
	return m.store.GetTenantByPreviewSlug(ctx, slug)
}

// ListListeningPorts queries a running tenant instance's /_dsh_cloud/ports endpoint without waking stopped instances.
func (m *Manager) ListListeningPorts(ctx context.Context, tenantID string, agentType store.AgentType) (bool, []DiscoveredPort, error) {
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	inst, running := m.GetRunningForAgent(tenantID, agent)
	if !running || inst == nil || inst.Handle == nil {
		return false, []DiscoveredPort{}, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	endpoint := strings.TrimRight(inst.Handle.Endpoint, "/") + GuestPortsPath
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return true, []DiscoveredPort{}, err
	}
	req.Header.Set(GatewaySecretHeader, inst.GatewaySecret)
	if inst.Handle.UpstreamHost != "" {
		req.Host = inst.Handle.UpstreamHost
	}

	client := &http.Client{Transport: inst.Handle.Transport}
	resp, err := client.Do(req)
	if err != nil {
		return true, []DiscoveredPort{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return true, []DiscoveredPort{}, fmt.Errorf("guest port probe returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Ports []DiscoveredPort `json:"ports"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&payload); err != nil {
		return true, []DiscoveredPort{}, err
	}
	out := make([]DiscoveredPort, 0, len(payload.Ports))
	for _, p := range payload.Ports {
		if ValidatePreviewPort(p.Port) != nil {
			continue
		}
		out = append(out, p)
	}
	return true, out, nil
}

// CreatePreviewShare mints and stores a new time-limited share token for (tenantID, agentType, port).
func (m *Manager) CreatePreviewShare(ctx context.Context, tenantID string, agentType store.AgentType, port int, ttl time.Duration, label string) (store.PreviewShareRecord, string, error) {
	if !m.config().PreviewSharingEnabled {
		return store.PreviewShareRecord{}, "", ErrPreviewSharingDisabled
	}
	if err := ValidatePreviewPort(port); err != nil {
		return store.PreviewShareRecord{}, "", err
	}
	agent := store.NormalizeAgentTypeOrDefault(string(agentType))
	if agent == store.AgentPi && !m.PiAvailable() {
		return store.PreviewShareRecord{}, "", ErrPiDisabled
	}
	if agent == store.AgentSuperAgent && !m.SuperAgentAvailable() {
		return store.PreviewShareRecord{}, "", ErrSuperAgentDisabled
	}
	if _, err := m.EnsureTenantRecordForAgent(ctx, tenantID, agent); err != nil {
		return store.PreviewShareRecord{}, "", err
	}

	idBytes := make([]byte, 12)
	tokBytes := make([]byte, 32)
	if _, err := rand.Read(idBytes); err != nil {
		return store.PreviewShareRecord{}, "", err
	}
	if _, err := rand.Read(tokBytes); err != nil {
		return store.PreviewShareRecord{}, "", err
	}
	shareID := "psh_" + hex.EncodeToString(idBytes)
	rawToken := "hcps_" + base64.RawURLEncoding.EncodeToString(tokBytes)
	now := time.Now().UTC()
	rec := store.PreviewShareRecord{
		ShareID:   shareID,
		TokenHash: HashPreviewShareToken(rawToken),
		TenantID:  tenantID,
		AgentType: agent,
		Port:      port,
		Label:     strings.TrimSpace(label),
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	created, err := m.store.CreatePreviewShare(ctx, rec)
	if err != nil {
		return store.PreviewShareRecord{}, "", err
	}
	return created, rawToken, nil
}

// ListActivePreviewShares lists non-revoked, unexpired shares for tenantID (optionally filtered by agentType).
func (m *Manager) ListActivePreviewShares(ctx context.Context, tenantID string, agentType store.AgentType) ([]store.PreviewShareRecord, error) {
	return m.store.ListActivePreviewShares(ctx, tenantID, agentType, time.Now().UTC())
}

// ResolveActivePreviewShare validates a raw share token or tokenHash and returns its active share record.
func (m *Manager) ResolveActivePreviewShareByHash(ctx context.Context, tokenHash string) (store.PreviewShareRecord, error) {
	if !m.config().PreviewSharingEnabled {
		return store.PreviewShareRecord{}, ErrPreviewSharingDisabled
	}
	rec, err := m.store.GetActivePreviewShareByTokenHash(ctx, tokenHash, time.Now().UTC())
	if err != nil {
		return store.PreviewShareRecord{}, err
	}
	if err := ValidatePreviewPort(rec.Port); err != nil {
		return store.PreviewShareRecord{}, err
	}
	return rec, nil
}

// TouchPreviewShareLastUsed records a guest visit on shareID.
func (m *Manager) TouchPreviewShareLastUsed(ctx context.Context, shareID string) {
	_ = m.store.TouchPreviewShareLastUsed(ctx, shareID, time.Now().UTC())
}

// RevokePreviewShare revokes one tenant-owned preview share link immediately.
func (m *Manager) RevokePreviewShare(ctx context.Context, tenantID, shareID string) error {
	return m.store.RevokePreviewShare(ctx, tenantID, shareID, time.Now().UTC())
}

// OpenWorkspaceFS opens a sleep-safe, os.Root-confined workspace filesystem handle for tenantID.
func (m *Manager) OpenWorkspaceFS(ctx context.Context, tenantID string) (*runtime.LocalWorkspaceFS, error) {
	resolver, ok := m.driver.(runtime.WorkspaceRootResolver)
	if !ok {
		return nil, runtime.ErrWorkspaceFilesUnsupported
	}
	if _, err := m.EnsureTenantRecordForAgent(ctx, tenantID, store.AgentDSH); err != nil {
		return nil, err
	}
	hostDir, uid, gid, err := resolver.ResolveWorkspaceRoot(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return runtime.OpenLocalWorkspaceFS(hostDir, uid, gid)
}

// WorkspaceDiskQuotaSnapshot returns the tenant's current disk usage and remaining quota bytes.
func (m *Manager) WorkspaceDiskQuotaSnapshot(ctx context.Context, tenantID string) (usedBytes, quotaBytes, remainingBytes int64, enforce bool, err error) {
	rec, err := m.EnsureTenantRecordForAgent(ctx, tenantID, store.AgentDSH)
	if err != nil {
		return 0, 0, 0, false, err
	}
	usage, err := m.ComputeDiskUsageForAgent(ctx, tenantID, string(store.AgentDSH))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, rec.DiskQuotaBytes, 0, rec.DiskQuotaBytes > 0, err
	}
	usedBytes = usage.UsedBytes
	quotaBytes = rec.DiskQuotaBytes
	if quotaBytes > 0 {
		enforce = true
		remainingBytes = quotaBytes - usedBytes
		if remainingBytes < 0 {
			remainingBytes = 0
		}
	}
	return usedBytes, quotaBytes, remainingBytes, enforce, nil
}

// ParsePreviewSubdomainHost parses a Host header matching `p<port>-<agent>-<slug>.<baseDomain>[:<port>]`.
// Returns ok=false for non-preview hosts (including the main gateway domain).
func ParsePreviewSubdomainHost(rawHost, baseDomain string) (port int, agent store.AgentType, slug string, ok bool) {
	baseDomain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(baseDomain), "."))
	if baseDomain == "" {
		return 0, "", "", false
	}
	host := strings.TrimSpace(rawHost)
	if host == "" {
		return 0, "", "", false
	}
	if h, _, splitErr := net.SplitHostPort(host); splitErr == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	suffix := "." + baseDomain
	if !strings.HasSuffix(host, suffix) {
		return 0, "", "", false
	}
	label := strings.TrimSuffix(host, suffix)
	// Enforce single-label subdomain (no nested dots).
	if label == "" || strings.Contains(label, ".") || !strings.HasPrefix(label, "p") {
		return 0, "", "", false
	}
	rest := label[1:]
	dash1 := strings.IndexByte(rest, '-')
	if dash1 <= 0 {
		return 0, "", "", false
	}
	portNum, err := strconv.Atoi(rest[:dash1])
	if err != nil || ValidatePreviewPort(portNum) != nil {
		return 0, "", "", false
	}
	rest = rest[dash1+1:]
	dash2 := strings.IndexByte(rest, '-')
	if dash2 <= 0 {
		return 0, "", "", false
	}
	agentRaw := rest[:dash2]
	if agentRaw != "dsh" && agentRaw != "pi" && agentRaw != "superagent" {
		return 0, "", "", false
	}
	slugPart := rest[dash2+1:]
	if len(slugPart) < 2 || len(slugPart) > 48 {
		return 0, "", "", false
	}
	for i := 0; i < len(slugPart); i++ {
		ch := slugPart[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-') {
			return 0, "", "", false
		}
	}
	return portNum, store.AgentType(agentRaw), slugPart, true
}
