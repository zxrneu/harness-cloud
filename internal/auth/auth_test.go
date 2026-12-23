package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

func openTestAuthStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "auth-test.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestValidateTenantIDAndUsername(t *testing.T) {
	for _, valid := range []string{"alice", "user-01", "team_a", "a"} {
		if err := ValidateTenantID(valid); err != nil {
			t.Fatalf("expected %q to be valid tenant id, got %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "../etc", "Alice", "-bad", "has space", "a/b"} {
		if err := ValidateTenantID(invalid); err == nil {
			t.Fatalf("expected %q to be rejected as tenant id", invalid)
		}
	}

	for _, valid := range []string{"alice", "u1", "dev_01", "team-alpha"} {
		if err := ValidateUsername(valid); err != nil {
			t.Fatalf("expected %q to be valid username, got %v", valid, err)
		}
	}
	for _, invalid := range []string{"a", "admin", "root", "auth", "account", "system", "Alice", "-bob", "a/b"} {
		if err := ValidateUsername(invalid); err == nil {
			t.Fatalf("expected %q to be rejected as username", invalid)
		}
	}
}

func TestPasswordHashAndSanitizeNextURL(t *testing.T) {
	if err := ValidatePassword("short"); err == nil {
		t.Fatal("expected short password rejected")
	}
	if err := ValidatePassword("validpass123"); err != nil {
		t.Fatalf("unexpected error for valid password: %v", err)
	}

	hash, err := HashPassword("s3cr3t-password!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$") {
		t.Fatalf("unexpected hash format: %q", hash)
	}
	if !VerifyPassword("s3cr3t-password!", hash) {
		t.Fatal("expected correct password to verify")
	}
	if VerifyPassword("wrong-password!", hash) {
		t.Fatal("expected wrong password to fail")
	}

	// Open redirect defense.
	if got := SanitizeNextURL("/u/alice/?tab=1"); got != "/u/alice/?tab=1" {
		t.Fatalf("unexpected sanitized valid path: %q", got)
	}
	for _, bad := range []string{"https://evil.com", "//evil.com", `/\evil.com`, "/auth/login", "/auth/logout", "javascript:alert(1)"} {
		if got := SanitizeNextURL(bad); got != "" {
			t.Fatalf("expected %q to be rejected, got %q", bad, got)
		}
	}
}

func TestSessionTokenIssueAndVerify(t *testing.T) {
	a := New(Options{SigningSecret: "test-secret-0123456789abcdef", SessionTTL: time.Hour})
	tok, exp, err := a.IssueSessionToken("alice", "alice@example.com")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	if time.Until(exp) <= 0 {
		t.Fatalf("expected future expiry, got %v", exp)
	}

	// Bearer header works identically.
	bearerReq := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/status", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+tok)
	p2, err := a.AuthenticateRequest(bearerReq)
	if err != nil || p2.TenantID != "alice" {
		t.Fatalf("bearer auth failed: principal=%+v err=%v", p2, err)
	}

	// Tampered signature must fail.
	if _, err := a.VerifyToken(tok + "x"); err == nil {
		t.Fatal("expected tampered token to be rejected")
	}
}

func TestRegisterLoginLogoutAndDisableRevocation(t *testing.T) {
	st := openTestAuthStore(t)
	a := New(Options{
		SigningSecret:         "test-secret-0123456789abcdef",
		Store:                 st,
		AllowSelfRegistration: true,
		SessionTTL:            time.Hour,
		RememberSessionTTL:    24 * time.Hour,
	})
	mux := http.NewServeMux()
	a.Register(mux)

	// 1. Self-registration via JSON succeeds and sets opaque session cookie.
	regBody := strings.NewReader(`{"username":"Alice","displayName":"Alice L","email":"alice@example.com","password":"password123","confirmPassword":"password123"}`)
	regReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/auth/register", regBody)
	regReq.Header.Set("Content-Type", "application/json")
	regReq.Header.Set("Origin", "http://127.0.0.1:8090")
	regRec := httptest.NewRecorder()
	mux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register status = %d body=%s", regRec.Code, regRec.Body.String())
	}
	cookies := regRec.Result().Cookies()
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == SessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("expected session cookie after registration")
	}

	// 2. Cookie authenticates via SQLite user_sessions.
	authReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/u/alice/", nil)
	authReq.AddCookie(sessCookie)
	p, err := a.AuthenticateRequest(authReq)
	if err != nil || p.TenantID != "alice" || p.SessionID == "" {
		t.Fatalf("AuthenticateRequest failed: principal=%+v err=%v", p, err)
	}

	// 3. GET /auth/logout must NOT clear session (CSRF defense); POST /auth/logout revokes it.
	getLogout := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/auth/logout", nil)
	getLogout.AddCookie(sessCookie)
	getLogoutRec := httptest.NewRecorder()
	mux.ServeHTTP(getLogoutRec, getLogout)
	if getLogoutRec.Code != http.StatusOK {
		t.Fatalf("expected 200 confirm page on GET /auth/logout, got %d", getLogoutRec.Code)
	}
	if _, err := a.AuthenticateRequest(authReq); err != nil {
		t.Fatalf("GET /auth/logout should not revoke session: %v", err)
	}

	postLogout := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/auth/logout", nil)
	postLogout.Header.Set("Origin", "http://127.0.0.1:8090")
	postLogout.AddCookie(sessCookie)
	postLogoutRec := httptest.NewRecorder()
	mux.ServeHTTP(postLogoutRec, postLogout)
	if postLogoutRec.Code != http.StatusFound {
		t.Fatalf("expected 302 on POST /auth/logout, got %d", postLogoutRec.Code)
	}
	if _, err := a.AuthenticateRequest(authReq); err == nil {
		t.Fatal("expected revoked session cookie to fail authentication")
	}

	// 4. Form login with wrong password returns 401; correct password succeeds and honors safe next.
	badForm := url.Values{"username": {"alice"}, "password": {"wrongpass123"}}
	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/auth/login", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong password, got %d", badRec.Code)
	}

	goodForm := url.Values{"username": {"alice"}, "password": {"password123"}, "remember_me": {"1"}, "next": {"/account"}}
	goodReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/auth/login", strings.NewReader(goodForm.Encode()))
	goodReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodRec := httptest.NewRecorder()
	mux.ServeHTTP(goodRec, goodReq)
	if goodRec.Code != http.StatusFound || goodRec.Header().Get("Location") != "/account" {
		t.Fatalf("expected 302 -> /account, got %d loc=%q", goodRec.Code, goodRec.Header().Get("Location"))
	}
	var loginCookie *http.Cookie
	for _, c := range goodRec.Result().Cookies() {
		if c.Name == SessionCookieName {
			loginCookie = c
		}
	}
	if loginCookie == nil {
		t.Fatal("expected session cookie after login")
	}

	// 5. Disabling user immediately invalidates active session and blocks re-login.
	if _, err := st.UpdateUserStatus(context.Background(), "alice", store.UserDisabled); err != nil {
		t.Fatalf("UpdateUserStatus: %v", err)
	}
	checkReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/u/alice/", nil)
	checkReq.AddCookie(loginCookie)
	if _, err := a.AuthenticateRequest(checkReq); err == nil {
		t.Fatal("expected disabled user's session to fail immediately")
	}

	// 6. Disabling self-registration dynamically blocks new signups.
	a.UpdateDynamicAuth(false, time.Hour, 24*time.Hour, "", "")
	reg2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/auth/register", strings.NewReader(`{"username":"bob","password":"password123"}`))
	reg2.Header.Set("Content-Type", "application/json")
	reg2Rec := httptest.NewRecorder()
	mux.ServeHTTP(reg2Rec, reg2)
	if reg2Rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when self-registration disabled, got %d", reg2Rec.Code)
	}

	// 7. GET /auth/login?user=alice no longer logs in without password.
	devAttempt := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/auth/login?user=alice", nil)
	devRec := httptest.NewRecorder()
	mux.ServeHTTP(devRec, devAttempt)
	if devRec.Code != http.StatusOK || len(devRec.Result().Cookies()) != 0 {
		t.Fatalf("expected login page without cookies for ?user=alice, got code=%d cookies=%d", devRec.Code, len(devRec.Result().Cookies()))
	}
}

