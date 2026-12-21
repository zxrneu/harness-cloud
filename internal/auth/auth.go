package auth

import (
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SessionCookieName is the gateway-level multi-tenant authentication cookie.
const SessionCookieName = "dsh_cloud_session"

// AdminCookieName is the dedicated administrator session cookie for /admin and /cloud-api/v1/admin/*.
const AdminCookieName = "dsh_cloud_admin_session"

var tenantIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// Principal represents an authenticated dsh-cloud user bound to one tenant ID.
type Principal struct {
	TenantID string
	Subject  string
	Expires  time.Time
}

// ValidateTenantID enforces strict safe identifiers usable in URL paths, container names, and directories.
func ValidateTenantID(id string) error {
	if !tenantIDPattern.MatchString(id) {
		return fmt.Errorf("invalid tenant id %q: must match %s", id, tenantIDPattern.String())
	}
	return nil
}

// Authenticator verifies HS256 gateway session cookies, dedicated admin sessions, and OIDC JWTs.
type Authenticator struct {
	hmacSecret    []byte
	adminUserHash [32]byte
	adminPassHash [32]byte
	adminUserName  string
	hasAdminPass   bool
	adminTokenHash [32]byte
	hasAdminToken  bool
	oidcIssuer     string
	jwksURL        string
	secureCookie   bool
	allowDevLogin  bool
	sessionTTL     time.Duration
	httpClient     *http.Client

	mu             sync.RWMutex
	rsaKeys        map[string]*rsa.PublicKey
	jwksAt         time.Time
	jwksTTL        time.Duration
	jwksMinRefresh time.Duration
}

// Options configures the Authenticator.
type Options struct {
	SigningSecret string
	AdminUsername string
	AdminPassword string
	AdminToken    string
	OIDCIssuer    string
	OIDCJWKSURL   string
	SecureCookie  bool
	AllowDevLogin bool
	SessionTTL    time.Duration
}

// New creates an Authenticator with the supplied signing and optional OIDC JWKS configuration.
func New(opts Options) *Authenticator {
	ttl := opts.SessionTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	adminUser := strings.TrimSpace(opts.AdminUsername)
	if adminUser == "" {
		adminUser = "admin"
	}
	adminPass := strings.TrimSpace(opts.AdminPassword)
	adminTokStr := strings.TrimSpace(opts.AdminToken)
	return &Authenticator{
		hmacSecret:     []byte(opts.SigningSecret),
		adminUserName:  adminUser,
		adminUserHash:  sha256.Sum256([]byte(adminUser)),
		adminPassHash:  sha256.Sum256([]byte(adminPass)),
		hasAdminPass:   adminPass != "",
		adminTokenHash: sha256.Sum256([]byte(adminTokStr)),
		hasAdminToken:  adminTokStr != "",
		oidcIssuer:     strings.TrimSpace(opts.OIDCIssuer),
		jwksURL:        strings.TrimSpace(opts.OIDCJWKSURL),
		secureCookie:   opts.SecureCookie,
		allowDevLogin:  opts.AllowDevLogin,
		sessionTTL:     ttl,
		httpClient:     &http.Client{Timeout: 5 * time.Second},
		rsaKeys:        make(map[string]*rsa.PublicKey),
		jwksTTL:        10 * time.Minute,
		jwksMinRefresh: 30 * time.Second,
	}
}

// UpdateDynamicAuth hot-reloads dev login and OIDC settings, clearing cached JWKS keys when jwksURL changes.
func (a *Authenticator) UpdateDynamicAuth(allowDevLogin bool, oidcIssuer, oidcJWKSURL string) {
	nextIssuer := strings.TrimSpace(oidcIssuer)
	nextJWKS := strings.TrimSpace(oidcJWKSURL)
	a.mu.Lock()
	jwksChanged := a.jwksURL != nextJWKS
	a.allowDevLogin = allowDevLogin
	a.oidcIssuer = nextIssuer
	a.jwksURL = nextJWKS
	if jwksChanged {
		a.rsaKeys = make(map[string]*rsa.PublicKey)
		a.jwksAt = time.Time{}
	}
	a.mu.Unlock()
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

// IssueSessionToken mints an HS256 JWT bound to tenantID and subject.
func (a *Authenticator) IssueSessionToken(tenantID, subject string) (string, time.Time, error) {
	if err := ValidateTenantID(tenantID); err != nil {
		return "", time.Time{}, err
	}
	now := time.Now().UTC()
	exp := now.Add(a.sessionTTL)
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

// SetSessionCookie writes the signed gateway cookie scoped to Path=/.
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

// ClearSessionCookie expires the gateway session cookie.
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
	now := time.Now().UTC()
	exp := now.Add(a.sessionTTL)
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
func (a *Authenticator) AuthenticateRequest(r *http.Request) (Principal, error) {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		token := strings.TrimSpace(authz[len("bearer "):])
		return a.VerifyToken(token)
	}
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return Principal{}, errors.New("missing authentication credentials")
	}
	return a.VerifyToken(cookie.Value)
}

// VerifyToken validates an HS256 or RS256 JWT and resolves the caller's Principal.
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

// HandleDevLogin authenticates a local/development user via GET /auth/login?user=<tenant> when enabled.
func (a *Authenticator) HandleDevLogin(w http.ResponseWriter, r *http.Request) {
	a.mu.RLock()
	allowed := a.allowDevLogin
	a.mu.RUnlock()
	if !allowed {
		http.Error(w, "dev login disabled", http.StatusNotFound)
		return
	}
	user := strings.TrimSpace(r.URL.Query().Get("user"))
	if user == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(devLoginHTML))
		return
	}
	if err := ValidateTenantID(user); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	token, exp, err := a.IssueSessionToken(user, user)
	if err != nil {
		http.Error(w, "failed to issue session", http.StatusInternalServerError)
		return
	}
	a.SetSessionCookie(w, token, exp)
	http.Redirect(w, r, "/u/"+user+"/", http.StatusFound)
}

