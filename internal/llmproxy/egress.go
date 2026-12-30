package llmproxy

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/sandboxbroker"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// HeaderHMACTenantID carries the authenticated tenant ID from a resident multi-tenant DSH Host.
	HeaderHMACTenantID = "X-DSH-Tenant-ID"
	// HeaderHMACTimestamp carries the Unix seconds timestamp used for replay-bounded HMAC verification.
	HeaderHMACTimestamp = "X-DSH-Timestamp"
	// HeaderHMACSignature carries hex(HMAC-SHA256(secret, method + "\n" + path + "\n" + tenantId + "\n" + ts)).
	HeaderHMACSignature = "X-DSH-Signature"
	hmacSkewWindow      = 5 * time.Minute
)

type sandboxTokenRegistry struct {
	*sandboxbroker.MemoryEgressTokenManager
}

func newSandboxTokenRegistry() *sandboxTokenRegistry {
	return &sandboxTokenRegistry{
		MemoryEgressTokenManager: sandboxbroker.NewMemoryEgressTokenManager(),
	}
}

// Compile-time check that *Proxy directly implements sandboxbroker.EgressTokenManager.
var _ sandboxbroker.EgressTokenManager = (*Proxy)(nil)

// SetHMACSecret configures the shared secret used by a resident multi-tenant DSH Host to authenticate
// per-tenant LLM/BYOK calls directly against the host-side Egress Credential Proxy without holding upstream keys.
func (p *Proxy) SetHMACSecret(secret string) {
	p.mu.Lock()
	if strings.TrimSpace(secret) == "" {
		p.hmacSecret = nil
	} else {
		p.hmacSecret = []byte(strings.TrimSpace(secret))
	}
	p.mu.Unlock()
}

// FreezeInstance marks the active virtual token for (tenantID, agentType) as temporarily frozen (Plan C+ pause)
// so a paused MicroVM cannot call upstream LLMs while retaining the same token string across fast Resume.
func (p *Proxy) FreezeInstance(tenantID, agentType string) bool {
	instKey := tokenInstanceKey(tenantID, agentType)
	p.mu.Lock()
	defer p.mu.Unlock()
	tokHash, ok := p.byInstance[instKey]
	if !ok {
		return false
	}
	rec, exists := p.byToken[tokHash]
	if !exists {
		return false
	}
	rec.Frozen = true
	p.byToken[tokHash] = rec
	return true
}

// UnfreezeInstance re-activates a previously frozen virtual token for (tenantID, agentType) upon Plan C+ Resume.
func (p *Proxy) UnfreezeInstance(tenantID, agentType string) bool {
	instKey := tokenInstanceKey(tenantID, agentType)
	p.mu.Lock()
	defer p.mu.Unlock()
	tokHash, ok := p.byInstance[instKey]
	if !ok {
		return false
	}
	rec, exists := p.byToken[tokHash]
	if !exists {
		return false
	}
	rec.Frozen = false
	p.byToken[tokHash] = rec
	return true
}

// HasActiveToken reports whether (tenantID, agentType) currently holds a virtual token (active or frozen).
func (p *Proxy) HasActiveToken(tenantID, agentType string) (exists bool, frozen bool) {
	instKey := tokenInstanceKey(tenantID, agentType)
	p.mu.RLock()
	defer p.mu.RUnlock()
	tokHash, ok := p.byInstance[instKey]
	if !ok {
		return false, false
	}
	rec, found := p.byToken[tokHash]
	if !found {
		return false, false
	}
	return true, rec.Frozen
}

// IssueSandboxToken implements sandboxbroker.EgressTokenManager.
func (p *Proxy) IssueSandboxToken(req sandboxbroker.EgressTokenIssueRequest) (string, error) {
	return p.sandboxTokens.IssueSandboxToken(req)
}

// ExtendLeaseToken implements sandboxbroker.EgressTokenManager.
func (p *Proxy) ExtendLeaseToken(leaseID string, newExpiresAt time.Time) {
	p.sandboxTokens.ExtendLeaseToken(leaseID, newExpiresAt)
}

// RevokeLeaseToken implements sandboxbroker.EgressTokenManager.
func (p *Proxy) RevokeLeaseToken(leaseID string) {
	p.sandboxTokens.RevokeLeaseToken(leaseID)
}

// RevokeSandboxTokens implements sandboxbroker.EgressTokenManager.
func (p *Proxy) RevokeSandboxTokens(sandboxID string) {
	p.sandboxTokens.RevokeSandboxTokens(sandboxID)
}