func TestSelfRegistrationBlocksUnboundTenantTakeover(t *testing.T) {
	st := openTestAuthStore(t)
	if _, err := st.CreateTenant(context.Background(), store.TenantRecord{
		TenantID:       "legacy",
		NodeID:         "node-1",
		Driver:         "local",
		VolumePath:     "/tmp/legacy-private-data",
		DiskQuotaBytes: 1024,
	}); err != nil {
		t.Fatalf("CreateTenant legacy: %v", err)
	}

	buildCalled := false
	a := New(Options{
		SigningSecret:         "test-secret-0123456789abcdef",
		Store:                 st,
		AllowSelfRegistration: true,
		BuildTenantRecord: func(_ context.Context, username string) (store.TenantRecord, error) {
			buildCalled = true
			return store.TenantRecord{TenantID: username}, nil
		},
	})
	mux := http.NewServeMux()
	a.Register(mux)

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8090/auth/register", strings.NewReader(`{"username":"legacy","password":"password123","confirmPassword":"password123"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:8090")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 rejecting takeover of unbound historical tenant, got %d body=%s", rec.Code, rec.Body.String())
	}
	if buildCalled {
		t.Fatal("BuildTenantRecord should not be invoked when tenant already exists")
	}
	if _, err := st.GetUser(context.Background(), "legacy"); err == nil {
		t.Fatal("expected no user account created for hijacked tenant")
	}
}

