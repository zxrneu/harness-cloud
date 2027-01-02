package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func (p *Proxy) setWorkspaceCookie(w http.ResponseWriter, ws store.WorkspaceKind) {
	ws = store.NormalizeWorkspaceKindOrDefault(string(ws))
	http.SetCookie(w, &http.Cookie{
		Name:     WorkspaceCookieName,
		Value:    string(ws),
		Path:     "/",
		MaxAge:   30 * 24 * 3600,
		HttpOnly: true,
		Secure:   p.isPublicHTTPS,
		SameSite: http.SameSiteLaxMode,
	})
}

func (p *Proxy) readWorkspaceCookie(r *http.Request) store.WorkspaceKind {
	c, err := r.Cookie(WorkspaceCookieName)
	if err != nil {
		return ""
	}
	ws, err := store.NormalizeWorkspaceKind(c.Value)
	if err != nil {
		return ""
	}
	return ws
}

func (p *Proxy) resolveEffectiveWorkspace(r *http.Request, principal auth.Principal) store.WorkspaceKind {
	piAvail := p.manager.PiAvailable()
	saAvail := p.manager.SuperAgentAvailable()
	isAvail := func(ws store.WorkspaceKind) bool {
		switch ws {
		case store.WorkspaceDSH:
			return true
		case store.WorkspaceSuperAgent:
			return saAvail
		default:
			return piAvail
		}
	}
	if ws := p.readWorkspaceCookie(r); ws != "" {
		if isAvail(ws) {
			return ws
		}
		return store.WorkspaceDSH
	}
	if principal.DefaultWorkspace != "" {
		ws := store.NormalizeWorkspaceKindOrDefault(string(principal.DefaultWorkspace))
		if isAvail(ws) {
			return ws
		}
		return store.WorkspaceDSH
	}
	cfgWS := store.NormalizeWorkspaceKindOrDefault(p.manager.ConfigSnapshot().DefaultWorkspace)
	if isAvail(cfgWS) {
		return cfgWS
	}
	return store.WorkspaceDSH
}

// ServeRoot is retained as an alias for ServeRootOrPi for backward compatibility.
func (p *Proxy) ServeRoot(w http.ResponseWriter, r *http.Request) {
	p.ServeRootOrPi(w, r)
}

