package gateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// PreviewOwnerCookieName is the host-only HttpOnly cookie scoped strictly to one preview subdomain.
	PreviewOwnerCookieName = "dsh_preview_session"
	// PreviewShareCookieName is the host-only (or path-fallback-scoped) HttpOnly cookie for external share guests.
	PreviewShareCookieName = "dsh_preview_share"

	previewAuthCallbackPath  = "/_harness_preview_auth"
	previewShareCallbackPath = "/_harness_preview_share"

	previewOwnerPurpose = "harness-preview-owner-v1"
	previewSharePurpose = "harness-preview-share-v1"

	previewTicketTTL       = 30 * time.Second
	previewOwnerCookieTTL  = 12 * time.Hour
	previewMaxTickets      = 2048
	previewOwnerAuthHeader = "X-Harness-Preview-Mode"
)

type previewTicket struct {
	TenantID       string
	AgentType      store.AgentType
	Port           int
	PreviewHost    string
	OwnerSessionID string
	NextPath       string
	ExpiresAt      time.Time
}

type previewOwnerCookiePayload struct {
	TenantID       string          `json:"t"`
	AgentType      store.AgentType `json:"a"`
	Port           int             `json:"p"`
	Host           string          `json:"h"`
	OwnerSessionID string          `json:"s,omitempty"`
	Exp            int64           `json:"e"`
}

type previewShareCookiePayload struct {
	ShareID   string          `json:"id"`
	TokenHash string          `json:"th"`
	TenantID  string          `json:"t"`
	AgentType store.AgentType `json:"a"`
	Port      int             `json:"p"`
	Scope     string          `json:"sc"`
	Exp       int64           `json:"e"`
}

// PreviewSubdomainMatch identifies a parsed single-label preview subdomain request.
type PreviewSubdomainMatch struct {
	Port      int
	AgentType store.AgentType
	Slug      string
	Host      string
}

// MatchPreviewSubdomain reports whether r.Host targets an active preview subdomain
// (`p<port>-<agent>-<slug>.<previewBaseDomain>` or `*.localhost` in local dev).
func (p *Proxy) MatchPreviewSubdomain(rawHost string) (PreviewSubdomainMatch, bool) {
	if p.manager == nil {
		return PreviewSubdomainMatch{}, false
	}
	baseDomain, mode := p.manager.EffectivePreviewBaseDomain()
	if mode != orchestrator.PreviewModeSubdomain && mode != orchestrator.PreviewModeLocalSubdomain {
		return PreviewSubdomainMatch{}, false
	}
	port, agent, slug, ok := orchestrator.ParsePreviewSubdomainHost(rawHost, baseDomain)
	if !ok {
		return PreviewSubdomainMatch{}, false
	}
	return PreviewSubdomainMatch{
		Port:      port,
		AgentType: agent,
		Slug:      slug,
		Host:      strings.ToLower(strings.TrimSpace(rawHost)),
	}, true
}

func (p *Proxy) mintPreviewTicket(t previewTicket) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(token))
	now := time.Now().UTC()
	t.ExpiresAt = now.Add(previewTicketTTL)

	p.previewMu.Lock()
	defer p.previewMu.Unlock()
	if p.previewTickets == nil {
		p.previewTickets = make(map[[32]byte]previewTicket)
	}
	if len(p.previewTickets) >= previewMaxTickets {
		for k, v := range p.previewTickets {
			if !v.ExpiresAt.After(now) {
				delete(p.previewTickets, k)
			}
		}
		if len(p.previewTickets) >= previewMaxTickets {
			// Evict oldest arbitrary entry to stay strictly bounded.
			for k := range p.previewTickets {
				delete(p.previewTickets, k)
				break
			}
		}
	}
	p.previewTickets[hash] = t
	return token, nil
}

func (p *Proxy) consumePreviewTicket(rawToken string) (previewTicket, bool) {
	if strings.TrimSpace(rawToken) == "" {
		return previewTicket{}, false
	}
	hash := sha256.Sum256([]byte(rawToken))
	now := time.Now().UTC()

	p.previewMu.Lock()
	t, ok := p.previewTickets[hash]
	if ok {
		delete(p.previewTickets, hash)
	}
	p.previewMu.Unlock()
	if !ok || !t.ExpiresAt.After(now) {
		return previewTicket{}, false
	}
	return t, true
}

