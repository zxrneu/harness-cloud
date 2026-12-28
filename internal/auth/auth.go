package auth

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/store"
)

// SessionCookieName is the gateway-level multi-tenant authentication cookie.
const SessionCookieName = "dsh_cloud_session"

// AdminCookieName is the dedicated administrator session cookie for /admin and /cloud-api/v1/admin/*.
const AdminCookieName = "dsh_cloud_admin_session"

const (
	sessionTouchInterval = 5 * time.Minute
	sessionCleanupPeriod = 15 * time.Minute
)

var tenantIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ErrUserDisabled indicates the authenticated user account has been disabled by an administrator.
var ErrUserDisabled = errors.New("user account is disabled")

// Principal represents an authenticated dsh-cloud user bound to one tenant ID.
type Principal struct {
	TenantID           string
	Subject            string
	SessionID          string
	DefaultWorkspace   store.WorkspaceKind
	MustChangePassword bool
	AuthViaCookie      bool
	Expires            time.Time
}

// ValidateTenantID enforces strict safe identifiers usable in URL paths, container names, and directories.
func ValidateTenantID(id string) error {
	if !tenantIDPattern.MatchString(id) {
		return fmt.Errorf("invalid tenant id %q: must match %s", id, tenantIDPattern.String())
	}
	return nil
}

// Authenticator verifies stateful SQLite user sessions, dedicated admin sessions, and Bearer JWTs (HS256/RS256 OIDC).
type Authenticator struct {
	hmacSecret        []byte
	store             *store.Store
	buildTenantRecord func(ctx context.Context, username string) (store.TenantRecord, error)

	adminUserHash  [32]byte
	adminPassHash  [32]byte
	adminUserName  string
	hasAdminPass   bool
	adminTokenHash [32]byte
	hasAdminToken  bool
	secureCookie   bool
	httpClient     *http.Client

	mu                 sync.RWMutex
	allowSelfReg       bool
	piEnabled          bool
	defaultWorkspace   store.WorkspaceKind
	sessionTTL         time.Duration
	rememberSessionTTL time.Duration
	oidcIssuer         string
	jwksURL            string
	rsaKeys            map[string]*rsa.PublicKey
	jwksAt             time.Time
	jwksTTL            time.Duration
	jwksMinRefresh     time.Duration
}

// Options configures the Authenticator.
type Options struct {
	SigningSecret         string
	Store                 *store.Store
	BuildTenantRecord     func(ctx context.Context, username string) (store.TenantRecord, error)
	AdminUsername         string
	AdminPassword         string
	AdminToken            string
	OIDCIssuer            string
	OIDCJWKSURL           string
	SecureCookie          bool
	AllowSelfRegistration bool
	PiEnabled             bool
	DefaultWorkspace      string
	SessionTTL            time.Duration
	RememberSessionTTL    time.Duration
}

// New creates an Authenticator with stateful SQLite session support and optional OIDC JWKS verification.
func New(opts Options) *Authenticator {
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	remTTL := opts.RememberSessionTTL
	if remTTL < ttl {
		remTTL = 168 * time.Hour
		if remTTL < ttl {
			remTTL = ttl
		}
	}
	adminUser := strings.TrimSpace(opts.AdminUsername)
	if adminUser == "" {
		adminUser = "admin"
	}
	adminPass := strings.TrimSpace(opts.AdminPassword)
	adminTokStr := strings.TrimSpace(opts.AdminToken)
	defWS := store.NormalizeWorkspaceKindOrDefault(opts.DefaultWorkspace)
	if !opts.PiEnabled && defWS != store.WorkspaceDSH {
		defWS = store.WorkspaceDSH
	}
	return &Authenticator{
		hmacSecret:         []byte(opts.SigningSecret),
		store:              opts.Store,
		buildTenantRecord:  opts.BuildTenantRecord,
		adminUserName:      adminUser,
		adminUserHash:      sha256.Sum256([]byte(adminUser)),
		adminPassHash:      sha256.Sum256([]byte(adminPass)),
		hasAdminPass:       adminPass != "",
		adminTokenHash:     sha256.Sum256([]byte(adminTokStr)),
		hasAdminToken:      adminTokStr != "",
		secureCookie:       opts.SecureCookie,
		allowSelfReg:       opts.AllowSelfRegistration,
		piEnabled:          opts.PiEnabled,
		defaultWorkspace:   defWS,
		sessionTTL:         ttl,
		rememberSessionTTL: remTTL,
		oidcIssuer:         strings.TrimSpace(opts.OIDCIssuer),
		jwksURL:            strings.TrimSpace(opts.OIDCJWKSURL),
		httpClient:         &http.Client{Timeout: 5 * time.Second},
		rsaKeys:            make(map[string]*rsa.PublicKey),
		jwksTTL:            10 * time.Minute,
		jwksMinRefresh:     30 * time.Second,
	}
}