func TestSlidingRenewalOnlyWhenResponseWriterPresent(t *testing.T) {
	st := openTestAuthStore(t)
	a := New(Options{
		SigningSecret:      "test-secret-0123456789abcdef",
		Store:              st,
		SessionTTL:         10 * time.Minute,
		RememberSessionTTL: time.Hour,
	})
	hash, _ := HashPassword("password123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:     "alice",
		PasswordHash: hash,
		Status:       store.UserActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rawTok, sess, err := a.CreateUserSession(context.Background(), "alice", "UA", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}

	// Age session so < 50% TTL (3m of 10m) remains.
	nearExpiry := time.Now().UTC().Add(3 * time.Minute)
	if err := st.TouchSession(context.Background(), sess.SessionID, time.Now().UTC().Add(-7*time.Minute), &nearExpiry); err != nil {
		t.Fatalf("TouchSession seed: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8090/u/alice/", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: rawTok})

	// 1. AuthenticateRequest (w == nil) must NOT advance DB expires_at without being able to send Set-Cookie.
	if _, err := a.AuthenticateRequest(req); err != nil {
		t.Fatalf("AuthenticateRequest: %v", err)
	}
	afterNil, err := st.LookupSessionByTokenHash(context.Background(), HashSessionToken(rawTok))
	if err != nil {
		t.Fatalf("LookupSessionByTokenHash: %v", err)
	}
	if afterNil.Session.ExpiresAt.Sub(nearExpiry).Abs() > time.Second {
		t.Fatalf("expected DB expires_at unchanged when w==nil, got %v vs %v", afterNil.Session.ExpiresAt, nearExpiry)
	}

	// 2. AuthenticateRequestAndRenew (w != nil) slides DB expires_at AND emits refreshed Set-Cookie.
	rec := httptest.NewRecorder()
	if _, err := a.AuthenticateRequestAndRenew(rec, req); err != nil {
		t.Fatalf("AuthenticateRequestAndRenew: %v", err)
	}
	afterRenew, err := st.LookupSessionByTokenHash(context.Background(), HashSessionToken(rawTok))
	if err != nil {
		t.Fatalf("LookupSessionByTokenHash after renew: %v", err)
	}
	if time.Until(afterRenew.Session.ExpiresAt) < 8*time.Minute {
		t.Fatalf("expected DB expires_at extended to ~10m, got %v", time.Until(afterRenew.Session.ExpiresAt))
	}
	var refreshedCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookieName {
			refreshedCookie = c
		}
	}
	if refreshedCookie == nil || time.Until(refreshedCookie.Expires) < 8*time.Minute {
		t.Fatalf("expected refreshed Set-Cookie matching extended expiry, got %+v", refreshedCookie)
	}
}