func normalizePreviewHost(rawHost string, isHTTPS bool) string {
	h := strings.ToLower(strings.TrimSpace(rawHost))
	if h == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return strings.TrimSuffix(h, ".")
	}
	host = strings.TrimSuffix(host, ".")
	if (isHTTPS && port == "443") || (!isHTTPS && port == "80") {
		return host
	}
	return net.JoinHostPort(host, port)
}

func (p *Proxy) touchPreviewShareThrottled(ctx context.Context, shareID string) {
	if shareID == "" {
		return
	}
	now := time.Now().UTC()
	p.previewMu.Lock()
	if p.previewShareTouched == nil {
		p.previewShareTouched = make(map[string]time.Time)
	}
	if last, ok := p.previewShareTouched[shareID]; ok && now.Sub(last) < time.Minute {
		p.previewMu.Unlock()
		return
	}
	if len(p.previewShareTouched) >= 4096 {
		for k, ts := range p.previewShareTouched {
			if now.Sub(ts) >= time.Minute {
				delete(p.previewShareTouched, k)
			}
		}
	}
	p.previewShareTouched[shareID] = now
	p.previewMu.Unlock()
	p.manager.TouchPreviewShareLastUsed(ctx, shareID)
}

func sanitizePreviewNextPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\r\n\\") {
		return "/"
	}
	return s
}

// ServePreviewOpen handles GET /preview/open on the main gateway origin.
// It verifies the user's main session, mints a 30s single-use SSO ticket for the target preview
// subdomain (or redirects to path fallback when active), and bounces the browser to the preview URL.
func (p *Proxy) ServePreviewOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	principal, err := p.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		loginTarget := "/auth/login"
		if next := auth.SanitizeNextURL(r.URL.RequestURI()); next != "" {
			loginTarget += "?next=" + url.QueryEscape(next)
		}
		http.Redirect(w, r, loginTarget, http.StatusFound)
		return
	}
	if principal.MustChangePassword {
		http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
		return
	}

	agent, err := store.NormalizeAgentType(strings.TrimSpace(r.URL.Query().Get("agent")))
	if err != nil {
		if strings.TrimSpace(r.URL.Query().Get("agent")) == "" {
			agent = store.AgentDSH
		} else {
			http.Error(w, "invalid agent parameter", http.StatusBadRequest)
			return
		}
	}
	if agent == store.AgentPi && !p.manager.PiAvailable() {
		http.Error(w, "pi agent is unavailable on this node", http.StatusServiceUnavailable)
		return
	}
	if agent == store.AgentSuperAgent && !p.manager.SuperAgentAvailable() {
		http.Error(w, "super-agent is unavailable on this node", http.StatusServiceUnavailable)
		return
	}

	port, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("port")))
	if err != nil || orchestrator.ValidatePreviewPort(port) != nil {
		http.Error(w, orchestrator.ErrInvalidPreviewPort.Error(), http.StatusBadRequest)
		return
	}

	slug, err := p.manager.GetTenantPreviewSlug(r.Context(), principal.TenantID)
	if err != nil {
		http.Error(w, "failed to resolve tenant preview slug", http.StatusInternalServerError)
		return
	}
	if reqSlug := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("slug"))); reqSlug != "" && reqSlug != slug {
		http.Error(w, "forbidden: preview target belongs to another tenant", http.StatusForbidden)
		return
	}

	nextPath := sanitizePreviewNextPath(r.URL.Query().Get("next"))
	resolved := p.manager.ResolvePreviewURL(principal.TenantID, slug, agent, port)

	switch resolved.Mode {
	case orchestrator.PreviewModeSubdomain, orchestrator.PreviewModeLocalSubdomain:
		ticket, mErr := p.mintPreviewTicket(previewTicket{
			TenantID:       principal.TenantID,
			AgentType:      agent,
			Port:           port,
			PreviewHost:    normalizePreviewHost(resolved.PreviewHost, p.isPublicHTTPS),
			OwnerSessionID: principal.SessionID,
			NextPath:       nextPath,
		})
		if mErr != nil {
			http.Error(w, "failed to mint preview auth ticket", http.StatusInternalServerError)
			return
		}
		dest := strings.TrimRight(resolved.PreviewURL, "/") + previewAuthCallbackPath +
			"?ticket=" + url.QueryEscape(ticket) + "&next=" + url.QueryEscape(nextPath)
		http.Redirect(w, r, dest, http.StatusFound)
	case orchestrator.PreviewModePathFallback:
		dest := strings.TrimRight(resolved.OpenURL, "/") + nextPath
		http.Redirect(w, r, dest, http.StatusFound)
	default:
		servePreviewStatusPage(w, http.StatusServiceUnavailable,
			"尚未配置应用端口预览域名",
			"当前节点未设置独立预览域名（--preview-base-domain），且未启用同域路径回退。请联系管理员在 /admin#config 配置预览域名或按需启用路径回退。")
	}
}