// Store returns the attached SQLite control-plane store (may be nil in JWT-only unit tests).
func (a *Authenticator) Store() *store.Store {
	return a.store
}

// AllowSelfRegistration reports whether public self-registration at /auth/register is currently enabled.
func (a *Authenticator) AllowSelfRegistration() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.allowSelfReg
}

// PiEnabled reports whether Pi Agent workspaces are currently advertised during registration/login.
func (a *Authenticator) PiEnabled() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.piEnabled
}

// DefaultWorkspace returns the node-wide default workspace kind for new registrations.
func (a *Authenticator) DefaultWorkspace() store.WorkspaceKind {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.piEnabled && a.defaultWorkspace != store.WorkspaceDSH {
		return store.WorkspaceDSH
	}
	return store.NormalizeWorkspaceKindOrDefault(string(a.defaultWorkspace))
}

// UpdateWorkspaceSettings hot-reloads Pi availability and default workspace preference.
func (a *Authenticator) UpdateWorkspaceSettings(piEnabled bool, defaultWorkspace string) {
	defWS := store.NormalizeWorkspaceKindOrDefault(defaultWorkspace)
	if !piEnabled && defWS != store.WorkspaceDSH {
		defWS = store.WorkspaceDSH
	}
	a.mu.Lock()
	a.piEnabled = piEnabled
	a.defaultWorkspace = defWS
	a.mu.Unlock()
}

// SessionTTLs returns the active standard and "remember me" session durations.
func (a *Authenticator) SessionTTLs() (time.Duration, time.Duration) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.sessionTTL, a.rememberSessionTTL
}

// UpdateDynamicAuth hot-reloads self-registration, session TTLs, and OIDC settings, clearing cached JWKS keys when jwksURL changes.
func (a *Authenticator) UpdateDynamicAuth(allowSelfReg bool, sessionTTL, rememberSessionTTL time.Duration, oidcIssuer, oidcJWKSURL string) {
	nextIssuer := strings.TrimSpace(oidcIssuer)
	nextJWKS := strings.TrimSpace(oidcJWKSURL)
	a.mu.Lock()
	jwksChanged := a.jwksURL != nextJWKS
	a.allowSelfReg = allowSelfReg
	if sessionTTL > 0 {
		a.sessionTTL = sessionTTL
	}
	if rememberSessionTTL >= a.sessionTTL {
		a.rememberSessionTTL = rememberSessionTTL
	}
	a.oidcIssuer = nextIssuer
	a.jwksURL = nextJWKS
	if jwksChanged {
		a.rsaKeys = make(map[string]*rsa.PublicKey)
		a.jwksAt = time.Time{}
	}
	a.mu.Unlock()
}

// StartSessionCleanupLoop periodically purges expired rows from user_sessions until ctx is cancelled.
func (a *Authenticator) StartSessionCleanupLoop(ctx context.Context) {
	if a.store == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(sessionCleanupPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = a.store.DeleteExpiredSessions(ctx, time.Now().UTC())
			}
		}
	}()
}

