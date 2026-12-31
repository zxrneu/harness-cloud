package llmproxy

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zxrneu/harness-cloud/internal/sandboxbroker"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// HeaderHMACTenantID carries the authenticated tenant ID from a resident multi-tenant DSH Host.
	HeaderHMACTenantID = "X-DSH-Tenant-ID"
	// HeaderHMACTimestamp carries the Unix seconds timestamp used for replay-bounded HMAC verification.
	HeaderHMACTimestamp = "X-DSH-Timestamp"
	// HeaderHMACNonce carries a per-request unique nonce rejected if replayed within hmacSkewWindow.
	HeaderHMACNonce = "X-DSH-Nonce"
	// HeaderHMACBodySHA256 carries the lowercase hex SHA-256 digest of the request body.
	HeaderHMACBodySHA256 = "X-DSH-Content-SHA256"
	// HeaderHMACSignature carries hex(HMAC-SHA256(secret, method\npath\nrawQuery\ntenantId\nts\nnonce\nbodySHA256)).
	HeaderHMACSignature = "X-DSH-Signature"

	hmacSkewWindow   = 5 * time.Minute
	maxHMACNonceSize = 128
	maxHMACNonces    = 65536
)

var (
	// ErrEgressTargetBlocked indicates a tenant BYOK or Egress Connector target resolved to a forbidden
	// scheme or non-public IP address (loopback, RFC1918 private, link-local / cloud metadata, CGNAT, etc.).
	ErrEgressTargetBlocked = errors.New("llmproxy: egress target blocked by SSRF policy")
	// ErrInvalidEgressHeader indicates an egress connector configured an invalid or sensitive HTTP header name.
	ErrInvalidEgressHeader = errors.New("llmproxy: invalid or forbidden egress auth header")
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
	thisNetPrefix   = netip.MustParsePrefix("0.0.0.0/8")
	ietfProtoPrefix = netip.MustParsePrefix("192.0.0.0/24")
	reservedV4      = netip.MustParsePrefix("240.0.0.0/4")
	ipv6Discard     = netip.MustParsePrefix("100::/64")
)

var forbiddenEgressHeaders = map[string]struct{}{
	"Host":                {},
	"Content-Length":      {},
	"Transfer-Encoding":   {},
	"Connection":          {},
	"Keep-Alive":          {},
	"Te":                  {},
	"Trailer":             {},
	"Upgrade":             {},
	"Proxy-Authorization": {},
	"Proxy-Authenticate":  {},
	"Proxy-Connection":    {},
	"Cookie":              {},
	"Origin":              {},
	"Referer":             {},
	"Forwarded":           {},
	"Via":                 {},
}

func isBlockedEgressAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		if cgnatPrefix.Contains(addr) ||
			benchmarkPrefix.Contains(addr) ||
			thisNetPrefix.Contains(addr) ||
			ietfProtoPrefix.Contains(addr) ||
			reservedV4.Contains(addr) {
			return true
		}
	} else if ipv6Discard.Contains(addr) {
		return true
	}
	return false
}

func validateEgressURL(rawBase string) (*url.URL, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	target, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream URL")
	}
	scheme := strings.ToLower(strings.TrimSpace(target.Scheme))
	if scheme == "" {
		return nil, fmt.Errorf("invalid upstream URL")
	}
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: scheme %q not permitted", ErrEgressTargetBlocked, target.Scheme)
	}
	if target.Host == "" {
		return nil, fmt.Errorf("invalid upstream URL")
	}
	if target.User != nil {
		return nil, fmt.Errorf("%w: userinfo in upstream URL not permitted", ErrEgressTargetBlocked)
	}
	target.Scheme = scheme
	return target, nil
}