// ServePreviewSubdomain handles all HTTP and WebSocket traffic arriving on a preview subdomain host.
func (p *Proxy) ServePreviewSubdomain(w http.ResponseWriter, r *http.Request, match PreviewSubdomainMatch) {
	tenant, err := p.manager.LookupTenantByPreviewSlug(r.Context(), match.Slug)
	if err != nil {
		servePreviewStatusPage(w, http.StatusNotFound, "预览工作区不存在", "未找到对应的工作区或链接已失效。")
		return
	}
	if match.AgentType == store.AgentPi && !p.manager.PiAvailable() {
		servePreviewStatusPage(w, http.StatusServiceUnavailable, "Pi 引擎不可用", "当前节点未启用 Pi Agent 引擎。")
		return
	}
	if match.AgentType == store.AgentSuperAgent && !p.manager.SuperAgentAvailable() {
		servePreviewStatusPage(w, http.StatusServiceUnavailable, "SuperAgent 引擎不可用", "当前节点未启用 SuperAgent 引擎。")
		return
	}

	reqHost := normalizePreviewHost(r.Host, p.isPublicHTTPS || r.TLS != nil)
	cleanPath := path.Clean("/" + r.URL.Path)

	// 1. One-time owner SSO callback: exchange ticket for host-only preview owner cookie.
	if cleanPath == previewAuthCallbackPath {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		rawTicket := r.URL.Query().Get("ticket")
		ticket, ok := p.consumePreviewTicket(rawTicket)
		if !ok ||
			ticket.TenantID != tenant.TenantID ||
			ticket.AgentType != match.AgentType ||
			ticket.Port != match.Port ||
			!strings.EqualFold(ticket.PreviewHost, reqHost) {
			servePreviewStatusPage(w, http.StatusUnauthorized, "预览认证票据无效或已过期", "请返回工作区重新点击「打开预览」。")
			return
		}
		exp := time.Now().UTC().Add(previewOwnerCookieTTL)
		payloadBytes, _ := json.Marshal(previewOwnerCookiePayload{
			TenantID:       ticket.TenantID,
			AgentType:      ticket.AgentType,
			Port:           ticket.Port,
			Host:           reqHost,
			OwnerSessionID: ticket.OwnerSessionID,
			Exp:            exp.Unix(),
		})
		signed := p.auth.SignScopedPayload(previewOwnerPurpose, payloadBytes)
		http.SetCookie(w, &http.Cookie{
			Name:     PreviewOwnerCookieName,
			Value:    signed,
			Path:     "/",
			HttpOnly: true,
			Secure:   p.isPublicHTTPS,
			SameSite: http.SameSiteLaxMode,
			Expires:  exp,
		})
		next := sanitizePreviewNextPath(r.URL.Query().Get("next"))
		if ticket.NextPath != "" {
			next = ticket.NextPath
		}
		http.Redirect(w, r, next, http.StatusFound)
		return
	}

	// 2. External share link entry callback: validate token and set host-only share cookie.
	if cleanPath == previewShareCallbackPath {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		p.handlePreviewShareEntry(w, r, tenant.TenantID, match.AgentType, match.Port, reqHost, "/", "/")
		return
	}

	// 3. Authenticate either owner cookie or active share cookie.
	isOwner := p.verifyPreviewOwnerCookie(r, tenant.TenantID, match.AgentType, match.Port, reqHost)
	isGuest := false
	if !isOwner {
		if shareRec, ok := p.verifyPreviewShareCookie(r, tenant.TenantID, match.AgentType, match.Port, reqHost); ok {
			isGuest = true
			p.touchPreviewShareThrottled(r.Context(), shareRec.ShareID)
		}
	}

	wsUpgrade := isWebSocketUpgrade(r)
	if !isOwner && !isGuest {
		if !wsUpgrade && r.Method == http.MethodGet && wantsHTML(r) {
			cfg := p.manager.ConfigSnapshot()
			openURL := strings.TrimRight(cfg.PublicBaseURL, "/") +
				fmt.Sprintf("/preview/open?agent=%s&port=%d&slug=%s&next=%s",
					url.QueryEscape(string(match.AgentType)),
					match.Port,
					url.QueryEscape(match.Slug),
					url.QueryEscape(sanitizePreviewNextPath(r.URL.RequestURI())),
				)
			http.Redirect(w, r, openURL, http.StatusFound)
			return
		}
		http.Error(w, "preview authentication required", http.StatusUnauthorized)
		return
	}

	p.forwardPreviewTraffic(w, r, tenant.TenantID, match.AgentType, match.Port, r.URL.RequestURI(), "", isOwner, wsUpgrade)
}

