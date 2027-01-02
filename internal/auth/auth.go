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
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/httputil"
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

// Principal represents an authenticated harness-cloud user bound to one tenant ID.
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

// Authenticator verifies stateful SQLite user sessions, revocable admin sessions, and Bearer JWTs (HS256/RS256 OIDC).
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
	trustedProxies []netip.Prefix
	httpClient     *http.Client

	loginIPLimiter      *RateLimiter
	loginUserLimiter    *RateLimiter
	registerIPLimiter   *RateLimiter
	adminLoginIPLimiter *RateLimiter

	jwksRefreshMu   sync.Mutex
	jwksLastAttempt time.Time

	mu                 sync.RWMutex
	allowSelfReg       bool
	piEnabled          bool
	superAgentEnabled  bool
	defaultWorkspace   store.WorkspaceKind
	sessionTTL         time.Duration
	rememberSessionTTL time.Duration
	oidcIssuer         string
	jwksURL            string
	oidcAudience       string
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
	OIDCAudience          string
	TrustedProxies        []string
	SecureCookie          bool
	AllowSelfRegistration bool
	PiEnabled             bool
	SuperAgentEnabled     bool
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
	if store.IsPiWorkspace(defWS) && !opts.PiEnabled {
		defWS = store.WorkspaceDSH
	}
	if store.IsSuperAgentWorkspace(defWS) && !opts.SuperAgentEnabled {
		defWS = store.WorkspaceDSH
	}
	var prefixes []netip.Prefix
	for _, raw := range opts.TrustedProxies {
		if p, err := config.ParseTrustedProxyPrefix(raw); err == nil {
			prefixes = append(prefixes, p)
		}
	}
	return &Authenticator{
		hmacSecret:          []byte(opts.SigningSecret),
		store:               opts.Store,
		buildTenantRecord:   opts.BuildTenantRecord,
		adminUserName:       adminUser,
		adminUserHash:       sha256.Sum256([]byte(adminUser)),
		adminPassHash:       sha256.Sum256([]byte(adminPass)),
		hasAdminPass:        adminPass != "",
		adminTokenHash:      sha256.Sum256([]byte(adminTokStr)),
		hasAdminToken:       adminTokStr != "",
		secureCookie:        opts.SecureCookie,
		trustedProxies:      prefixes,
		allowSelfReg:        opts.AllowSelfRegistration,
		piEnabled:           opts.PiEnabled,
		superAgentEnabled:   opts.SuperAgentEnabled,
		defaultWorkspace:    defWS,
		sessionTTL:          ttl,
		rememberSessionTTL:  remTTL,
		oidcIssuer:          strings.TrimSpace(opts.OIDCIssuer),
		jwksURL:             strings.TrimSpace(opts.OIDCJWKSURL),
		oidcAudience:        strings.TrimSpace(opts.OIDCAudience),
		loginIPLimiter:      NewRateLimiter(30, 5*time.Minute, 4096),
		loginUserLimiter:    NewRateLimiter(15, 5*time.Minute, 4096),
		registerIPLimiter:   NewRateLimiter(15, 15*time.Minute, 4096),
		adminLoginIPLimiter: NewRateLimiter(15, 15*time.Minute, 2048),
		httpClient: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		rsaKeys:        make(map[string]*rsa.PublicKey),
		jwksTTL:        10 * time.Minute,
		jwksMinRefresh: 30 * time.Second,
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

// SuperAgentEnabled reports whether Super-agent workspaces are currently enabled on this node.
func (a *Authenticator) SuperAgentEnabled() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.superAgentEnabled
}

// DefaultWorkspace returns the node-wide default workspace kind for new registrations.
func (a *Authenticator) DefaultWorkspace() store.WorkspaceKind {
	a.mu.RLock()
	defer a.mu.RUnlock()
	ws := store.NormalizeWorkspaceKindOrDefault(string(a.defaultWorkspace))
	if store.IsPiWorkspace(ws) && !a.piEnabled {
		return store.WorkspaceDSH
	}
	if store.IsSuperAgentWorkspace(ws) && !a.superAgentEnabled {
		return store.WorkspaceDSH
	}
	return ws
}