func newSSRFGuardedTransport(allowPrivate *atomic.Bool) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		// Do not inherit arbitrary host proxy env vars for tenant-supplied URLs when SSRF protection is active.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if allowPrivate != nil && allowPrivate.Load() {
				return dialer.DialContext(ctx, network, address)
			}
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid address %q", ErrEgressTargetBlocked, address)
			}
			if ipAddr, parseErr := netip.ParseAddr(host); parseErr == nil {
				if isBlockedEgressAddr(ipAddr) {
					return nil, fmt.Errorf("%w: ip %s denied", ErrEgressTargetBlocked, ipAddr)
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.String(), port))
			}
			resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(resolved) == 0 {
				return nil, fmt.Errorf("%w: host %q resolved no addresses", ErrEgressTargetBlocked, host)
			}
			// Reject if ANY resolved address is non-public (prevents multi-A/DNS-rebinding bypasses),
			// then dial the validated literal IP directly so no second DNS resolution occurs.
			validated := make([]netip.Addr, 0, len(resolved))
			for _, ip := range resolved {
				addr, ok := netip.AddrFromSlice(ip.IP)
				if !ok || isBlockedEgressAddr(addr) {
					return nil, fmt.Errorf("%w: host %q resolved to blocked address", ErrEgressTargetBlocked, host)
				}
				validated = append(validated, addr.Unmap())
			}
			var lastErr error
			for _, addr := range validated {
				conn, dErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			return nil, lastErr
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func isValidHTTPHeaderToken(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validateEgressAuthHeader(raw string) (string, error) {
	hdr := strings.TrimSpace(raw)
	if hdr == "" {
		return "X-API-Key", nil
	}
	if !isValidHTTPHeaderToken(hdr) {
		return "", fmt.Errorf("%w: invalid header syntax", ErrInvalidEgressHeader)
	}
	canonical := http.CanonicalHeaderKey(hdr)
	if _, blocked := forbiddenEgressHeaders[canonical]; blocked {
		return "", fmt.Errorf("%w: header %q is forbidden", ErrInvalidEgressHeader, canonical)
	}
	lower := strings.ToLower(canonical)
	if strings.HasPrefix(lower, "x-forwarded-") ||
		strings.HasPrefix(lower, "x-real-ip") ||
		strings.HasPrefix(lower, "x-dsh-") ||
		strings.HasPrefix(lower, "sec-") ||
		strings.HasPrefix(lower, "proxy-") {
		return "", fmt.Errorf("%w: header %q is forbidden", ErrInvalidEgressHeader, canonical)
	}
	return canonical, nil
}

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

// SHA256Hex returns the lowercase hexadecimal SHA-256 digest of payload.
func SHA256Hex(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// SignInternalHMAC computes the replay-bounded HMAC signature for trusted resident-host -> egress-proxy requests,
// covering HTTP method, path, raw query string, tenant ID, Unix timestamp, unique nonce, and body SHA-256 digest.
func SignInternalHMAC(secret, method, reqPath, rawQuery, tenantID string, ts int64, nonce, bodySHA256 string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strings.ToUpper(strings.TrimSpace(method))))
	mac.Write([]byte("\n"))
	mac.Write([]byte(reqPath))
	mac.Write([]byte("\n"))
	mac.Write([]byte(rawQuery))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strings.TrimSpace(tenantID)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strings.TrimSpace(nonce)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strings.ToLower(strings.TrimSpace(bodySHA256))))
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *Proxy) recordAndCheckHMACNonce(tenantID, nonce string, now time.Time) bool {
	key := tenantID + "\x00" + nonce
	p.hmacNonceMu.Lock()
	defer p.hmacNonceMu.Unlock()
	if p.hmacNonces == nil {
		p.hmacNonces = make(map[string]time.Time)
	}
	if exp, exists := p.hmacNonces[key]; exists && now.Before(exp) {
		return false
	}
	// Prune expired nonces periodically or when the map grows large.
	if len(p.hmacNonces) >= 1024 {
		for k, exp := range p.hmacNonces {
			if !now.Before(exp) {
				delete(p.hmacNonces, k)
			}
		}
	}
	if len(p.hmacNonces) >= maxHMACNonces {
		return false
	}
	p.hmacNonces[key] = now.Add(hmacSkewWindow)
	return true
}