// ServeWorkspaceSwitch handles GET /w/{workspace} (dsh | pi-web | pi-roam), updating the active
// workspace cookie, waking the target agent container if needed, and initiating seamless Pi Roam owner SSO.
func (p *Proxy) ServeWorkspaceSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	wsRaw := r.PathValue("workspace")
	if wsRaw == "" {
		wsRaw = strings.Trim(strings.TrimPrefix(r.URL.Path, "/w/"), "/")
	}
	ws, err := store.NormalizeWorkspaceKind(wsRaw)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	principal, err := p.auth.AuthenticateRequestAndRenew(w, r)
	if err != nil {
		if wantsHTML(r) {
			http.Redirect(w, r, "/auth/login?next="+url.QueryEscape("/w/"+string(ws)), http.StatusFound)
			return
		}
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if principal.MustChangePassword {
		if wantsHTML(r) {
			http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
			return
		}
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}

	prevRoamTarget := p.readRoamTargetCookie(r)

	if ws == store.WorkspaceDSH {
		p.clearRoamTargetCookie(w)
		p.setWorkspaceCookie(w, store.WorkspaceDSH)
		http.Redirect(w, r, "/u/"+principal.TenantID+"/", http.StatusFound)
		return
	}

	if ws == store.WorkspaceSuperAgent {
		if !p.manager.SuperAgentAvailable() {
			if wantsHTML(r) {
				http.Redirect(w, r, "/account?superAgentUnavailable=1", http.StatusFound)
				return
			}
			http.Error(w, "super-agent is unavailable on this node", http.StatusServiceUnavailable)
			return
		}
		p.clearRoamTargetCookie(w)
		p.setWorkspaceCookie(w, store.WorkspaceSuperAgent)
		http.Redirect(w, r, "/s/"+principal.TenantID+"/", http.StatusFound)
		return
	}

	if !p.manager.PiAvailable() {
		if wantsHTML(r) {
			http.Redirect(w, r, "/account?piUnavailable=1", http.StatusFound)
			return
		}
		http.Error(w, "pi agent is unavailable on this node", http.StatusServiceUnavailable)
		return
	}

	p.clearRoamTargetCookie(w)
	p.setWorkspaceCookie(w, ws)

	inst, running := p.manager.GetRunningForAgent(principal.TenantID, store.AgentPi)
	if !running {
		if r.Method == http.MethodHead {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		p.manager.StartWakeAsyncForAgent(principal.TenantID, store.AgentPi)
		targetURL := "/"
		if ws == store.WorkspacePiRoam {
			targetURL = "/w/pi-roam"
		}
		serveWakingPageForWorkspace(w, principal.TenantID, ws, targetURL)
		return
	}

	if ws == store.WorkspacePiWeb {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	stashPrevCollab := prevRoamTarget != "" && prevRoamTarget != principal.TenantID && r.Method == http.MethodGet
	p.servePiRoamSSO(w, r, principal.TenantID, inst, stashPrevCollab)
}

func (p *Proxy) servePiRoamSSO(w http.ResponseWriter, r *http.Request, tenantID string, inst *orchestrator.ActiveInstance, stashPrevCollab bool) {
	targetURL, err := url.Parse(inst.Handle.Endpoint)
	if err != nil {
		http.Error(w, "invalid upstream endpoint", http.StatusBadGateway)
		return
	}
	targetURL.Path = orchestrator.PiRoamSSOPath
	targetURL.RawQuery = ""

	ssoCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ssoCtx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		http.Error(w, "failed to prepare pi roam sso request", http.StatusInternalServerError)
		return
	}
	req.Host = r.Host
	req.Header.Set(orchestrator.GatewaySecretHeader, inst.GatewaySecret)
	if p.isPublicHTTPS {
		req.Header.Set("X-Forwarded-Proto", "https")
	} else {
		req.Header.Set("X-Forwarded-Proto", "http")
	}

	client := &http.Client{
		Transport: inst.Handle.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if !errors.Is(err, context.Canceled) && r.Context().Err() == nil {
			go p.manager.EvictIfUnhealthy(tenantID, inst)
		}
		w.Header().Set("Retry-After", "2")
		http.Error(w, "pi roam sso unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusSeeOther || resp.StatusCode == http.StatusTemporaryRedirect {
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if isSafePiRoamSSOLocation(loc) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			p.manager.TouchTrafficForAgent(tenantID, store.AgentPi)
			w.Header().Set("Cache-Control", "no-store")
			if stashPrevCollab {
				serveRoamTargetHandoff(w, tenantID, loc, true)
				return
			}
			http.Redirect(w, r, loc, http.StatusFound)
			return
		}
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	msg := strings.TrimSpace(string(bodyBytes))
	if msg == "" {
		msg = "pi roam owner sign-in failed"
	}
	w.Header().Set("Retry-After", "2")
	http.Error(w, msg, http.StatusServiceUnavailable)
}

func isSafePiRoamSSOLocation(loc string) bool {
	if loc == "" || strings.ContainsAny(loc, "\r\n\\") {
		return false
	}
	if !strings.HasPrefix(loc, "/_pi-roam/") && !strings.HasPrefix(loc, "/_p4/") {
		return false
	}
	basePath := loc
	if idx := strings.IndexAny(basePath, "?#"); idx >= 0 {
		basePath = basePath[:idx]
	}
	for _, seg := range strings.Split(basePath, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// ServeRootOrPi serves the catch-all "/" route:
//   - On "/", redirects DSH users to /u/{tenant}/ or proxies active Pi Web / Pi Roam workspaces.
//   - On non-reserved subpaths, deterministically routes Pi Web and Pi Roam assets, APIs, and WebSockets
//     without waking Pi for unknown paths when the user is in DSH mode.
func (p *Proxy) ServeRootOrPi(w http.ResponseWriter, r *http.Request) {
	cleanPath := path.Clean("/" + r.URL.Path)
	forwardPath := cleanPath
	if forwardPath != "/" && strings.HasSuffix(r.URL.Path, "/") {
		forwardPath += "/"
	}

	if cleanPath == orchestrator.GuestStatusPath || cleanPath == "/_dsh_cloud" || strings.HasPrefix(cleanPath, "/_dsh_cloud/") {
		http.NotFound(w, r)
		return
	}

	wsUpgrade := isWebSocketUpgrade(r)
	roamTarget := p.readRoamTargetCookie(r)
	cookieWS := p.readWorkspaceCookie(r)

	if r.URL.Path == "/" {
		allowForeignBearer := cookieWS == store.WorkspacePiRoam || roamTarget != ""
		var (
			principal auth.Principal
			err       error
		)
		if wsUpgrade {
			if allowForeignBearer {
				principal, err = p.auth.AuthenticateRequestAllowingForeignBearer(r)
			} else {
				principal, err = p.auth.AuthenticateRequest(r)
			}
		} else {
			if allowForeignBearer {
				principal, err = p.auth.AuthenticateRequestAndRenewAllowingForeignBearer(w, r)
			} else {
				principal, err = p.auth.AuthenticateRequestAndRenew(w, r)
			}
		}

		// External anonymous guest or logged-in collaborator targeting another tenant's Pi Roam.
		if roamTarget != "" && cookieWS == store.WorkspacePiRoam && p.manager.PiAvailable() && (err != nil || roamTarget != principal.TenantID) {
			allowed, allowErr := p.manager.PiRoamSharingAllowed(r.Context(), roamTarget)
			if allowErr != nil {
				http.Error(w, "failed to verify pi roam collaboration access", http.StatusInternalServerError)
				return
			}
			if !allowed {
				p.clearRoamTargetCookie(w)
				http.Error(w, "pi roam collaboration is disabled for this workspace", http.StatusForbidden)
				return
			}
			p.servePiGuestRequest(w, r, roamTarget, principal, err == nil, "/", "/")
			return
		}

		if err != nil {
			if !wsUpgrade && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				http.Redirect(w, r, "/auth/login", http.StatusFound)
				return
			}
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if principal.MustChangePassword {
			if wantsHTML(r) {
				http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
				return
			}
			http.Error(w, "password change required", http.StatusForbidden)
			return
		}

		ws := p.resolveEffectiveWorkspace(r, principal)
		if ws == store.WorkspaceDSH {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			http.Redirect(w, r, "/u/"+principal.TenantID+"/", http.StatusFound)
			return
		}
		if ws == store.WorkspaceSuperAgent {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			http.Redirect(w, r, "/s/"+principal.TenantID+"/", http.StatusFound)
			return
		}
		// When a user whose default workspace is pi-roam visits "/" without an active pi-roam workspace
		// cookie yet, route through /w/pi-roam so the workspace cookie is set and Pi Roam owner SSO runs.
		if ws == store.WorkspacePiRoam && cookieWS != store.WorkspacePiRoam && !wsUpgrade && r.Method == http.MethodGet {
			http.Redirect(w, r, "/w/pi-roam", http.StatusFound)
			return
		}
		if ws == store.WorkspacePiWeb && cookieWS == "" && !wsUpgrade {
			p.setWorkspaceCookie(w, store.WorkspacePiWeb)
		}
		p.servePiRequest(w, r, principal, ws, "/", "/")
		return
	}

	targetWS, matched := resolvePiUIForSubpath(cleanPath, cookieWS)
	if !matched || !p.manager.PiAvailable() {
		http.NotFound(w, r)
		return
	}

	passivePoll := !wsUpgrade && isPiPassivePoll(r, cleanPath)
	allowForeignBearer := targetWS == store.WorkspacePiRoam
	var (
		principal auth.Principal
		err       error
	)
	if wsUpgrade || passivePoll {
		if allowForeignBearer {
			principal, err = p.auth.AuthenticateRequestAllowingForeignBearer(r)
		} else {
			principal, err = p.auth.AuthenticateRequest(r)
		}
	} else {
		if allowForeignBearer {
			principal, err = p.auth.AuthenticateRequestAndRenewAllowingForeignBearer(w, r)
		} else {
			principal, err = p.auth.AuthenticateRequestAndRenew(w, r)
		}
	}

	// Strictly only Pi Roam paths may route to a collaborator/guest target; pi-web always requires owner auth.
	if targetWS == store.WorkspacePiRoam && roamTarget != "" && (err != nil || roamTarget != principal.TenantID) {
		allowed, allowErr := p.manager.PiRoamSharingAllowed(r.Context(), roamTarget)
		if allowErr != nil {
			http.Error(w, "failed to verify pi roam collaboration access", http.StatusInternalServerError)
			return
		}
		if !allowed {
			p.clearRoamTargetCookie(w)
			http.Error(w, "pi roam collaboration is disabled for this workspace", http.StatusForbidden)
			return
		}
		p.servePiGuestRequest(w, r, roamTarget, principal, err == nil, cleanPath, forwardPath)
		return
	}

	if err != nil {
		if wantsHTML(r) {
			loginTarget := "/auth/login"
			if next := auth.SanitizeNextURL(r.URL.RequestURI()); next != "" {
				loginTarget += "?next=" + url.QueryEscape(next)
			}
			http.Redirect(w, r, loginTarget, http.StatusFound)
			return
		}
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if principal.MustChangePassword {
		if wantsHTML(r) {
			http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
			return
		}
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}

	p.servePiRequest(w, r, principal, targetWS, cleanPath, forwardPath)
}

func resolvePiUIForSubpath(cleanPath string, cookieWS store.WorkspaceKind) (store.WorkspaceKind, bool) {
	switch {
	case cleanPath == "/_next" || strings.HasPrefix(cleanPath, "/_next/"),
		cleanPath == "/api" || strings.HasPrefix(cleanPath, "/api/"),
		cleanPath == "/sw.js":
		return store.WorkspacePiWeb, true
	case cleanPath == "/manifest.webmanifest":
		if cookieWS == store.WorkspacePiRoam {
			return store.WorkspacePiRoam, true
		}
		return store.WorkspacePiWeb, true
	case cleanPath == "/_pi-roam" || strings.HasPrefix(cleanPath, "/_pi-roam/"),
		cleanPath == "/_p4" || strings.HasPrefix(cleanPath, "/_p4/"),
		cleanPath == "/_chord" || strings.HasPrefix(cleanPath, "/_chord/"),
		cleanPath == "/chord" || strings.HasPrefix(cleanPath, "/chord/"),
		cleanPath == "/x" || strings.HasPrefix(cleanPath, "/x/"),
		cleanPath == "/v1" || strings.HasPrefix(cleanPath, "/v1/"):
		return store.WorkspacePiRoam, true
	case strings.HasPrefix(cleanPath, "/w/") &&
		cleanPath != "/w/dsh" &&
		cleanPath != "/w/pi-web" &&
		cleanPath != "/w/pi-roam" &&
		cleanPath != "/w/superagent":
		if cookieWS == store.WorkspacePiRoam {
			return store.WorkspacePiRoam, true
		}
		return "", false
	}
	if cookieWS == store.WorkspacePiWeb || cookieWS == store.WorkspacePiRoam {
		return cookieWS, true
	}
	return "", false
}

func isPiPassivePoll(r *http.Request, cleanPath string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch cleanPath {
	case "/sw.js",
		"/manifest.webmanifest",
		"/favicon.ico",
		"/robots.txt",
		"/apple-touch-icon.png",
		"/apple-touch-icon-precomposed.png":
		return true
	case "/api/sessions":
		return r.URL.Query().Get("summary") == "1"
	default:
		return strings.HasPrefix(cleanPath, "/apple-touch-icon-") && strings.HasSuffix(cleanPath, ".png")
	}
}

func (p *Proxy) servePiRequest(w http.ResponseWriter, r *http.Request, principal auth.Principal, targetWS store.WorkspaceKind, cleanPath, forwardPath string) {
	wsUpgrade := isWebSocketUpgrade(r)
	passivePoll := !wsUpgrade && isPiPassivePoll(r, cleanPath)

	if wsUpgrade {
		if r.Method != http.MethodGet {
			http.Error(w, "websocket upgrade requires GET", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-origin websocket rejected", http.StatusForbidden)
			return
		}
	} else if principal.AuthViaCookie && isUnsafeBrowserCrossOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}

	inst, running := p.manager.GetRunningForAgent(principal.TenantID, store.AgentPi)
	if !running {
		if wsUpgrade || passivePoll || r.Method == http.MethodHead {
			w.Header().Set("Retry-After", "5")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "pi instance stopped; reload or open /w/pi-web to wake", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && wantsHTML(r) && (cleanPath == "/" || cleanPath == "/index.html" || strings.HasPrefix(cleanPath, "/_pi-roam/") || (targetWS == store.WorkspacePiRoam && strings.HasPrefix(cleanPath, "/w/"))) {
			p.manager.StartWakeAsyncForAgent(principal.TenantID, store.AgentPi)
			targetURL := "/"
			if targetWS == store.WorkspacePiRoam {
				targetURL = "/w/pi-roam"
			}
			serveWakingPageForWorkspace(w, principal.TenantID, targetWS, targetURL)
			return
		}
		holdCtx, cancel := context.WithTimeout(r.Context(), p.wakeHoldTimeout())
		defer cancel()
		var bootErr error
		inst, bootErr = p.manager.EnsureRunningForAgent(holdCtx, principal.TenantID, store.AgentPi)
		if bootErr != nil {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "pi instance waking; retry shortly: "+bootErr.Error(), http.StatusServiceUnavailable)
			return
		}
	}

	preserveAuth := principal.AuthViaCookie && targetWS == store.WorkspacePiRoam
	if wsUpgrade {
		p.proxyWebSocket(w, r, principal.TenantID, store.AgentPi, targetWS, forwardPath, inst, preserveAuth)
		return
	}
	p.proxyHTTP(w, r, principal.TenantID, store.AgentPi, targetWS, forwardPath, inst, !passivePoll, preserveAuth)
}