// tryServePathFallbackPreview checks if a `/u/<tenant>/*` request matches `/p/<port>(/*)` (DSH),
// `/p/pi/<port>(/*)` (Pi), or `/p/superagent/<port>(/*)` (SuperAgent). Returns true when handled.
func (p *Proxy) tryServePathFallbackPreview(w http.ResponseWriter, r *http.Request, tenantID, strippedPath string, wsUpgrade bool) bool {
	if !strings.HasPrefix(strippedPath, "/p/") {
		return false
	}
	rest := strings.TrimPrefix(strippedPath, "/p/")
	agent := store.AgentDSH
	if strings.HasPrefix(rest, "pi/") {
		agent = store.AgentPi
		rest = strings.TrimPrefix(rest, "pi/")
	} else if strings.HasPrefix(rest, "superagent/") {
		agent = store.AgentSuperAgent
		rest = strings.TrimPrefix(rest, "superagent/")
	}
	slash := strings.IndexByte(rest, '/')
	var portStr, subPath string
	if slash < 0 {
		portStr = rest
		subPath = ""
	} else {
		portStr = rest[:slash]
		subPath = rest[slash:]
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || orchestrator.ValidatePreviewPort(port) != nil {
		http.Error(w, orchestrator.ErrInvalidPreviewPort.Error(), http.StatusBadRequest)
		return true
	}

	cfg := p.manager.ConfigSnapshot()
	if !cfg.PreviewPathFallbackEnabled {
		servePreviewStatusPage(w, http.StatusForbidden,
			"同域路径预览回退未开启",
			"出于跨源安全考虑，同域路径前缀预览默认关闭。推荐配置 --preview-base-domain 使用独立子域，或由管理员在 /admin#config 显式开启路径回退。")
		return true
	}
	if agent == store.AgentPi && !p.manager.PiAvailable() {
		servePreviewStatusPage(w, http.StatusServiceUnavailable, "Pi 引擎不可用", "当前节点未启用 Pi Agent 引擎。")
		return true
	}
	if agent == store.AgentSuperAgent && !p.manager.SuperAgentAvailable() {
		servePreviewStatusPage(w, http.StatusServiceUnavailable, "SuperAgent 引擎不可用", "当前节点未启用 SuperAgent 引擎。")
		return true
	}

	mountPrefix := fmt.Sprintf("/u/%s/p/%d", tenantID, port)
	if agent == store.AgentPi {
		mountPrefix = fmt.Sprintf("/u/%s/p/pi/%d", tenantID, port)
	} else if agent == store.AgentSuperAgent {
		mountPrefix = fmt.Sprintf("/u/%s/p/superagent/%d", tenantID, port)
	}
	if slash < 0 {
		target := mountPrefix + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return true
	}

	cleanSub := path.Clean("/" + subPath)
	if cleanSub == previewShareCallbackPath {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		w.Header().Set("Cache-Control", "no-store")
		p.handlePreviewShareEntry(w, r, tenantID, agent, port, mountPrefix, mountPrefix+"/", mountPrefix+"/")
		return true
	}

	// Authenticate either logged-in owner (main session) or path-scoped share guest.
	isOwner := false
	isGuest := false
	var (
		principal auth.Principal
		authErr   error
	)
	if wsUpgrade {
		principal, authErr = p.auth.AuthenticateRequest(r)
	} else {
		principal, authErr = p.auth.AuthenticateRequestAndRenew(w, r)
	}
	if authErr == nil && principal.TenantID == tenantID {
		if principal.MustChangePassword {
			if wantsHTML(r) {
				http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
			} else {
				http.Error(w, "password change required", http.StatusForbidden)
			}
			return true
		}
		isOwner = true
	} else if shareRec, ok := p.verifyPreviewShareCookie(r, tenantID, agent, port, mountPrefix); ok {
		isGuest = true
		p.touchPreviewShareThrottled(r.Context(), shareRec.ShareID)
	}

	if !isOwner && !isGuest {
		if !wsUpgrade && r.Method == http.MethodGet && wantsHTML(r) {
			loginTarget := "/auth/login"
			if next := auth.SanitizeNextURL(r.URL.RequestURI()); next != "" {
				loginTarget += "?next=" + url.QueryEscape(next)
			}
			http.Redirect(w, r, loginTarget, http.StatusFound)
			return true
		}
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return true
	}

	forwardURI := cleanSub
	if forwardURI != "/" && strings.HasSuffix(subPath, "/") {
		forwardURI += "/"
	}
	// Preserve percent-encoded path segments when forwarding to upstream.
	if escaped := r.URL.EscapedPath(); strings.HasPrefix(escaped, mountPrefix+"/") {
		forwardURI = strings.TrimPrefix(escaped, mountPrefix)
	}
	if r.URL.RawQuery != "" {
		forwardURI += "?" + r.URL.RawQuery
	}
	p.forwardPreviewTraffic(w, r, tenantID, agent, port, forwardURI, mountPrefix, isOwner, wsUpgrade)
	return true
}

func (p *Proxy) handlePreviewShareEntry(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agent store.AgentType,
	port int,
	scope string,
	cookiePath string,
	redirectTarget string,
) {
	rawToken := strings.TrimSpace(r.URL.Query().Get("token"))
	if rawToken == "" {
		servePreviewStatusPage(w, http.StatusUnauthorized, "缺少分享凭证", "分享链接不完整，请向分享者重新获取。")
		return
	}
	tokenHash := orchestrator.HashPreviewShareToken(rawToken)
	rec, err := p.manager.ResolveActivePreviewShareByHash(r.Context(), tokenHash)
	if err != nil {
		if errors.Is(err, orchestrator.ErrPreviewSharingDisabled) {
			servePreviewStatusPage(w, http.StatusForbidden, "管理员已关闭预览分享", "当前平台未启用对外预览分享功能。")
			return
		}
		servePreviewStatusPage(w, http.StatusUnauthorized, "分享链接已失效或被撤销", "该临时预览链接已过期、被撤销或不存在。")
		return
	}
	if rec.TenantID != tenantID || rec.AgentType != agent || rec.Port != port {
		servePreviewStatusPage(w, http.StatusForbidden, "分享链接与目标端口不匹配", "该分享凭证不适用于当前预览地址。")
		return
	}

	p.touchPreviewShareThrottled(r.Context(), rec.ShareID)
	// Align cookie expiration with the share's ExpiresAt (every request still validates live revocation in SQLite).
	exp := rec.ExpiresAt
	payloadBytes, _ := json.Marshal(previewShareCookiePayload{
		ShareID:   rec.ShareID,
		TokenHash: tokenHash,
		TenantID:  rec.TenantID,
		AgentType: rec.AgentType,
		Port:      rec.Port,
		Scope:     scope,
		Exp:       exp.Unix(),
	})
	signed := p.auth.SignScopedPayload(previewSharePurpose, payloadBytes)
	http.SetCookie(w, &http.Cookie{
		Name:     PreviewShareCookieName,
		Value:    signed,
		Path:     cookiePath,
		HttpOnly: true,
		Secure:   p.isPublicHTTPS,
		SameSite: http.SameSiteLaxMode,
		Expires:  exp,
	})
	http.Redirect(w, r, redirectTarget, http.StatusFound)
}

func (p *Proxy) verifyPreviewOwnerCookie(r *http.Request, tenantID string, agent store.AgentType, port int, host string) bool {
	c, err := r.Cookie(PreviewOwnerCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	raw, ok := p.auth.VerifyScopedPayload(previewOwnerPurpose, c.Value)
	if !ok {
		return false
	}
	var payload previewOwnerCookiePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return false
	}
	if payload.Exp <= time.Now().UTC().Unix() {
		return false
	}
	if payload.TenantID != tenantID || payload.AgentType != agent || payload.Port != port || !strings.EqualFold(payload.Host, host) {
		return false
	}
	return p.auth.ValidateOwnerSession(r.Context(), tenantID, payload.OwnerSessionID)
}

func (p *Proxy) verifyPreviewShareCookie(r *http.Request, tenantID string, agent store.AgentType, port int, scope string) (store.PreviewShareRecord, bool) {
	c, err := r.Cookie(PreviewShareCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return store.PreviewShareRecord{}, false
	}
	raw, ok := p.auth.VerifyScopedPayload(previewSharePurpose, c.Value)
	if !ok {
		return store.PreviewShareRecord{}, false
	}
	var payload previewShareCookiePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return store.PreviewShareRecord{}, false
	}
	if payload.Exp <= time.Now().UTC().Unix() {
		return store.PreviewShareRecord{}, false
	}
	if payload.TenantID != tenantID || payload.AgentType != agent || payload.Port != port || !strings.EqualFold(payload.Scope, scope) {
		return store.PreviewShareRecord{}, false
	}
	rec, err := p.manager.ResolveActivePreviewShareByHash(r.Context(), payload.TokenHash)
	if err != nil {
		return store.PreviewShareRecord{}, false
	}
	if rec.ShareID != payload.ShareID || rec.TenantID != tenantID || rec.AgentType != agent || rec.Port != port {
		return store.PreviewShareRecord{}, false
	}
	return rec, true
}