// CreateUserSession creates and persists a new stateful opaque browser session for username.
func (a *Authenticator) CreateUserSession(ctx context.Context, username, userAgent, ipAddr string, rememberMe bool) (string, store.UserSessionRecord, error) {
	if a.store == nil {
		return "", store.UserSessionRecord{}, errors.New("auth: session store is not configured")
	}
	rawToken, err := GenerateRandomToken(32)
	if err != nil {
		return "", store.UserSessionRecord{}, fmt.Errorf("auth: generate session token: %w", err)
	}
	sidSuffix, err := GenerateRandomToken(12)
	if err != nil {
		return "", store.UserSessionRecord{}, fmt.Errorf("auth: generate session id: %w", err)
	}
	baseTTL, rememberTTL := a.SessionTTLs()
	ttl := baseTTL
	if rememberMe {
		ttl = rememberTTL
	}
	now := time.Now().UTC()
	ua := strings.TrimSpace(userAgent)
	if len(ua) > 256 {
		ua = ua[:256]
	}
	rec := store.UserSessionRecord{
		SessionID:  "sess_" + sidSuffix,
		TokenHash:  HashSessionToken(rawToken),
		Username:   username,
		UserAgent:  ua,
		IPAddr:     strings.TrimSpace(ipAddr),
		RememberMe: rememberMe,
		CreatedAt:  now,
		LastSeenAt: now,
		ExpiresAt:  now.Add(ttl),
	}
	if err := a.store.CreateSession(ctx, rec); err != nil {
		return "", store.UserSessionRecord{}, err
	}
	return rawToken, rec, nil
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid,omitempty"`
}

type jwtClaims struct {
	Sub      string `json:"sub"`
	TenantID string `json:"tenant_id,omitempty"`
	Role     string `json:"role,omitempty"`
	Iss      string `json:"iss,omitempty"`
	Exp      int64  `json:"exp"`
	Iat      int64  `json:"iat,omitempty"`
}

// IssueSessionToken mints an HS256 JWT bound to tenantID and subject (for Bearer/programmatic API usage).
func (a *Authenticator) IssueSessionToken(tenantID, subject string) (string, time.Time, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return "", time.Time{}, err
	}
	ttl, _ := a.SessionTTLs()
	now := time.Now().UTC()
	exp := now.Add(ttl)
	headerBytes, _ := json.Marshal(jwtHeader{Alg: "HS256", Typ: "JWT"})
	claimsBytes, _ := json.Marshal(jwtClaims{
		Sub:      subject,
		TenantID: tenantID,
		Iss:      "dsh-cloud",
		Iat:      now.Unix(),
		Exp:      exp.Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	mac := hmac.New(sha256.New, a.hmacSecret)
	mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig, exp, nil
}

// SetSessionCookie writes the gateway session cookie scoped to Path=/.
func (a *Authenticator) SetSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   a.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie expires the gateway session cookie and any active single-domain Pi Roam
// collaboration target cookie so logging out never leaves a browser pinned to another tenant.
func (a *Authenticator) ClearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     "dsh_cloud_roam_target",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})
}

// VerifyAdminCredentials checks username and password in constant time.
func (a *Authenticator) VerifyAdminCredentials(username, password string) bool {
	if !a.hasAdminPass {
		return false
	}
	uHash := sha256.Sum256([]byte(strings.TrimSpace(username)))
	pHash := sha256.Sum256([]byte(password))
	uOK := subtle.ConstantTimeCompare(uHash[:], a.adminUserHash[:]) == 1
	pOK := subtle.ConstantTimeCompare(pHash[:], a.adminPassHash[:]) == 1
	return uOK && pOK
}

// IssueAdminToken mints an HS256 JWT with role="admin" strictly for admin endpoints.
func (a *Authenticator) IssueAdminToken(username string) (string, time.Time, error) {
	ttl, _ := a.SessionTTLs()
	now := time.Now().UTC()
	exp := now.Add(ttl)
	headerBytes, _ := json.Marshal(jwtHeader{Alg: "HS256", Typ: "JWT"})
	claimsBytes, _ := json.Marshal(jwtClaims{
		Sub:  username,
		Role: "admin",
		Iss:  "dsh-cloud-admin",
		Iat:  now.Unix(),
		Exp:  exp.Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	mac := hmac.New(sha256.New, a.hmacSecret)
	mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig, exp, nil
}

// SetAdminCookie writes the dedicated administrator session cookie.
func (a *Authenticator) SetAdminCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     AdminCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   a.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearAdminCookie expires the dedicated administrator session cookie.
func (a *Authenticator) ClearAdminCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     AdminCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})
}

