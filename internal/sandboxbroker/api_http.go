package sandboxbroker

import (
	"errors"
	"net/http"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/httputil"
)

const sandboxAPIPrefix = "/internal/sandbox/v1/"

// Handler returns an http.Handler serving the complete /internal/sandbox/v1/* HTTP & WebSocket contract (PROJECT.md § 2).
func (b *Broker) Handler() http.Handler {
	return b
}

// ServeHTTP dispatches /internal/sandbox/v1/* with two-stage authentication (401) and tenant/lease authorization (403)
// without http.ServeMux path-cleaning 301 redirects.
func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	authedTenantID, authErr := b.authenticator.AuthenticateRequest(r)
	if authErr != nil {
		if errors.Is(authErr, ErrBrokerForbidden) {
			httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, authErr.Error())
			return
		}
		httputil.WriteAPIError(w, http.StatusUnauthorized, httputil.ErrCodeUnauthorized, authErr.Error())
		return
	}

	rawPath := r.URL.Path
	if hasDotDotSegment(rawPath) || hasDotDotSegment(r.URL.EscapedPath()) {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "path traversal is not allowed")
		return
	}
	if !strings.HasPrefix(rawPath, sandboxAPIPrefix) {
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "unknown sandbox broker route")
		return
	}
	sub := strings.TrimPrefix(rawPath, sandboxAPIPrefix)

	switch {
	case sub == "leases/acquire":
		b.handleLeaseAcquire(w, r, authedTenantID)
	case sub == "leases/renew":
		b.handleLeaseRenew(w, r, authedTenantID)
	case sub == "leases/release":
		b.handleLeaseRelease(w, r, authedTenantID)
	case sub == "state":
		b.handleGetState(w, r, authedTenantID)
	case sub == "exec":
		b.handleExec(w, r, authedTenantID)
	case sub == "kill":
		b.handleKill(w, r, authedTenantID)
	case sub == "fs":
		b.handleFS(w, r, authedTenantID)
	case sub == "pty":
		b.handlePTYWebSocket(w, r, authedTenantID)
	case sub == "pty/activity":
		b.handlePTYActivity(w, r, authedTenantID)
	case sub == "ports":
		b.handleDiscoverPorts(w, r, authedTenantID)
	case sub == "port-ws":
		b.handlePortWebSocketUpgrade(w, r, authedTenantID)
	case strings.HasPrefix(sub, "port/"):
		b.handlePortHTTPProxy(w, r, authedTenantID, strings.TrimPrefix(sub, "port/"))
	case sub == "artifacts/promote":
		b.handleArtifactPromote(w, r, authedTenantID)
	default:
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "unknown sandbox broker endpoint")
	}
}

func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		lower := strings.ToLower(seg)
		if lower == ".." || lower == "%2e%2e" || lower == ".%2e" || lower == "%2e." || strings.Contains(lower, "%252e") {
			return true
		}
	}
	return false
}

func authorizeTenantParam(w http.ResponseWriter, authedTenantID, requestedTenantID string) (string, bool) {
	req := strings.TrimSpace(requestedTenantID)
	if req == "" {
		return authedTenantID, true
	}
	if req != authedTenantID {
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, "cross-tenant access forbidden")
		return "", false
	}
	return authedTenantID, true
}

func writeBrokerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrLeaseTenantMismatch),
		errors.Is(err, ErrTaintViolation),
		errors.Is(err, ErrBrokerForbidden),
		errors.Is(err, ErrSymlinkDisallowed),
		errors.Is(err, ErrReadOnlySandboxMount),
		errors.Is(err, ErrProtectedSandboxPath),
		errors.Is(err, artifactstore.ErrArtifactSymlink),
		errors.Is(err, artifactstore.ErrArtifactForbidden):
		httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeForbidden, err.Error())

	case errors.Is(err, ErrLeaseNotFound),
		errors.Is(err, ErrFSNotFound),
		errors.Is(err, artifactstore.ErrArtifactNotFound):
		httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, err.Error())

	case errors.Is(err, ErrMaxPerTenantReached):
		httputil.WriteAPIError(w, http.StatusTooManyRequests, httputil.ErrCodeRateLimited, err.Error())

	case errors.Is(err, ErrMaxRunningSandboxesReached),
		errors.Is(err, ErrBrokerShuttingDown):
		httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, err.Error())

	case errors.Is(err, ErrDiskQuotaExceeded),
		errors.Is(err, artifactstore.ErrArtifactQuotaExceeded):
		httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeDiskQuotaExceeded, err.Error())

	case errors.Is(err, ErrFSTooLarge),
		errors.Is(err, artifactstore.ErrArtifactTooLarge):
		httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, err.Error())

	case errors.Is(err, ErrFSAlreadyExists),
		errors.Is(err, ErrFSVersionMismatch),
		errors.Is(err, ErrSandboxNotActive):
		httputil.WriteAPIError(w, http.StatusConflict, httputil.ErrCodeConflict, err.Error())

	case errors.Is(err, ErrInvalidSandboxPath),
		errors.Is(err, ErrFSNotRegular),
		errors.Is(err, ErrFSNotDirectory),
		errors.Is(err, ErrDisallowedPreviewPort),
		errors.Is(err, ErrInvalidPTYShell),
		errors.Is(err, ErrInvalidPTYTerm),
		errors.Is(err, artifactstore.ErrInvalidArtifactPath),
		errors.Is(err, artifactstore.ErrArtifactNotRegular):
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())

	default:
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
	}
}

func (b *Broker) handleLeaseAcquire(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodPost {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	var req AcquireRequest
	if err := httputil.DecodeJSON(w, r, 64<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	tenantID, ok := authorizeTenantParam(w, authedTenantID, req.TenantID)
	if !ok {
		return
	}
	req.TenantID = tenantID

	resp, err := b.AcquireLease(r.Context(), req)
	if err != nil {
		writeBrokerError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (b *Broker) handleLeaseRenew(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodPost {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	var req RenewRequest
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	resp, err := b.RenewLease(r.Context(), authedTenantID, req)
	if err != nil {
		writeBrokerError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (b *Broker) handleLeaseRelease(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodPost {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	var req ReleaseRequest
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	resp, err := b.ReleaseLease(r.Context(), authedTenantID, req.LeaseID)
	if err != nil {
		writeBrokerError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (b *Broker) handleGetState(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodGet {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	tenantID, ok := authorizeTenantParam(w, authedTenantID, r.URL.Query().Get("tenantId"))
	if !ok {
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	snap := b.GetState(tenantID, sessionID)
	httputil.WriteJSON(w, http.StatusOK, snap)
}

func (b *Broker) handleExec(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodPost {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	var req ExecRequest
	if err := httputil.DecodeJSON(w, r, 16<<20, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	if _, ok := authorizeTenantParam(w, authedTenantID, req.TenantID); !ok {
		return
	}
	resp, err := b.Exec(r.Context(), authedTenantID, req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeBrokerError(w, err)
		return
	}
	if resp.PromotedArtifacts == nil {
		resp.PromotedArtifacts = make([]artifactstore.PromoteResponse, 0)
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (b *Broker) handleKill(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodPost {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	var req KillRequest
	if err := httputil.DecodeJSON(w, r, 32<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	if _, ok := authorizeTenantParam(w, authedTenantID, req.TenantID); !ok {
		return
	}
	resp, err := b.Kill(r.Context(), authedTenantID, req)
	if err != nil {
		writeBrokerError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

func (b *Broker) handleArtifactPromote(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodPost {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	var req artifactstore.PromoteRequest
	if err := httputil.DecodeJSON(w, r, 64<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}
	if _, ok := authorizeTenantParam(w, authedTenantID, req.TenantID); !ok {
		return
	}
	resp, err := b.PromoteArtifact(r.Context(), authedTenantID, req)
	if err != nil {
		writeBrokerError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}