// HandleLogout clears the gateway session cookie.
func (a *Authenticator) HandleLogout(w http.ResponseWriter, r *http.Request) {
	a.ClearSessionCookie(w)
	http.Redirect(w, r, "/auth/login", http.StatusFound)
}

// IsCrossSiteRequest reports whether a browser marked the request as cross-site via Fetch Metadata
// or sent a cross-origin Origin header (covering plain HTTP deployments where browsers omit Sec-Fetch-Site
// and sibling-subdomain requests where Sec-Fetch-Site is "same-site").
func IsCrossSiteRequest(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	if strings.EqualFold(origin, "null") {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return true
	}
	return !strings.EqualFold(u.Host, strings.TrimSpace(r.Host))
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
	a.rsaKeys = parsed
	a.jwksAt = time.Now()
	a.mu.Unlock()

	key, ok := parsed[kid]
	if !ok {
		return nil, fmt.Errorf("jwks key %q not found", kid)
	}
	return key, nil
}

const devLoginHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>dsh-cloud Sign In</title>
  <style>
    body { font-family: system-ui, -apple-system, sans-serif; display: grid; place-items: center; min-height: 100vh; margin: 0; background: #0f172a; color: #e2e8f0; }
    form { background: #1e293b; padding: 2rem; border-radius: 12px; width: min(360px, 90vw); box-shadow: 0 20px 40px rgba(0,0,0,.35); }
    h1 { margin: 0 0 .5rem; font-size: 1.25rem; }
    p { margin: 0 0 1.25rem; color: #94a3b8; font-size: .9rem; }
    input { width: 100%; box-sizing: border-box; padding: .65rem .75rem; border-radius: 8px; border: 1px solid #334155; background: #0f172a; color: #f8fafc; margin-bottom: 1rem; }
    button { width: 100%; padding: .7rem; border: 0; border-radius: 8px; background: #3b82f6; color: #fff; font-weight: 600; cursor: pointer; }
  </style>
</head>
<body>
  <form method="GET" action="/auth/login">
    <h1>DeepSeek Harness Cloud</h1>
    <p>Enter a tenant ID (lowercase letters, digits, hyphens) to launch your isolated DSH workspace.</p>
    <input name="user" placeholder="alice" pattern="[a-z0-9][a-z0-9_\-]{0,62}" required autofocus />
    <button type="submit">Continue</button>
  </form>
</body>
</html>
`