// AuthenticateAdmin validates either the static AdminToken bearer credential or a dedicated admin session cookie.
func (a *Authenticator) AuthenticateAdmin(r *http.Request) (Principal, int, error) {
	if a.hasAdminToken {
		if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
			candHash := sha256.Sum256([]byte(strings.TrimSpace(authz[len("bearer "):])))
			if subtle.ConstantTimeCompare(candHash[:], a.adminTokenHash[:]) == 1 {
				return Principal{TenantID: "admin", Subject: a.adminUserName}, http.StatusOK, nil
			}
		}
	}
	cookie, err := r.Cookie(AdminCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return Principal{}, http.StatusUnauthorized, errors.New("admin authentication required")
	}
	claims, err := a.verifyHS256Claims(cookie.Value)
	if err != nil || claims.Role != "admin" || claims.Iss != "dsh-cloud-admin" {
		return Principal{}, http.StatusUnauthorized, errors.New("invalid or expired admin session")
	}
	return Principal{TenantID: "admin", Subject: claims.Sub, Expires: time.Unix(claims.Exp, 0).UTC()}, http.StatusOK, nil
}

func (a *Authenticator) verifyHS256Claims(token string) (jwtClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return jwtClaims{}, errors.New("malformed jwt")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return jwtClaims{}, err
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "HS256" {
		return jwtClaims{}, errors.New("invalid admin jwt alg")
	}
	signingInput := parts[0] + "." + parts[1]
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return jwtClaims{}, err
	}
	mac := hmac.New(sha256.New, a.hmacSecret)
	mac.Write([]byte(signingInput))
	if !hmac.Equal(sigBytes, mac.Sum(nil)) {
		return jwtClaims{}, errors.New("invalid signature")
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return jwtClaims{}, err
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return jwtClaims{}, err
	}
	if claims.Exp <= time.Now().UTC().Unix() {
		return jwtClaims{}, errors.New("token expired")
	}
	return claims, nil
}

// AuthenticateRequest extracts and validates either an Authorization Bearer JWT or the gateway session cookie.
// If an Authorization Bearer header is present and invalid, it fails closed without falling back to cookies.
func (a *Authenticator) AuthenticateRequest(r *http.Request) (Principal, error) {
	return a.authenticateRequest(nil, r, false)
}

// AuthenticateRequestAndRenew validates credentials and performs debounced sliding expiration renewal
// for stateful SQLite cookie sessions when w is non-nil.
func (a *Authenticator) AuthenticateRequestAndRenew(w http.ResponseWriter, r *http.Request) (Principal, error) {
	return a.authenticateRequest(w, r, false)
}

// AuthenticateRequestAllowingForeignBearer behaves like AuthenticateRequest, except when an invalid
// Authorization Bearer token is accompanied by a platform session cookie (e.g. Pi Roam sending its
// own inner Bearer token alongside dsh_cloud_session), it falls back to authenticating the cookie.
func (a *Authenticator) AuthenticateRequestAllowingForeignBearer(r *http.Request) (Principal, error) {
	return a.authenticateRequest(nil, r, true)
}

// AuthenticateRequestAndRenewAllowingForeignBearer is the sliding-renewal counterpart of
// AuthenticateRequestAllowingForeignBearer for proxied Pi Roam HTTP requests.
func (a *Authenticator) AuthenticateRequestAndRenewAllowingForeignBearer(w http.ResponseWriter, r *http.Request) (Principal, error) {
	return a.authenticateRequest(w, r, true)
}

