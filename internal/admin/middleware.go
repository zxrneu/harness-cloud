package admin

import (
	"net/http"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
)

// requireAdmin authenticates the request as an administrator before invoking next.
func (h *Handler) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, status, err := h.auth.AuthenticateAdmin(r); err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		next(w, r)
	}
}

// requireAdminMutate authenticates the request as an administrator and rejects cross-site
// mutating requests (CSRF protection via Fetch Metadata and Origin checks).
func (h *Handler) requireAdminMutate(next http.HandlerFunc) http.HandlerFunc {
	return h.requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

// requireRuntimeCfg ensures the dynamic runtime configuration store is attached (else 501).
func (h *Handler) requireRuntimeCfg(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.runtimeCfg == nil {
			http.Error(w, "runtime configuration store is not enabled", http.StatusNotImplemented)
			return
		}
		next(w, r)
	}
}

// requireManager ensures the orchestrator manager is attached (else 503).
func (h *Handler) requireManager(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.manager == nil {
			http.Error(w, "orchestrator manager unavailable", http.StatusServiceUnavailable)
			return
		}
		next(w, r)
	}
}

// requireStore ensures the SQLite control-plane store is attached (else 503).
func (h *Handler) requireStore(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.store == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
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
			http.Error(w, err.Error(), http.StatusBadRequest)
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
			http.Error(w, "invalid username", http.StatusBadRequest)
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
			http.Error(w, "invalid provider id", http.StatusBadRequest)
			return
		}
		next(w, r, providerID)
	}
}
