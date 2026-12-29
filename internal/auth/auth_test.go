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

	"github.com/zxrneu/harness-cloud/internal/store"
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

func TestAuthRoutingMethodsCSRFAndErrorFormats(t *testing.T) {
	st := openTestAuthStore(t)
	a := New(Options{
		SigningSecret:         "test-signing-secret-auth-routes",
		Store:                 st,
		AllowSelfRegistration: true,
	})
	mux := http.NewServeMux()
	a.Register(mux)

	pwHash, _ := HashPassword("alice-pass-123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:     "alice",
		PasswordHash: pwHash,
		Status:       store.UserActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// 1. Wrong methods return 405 Method Not Allowed.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/auth/login"},
		{http.MethodDelete, "/auth/login"},
		{http.MethodPut, "/auth/register"},
		{http.MethodDelete, "/auth/register"},
		{http.MethodPut, "/auth/logout"},
		{http.MethodDelete, "/auth/logout"},
		{http.MethodPost, "/auth/assets/auth.css"},
		{http.MethodDelete, "/auth/assets/auth.css"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: got %d, want 405", tc.method, tc.path, rec.Code)
		}
	}

	// 2. GET & HEAD on /auth/login, /auth/register, /auth/logout, /auth/assets/auth.css -> 200.
	for _, path := range []string{"/auth/login", "/auth/register", "/auth/logout", "/auth/assets/auth.css"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s: got %d, want 200", method, path, rec.Code)
			}
			if path == "/auth/assets/auth.css" && method == http.MethodHead && rec.Body.Len() != 0 {
				t.Fatalf("HEAD /auth/assets/auth.css expected empty body, got %d bytes", rec.Body.Len())
			}
			if path == "/auth/assets/auth.css" && method == http.MethodGet {
				if got := rec.Header().Get("Content-Type"); got != "text/css; charset=utf-8" {
					t.Fatalf("GET /auth/assets/auth.css Content-Type=%q, want text/css; charset=utf-8", got)
				}
				if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
					t.Fatalf("GET /auth/assets/auth.css Cache-Control=%q, want no-cache", got)
				}
				if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
					t.Fatalf("GET /auth/assets/auth.css X-Content-Type-Options=%q, want nosniff", got)
				}
				body := rec.Body.String()
				for _, want := range []string{
					"color-scheme: light dark;",
					"--bg: light-dark(#fafafa, #0a0b0e);",
					"--shadow-float: light-dark(0 12px 32px rgba(0, 0, 0, 0.08), 0 16px 44px rgba(0, 0, 0, 0.6));",
					`:root:has(> head > meta[name="color-scheme"][content="dark"])`,
					".auth-body",
					".auth-card",
					".theme-switcher",
					"dialog.cloud-modal",
				} {
					if !strings.Contains(body, want) {
						t.Fatalf("GET /auth/assets/auth.css missing %q", want)
					}
				}
			}
		}
	}

	// 3. Invalid asset paths return 404.
	for _, path := range []string{"/auth/assets/missing.css", "/auth/assets/sub/auth.css", "/auth/assets/", "/auth/assets"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: got %d, want 404", path, rec.Code)
		}
	}

	// 4. CSRF on POST /auth/{login,register,logout} -> 403 plain text.
	for _, path := range []string{"/auth/login", "/auth/register", "/auth/logout"} {
		recFetch := httptest.NewRecorder()
		reqFetch := httptest.NewRequest(http.MethodPost, "https://dsh.example.com"+path, nil)
		reqFetch.Header.Set("Sec-Fetch-Site", "cross-site")
		mux.ServeHTTP(recFetch, reqFetch)
		if recFetch.Code != http.StatusForbidden || !strings.Contains(recFetch.Body.String(), "cross-site request rejected") {
			t.Fatalf("cross-site POST %s: got %d %q", path, recFetch.Code, recFetch.Body.String())
		}

		recOrig := httptest.NewRecorder()
		reqOrig := httptest.NewRequest(http.MethodPost, "https://dsh.example.com"+path, nil)
		reqOrig.Header.Set("Origin", "https://evil.example.com")
		mux.ServeHTTP(recOrig, reqOrig)
		if recOrig.Code != http.StatusForbidden {
			t.Fatalf("cross-origin POST %s: got %d, want 403", path, recOrig.Code)
		}
	}

	// 5. Trap 6: JSON vs HTML error formats on POST /auth/login & /auth/register.
	recBadJSON := httptest.NewRecorder()
	reqBadJSON := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader("{bad"))
	reqBadJSON.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(recBadJSON, reqBadJSON)
	if recBadJSON.Code != http.StatusBadRequest || !strings.HasPrefix(recBadJSON.Header().Get("Content-Type"), "application/json") || !strings.Contains(recBadJSON.Body.String(), `"error"`) {
		t.Fatalf("malformed JSON login: got %d ct=%q body=%s", recBadJSON.Code, recBadJSON.Header().Get("Content-Type"), recBadJSON.Body.String())
	}

	recWrongJSON := httptest.NewRecorder()
	reqWrongJSON := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"alice","password":"wrong-password"}`))
	reqWrongJSON.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(recWrongJSON, reqWrongJSON)
	if recWrongJSON.Code != http.StatusUnauthorized || !strings.HasPrefix(recWrongJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("wrong password JSON login: got %d ct=%q", recWrongJSON.Code, recWrongJSON.Header().Get("Content-Type"))
	}

	formVals := url.Values{"username": {"alice"}, "password": {"wrong-password"}}
	recFormJSON := httptest.NewRecorder()
	reqFormJSON := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(formVals.Encode()))
	reqFormJSON.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqFormJSON.Header.Set("Accept", "application/json")
	mux.ServeHTTP(recFormJSON, reqFormJSON)
	if recFormJSON.Code != http.StatusUnauthorized || !strings.HasPrefix(recFormJSON.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("form+Accept:json wrong password: got %d ct=%q", recFormJSON.Code, recFormJSON.Header().Get("Content-Type"))
	}

	recFormHTML := httptest.NewRecorder()
	reqFormHTML := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(formVals.Encode()))
	reqFormHTML.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqFormHTML.Header.Set("Accept", "text/html")
	mux.ServeHTTP(recFormHTML, reqFormHTML)
	if recFormHTML.Code != http.StatusUnauthorized || !strings.HasPrefix(recFormHTML.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("form+Accept:html wrong password: got %d ct=%q", recFormHTML.Code, recFormHTML.Header().Get("Content-Type"))
	}

	recBadReg := httptest.NewRecorder()
	reqBadReg := httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(`{"username":"admin","password":"valid-password-123"}`))
	reqBadReg.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(recBadReg, reqBadReg)
	if recBadReg.Code != http.StatusBadRequest || !strings.HasPrefix(recBadReg.Header().Get("Content-Type"), "application/json") || !strings.Contains(recBadReg.Body.String(), `"error"`) {
		t.Fatalf("invalid username JSON register: got %d ct=%q body=%s", recBadReg.Code, recBadReg.Header().Get("Content-Type"), recBadReg.Body.String())
	}

	// 6. GET /auth/logout must NOT revoke session or emit Set-Cookie; POST /auth/logout with Accept: application/json revokes and returns JSON.
	rawTok, _, err := a.CreateUserSession(context.Background(), "alice", "ua", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	sessCookie := &http.Cookie{Name: SessionCookieName, Value: rawTok}

	recGetLogout := httptest.NewRecorder()
	reqGetLogout := httptest.NewRequest(http.MethodGet, "/auth/logout", nil)
	reqGetLogout.AddCookie(sessCookie)
	mux.ServeHTTP(recGetLogout, reqGetLogout)
	if recGetLogout.Code != http.StatusOK || len(recGetLogout.Result().Cookies()) != 0 {
		t.Fatalf("GET /auth/logout: got %d cookies=%v", recGetLogout.Code, recGetLogout.Result().Cookies())
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/", nil)
	checkReq.AddCookie(sessCookie)
	if _, err := a.AuthenticateRequest(checkReq); err != nil {
		t.Fatalf("GET /auth/logout must not revoke session: %v", err)
	}

	recPostLogout := httptest.NewRecorder()
	reqPostLogout := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	reqPostLogout.AddCookie(sessCookie)
	reqPostLogout.Header.Set("Accept", "application/json")
	mux.ServeHTTP(recPostLogout, reqPostLogout)
	if recPostLogout.Code != http.StatusOK || !strings.Contains(recPostLogout.Body.String(), `"loggedOut":true`) {
		t.Fatalf("POST /auth/logout JSON: got %d %s", recPostLogout.Code, recPostLogout.Body.String())
	}
	if _, err := a.AuthenticateRequest(checkReq); err == nil {
		t.Fatal("POST /auth/logout must revoke session")
	}

	// 7. store == nil behavior: login & register -> 503; logout -> 302 / 200 JSON.
	noStoreAuth := New(Options{SigningSecret: "secret-no-store"})
	noStoreMux := http.NewServeMux()
	noStoreAuth.Register(noStoreMux)
	for _, path := range []string{"/auth/login", "/auth/register"} {
		rec := httptest.NewRecorder()
		noStoreMux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil-store POST %s: got %d, want 503", path, rec.Code)
		}
	}
	recNoStoreLogout := httptest.NewRecorder()
	noStoreMux.ServeHTTP(recNoStoreLogout, httptest.NewRequest(http.MethodPost, "/auth/logout", nil))
	if recNoStoreLogout.Code != http.StatusFound {
		t.Fatalf("nil-store POST /auth/logout: got %d, want 302", recNoStoreLogout.Code)
	}
}

func TestAuthExportedHandlersDirectInvocation(t *testing.T) {
	st := openTestAuthStore(t)
	a := New(Options{
		SigningSecret:         "test-direct-invocation-secret",
		Store:                 st,
		AllowSelfRegistration: true,
	})
	pwHash, _ := HashPassword("direct-pass-123")
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:     "alice",
		PasswordHash: pwHash,
		Status:       store.UserActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// 1. Direct HandleAsset (r.PathValue unset -> TrimPrefix fallback).
	recAssetGet := httptest.NewRecorder()
	a.HandleAsset(recAssetGet, httptest.NewRequest(http.MethodGet, "/auth/assets/auth.css", nil))
	if recAssetGet.Code != http.StatusOK || recAssetGet.Body.Len() == 0 || !strings.HasPrefix(recAssetGet.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("direct HandleAsset GET auth.css: got %d len=%d ct=%q", recAssetGet.Code, recAssetGet.Body.Len(), recAssetGet.Header().Get("Content-Type"))
	}
	recAssetHead := httptest.NewRecorder()
	a.HandleAsset(recAssetHead, httptest.NewRequest(http.MethodHead, "/auth/assets/auth.css", nil))
	if recAssetHead.Code != http.StatusOK || recAssetHead.Body.Len() != 0 {
		t.Fatalf("direct HandleAsset HEAD auth.css: got %d len=%d", recAssetHead.Code, recAssetHead.Body.Len())
	}
	for _, badPath := range []string{"/auth/assets/other.css", "/auth/assets/sub/auth.css", "/auth/assets/"} {
		rec := httptest.NewRecorder()
		a.HandleAsset(rec, httptest.NewRequest(http.MethodGet, badPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("direct HandleAsset GET %s: got %d, want 404", badPath, rec.Code)
		}
	}
	recAssetPost := httptest.NewRecorder()
	a.HandleAsset(recAssetPost, httptest.NewRequest(http.MethodPost, "/auth/assets/auth.css", nil))
	if recAssetPost.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct HandleAsset POST: got %d, want 405", recAssetPost.Code)
	}

	// 2. Direct HandleLogin (GET, HEAD, POST JSON, POST cross-site -> 403, DELETE -> 405).
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		a.HandleLogin(rec, httptest.NewRequest(m, "/auth/login", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("direct HandleLogin %s: got %d, want 200", m, rec.Code)
		}
	}
	recLoginCSRF := httptest.NewRecorder()
	reqLoginCSRF := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	reqLoginCSRF.Header.Set("Sec-Fetch-Site", "cross-site")
	a.HandleLogin(recLoginCSRF, reqLoginCSRF)
	if recLoginCSRF.Code != http.StatusForbidden {
		t.Fatalf("direct HandleLogin cross-site: got %d, want 403", recLoginCSRF.Code)
	}
	recLoginOK := httptest.NewRecorder()
	reqLoginOK := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"alice","password":"direct-pass-123"}`))
	reqLoginOK.Header.Set("Content-Type", "application/json")
	a.HandleLogin(recLoginOK, reqLoginOK)
	if recLoginOK.Code != http.StatusOK || !strings.Contains(recLoginOK.Body.String(), `"authenticated":true`) {
		t.Fatalf("direct HandleLogin valid JSON: got %d %s", recLoginOK.Code, recLoginOK.Body.String())
	}
	recLoginDel := httptest.NewRecorder()
	a.HandleLogin(recLoginDel, httptest.NewRequest(http.MethodDelete, "/auth/login", nil))
	if recLoginDel.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct HandleLogin DELETE: got %d, want 405", recLoginDel.Code)
	}

	// 3. Direct HandleRegister (GET, HEAD, POST JSON -> 201, POST cross-site -> 403, PUT -> 405).
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		a.HandleRegister(rec, httptest.NewRequest(m, "/auth/register", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("direct HandleRegister %s: got %d, want 200", m, rec.Code)
		}
	}
	recRegCSRF := httptest.NewRecorder()
	reqRegCSRF := httptest.NewRequest(http.MethodPost, "/auth/register", nil)
	reqRegCSRF.Header.Set("Sec-Fetch-Site", "cross-site")
	a.HandleRegister(recRegCSRF, reqRegCSRF)
	if recRegCSRF.Code != http.StatusForbidden {
		t.Fatalf("direct HandleRegister cross-site: got %d, want 403", recRegCSRF.Code)
	}
	recRegOK := httptest.NewRecorder()
	reqRegOK := httptest.NewRequest(http.MethodPost, "/auth/register", strings.NewReader(`{"username":"newuser","password":"newuser-pass-123"}`))
	reqRegOK.Header.Set("Content-Type", "application/json")
	a.HandleRegister(recRegOK, reqRegOK)
	if recRegOK.Code != http.StatusCreated || !strings.Contains(recRegOK.Body.String(), `"registered":true`) {
		t.Fatalf("direct HandleRegister valid JSON: got %d %s", recRegOK.Code, recRegOK.Body.String())
	}
	recRegPut := httptest.NewRecorder()
	a.HandleRegister(recRegPut, httptest.NewRequest(http.MethodPut, "/auth/register", nil))
	if recRegPut.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct HandleRegister PUT: got %d, want 405", recRegPut.Code)
	}

	// 4. Direct HandleLogout (GET/HEAD -> 200 non-revoking, POST cross-site -> 403, POST JSON -> 200 revoking, DELETE -> 405).
	rawTok, _, _ := a.CreateUserSession(context.Background(), "alice", "ua", "127.0.0.1", false)
	cookie := &http.Cookie{Name: SessionCookieName, Value: rawTok}
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(m, "/auth/logout", nil)
		req.AddCookie(cookie)
		a.HandleLogout(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("direct HandleLogout %s: got %d, want 200", m, rec.Code)
		}
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/", nil)
	checkReq.AddCookie(cookie)
	if _, err := a.AuthenticateRequest(checkReq); err != nil {
		t.Fatalf("direct HandleLogout GET/HEAD revoked session: %v", err)
	}

	recLogoutCSRF := httptest.NewRecorder()
	reqLogoutCSRF := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	reqLogoutCSRF.AddCookie(cookie)
	reqLogoutCSRF.Header.Set("Sec-Fetch-Site", "cross-site")
	a.HandleLogout(recLogoutCSRF, reqLogoutCSRF)
	if recLogoutCSRF.Code != http.StatusForbidden {
		t.Fatalf("direct HandleLogout cross-site: got %d, want 403", recLogoutCSRF.Code)
	}

	recLogoutOK := httptest.NewRecorder()
	reqLogoutOK := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
	reqLogoutOK.AddCookie(cookie)
	reqLogoutOK.Header.Set("Accept", "application/json")
	a.HandleLogout(recLogoutOK, reqLogoutOK)
	if recLogoutOK.Code != http.StatusOK || !strings.Contains(recLogoutOK.Body.String(), `"loggedOut":true`) {
		t.Fatalf("direct HandleLogout POST JSON: got %d %s", recLogoutOK.Code, recLogoutOK.Body.String())
	}
	if _, err := a.AuthenticateRequest(checkReq); err == nil {
		t.Fatal("direct HandleLogout POST did not revoke session")
	}

	recLogoutDel := httptest.NewRecorder()
	a.HandleLogout(recLogoutDel, httptest.NewRequest(http.MethodDelete, "/auth/logout", nil))
	if recLogoutDel.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct HandleLogout DELETE: got %d, want 405", recLogoutDel.Code)
	}
}