// UpdateWorkspaceSettings hot-reloads Pi availability and default workspace preference.
func (a *Authenticator) UpdateWorkspaceSettings(piEnabled bool, defaultWorkspace string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.piEnabled = piEnabled
	defWS := store.NormalizeWorkspaceKindOrDefault(defaultWorkspace)
	if store.IsPiWorkspace(defWS) && !piEnabled {
		defWS = store.WorkspaceDSH
	}
	if store.IsSuperAgentWorkspace(defWS) && !a.superAgentEnabled {
		defWS = store.WorkspaceDSH
	}
	a.defaultWorkspace = defWS
}

// UpdateSuperAgentEnabled hot-reloads Super-agent availability alongside default workspace validation.
func (a *Authenticator) UpdateSuperAgentEnabled(enabled bool, defaultWorkspace string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.superAgentEnabled = enabled
	defWS := store.NormalizeWorkspaceKindOrDefault(defaultWorkspace)
	if store.IsPiWorkspace(defWS) && !a.piEnabled {
		defWS = store.WorkspaceDSH
	}
	if store.IsSuperAgentWorkspace(defWS) && !enabled {
		defWS = store.WorkspaceDSH
	}
	a.defaultWorkspace = defWS
}

// UpdateAllWorkspaceSettings atomically updates Pi and Super-agent availability together with the default workspace.
func (a *Authenticator) UpdateAllWorkspaceSettings(piEnabled, superAgentEnabled bool, defaultWorkspace string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.piEnabled = piEnabled
	a.superAgentEnabled = superAgentEnabled
	defWS := store.NormalizeWorkspaceKindOrDefault(defaultWorkspace)
	if store.IsPiWorkspace(defWS) && !piEnabled {
		defWS = store.WorkspaceDSH
	}
	if store.IsSuperAgentWorkspace(defWS) && !superAgentEnabled {
		defWS = store.WorkspaceDSH
	}
	a.defaultWorkspace = defWS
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
		a.jwksLastAttempt = time.Time{}
	}
	a.mu.Unlock()
}

// UpdateOIDCAudience hot-reloads the expected OIDC JWT audience claim.
func (a *Authenticator) UpdateOIDCAudience(aud string) {
	a.mu.Lock()
	a.oidcAudience = strings.TrimSpace(aud)
	a.mu.Unlock()
}