func (p *Proxy) forwardPreviewTraffic(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agent store.AgentType,
	port int,
	forwardURI string,
	pathFallbackPrefix string,
	isOwner bool,
	wsUpgrade bool,
) {
	inst, running := p.manager.GetRunningForAgent(tenantID, agent)
	if !running {
		if !isOwner {
			// Guest visitors must NEVER wake a stopped instance.
			w.Header().Set("Retry-After", "10")
			if !wsUpgrade && wantsHTML(r) {
				servePreviewStatusPage(w, http.StatusServiceUnavailable,
					"预览应用当前未运行",
					"该工作区目前处于休眠或停止状态。为防止意外唤醒资源，访客链接不会自动启动工作区；请联系工作区拥有者唤醒后刷新重试。")
				return
			}
			http.Error(w, "preview workspace is sleeping; ask owner to wake it", http.StatusServiceUnavailable)
			return
		}
		if wsUpgrade || r.Method == http.MethodHead {
			w.Header().Set("Retry-After", "5")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "instance stopped; reload preview page to wake", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && wantsHTML(r) {
			p.manager.StartWakeAsyncForAgent(tenantID, agent)
			servePreviewWakingPage(w, tenantID, port)
			return
		}
		holdCtx, cancel := context.WithTimeout(r.Context(), p.wakeHoldTimeout())
		defer cancel()
		var bootErr error
		inst, bootErr = p.manager.EnsureRunningForAgent(holdCtx, tenantID, agent)
		if bootErr != nil {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "instance waking; retry shortly: "+bootErr.Error(), http.StatusServiceUnavailable)
			return
		}
	}

	// Both owner and authorized guest traffic refresh idle activity so active previews don't sleep mid-demo.
	p.manager.TouchTrafficForAgent(tenantID, agent)

	if wsUpgrade {
		p.proxyPreviewWebSocket(w, r, tenantID, agent, port, forwardURI, inst)
		return
	}
	p.proxyPreviewHTTP(w, r, port, forwardURI, pathFallbackPrefix, inst)
}