func TestIsCrossSiteRequestRefererFallback(t *testing.T) {
	cases := []struct {
		name         string
		host         string
		secFetchSite string
		origin       string
		referer      string
		want         bool
	}{
		{"cross_origin_referer_when_origin_and_fetch_absent", "cloud.example.com", "", "", "http://evil.example/page", true},
		{"malformed_referer_rejected", "cloud.example.com", "", "", "://bad-url", true},
		{"non_http_referer_rejected", "cloud.example.com", "", "", "javascript:alert(1)", true},
		{"same_origin_referer_allowed", "cloud.example.com", "", "", "http://cloud.example.com/account", false},
		{"same_origin_referer_case_insensitive", "Cloud.Example.COM", "", "", "https://cloud.example.com/account", false},
		{"empty_referer_allowed", "cloud.example.com", "", "", "", false},
		{"same_origin_sec_fetch_does_not_fail_on_empty_origin", "cloud.example.com", "same-origin", "", "http://other.example/", false},
		{"same_site_cross_origin_referer_rejected", "cloud.example.com", "same-site", "", "https://evil-sub.example.com/attack", true},
		{"same_site_same_origin_referer_rejected", "cloud.example.com", "same-site", "", "https://cloud.example.com/account", true},
		{"same_site_empty_referer_rejected", "cloud.example.com", "same-site", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/cloud-api/v1/me/dsh-home/export", nil)
			req.Host = tc.host
			if tc.secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				req.Header.Set("Referer", tc.referer)
			}
			if got := IsCrossSiteRequest(req); got != tc.want {
				t.Fatalf("IsCrossSiteRequest(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestLookupRSAKeyDiscardsStaleJWKSOnConcurrentURLChange(t *testing.T) {
	oldKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey old: %v", err)
	}
	newKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey new: %v", err)
	}

	encodeJWKS := func(kid string, pub *rsa.PublicKey) []byte {
		eBytes := big.NewInt(int64(pub.E)).Bytes()
		payload := map[string]any{
			"keys": []map[string]string{{
				"kty": "RSA",
				"kid": kid,
				"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(eBytes),
			}},
		}
		b, _ := json.Marshal(payload)
		return b
	}

	oldFetchStarted := make(chan struct{})
	releaseOldFetch := make(chan struct{})
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(oldFetchStarted)
		<-releaseOldFetch
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encodeJWKS("kid-old", &oldKey.PublicKey))
	}))
	defer oldSrv.Close()

	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encodeJWKS("kid-new", &newKey.PublicKey))
	}))
	defer newSrv.Close()

	a := New(Options{
		SigningSecret: "test-secret",
		OIDCIssuer:    "https://idp.example",
		OIDCJWKSURL:   oldSrv.URL,
	})

	errCh := make(chan error, 1)
	go func() {
		_, err := a.lookupRSAKey("kid-old")
		errCh <- err
	}()

	select {
	case <-oldFetchStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for old JWKS fetch to start")
	}

	// Switch to the new IdP while the old JWKS HTTP GET is in flight.
	a.UpdateDynamicAuth(false, 24*time.Hour, 7*24*time.Hour, "https://idp.example", newSrv.URL)
	close(releaseOldFetch)

	if err := <-errCh; err == nil {
		t.Fatal("expected in-flight stale JWKS lookup to fail after jwksURL changed")
	}

	// Cache must NOT have been poisoned with kid-old; kid-new must resolve immediately and kid-old must fail.
	if _, err := a.lookupRSAKey("kid-new"); err != nil {
		t.Fatalf("expected new IdP key kid-new to resolve immediately, got %v", err)
	}
	if _, err := a.lookupRSAKey("kid-old"); err == nil {
		t.Fatal("expected revoked/old key kid-old to be rejected after IdP switch")
	}
}