// ClientIP extracts the caller IP address, consulting X-Forwarded-For / X-Real-IP ONLY when
// the immediate TCP peer (r.RemoteAddr) matches a configured TrustedProxies CIDR.
func (a *Authenticator) ClientIP(r *http.Request) string {
	peer := ClientIP(r)
	if a == nil || len(a.trustedProxies) == 0 {
		return peer
	}
	peerAddr, err := netip.ParseAddr(peer)
	if err != nil {
		return peer
	}
	peerAddr = peerAddr.Unmap()
	if !a.isTrustedProxy(peerAddr) {
		return peer
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		// Walk right-to-left skipping trusted proxy hops to find the rightmost untrusted client IP.
		for i := len(parts) - 1; i >= 0; i-- {
			cand := strings.TrimSpace(parts[i])
			if cand == "" {
				continue
			}
			addr, err := netip.ParseAddr(cand)
			if err != nil {
				break
			}
			addr = addr.Unmap()
			if !a.isTrustedProxy(addr) {
				return addr.String()
			}
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		if addr, err := netip.ParseAddr(xri); err == nil {
			return addr.Unmap().String()
		}
	}
	return peer
}

func (a *Authenticator) isTrustedProxy(addr netip.Addr) bool {
	for _, p := range a.trustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// AllowLoginAttempt applies per-IP and per-username rate limits to POST /auth/login.
func (a *Authenticator) AllowLoginAttempt(r *http.Request, username string) (bool, time.Duration) {
	ip := a.ClientIP(r)
	if ok, retry := a.loginIPLimiter.Allow("ip:" + ip); !ok {
		return false, retry
	}
	if username != "" {
		if ok, retry := a.loginUserLimiter.Allow("user:" + username); !ok {
			return false, retry
		}
	}
	return true, 0
}

// AllowRegisterAttempt applies per-IP rate limits to POST /auth/register.
func (a *Authenticator) AllowRegisterAttempt(r *http.Request) (bool, time.Duration) {
	return a.registerIPLimiter.Allow("ip:" + a.ClientIP(r))
}

// AllowAdminLoginAttempt applies per-IP rate limits to POST /admin/login.
func (a *Authenticator) AllowAdminLoginAttempt(r *http.Request) (bool, time.Duration) {
	return a.adminLoginIPLimiter.Allow("ip:" + a.ClientIP(r))
}

// IsCrossSiteRequest validates Fetch Metadata, Origin, and Referer against the expected scheme
// (enforcing https when secureCookie is enabled) and request Host.
func (a *Authenticator) IsCrossSiteRequest(r *http.Request) bool {
	expectHTTPS := a != nil && a.secureCookie
	return isCrossSiteRequest(r, expectHTTPS)
}

// StartSessionCleanupLoop periodically purges expired rows from user_sessions and admin_sessions until ctx is cancelled.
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
				now := time.Now().UTC()
				_, _ = a.store.DeleteExpiredSessions(ctx, now)
				_, _ = a.store.DeleteExpiredPreviewShares(ctx, now.Add(-24*time.Hour))
			}
		}
	}()
}

// SignScopedPayload signs payload with the authenticator's HMAC key using a domain-separated purpose prefix.
func (a *Authenticator) SignScopedPayload(purpose string, payload []byte) string {
	enc := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, a.hmacSecret)
	mac.Write([]byte(purpose))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(enc))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return enc + "." + sig
}

// VerifyScopedPayload verifies a token produced by SignScopedPayload and returns the decoded payload bytes.
func (a *Authenticator) VerifyScopedPayload(purpose, token string) ([]byte, bool) {
	enc, sig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || enc == "" || sig == "" {
		return nil, false
	}
	mac := hmac.New(sha256.New, a.hmacSecret)
	mac.Write([]byte(purpose))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(enc))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil, false
	}
	return raw, true
}

// ValidateOwnerSession verifies that a preview cookie's backing user session is still active.
// For stateless JWT/OIDC logins (empty sessionID), verifies the user is not disabled when present in SQLite.
func (a *Authenticator) ValidateOwnerSession(ctx context.Context, tenantID, sessionID string) bool {
	if a.store == nil {
		return true
	}
	if sessionID != "" {
		active, err := a.store.IsUserSessionActive(ctx, tenantID, sessionID, time.Now().UTC())
		return err == nil && active
	}
	user, err := a.store.GetUser(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	if err != nil {
		return false
	}
	return user.Status == store.UserActive && !user.MustChangePassword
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

// jwtAudience supports both RFC 7519 string and string-array "aud" claim encodings.
type jwtAudience []string

func (a *jwtAudience) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*a = nil
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		if single != "" {
			*a = []string{single}
		}
		return nil
	}
	var multi []string
	if err := json.Unmarshal(data, &multi); err != nil {
		return err
	}
	*a = multi
	return nil
}

func (a jwtAudience) Contains(target string) bool {
	for _, v := range a {
		if v == target {
			return true
		}
	}
	return false
}

