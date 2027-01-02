package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

// isCollaboratorWriteAllowedOrchestratorPath returns true only for safe ticket/eval/thread collaboration actions.
// Owner-only management mutations (settings/*, prompts, setup/*, policy-sync/*, executor/pause, sources/*/labels)
// are blocked for all collaborators to preserve the guest-plugin security boundary against arbitrary command execution.
func isCollaboratorWriteAllowedOrchestratorPath(method, cleanPath string) bool {
	if method != http.MethodPost {
		return false
	}
	if !strings.HasPrefix(cleanPath, "/orchestrator/api/") {
		return false
	}
	rel := strings.TrimPrefix(cleanPath, "/orchestrator/api/")
	parts := strings.Split(rel, "/")
	if len(parts) == 3 {
		switch parts[0] {
		case "tickets":
			return parts[2] == "retry" || parts[2] == "stop"
		case "decisions":
			return parts[2] == "dismiss"
		case "triggers":
			return parts[2] == "requeue"
		case "threads":
			return parts[2] == "unsubscribe"
		}
	}
	return rel == "prompts/preview"
}

// ServeSuperAgentGuestStatus serves GET /s/{tenant}/_status for authenticated owners and collaborators
// so waking pages for shared SuperAgent sessions poll the target tenant's SuperAgent state.
func (p *Proxy) ServeSuperAgentGuestStatus(w http.ResponseWriter, r *http.Request) {
	tenantID := strings.TrimSpace(r.PathValue("tenant"))
	if err := auth.ValidateTenantID(tenantID); err != nil {
		http.Error(w, "invalid tenant path", http.StatusBadRequest)
		return
	}
	principal, err := p.auth.AuthenticateRequest(r)
	if err != nil {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if principal.MustChangePassword {
		http.Error(w, "password change required", http.StatusForbidden)
		return
	}
	if !p.manager.SuperAgentAvailable() {
		http.Error(w, "super-agent is unavailable on this node", http.StatusServiceUnavailable)
		return
	}
	if principal.TenantID != tenantID {
		_, allowed, rErr := p.manager.GetSuperAgentCollaboratorRole(r.Context(), tenantID, principal.TenantID)
		if rErr != nil {
			http.Error(w, "failed to verify super-agent collaborator access", http.StatusInternalServerError)
			return
		}
		if !allowed {
			http.Error(w, "forbidden: collaborator access not granted for this super-agent", http.StatusForbidden)
			return
		}
	}
	st, sErr := p.manager.StatusForAgent(r.Context(), tenantID, store.AgentSuperAgent)
	if sErr != nil {
		http.Error(w, "failed to inspect super-agent status", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tenantId":  tenantID,
		"state":     st.State,
		"lastError": st.LastError,
	})
}

// ServeSuperAgent routes /s/{tenant} and /s/{tenant}/* with owner + collaborator RBAC,
// prefix stripping, Cookie Path rewriting, gateway secret & authoritative actor/role injection,
// and bidirectional WebSocket tunneling to the tenant's AgentSuperAgent instance.
func (p *Proxy) ServeSuperAgent(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/s/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/s/")
	slash := strings.IndexByte(rest, '/')
	var tenantID, strippedPath string
	if slash < 0 {
		tenantID = rest
	} else {
		tenantID = rest[:slash]
		strippedPath = rest[slash:]
	}
	if err := auth.ValidateTenantID(tenantID); err != nil {
		http.Error(w, "invalid tenant path", http.StatusBadRequest)
		return
	}

	cleanPath := path.Clean("/" + strippedPath)
	if cleanPath == "/_status" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		r.SetPathValue("tenant", tenantID)
		p.ServeSuperAgentGuestStatus(w, r)
		return
	}
	forwardPath := cleanPath
	if forwardPath != "/" && strings.HasSuffix(strippedPath, "/") {
		forwardPath += "/"
	}

	wsUpgrade := isWebSocketUpgrade(r)
	passivePoll := !wsUpgrade && slash >= 0 && isPassiveBackgroundPoll(r, cleanPath)
	var (
		principal auth.Principal
		err       error
	)
	if wsUpgrade || passivePoll {
		principal, err = p.auth.AuthenticateRequest(r)
	} else {
		principal, err = p.auth.AuthenticateRequestAndRenew(w, r)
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

	if !p.manager.SuperAgentAvailable() {
		if wantsHTML(r) {
			http.Redirect(w, r, "/account?superAgentUnavailable=1", http.StatusFound)
			return
		}
		http.Error(w, "super-agent is unavailable on this node", http.StatusServiceUnavailable)
		return
	}

	// Determine authoritative guest role: owner vs collaborator-write vs collaborator-view.
	cloudRole := "owner"
	collabTarget := ""
	if principal.TenantID != tenantID {
		role, allowed, rErr := p.manager.GetSuperAgentCollaboratorRole(r.Context(), tenantID, principal.TenantID)
		if rErr != nil {
			http.Error(w, "failed to verify super-agent collaborator access", http.StatusInternalServerError)
			return
		}
		if !allowed {
			http.Error(w, "forbidden: collaborator access not granted for this super-agent", http.StatusForbidden)
			return
		}
		if role == store.SuperAgentRoleView {
			cloudRole = "collaborator-view"
		} else {
			cloudRole = "collaborator-write"
		}
		collabTarget = tenantID
	}

	// Bare mount /s/<tenant> redirects to /s/<tenant>/ so <base href="./"> anchors cleanly.
	if slash < 0 {
		target := "/s/" + tenantID + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	// Block external browser access to internal orchestrator routes.
	if cleanPath == orchestrator.GuestStatusPath || cleanPath == "/_dsh_cloud" || strings.HasPrefix(cleanPath, "/_dsh_cloud/") {
		http.NotFound(w, r)
		return
	}

	// Enforce RBAC on dsh-superagent's management API for collaborators:
	// - collaborator-view: read-only (GET/HEAD only)
	// - collaborator-write: allowlist of ticket/eval/thread actions only; owner-only settings/prompts/setup are blocked.
	if (cleanPath == "/orchestrator" || strings.HasPrefix(cleanPath, "/orchestrator/")) && r.Method != http.MethodGet && r.Method != http.MethodHead {
		if cloudRole == "collaborator-view" {
			http.Error(w, "forbidden: view-only collaborator cannot mutate super-agent management API", http.StatusForbidden)
			return
		}
		if cloudRole == "collaborator-write" && !isCollaboratorWriteAllowedOrchestratorPath(r.Method, cleanPath) {
			http.Error(w, "forbidden: owner-only super-agent configuration endpoint", http.StatusForbidden)
			return
		}
	}

	if wsUpgrade {
		if r.Method != http.MethodGet {
			http.Error(w, "websocket upgrade requires GET", http.StatusMethodNotAllowed)
			return
		}
		if p.auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-origin websocket rejected", http.StatusForbidden)
			return
		}
	} else if principal.AuthViaCookie && p.isUnsafeBrowserCrossOriginForRequest(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}

	inst, running := p.manager.GetRunningForAgent(tenantID, store.AgentSuperAgent)
	if !running {
		if wsUpgrade || passivePoll || r.Method == http.MethodHead {
			w.Header().Set("Retry-After", "5")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "super-agent instance stopped; reload or send an HTTP request to wake", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && (cleanPath == "/" || cleanPath == "/index.html") && wantsHTML(r) {
			p.manager.StartWakeAsyncForAgent(tenantID, store.AgentSuperAgent)
			if collabTarget != "" {
				serveSuperAgentCollabWakingPage(w, tenantID, "/s/"+tenantID+"/")
			} else {
				serveWakingPageForWorkspace(w, tenantID, store.WorkspaceSuperAgent, "/s/"+tenantID+"/")
			}
			return
		}
		holdCtx, cancel := context.WithTimeout(r.Context(), p.wakeHoldTimeout())
		defer cancel()
		var bootErr error
		inst, bootErr = p.manager.EnsureRunningForAgent(holdCtx, tenantID, store.AgentSuperAgent)
		if bootErr != nil {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "super-agent waking; retry shortly: "+bootErr.Error(), http.StatusServiceUnavailable)
			return
		}
	}

	if wsUpgrade {
		p.proxyWebSocketWithIdentity(w, r, tenantID, store.AgentSuperAgent, store.WorkspaceSuperAgent, forwardPath, inst, false, principal.TenantID, cloudRole)
		return
	}
	p.proxyHTTPWithIdentity(w, r, tenantID, store.AgentSuperAgent, store.WorkspaceSuperAgent, forwardPath, inst, !passivePoll, false, principal.TenantID, collabTarget, principal.TenantID, cloudRole)
}