// SignInternalHMAC computes the replay-bounded HMAC signature for trusted resident-host -> egress-proxy requests.
func SignInternalHMAC(secret, method, reqPath, tenantID string, ts int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strings.ToUpper(strings.TrimSpace(method))))
	mac.Write([]byte("\n"))
	mac.Write([]byte(reqPath))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strings.TrimSpace(tenantID)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *Proxy) verifyInternalHMAC(r *http.Request) (string, bool) {
	p.mu.RLock()
	secret := p.hmacSecret
	p.mu.RUnlock()
	if len(secret) == 0 {
		return "", false
	}
	tenants := r.Header.Values(HeaderHMACTenantID)
	tss := r.Header.Values(HeaderHMACTimestamp)
	sigs := r.Header.Values(HeaderHMACSignature)
	if len(tenants) != 1 || len(tss) != 1 || len(sigs) != 1 {
		return "", false
	}
	tenantID := strings.TrimSpace(tenants[0])
	tsStr := strings.TrimSpace(tss[0])
	sigHex := strings.TrimSpace(sigs[0])
	if tenantID == "" || tsStr == "" || sigHex == "" {
		return "", false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "", false
	}
	skew := time.Since(time.Unix(ts, 0))
	if skew < -hmacSkewWindow || skew > hmacSkewWindow {
		return "", false
	}
	expected := SignInternalHMAC(string(secret), r.Method, r.URL.Path, tenantID, ts)
	gotBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		return "", false
	}
	expBytes, _ := hex.DecodeString(expected)
	if !hmac.Equal(gotBytes, expBytes) {
		return "", false
	}
	return tenantID, true
}

func (p *Proxy) authenticateLLMCaller(r *http.Request) (TokenRecord, []string, bool) {
	candidate := extractCandidateToken(r)
	if strings.HasPrefix(candidate, "dsh_vt_") {
		rec, ok := p.verifyToken(candidate)
		return rec, nil, ok
	}
	if strings.HasPrefix(candidate, "dsh_st_") {
		srec, ok := p.sandboxTokens.VerifySandboxToken(candidate)
		if !ok {
			return TokenRecord{}, nil, false
		}
		return TokenRecord{
			TenantID:  srec.TenantID,
			AgentType: "sandbox",
			Token:     srec.Token,
			IssuedAt:  srec.IssuedAt,
			ExpiresAt: srec.ExpiresAt,
		}, srec.Scopes, true
	}
	if tenantID, ok := p.verifyInternalHMAC(r); ok {
		return TokenRecord{TenantID: tenantID, AgentType: "multitenant"}, nil, true
	}
	return TokenRecord{}, nil, false
}

func scopeAllows(scopes []string, required string) bool {
	if len(scopes) == 0 {
		return false
	}
	req := strings.ToLower(strings.TrimSpace(required))
	for _, sc := range scopes {
		norm := strings.ToLower(strings.TrimSpace(sc))
		if norm == "*" || norm == req {
			return true
		}
		if strings.HasSuffix(norm, ":*") {
			prefix := strings.TrimSuffix(norm, "*")
			if strings.HasPrefix(req, prefix) {
				return true
			}
		}
	}
	return false
}

func (p *Proxy) serveTenantBYOKProvider(w http.ResponseWriter, r *http.Request, tenantID, rest string) {
	if p.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "BYOK secret store unavailable")
		return
	}
	slash := strings.IndexByte(rest, '/')
	var name, suffix string
	if slash < 0 {
		name = rest
	} else {
		name = rest[:slash]
		suffix = rest[slash:]
	}
	name = strings.TrimSpace(name)
	if name == "" {
		writeJSONError(w, http.StatusNotFound, "missing BYOK provider name")
		return
	}
	secretRec, err := p.store.GetTenantSecret(r.Context(), tenantID, store.TenantSecretKindBYOK, name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("tenant BYOK provider %q not found", name))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to load tenant BYOK provider")
		return
	}
	if !secretRec.Enabled || strings.TrimSpace(secretRec.SecretValue) == "" {
		writeJSONError(w, http.StatusForbidden, fmt.Sprintf("tenant BYOK provider %q is disabled", name))
		return
	}

	cleanedSuffix := cleanSubpath(suffix)
	if !p.allowAllPaths.Load() && !isAllowedInferenceEndpoint(secretRec.Protocol, r.Method, cleanedSuffix) {
		writeJSONError(w, http.StatusForbidden, "BYOK endpoint or method is not permitted")
		return
	}
	target, err := url.Parse(strings.TrimRight(secretRec.BaseURL, "/"))
	if err != nil || target.Scheme == "" || target.Host == "" {
		writeJSONError(w, http.StatusBadGateway, "invalid BYOK upstream base URL")
		return
	}

	reqBytes := prepareRequestBodyForUsage(r, secretRec.Protocol, cleanedSuffix)
	rp := &httputil.ReverseProxy{
		Transport:     p.transport,
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, cleanedSuffix)
			req.URL.RawPath = ""
			req.Host = target.Host
			req.Header.Del("Accept-Encoding")
			scrubAuthHeaders(req)
			applyProtocolAuth(req, secretRec.Protocol, secretRec.SecretValue)
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			slog.Warn("llmproxy BYOK upstream request failed", "tenant", tenantID, "name", name, "error", proxyErr)
			writeJSONError(rw, http.StatusBadGateway, "upstream BYOK LLM request failed")
		},
	}
	tap := &usageTapResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
	rp.ServeHTTP(tap, r)
	p.recordRequestUsage(tenantID, r.Method, tap, reqBytes)
}