type jwtClaims struct {
	Sub      string      `json:"sub"`
	TenantID string      `json:"tenant_id,omitempty"`
	Role     string      `json:"role,omitempty"`
	Iss      string      `json:"iss,omitempty"`
	Aud      jwtAudience `json:"aud,omitempty"`
	Exp      int64       `json:"exp"`
	Nbf      int64       `json:"nbf,omitempty"`
	Iat      int64       `json:"iat,omitempty"`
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

// ClearSessionCookie expires the gateway session cookie along with single-domain workspace and
// Pi Roam collaboration target cookies so logging out never leaves a browser pinned to a stale
// workspace selection or another tenant.
func (a *Authenticator) ClearSessionCookie(w http.ResponseWriter) {
	for _, name := range []string{SessionCookieName, "dsh_cloud_roam_target", "dsh_cloud_workspace"} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   a.secureCookie,
			SameSite: http.SameSiteLaxMode,
		})
	}
}

// ClearWorkspaceSelectionOnLogin expires stale cross-session collaboration and workspace cookies
// when establishing a brand-new user session, while preserving dsh_cloud_workspace only when
// returning directly to a Pi Roam deep path (e.g. /w/<workspace-uuid>) that relies on it.
func (a *Authenticator) ClearWorkspaceSelectionOnLogin(w http.ResponseWriter, nextURL string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "dsh_cloud_roam_target",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.secureCookie,
		SameSite: http.SameSiteLaxMode,
	})
	pathOnly, _, _ := strings.Cut(strings.TrimSpace(nextURL), "?")
	keepWorkspace := strings.HasPrefix(pathOnly, "/w/") &&
		pathOnly != "/w/dsh" &&
		pathOnly != "/w/pi-web" &&
		pathOnly != "/w/pi-roam" &&
		pathOnly != "/w/superagent"
	if !keepWorkspace {
		http.SetCookie(w, &http.Cookie{
			Name:     "dsh_cloud_workspace",
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   a.secureCookie,
			SameSite: http.SameSiteLaxMode,
		})
	}
}

// VerifyAdminCredentials checks username and password in constant time.
func (a *Authenticator) VerifyAdminCredentials(username, password string) bool {
	if !a.hasAdminPass {
		return false
	}
	uHash := sha256.Sum256([]byte(strings.TrimSpace(username)))
	pHash := sha256.Sum256([]byte(strings.TrimSpace(password)))
	uOK := subtle.ConstantTimeCompare(uHash[:], a.adminUserHash[:]) == 1
	pOK := subtle.ConstantTimeCompare(pHash[:], a.adminPassHash[:]) == 1
	return uOK && pOK
}

// CreateAdminSession creates a revocable stateful admin session in SQLite when Store is configured,
// falling back to an HS256 admin JWT only in stateless unit tests without a store.
func (a *Authenticator) CreateAdminSession(ctx context.Context, username, userAgent, ipAddr string) (string, time.Time, error) {
	if a.store == nil {
		return a.issueStatelessAdminJWT(username)
	}
	rawToken, err := GenerateRandomToken(32)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: generate admin session token: %w", err)
	}
	sidSuffix, err := GenerateRandomToken(12)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: generate admin session id: %w", err)
	}
	ttl, _ := a.SessionTTLs()
	now := time.Now().UTC()
	exp := now.Add(ttl)
	ua := strings.TrimSpace(userAgent)
	if len(ua) > 256 {
		ua = ua[:256]
	}
	rec := store.AdminSessionRecord{
		SessionID:  "adm_" + sidSuffix,
		TokenHash:  HashSessionToken(rawToken),
		Username:   strings.TrimSpace(username),
		UserAgent:  ua,
		IPAddr:     strings.TrimSpace(ipAddr),
		CreatedAt:  now,
		LastSeenAt: now,
		ExpiresAt:  exp,
	}
	if err := a.store.CreateAdminSession(ctx, rec); err != nil {
		return "", time.Time{}, err
	}
	return rawToken, exp, nil
}

// IssueAdminToken creates an admin session token (stateful & revocable in SQLite when Store is configured,
// or an HS256 admin JWT when Store is nil).
func (a *Authenticator) IssueAdminToken(username string) (string, time.Time, error) {
	if a.store != nil {
		return a.CreateAdminSession(context.Background(), username, "", "")
	}
	return a.issueStatelessAdminJWT(username)
}