func (a *Authenticator) authenticateRequest(w http.ResponseWriter, r *http.Request, allowForeignBearer bool) (Principal, error) {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		token := strings.TrimSpace(authz[len("bearer "):])
		principal, err := a.VerifyToken(token)
		if err == nil {
			return principal, nil
		}
		if !allowForeignBearer {
			return Principal{}, err
		}
		// Pi Roam sends its own Authorization: Bearer <roam-token> alongside dsh_cloud_session;
		// only fall back when a platform session cookie is actually present.
		if cookie, cErr := r.Cookie(SessionCookieName); cErr != nil || strings.TrimSpace(cookie.Value) == "" {
			return Principal{}, err
		}
	}
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return Principal{}, errors.New("missing authentication credentials")
	}
	rawToken := strings.TrimSpace(cookie.Value)
	if a.store == nil {
		principal, vErr := a.VerifyToken(rawToken)
		if vErr == nil {
			principal.AuthViaCookie = true
		}
		return principal, vErr
	}

	tokenHash := HashSessionToken(rawToken)
	view, err := a.store.LookupSessionByTokenHash(r.Context(), tokenHash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Principal{}, errors.New("invalid or expired session")
		}
		return Principal{}, err
	}

	now := time.Now().UTC()
	if !view.Session.ExpiresAt.After(now) {
		_ = a.store.DeleteSessionByHash(r.Context(), tokenHash)
		return Principal{}, errors.New("session expired")
	}
	if view.User.Status != store.UserActive {
		return Principal{}, ErrUserDisabled
	}

	baseTTL, rememberTTL := a.SessionTTLs()
	ttl := baseTTL
	if view.Session.RememberMe {
		ttl = rememberTTL
	}
	effExpires := view.Session.ExpiresAt
	// Only slide expires_at when w != nil so the browser cookie's Expires attribute stays in sync with SQLite.
	needSlide := w != nil && effExpires.Sub(now) < ttl/2
	needTouch := now.Sub(view.Session.LastSeenAt) >= sessionTouchInterval
	if needSlide || needTouch {
		var nextExpPtr *time.Time
		if needSlide {
			nextExp := now.Add(ttl)
			nextExpPtr = &nextExp
			effExpires = nextExp
		}
		if err := a.store.TouchSession(r.Context(), view.Session.SessionID, now, nextExpPtr); err == nil && nextExpPtr != nil {
			a.SetSessionCookie(w, rawToken, *nextExpPtr)
		}
	}

	return Principal{
		TenantID:           view.User.Username,
		Subject:            view.User.Username,
		SessionID:          view.Session.SessionID,
		DefaultWorkspace:   store.NormalizeWorkspaceKindOrDefault(view.User.DefaultWorkspace),
		MustChangePassword: view.User.MustChangePassword,
		AuthViaCookie:      true,
		Expires:            effExpires,
	}, nil
}