func TestClearSessionAndLoginWorkspaceCookies(t *testing.T) {
	a := New(Options{SigningSecret: "test-secret"})

	// 1. ClearSessionCookie clears session, roam target, and workspace selection cookies.
	recClear := httptest.NewRecorder()
	a.ClearSessionCookie(recClear)
	cleared := map[string]bool{}
	for _, c := range recClear.Result().Cookies() {
		if c.MaxAge < 0 {
			cleared[c.Name] = true
		}
	}
	for _, name := range []string{SessionCookieName, "dsh_cloud_roam_target", "dsh_cloud_workspace"} {
		if !cleared[name] {
			t.Fatalf("ClearSessionCookie must expire %q, got cookies=%+v", name, recClear.Result().Cookies())
		}
	}

	// 2. ClearWorkspaceSelectionOnLogin clears both roam target and workspace for "/" or empty next.
	for _, next := range []string{"", "/", "/w/pi-roam", "/u/alice/"} {
		rec := httptest.NewRecorder()
		a.ClearWorkspaceSelectionOnLogin(rec, next)
		got := map[string]bool{}
		for _, c := range rec.Result().Cookies() {
			if c.MaxAge < 0 {
				got[c.Name] = true
			}
		}
		if !got["dsh_cloud_roam_target"] || !got["dsh_cloud_workspace"] {
			t.Fatalf("ClearWorkspaceSelectionOnLogin(%q) expected both cookies cleared, got %+v", next, got)
		}
	}

	// 3. Returning to a Pi Roam deep path (/w/<uuid>) preserves dsh_cloud_workspace while still clearing roam target.
	recDeep := httptest.NewRecorder()
	a.ClearWorkspaceSelectionOnLogin(recDeep, "/w/01a2bb9d-064d-7425-9d24-d668610efe13?tab=1")
	gotDeep := map[string]bool{}
	for _, c := range recDeep.Result().Cookies() {
		if c.MaxAge < 0 {
			gotDeep[c.Name] = true
		}
	}
	if !gotDeep["dsh_cloud_roam_target"] {
		t.Fatal("ClearWorkspaceSelectionOnLogin on deep path must still clear dsh_cloud_roam_target")
	}
	if gotDeep["dsh_cloud_workspace"] {
		t.Fatal("ClearWorkspaceSelectionOnLogin on /w/<uuid> must preserve dsh_cloud_workspace")
	}
}