func (a *Authenticator) issueStatelessAdminJWT(username string) (string, time.Time, error) {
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

// RevokeAdminSession deletes the active admin session cookie from SQLite when Store is configured.
func (a *Authenticator) RevokeAdminSession(ctx context.Context, r *http.Request) {
	if a.store == nil || r == nil {
		return
	}
	if cookie, err := r.Cookie(AdminCookieName); err == nil && strings.TrimSpace(cookie.Value) != "" {
		_ = a.store.DeleteAdminSessionByHash(ctx, HashSessionToken(strings.TrimSpace(cookie.Value)))
	}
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
	return a.authenticateAdmin(nil, r)
}

// AuthenticateAdminAndRenew validates admin credentials and performs sliding renewal for stateful admin sessions.
func (a *Authenticator) AuthenticateAdminAndRenew(w http.ResponseWriter, r *http.Request) (Principal, int, error) {
	return a.authenticateAdmin(w, r)
}

func (a *Authenticator) authenticateAdmin(w http.ResponseWriter, r *http.Request) (Principal, int, error) {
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
	rawToken := strings.TrimSpace(cookie.Value)
	if a.store == nil {
		claims, err := a.verifyHS256Claims(rawToken)
		if err != nil || claims.Role != "admin" || claims.Iss != "dsh-cloud-admin" {
			return Principal{}, http.StatusUnauthorized, errors.New("invalid or expired admin session")
		}
		return Principal{TenantID: "admin", Subject: claims.Sub, AuthViaCookie: true, Expires: time.Unix(claims.Exp, 0).UTC()}, http.StatusOK, nil
	}

	tokenHash := HashSessionToken(rawToken)
	rec, err := a.store.LookupAdminSessionByTokenHash(r.Context(), tokenHash)
	if err != nil {
		return Principal{}, http.StatusUnauthorized, errors.New("invalid or expired admin session")
	}
	now := time.Now().UTC()
	if !rec.ExpiresAt.After(now) {
		_ = a.store.DeleteAdminSessionByHash(r.Context(), tokenHash)
		return Principal{}, http.StatusUnauthorized, errors.New("admin session expired")
	}

	ttl, _ := a.SessionTTLs()
	effExpires := rec.ExpiresAt
	needSlide := w != nil && effExpires.Sub(now) < ttl/2
	needTouch := now.Sub(rec.LastSeenAt) >= sessionTouchInterval
	if needSlide || needTouch {
		var nextExpPtr *time.Time
		if needSlide {
			nextExp := now.Add(ttl)
			nextExpPtr = &nextExp
			effExpires = nextExp
		}
		if err := a.store.TouchAdminSession(r.Context(), rec.SessionID, now, nextExpPtr); err == nil && nextExpPtr != nil {
			a.SetAdminCookie(w, rawToken, *nextExpPtr)
		}
	}

	return Principal{
		TenantID:      "admin",
		Subject:       rec.Username,
		SessionID:     rec.SessionID,
		AuthViaCookie: true,
		Expires:       effExpires,
	}, http.StatusOK, nil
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
	nowUnix := time.Now().UTC().Unix()
	if claims.Exp <= nowUnix {
		return jwtClaims{}, errors.New("token expired")
	}
	if claims.Nbf > 0 && claims.Nbf > nowUnix+30 {
		return jwtClaims{}, errors.New("token not yet valid")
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
			if a.store != nil {
				if user, uErr := a.store.GetUser(r.Context(), principal.TenantID); uErr == nil {
					if user.Status != store.UserActive {
						return Principal{}, ErrUserDisabled
					}
					principal.MustChangePassword = user.MustChangePassword
					principal.DefaultWorkspace = store.NormalizeWorkspaceKindOrDefault(user.DefaultWorkspace)
				} else if !errors.Is(uErr, sql.ErrNoRows) {
					return Principal{}, uErr
				}
			}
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
	nowUnix := time.Now().UTC().Unix()
	if claims.Exp <= nowUnix {
		return Principal{}, errors.New("token expired")
	}
	if claims.Nbf > 0 && claims.Nbf > nowUnix+30 {
		return Principal{}, errors.New("token not yet valid")
	}
	if hdr.Alg == "HS256" {
		if claims.Iss != "dsh-cloud" || claims.Role != "" {
			return Principal{}, errors.New("invalid session token scope")
		}
	}
	a.mu.RLock()
	oidcIssuer := a.oidcIssuer
	oidcAudience := a.oidcAudience
	a.mu.RUnlock()
	if hdr.Alg == "RS256" {
		if oidcIssuer != "" && claims.Iss != oidcIssuer {
			return Principal{}, errors.New("unexpected oidc issuer")
		}
		if oidcAudience != "" && !claims.Aud.Contains(oidcAudience) {
			return Principal{}, errors.New("unexpected oidc audience")
		}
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

// IsCrossSiteRequest reports whether a browser marked the request as cross-site/same-site via Fetch Metadata,
// sent a cross-origin Origin header, or (when Origin is absent) sent a cross-origin Referer header.
func IsCrossSiteRequest(r *http.Request) bool {
	return isCrossSiteRequest(r, r.TLS != nil)
}

func isCrossSiteRequest(r *http.Request, expectHTTPS bool) bool {
	secFetchSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if strings.EqualFold(secFetchSite, "cross-site") || strings.EqualFold(secFetchSite, "same-site") {
		return true
	}
	reqScheme := "http"
	if expectHTTPS || r.TLS != nil {
		reqScheme = "https"
	}
	reqHost := httputil.NormalizeOriginHost(reqScheme, r.Host)

	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		if strings.EqualFold(origin, "null") {
			return true
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return true
		}
		if expectHTTPS && !strings.EqualFold(u.Scheme, "https") {
			return true
		}
		return httputil.NormalizeOriginHost(u.Scheme, u.Host) != reqHost
	}
	if strings.EqualFold(secFetchSite, "same-origin") {
		return false
	}
	if ref := strings.TrimSpace(r.Header.Get("Referer")); ref != "" {
		u, err := url.Parse(ref)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return true
		}
		if expectHTTPS && !strings.EqualFold(u.Scheme, "https") {
			return true
		}
		return httputil.NormalizeOriginHost(u.Scheme, u.Host) != reqHost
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
	if key, found, blocked := a.lookupCachedRSAKey(kid); found {
		return key, nil
	} else if blocked {
		return nil, fmt.Errorf("jwks key %q not found", kid)
	}

	// Singleflight refresh: serialize concurrent outbound JWKS fetches and throttle retries on failure.
	a.jwksRefreshMu.Lock()
	defer a.jwksRefreshMu.Unlock()

	if key, found, blocked := a.lookupCachedRSAKey(kid); found {
		return key, nil
	} else if blocked {
		return nil, fmt.Errorf("jwks key %q not found", kid)
	}

	a.mu.Lock()
	jwksURL := a.jwksURL
	if !a.jwksLastAttempt.IsZero() && time.Since(a.jwksLastAttempt) < a.jwksMinRefresh {
		a.mu.Unlock()
		return nil, fmt.Errorf("jwks key %q not found (refresh throttled)", kid)
	}
	if jwksURL == "" {
		a.mu.Unlock()
		return nil, errors.New("rs256 rejected: oidc jwks not configured")
	}
	a.jwksLastAttempt = time.Now()
	a.mu.Unlock()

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

func (a *Authenticator) lookupCachedRSAKey(kid string) (key *rsa.PublicKey, found bool, blocked bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.jwksAt.IsZero() || time.Since(a.jwksAt) >= a.jwksTTL {
		return nil, false, false
	}
	if k, ok := a.rsaKeys[kid]; ok {
		return k, true, false
	}
	if time.Since(a.jwksAt) < a.jwksMinRefresh {
		return nil, false, true
	}
	return nil, false, false
}