// VerifyToken validates an HS256 or RS256 (OIDC) JWT and resolves the caller's Principal.
func (a *Authenticator) VerifyToken(token string) (Principal, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Principal{}, errors.New("malformed jwt")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Principal{}, errors.New("invalid jwt header encoding")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return Principal{}, errors.New("invalid jwt header json")
	}
	signingInput := parts[0] + "." + parts[1]
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Principal{}, errors.New("invalid jwt signature encoding")
	}

	switch hdr.Alg {
	case "HS256":
		mac := hmac.New(sha256.New, a.hmacSecret)
		mac.Write([]byte(signingInput))
		if !hmac.Equal(sigBytes, mac.Sum(nil)) {
			return Principal{}, errors.New("invalid hs256 signature")
		}
	case "RS256":
		a.mu.RLock()
		jwksURL := a.jwksURL
		a.mu.RUnlock()
		if jwksURL == "" {
			return Principal{}, errors.New("rs256 rejected: oidc jwks not configured")
		}
		pub, err := a.lookupRSAKey(hdr.Kid)
		if err != nil {
			return Principal{}, err
		}
		sum := sha256.Sum256([]byte(signingInput))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sigBytes); err != nil {
			return Principal{}, errors.New("invalid rs256 signature")
		}
	default:
		return Principal{}, fmt.Errorf("unsupported jwt alg %q", hdr.Alg)
	}

	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Principal{}, errors.New("invalid jwt claims encoding")
	}
	var claims jwtClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return Principal{}, errors.New("invalid jwt claims json")
	}
	if claims.Exp <= time.Now().UTC().Unix() {
		return Principal{}, errors.New("token expired")
	}
	if hdr.Alg == "HS256" {
		if claims.Iss != "dsh-cloud" || claims.Role != "" {
			return Principal{}, errors.New("invalid session token scope")
		}
	}
	a.mu.RLock()
	oidcIssuer := a.oidcIssuer
	a.mu.RUnlock()
	if hdr.Alg == "RS256" && oidcIssuer != "" && claims.Iss != oidcIssuer {
		return Principal{}, errors.New("unexpected oidc issuer")
	}
	tenantID := claims.TenantID
	if tenantID == "" {
		tenantID = claims.Sub
	}
	if err := ValidateTenantID(tenantID); err != nil {
		return Principal{}, err
	}
	return Principal{
		TenantID: tenantID,
		Subject:  claims.Sub,
		Expires:  time.Unix(claims.Exp, 0).UTC(),
	}, nil
}

// ClientIP extracts a clean client IP string from r.RemoteAddr (without trusting spoofable X-Forwarded-For by default).
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

// IsCrossSiteRequest reports whether a browser marked the request as cross-site via Fetch Metadata,
// sent a cross-origin Origin header, or (when Origin is absent and Sec-Fetch-Site is absent or
// same-site) sent a cross-origin Referer header.
func IsCrossSiteRequest(r *http.Request) bool {
	secFetchSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if strings.EqualFold(secFetchSite, "cross-site") {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if strings.EqualFold(origin, "null") {
			return true
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return true
		}
		return !strings.EqualFold(u.Host, strings.TrimSpace(r.Host))
	}
	if secFetchSite == "" || strings.EqualFold(secFetchSite, "same-site") {
		if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
			u, err := url.Parse(ref)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return true
			}
			return !strings.EqualFold(u.Host, strings.TrimSpace(r.Host))
		}
	}
	return false
}

type jwksDocument struct {
	Keys []struct {
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		N   string `json:"n"`
		E   string `json:"e"`
	} `json:"keys"`
}

func (a *Authenticator) lookupRSAKey(kid string) (*rsa.PublicKey, error) {
	a.mu.RLock()
	jwksURL := a.jwksURL
	sinceFetch := time.Since(a.jwksAt)
	if !a.jwksAt.IsZero() && sinceFetch < a.jwksTTL {
		if key, ok := a.rsaKeys[kid]; ok {
			a.mu.RUnlock()
			return key, nil
		}
		if sinceFetch < a.jwksMinRefresh {
			a.mu.RUnlock()
			return nil, fmt.Errorf("jwks key %q not found", kid)
		}
	}
	a.mu.RUnlock()

	if jwksURL == "" {
		return nil, errors.New("rs256 rejected: oidc jwks not configured")
	}
	resp, err := a.httpClient.Get(jwksURL)
	if err != nil {
		return nil, fmt.Errorf("fetch jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch jwks: status %d", resp.StatusCode)
	}
	var doc jwksDocument
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode jwks: %w", err)
	}
	parsed := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.N == "" || k.E == "" {
			continue
		}
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		eInt := int(new(big.Int).SetBytes(eb).Int64())
		if eInt <= 0 {
			continue
		}
		parsed[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eInt}
	}

	a.mu.Lock()
	if a.jwksURL != jwksURL {
		a.mu.Unlock()
		return nil, errors.New("jwks url changed during fetch")
	}
	a.rsaKeys = parsed
	a.jwksAt = time.Now()
	a.mu.Unlock()

	key, ok := parsed[kid]
	if !ok {
		return nil, fmt.Errorf("jwks key %q not found", kid)
	}
	return key, nil
}