// serveEgressConnector handles /internal/egress/connector/<name>/* and /internal/egress/git/<name>/*
// with strict dsh_st_* scope verification (or trusted HMAC), host-side credential injection, and audit logging.
func (p *Proxy) serveEgressConnector(w http.ResponseWriter, r *http.Request) {
	if p.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "egress credential store unavailable")
		return
	}

	var (
		tenantID  string
		sandboxID string
		scopes    []string
		isSandbox bool
	)
	candidate := extractCandidateToken(r)
	if strings.HasPrefix(candidate, "dsh_st_") {
		srec, ok := p.sandboxTokens.VerifySandboxToken(candidate)
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "invalid, expired, or revoked sandbox egress token")
			return
		}
		tenantID = srec.TenantID
		sandboxID = srec.SandboxID
		scopes = srec.Scopes
		isSandbox = true
	} else if tID, ok := p.verifyInternalHMAC(r); ok {
		tenantID = tID
	} else {
		writeJSONError(w, http.StatusUnauthorized, "sandbox egress token or internal HMAC signature required")
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/internal/egress/")
	var (
		kind          string
		connectorName string
		suffix        string
	)
	switch {
	case strings.HasPrefix(rest, "connector/"):
		kind = "connector"
		sub := strings.TrimPrefix(rest, "connector/")
		if i := strings.IndexByte(sub, '/'); i < 0 {
			connectorName = sub
		} else {
			connectorName = sub[:i]
			suffix = sub[i:]
		}
	case strings.HasPrefix(rest, "git/"):
		kind = "git"
		sub := strings.TrimPrefix(rest, "git/")
		if i := strings.IndexByte(sub, '/'); i < 0 {
			connectorName = sub
		} else {
			connectorName = sub[:i]
			suffix = sub[i:]
		}
	default:
		writeJSONError(w, http.StatusNotFound, "unknown egress proxy route")
		return
	}

	connectorName = strings.TrimSpace(connectorName)
	if connectorName == "" {
		writeJSONError(w, http.StatusNotFound, "missing egress connector name")
		return
	}
	requiredScope := kind + ":" + connectorName
	if isSandbox && !scopeAllows(scopes, requiredScope) && !scopeAllows(scopes, kind) {
		writeJSONError(w, http.StatusForbidden, fmt.Sprintf("sandbox token lacks required scope %q", requiredScope))
		return
	}

	secretRec, err := p.store.GetTenantSecret(r.Context(), tenantID, store.TenantSecretKindEgress, connectorName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("egress connector %q not configured", connectorName))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "failed to load egress connector secret")
		return
	}
	if !secretRec.Enabled || strings.TrimSpace(secretRec.SecretValue) == "" {
		writeJSONError(w, http.StatusForbidden, fmt.Sprintf("egress connector %q is disabled", connectorName))
		return
	}

	target, err := url.Parse(strings.TrimRight(secretRec.BaseURL, "/"))
	if err != nil || target.Scheme == "" || target.Host == "" {
		writeJSONError(w, http.StatusBadGateway, "invalid egress connector upstream URL")
		return
	}

	cleanedSuffix := cleanSubpath(suffix)
	slog.Info("egress credential proxy forwarding", "tenant", tenantID, "sandbox", sandboxID, "kind", kind, "connector", connectorName, "method", r.Method)

	rp := &httputil.ReverseProxy{
		Transport:     p.transport,
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, cleanedSuffix)
			req.URL.RawPath = ""
			req.Host = target.Host
			req.Header.Del("Accept-Encoding")
			scrubAuthHeaders(req)
			req.Header.Del(HeaderHMACTenantID)
			req.Header.Del(HeaderHMACTimestamp)
			req.Header.Del(HeaderHMACSignature)

			switch strings.ToLower(strings.TrimSpace(secretRec.Protocol)) {
			case "git-basic", "basic":
				user := strings.TrimSpace(secretRec.Metadata["username"])
				if user == "" {
					user = "x-access-token"
				}
				cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + secretRec.SecretValue))
				req.Header.Set("Authorization", "Basic "+cred)
			case "header":
				hdr := strings.TrimSpace(secretRec.Metadata["header"])
				if hdr == "" {
					hdr = "X-API-Key"
				}
				req.Header.Set(hdr, secretRec.SecretValue)
			default:
				req.Header.Set("Authorization", "Bearer "+secretRec.SecretValue)
			}
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			slog.Warn("egress proxy upstream request failed", "tenant", tenantID, "connector", connectorName, "error", proxyErr)
			writeJSONError(rw, http.StatusBadGateway, "upstream egress connector request failed")
		},
	}
	rp.ServeHTTP(w, r)
}