func (p *Proxy) proxyPreviewHTTP(
	w http.ResponseWriter,
	r *http.Request,
	port int,
	forwardURI string,
	pathFallbackPrefix string,
	inst *orchestrator.ActiveInstance,
) {
	targetURL, err := url.Parse(inst.Handle.Endpoint)
	if err != nil {
		http.Error(w, "invalid upstream endpoint", http.StatusBadGateway)
		return
	}
	origHost := r.Host
	proto := "http"
	if p.isPublicHTTPS || r.TLS != nil {
		proto = "https"
	}

	guestPath := orchestrator.GuestPortProxyPrefix + strconv.Itoa(port)
	subRawPath, rawQuery, _ := strings.Cut(forwardURI, "?")
	if !strings.HasPrefix(subRawPath, "/") {
		subRawPath = "/" + subRawPath
	}
	upstreamRawPath := guestPath + subRawPath
	upstreamDecodedPath, unescErr := url.PathUnescape(upstreamRawPath)
	if unescErr != nil {
		upstreamDecodedPath = upstreamRawPath
	}

	rp := &httputil.ReverseProxy{
		Transport:     inst.Handle.Transport,
		FlushInterval: -1,
		Director: func(outReq *http.Request) {
			outReq.URL.Scheme = targetURL.Scheme
			outReq.URL.Host = targetURL.Host
			outReq.URL.Path = upstreamDecodedPath
			if (&url.URL{Path: upstreamDecodedPath}).EscapedPath() != upstreamRawPath {
				outReq.URL.RawPath = upstreamRawPath
			} else {
				outReq.URL.RawPath = ""
			}
			outReq.URL.RawQuery = rawQuery
			if inst.Handle.UpstreamHost != "" {
				outReq.Host = inst.Handle.UpstreamHost
			} else {
				outReq.Host = origHost
			}
			prepareUpstreamHeaders(outReq.Header, inst.GatewaySecret, false)
			outReq.Header.Set("X-Forwarded-Host", origHost)
			outReq.Header.Set("X-Forwarded-Proto", proto)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Set("X-Robots-Tag", "noindex, nofollow")
			if pathFallbackPrefix != "" {
				resp.Header.Set("Referrer-Policy", "no-referrer")
				rewritePreviewFallbackHeaders(resp.Header, pathFallbackPrefix, origHost, p.isPublicHTTPS)
			} else {
				// Always drop platform cookies and strip Domain= attributes in subdomain mode to prevent
				// cross-tenant cookie tossing across sibling *.preview-base subdomains.
				rewriteSetCookies(resp.Header, "", p.isPublicHTTPS)
			}
			// Friendly HTML error page if nothing is listening on the target port.
			if resp.StatusCode == http.StatusBadGateway &&
				strings.EqualFold(resp.Header.Get(orchestrator.PreviewErrorHeader), "upstream_refused") &&
				wantsHTML(r) {
				_ = resp.Body.Close()
				bodyStr := renderPreviewStatusHTML(
					fmt.Sprintf("端口 %d 暂无服务监听", port),
					fmt.Sprintf("工作区容器已运行，但 127.0.0.1:%d 未接受连接。请确认应用已在工作区内启动并监听该端口（如 Vite/Next.js/Flask），然后点击刷新重试。", port),
					true,
				)
				resp.Header.Del(orchestrator.PreviewErrorHeader)
				resp.Header.Set("Content-Type", "text/html; charset=utf-8")
				resp.Header.Set("Cache-Control", "no-store")
				resp.Header.Set("Content-Length", strconv.Itoa(len(bodyStr)))
				resp.ContentLength = int64(len(bodyStr))
				resp.Body = io.NopCloser(strings.NewReader(bodyStr))
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			if errors.Is(proxyErr, context.Canceled) {
				return
			}
			if wantsHTML(r) {
				servePreviewStatusPage(rw, http.StatusBadGateway, "无法连接预览端口", "与工作区实例的代理连接失败，请确认实例运行正常后重试。")
				return
			}
			http.Error(rw, "preview upstream error", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func rewritePreviewFallbackHeaders(h http.Header, mountPrefix, origHost string, secure bool) {
	if loc := strings.TrimSpace(h.Get("Location")); loc != "" && !strings.ContainsAny(loc, "\r\n\x00") {
		if strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") && !strings.HasPrefix(loc, mountPrefix+"/") && loc != mountPrefix {
			h.Set("Location", mountPrefix+loc)
		} else if origHost != "" && (strings.HasPrefix(loc, "http://") || strings.HasPrefix(loc, "https://")) {
			// Guest proxy rewrites loopback redirects (http://localhost:<port>/foo) to <proto>://<origHost>/foo.
			// In path-fallback mode, also prefix same-origin absolute redirects with mountPrefix.
			if u, err := url.Parse(loc); err == nil && strings.EqualFold(normalizePreviewHost(u.Host, u.Scheme == "https"), normalizePreviewHost(origHost, secure)) {
				p := u.Path
				if p == "" {
					p = "/"
				}
				if !strings.HasPrefix(p, mountPrefix+"/") && p != mountPrefix {
					u.Path = mountPrefix + p
					if u.RawPath != "" {
						u.RawPath = mountPrefix + u.RawPath
					}
					h.Set("Location", u.String())
				}
			}
		}
	}
	rewriteSetCookies(h, mountPrefix+"/", secure)
}

func (p *Proxy) proxyPreviewWebSocket(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agent store.AgentType,
	port int,
	forwardURI string,
	inst *orchestrator.ActiveInstance,
) {
	if inst.Handle == nil || inst.Handle.DialRaw == nil {
		http.Error(w, "websocket tunneling unavailable", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijack unsupported", http.StatusInternalServerError)
		return
	}

	dialCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	upConn, err := inst.Handle.DialRaw(dialCtx)
	cancel()
	if err != nil {
		http.Error(w, "failed to connect preview websocket upstream", http.StatusBadGateway)
		return
	}
	defer upConn.Close()

	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	origHost := r.Host
	proto := "http"
	if p.isPublicHTTPS || r.TLS != nil {
		proto = "https"
	}

	safeForwardURI := forwardURI
	if !strings.HasPrefix(safeForwardURI, "/") || strings.ContainsAny(safeForwardURI, " \t\r\n\x00") {
		safeForwardURI = "/"
	}

	outReq := r.Clone(r.Context())
	outReq.URL = &url.URL{Path: orchestrator.GuestPortWSPath}
	outReq.RequestURI = ""
	if inst.Handle.UpstreamHost != "" {
		outReq.Host = inst.Handle.UpstreamHost
	} else {
		outReq.Host = origHost
	}
	prepareUpstreamHeaders(outReq.Header, inst.GatewaySecret, false)
	outReq.Header.Set(orchestrator.PreviewPortHeader, strconv.Itoa(port))
	outReq.Header.Set(orchestrator.PreviewPathHeader, safeForwardURI)
	outReq.Header.Set("X-Forwarded-Host", origHost)
	outReq.Header.Set("X-Forwarded-Proto", proto)

	if err := outReq.Write(upConn); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	touch := func() {
		p.manager.TouchTrafficForAgent(tenantID, agent)
	}
	go func() {
		var src io.Reader = clientConn
		if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
			src = io.MultiReader(clientBuf, clientConn)
		}
		_ = copyWebSocketStream(upConn, src, false, touch)
		if tc, ok := upConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_ = copyWebSocketStream(clientConn, bufio.NewReader(upConn), true, touch)
		if tc, ok := clientConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	// Wait for the first direction to finish, then give the reverse direction a short drain window
	// so close frames or error responses are not truncated.
	<-done
	drainDeadline := time.Now().Add(2 * time.Second)
	_ = clientConn.SetDeadline(drainDeadline)
	_ = upConn.SetDeadline(drainDeadline)
	<-done
}

func copyWebSocketStream(dst io.Writer, src io.Reader, trackServerHandshake bool, onDataActivity func()) error {
	buf := make([]byte, 32*1024)
	tracker := newWSFrameActivityTracker(trackServerHandshake)
	var lastTouch time.Time
	for {
		n, rErr := src.Read(buf)
		if n > 0 {
			if tracker.feed(buf[:n]) {
				if now := time.Now(); now.Sub(lastTouch) >= 5*time.Second {
					lastTouch = now
					if onDataActivity != nil {
						onDataActivity()
					}
				}
			}
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return wErr
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return nil
			}
			return rErr
		}
	}
}

func renderPreviewStatusHTML(title, message string, showReload bool) string {
	reloadBtn := ""
	if showReload {
		reloadBtn = `<a class="reload-btn" href="">重新加载</a>`
	}
	return fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow">
<title>%s - Harness Cloud Preview</title>
<style>
  body{margin:0;min-height:100vh;display:grid;place-items:center;background:#0f172a;color:#e2e8f0;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;padding:24px;}
  .card{max-width:460px;width:100%%;background:#1e293b;border:1px solid #334155;border-radius:16px;padding:28px;box-shadow:0 20px 50px rgba(0,0,0,.35);}
  h1{margin:0 0 10px;font-size:18px;font-weight:600;color:#f8fafc;}
  p{margin:0;font-size:14px;line-height:1.6;color:#cbd5e1;}
  .reload-btn{display:inline-block;margin-top:18px;padding:9px 18px;border-radius:10px;border:1px solid #334155;background:#2563eb;color:#fff;font-size:14px;font-weight:500;text-decoration:none;}
  .reload-btn:hover{background:#1d4ed8;}
</style>
</head>
<body>
  <div class="card">
    <h1>%s</h1>
    <p>%s</p>
    %s
  </div>
</body>
</html>`, html.EscapeString(title), html.EscapeString(title), html.EscapeString(message), reloadBtn)
}

func servePreviewStatusPage(w http.ResponseWriter, status int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, renderPreviewStatusHTML(title, message, status == http.StatusBadGateway || status == http.StatusServiceUnavailable))
}

func servePreviewWakingPage(w http.ResponseWriter, tenantID string, port int) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, fmt.Sprintf(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="3">
<title>正在唤醒工作区预览 - Harness Cloud</title>
<style>
  body{margin:0;min-height:100vh;display:grid;place-items:center;background:#0f172a;color:#e2e8f0;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;padding:24px;}
  .card{max-width:440px;width:100%%;background:#1e293b;border:1px solid #334155;border-radius:16px;padding:28px;text-align:center;}
  h1{margin:0 0 10px;font-size:18px;color:#f8fafc;}
  p{margin:0;font-size:14px;line-height:1.6;color:#94a3b8;}
</style>
</head>
<body>
  <div class="card">
    <h1>正在唤醒工作区 (%s :%d)…</h1>
    <p>实例启动就绪后将自动刷新进入应用预览页面。</p>
  </div>
</body>
</html>`, html.EscapeString(tenantID), port))
}