func TestAdminTokenCannotAuthenticateAsTenant(t *testing.T) {
	a := New(Options{SigningSecret: "test-secret-0123456789abcdef", AdminUsername: "admin", AdminPassword: "pw", SessionTTL: time.Hour})
	adminTok, _, err := a.IssueAdminToken("admin")
	if err != nil {
		t.Fatalf("IssueAdminToken: %v", err)
	}
	if _, err := a.VerifyToken(adminTok); err == nil {
		t.Fatal("expected admin JWT to be rejected by tenant VerifyToken")
	}
	req := httptest.NewRequest(http.MethodGet, "/u/admin/", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	if _, err := a.AuthenticateRequest(req); err == nil {
		t.Fatal("expected admin JWT to be rejected by tenant AuthenticateRequest")
	}
}

func TestJWKSLookupCooldownOnUnknownKid(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	var fetches atomic.Int32
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"kid": "known-kid",
				"n":   base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.PublicKey.E)).Bytes()),
			}},
		})
	}))
	defer jwksSrv.Close()

	a := New(Options{SigningSecret: "secret", OIDCJWKSURL: jwksSrv.URL})
	if _, err := a.lookupRSAKey("unknown-1"); err == nil {
		t.Fatal("expected error for unknown-1")
	}
	if _, err := a.lookupRSAKey("unknown-2"); err == nil {
		t.Fatal("expected error for unknown-2")
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected JWKS cooldown to prevent repeated fetches on unknown kids, got %d fetches", got)
	}
	if _, err := a.lookupRSAKey("known-kid"); err != nil {
		t.Fatalf("expected known-kid from cache, got %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected still 1 JWKS fetch, got %d", got)
	}
}

func TestIsCrossSiteRequestChecksOriginAndFetchMetadata(t *testing.T) {
	r1 := httptest.NewRequest(http.MethodPost, "http://dsh.example.com/cloud-api/v1/admin/config", nil)
	r1.Header.Set("Sec-Fetch-Site", "cross-site")
	if !IsCrossSiteRequest(r1) {
		t.Fatal("expected Sec-Fetch-Site: cross-site to be rejected")
	}

	r2 := httptest.NewRequest(http.MethodPost, "http://10.0.0.5:8090/cloud-api/v1/admin/config", nil)
	r2.Header.Set("Origin", "http://evil.example.com")
	if !IsCrossSiteRequest(r2) {
		t.Fatal("expected cross-origin Origin without Sec-Fetch-Site to be rejected")
	}

	r3 := httptest.NewRequest(http.MethodPost, "https://dsh.example.com/cloud-api/v1/admin/config", nil)
	r3.Header.Set("Sec-Fetch-Site", "same-site")
	r3.Header.Set("Origin", "https://other.example.com")
	if !IsCrossSiteRequest(r3) {
		t.Fatal("expected sibling-subdomain Origin to be rejected")
	}

	r4 := httptest.NewRequest(http.MethodPost, "https://dsh.example.com/cloud-api/v1/admin/config", nil)
	r4.Header.Set("Origin", "null")
	if !IsCrossSiteRequest(r4) {
		t.Fatal("expected Origin: null to be rejected")
	}

	r5 := httptest.NewRequest(http.MethodPost, "https://dsh.example.com/cloud-api/v1/admin/config", nil)
	r5.Header.Set("Sec-Fetch-Site", "same-origin")
	r5.Header.Set("Origin", "https://dsh.example.com")
	if IsCrossSiteRequest(r5) {
		t.Fatal("expected same-origin request to be allowed")
	}
}
