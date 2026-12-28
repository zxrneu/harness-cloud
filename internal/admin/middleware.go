package admin

import (
	"net/http"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/httputil"
)

// requireAdmin authenticates the request as an administrator before invoking next.
func (h *Handler) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, status, err := h.auth.AuthenticateAdminAndRenew(w, r); err != nil {
			code := httputil.ErrCodeUnauthorized
			if status == http.StatusForbidden {
				code = httputil.ErrCodeForbidden
			} else if status >= 500 {
				code = httputil.ErrCodeServiceUnavailable
			}
			httputil.WriteAPIError(w, status, code, err.Error())
			return
		}
		next(w, r)
	}
}

// requireAdminMutate authenticates the request as an administrator and rejects cross-site
// mutating requests (CSRF protection via Fetch Metadata and Origin checks).
func (h *Handler) requireAdminMutate(next http.HandlerFunc) http.HandlerFunc {
	return h.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if h.auth.IsCrossSiteRequest(r) {
			httputil.WriteAPIError(w, http.StatusForbidden, httputil.ErrCodeCSRFBlocked, "cross-site request rejected")
			return
		}
		next(w, r)
	})
}

// requireRuntimeCfg ensures the dynamic runtime configuration store is attached (else 501).
func (h *Handler) requireRuntimeCfg(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.runtimeCfg == nil {
			httputil.WriteAPIError(w, http.StatusNotImplemented, httputil.ErrCodeServiceUnavailable, "runtime configuration store is not enabled")
			return
		}
		next(w, r)
	}
}

// requireManager ensures the orchestrator manager is attached (else 503).
func (h *Handler) requireManager(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.manager == nil {
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "orchestrator manager unavailable")
			return
		}
		next(w, r)
	}
}

// requireStore ensures the SQLite control-plane store is attached (else 503).
func (h *Handler) requireStore(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.store == nil {
			httputil.WriteAPIError(w, http.StatusServiceUnavailable, httputil.ErrCodeServiceUnavailable, "store unavailable")
			return
		}
		next(w, r)
	}
}

// withTenantID extracts and validates the {tenantId} path parameter via auth.ValidateTenantID.
func (h *Handler) withTenantID(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tenantID := r.PathValue("tenantId")
		if err := auth.ValidateTenantID(tenantID); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		next(w, r, tenantID)
	}
}

// withUsername extracts, normalizes, and validates the {username} path parameter.
// Uses auth.ValidateTenantID (not ValidateUsername) to support adopted historical tenants.
func (h *Handler) withUsername(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		username := auth.NormalizeUsername(r.PathValue("username"))
		if err := auth.ValidateTenantID(username); err != nil {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid username")
			return
		}
		next(w, r, username)
	}
}

// withProviderID extracts and validates the {providerId} path parameter against providerIDPattern.
func (h *Handler) withProviderID(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		providerID := r.PathValue("providerId")
		if !providerIDPattern.MatchString(providerID) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid provider id")
			return
		}
		next(w, r, providerID)
	}
}