func scrubInternalHMACHeaders(req *http.Request) {
	req.Header.Del(HeaderHMACTenantID)
	req.Header.Del(HeaderHMACTimestamp)
	req.Header.Del(HeaderHMACNonce)
	req.Header.Del(HeaderHMACBodySHA256)
	req.Header.Del(HeaderHMACSignature)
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
	nonces := r.Header.Values(HeaderHMACNonce)
	bodyDigests := r.Header.Values(HeaderHMACBodySHA256)
	sigs := r.Header.Values(HeaderHMACSignature)
	if len(tenants) != 1 || len(tss) != 1 || len(nonces) != 1 || len(bodyDigests) != 1 || len(sigs) != 1 {
		return "", false
	}
	tenantID := strings.TrimSpace(tenants[0])
	tsStr := strings.TrimSpace(tss[0])
	nonce := strings.TrimSpace(nonces[0])
	claimedBodyHash := strings.ToLower(strings.TrimSpace(bodyDigests[0]))
	sigHex := strings.TrimSpace(sigs[0])
	if tenantID == "" || tsStr == "" || nonce == "" || len(nonce) > maxHMACNonceSize || len(claimedBodyHash) != 64 || sigHex == "" {
		return "", false
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "", false
	}
	now := time.Now()
	skew := now.Sub(time.Unix(ts, 0))
	if skew < -hmacSkewWindow || skew > hmacSkewWindow {
		return "", false
	}

	var bodyBytes []byte
	if r.Body != nil {
		limited := io.LimitReader(r.Body, maxLLMRequestBodyBytes+1)
		readBytes, rErr := io.ReadAll(limited)
		_ = r.Body.Close()
		if rErr != nil || int64(len(readBytes)) > maxLLMRequestBodyBytes {
			return "", false
		}
		bodyBytes = readBytes
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		r.ContentLength = int64(len(bodyBytes))
	}
	actualBodyHash := SHA256Hex(bodyBytes)
	if subtle.ConstantTimeCompare([]byte(actualBodyHash), []byte(claimedBodyHash)) != 1 {
		return "", false
	}

	expected := SignInternalHMAC(string(secret), r.Method, r.URL.Path, r.URL.RawQuery, tenantID, ts, nonce, actualBodyHash)
	gotBytes, err := hex.DecodeString(sigHex)
	if err != nil {
		return "", false
	}
	expBytes, _ := hex.DecodeString(expected)
	if !hmac.Equal(gotBytes, expBytes) {
		return "", false
	}
	if !p.recordAndCheckHMACNonce(tenantID, nonce, now) {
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
	target, err := validateEgressURL(secretRec.BaseURL)
	if err != nil {
		if errors.Is(err, ErrEgressTargetBlocked) {
			writeJSONError(w, http.StatusForbidden, "BYOK upstream URL scheme or host is blocked")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "invalid BYOK upstream base URL")
		return
	}

	reqBytes := prepareRequestBodyForUsage(r, secretRec.Protocol, cleanedSuffix)
	rp := &httputil.ReverseProxy{
		Transport:     p.egressTransport,
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, cleanedSuffix)
			req.URL.RawPath = ""
			req.Host = target.Host
			req.Header.Del("Accept-Encoding")
			scrubAuthHeaders(req)
			scrubInternalHMACHeaders(req)
			applyProtocolAuth(req, secretRec.Protocol, secretRec.SecretValue)
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			if errors.Is(proxyErr, ErrEgressTargetBlocked) {
				slog.Warn("llmproxy BYOK target blocked by SSRF guard", "tenant", tenantID, "name", name, "error", proxyErr)
				writeJSONError(rw, http.StatusForbidden, "BYOK upstream target address is blocked")
				return
			}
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

	target, err := validateEgressURL(secretRec.BaseURL)
	if err != nil {
		if errors.Is(err, ErrEgressTargetBlocked) {
			writeJSONError(w, http.StatusForbidden, "egress connector upstream URL scheme or host is blocked")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "invalid egress connector upstream URL")
		return
	}

	proto := strings.ToLower(strings.TrimSpace(secretRec.Protocol))
	var customAuthHeader string
	if proto == "header" {
		validatedHdr, hErr := validateEgressAuthHeader(secretRec.Metadata["header"])
		if hErr != nil {
			writeJSONError(w, http.StatusBadRequest, "egress connector auth header is invalid or forbidden")
			return
		}
		customAuthHeader = validatedHdr
	}

	cleanedSuffix := cleanSubpath(suffix)
	slog.Info("egress credential proxy forwarding", "tenant", tenantID, "sandbox", sandboxID, "kind", kind, "connector", connectorName, "method", r.Method)

	rp := &httputil.ReverseProxy{
		Transport:     p.egressTransport,
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, cleanedSuffix)
			req.URL.RawPath = ""
			req.Host = target.Host
			req.Header.Del("Accept-Encoding")
			scrubAuthHeaders(req)
			scrubInternalHMACHeaders(req)

			switch proto {
			case "git-basic", "basic":
				user := strings.TrimSpace(secretRec.Metadata["username"])
				if user == "" {
					user = "x-access-token"
				}
				cred := base64.StdEncoding.EncodeToString([]byte(user + ":" + secretRec.SecretValue))
				req.Header.Set("Authorization", "Basic "+cred)
			case "header":
				req.Header.Set(customAuthHeader, secretRec.SecretValue)
			default:
				req.Header.Set("Authorization", "Bearer "+secretRec.SecretValue)
			}
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			if errors.Is(proxyErr, ErrEgressTargetBlocked) {
				slog.Warn("egress proxy target blocked by SSRF guard", "tenant", tenantID, "connector", connectorName, "error", proxyErr)
				writeJSONError(rw, http.StatusForbidden, "egress connector upstream target address is blocked")
				return
			}
			slog.Warn("egress proxy upstream request failed", "tenant", tenantID, "connector", connectorName, "error", proxyErr)
			writeJSONError(rw, http.StatusBadGateway, "upstream egress connector request failed")
		},
	}
	rp.ServeHTTP(w, r)
}
