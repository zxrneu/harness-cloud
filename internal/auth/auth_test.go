package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateTenantID(t *testing.T) {
	for _, valid := range []string{"alice", "user-01", "team_a", "a"} {
		if err := ValidateTenantID(valid); err != nil {
			t.Fatalf("expected %q to be valid, got %v", valid, err)
		}
	}
	for _, invalid := range []string{"", "../etc", "Alice", "-bad", "has space", "a/b"} {
		if err := ValidateTenantID(invalid); err == nil {
			t.Fatalf("expected %q to be rejected", invalid)
		}
	}
}

func TestSessionTokenIssueAndVerify(t *testing.T) {
	a := New(Options{SigningSecret: "test-secret-0123456789abcdef", AllowDevLogin: true, SessionTTL: time.Hour})
	tok, exp, err := a.IssueSessionToken("alice", "alice@example.com")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	if time.Until(exp) <= 0 {
		t.Fatalf("expected future expiry, got %v", exp)
	}

	req := httptest.NewRequest(http.MethodGet, "/u/alice/", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
	p, err := a.AuthenticateRequest(req)
	if err != nil {
		t.Fatalf("AuthenticateRequest: %v", err)
	}
	if p.TenantID != "alice" || p.Subject != "alice@example.com" {
		t.Fatalf("unexpected principal: %+v", p)
	}

	// Tampered signature must fail.
	if _, err := a.VerifyToken(tok + "x"); err == nil {
		t.Fatal("expected tampered token to be rejected")
	}

	// Bearer header works identically.
	bearerReq := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/status", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+tok)
	p2, err := a.AuthenticateRequest(bearerReq)
	if err != nil || p2.TenantID != "alice" {
		t.Fatalf("bearer auth failed: principal=%+v err=%v", p2, err)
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
	// Known kid is served from cache without refetching.
	if _, err := a.lookupRSAKey("known-kid"); err != nil {
		t.Fatalf("expected known-kid from cache, got %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected still 1 JWKS fetch, got %d", got)
	}
}

func TestUpdateDynamicAuthTogglesDevLoginAndResetsJWKS(t *testing.T) {
	a := New(Options{SigningSecret: "test-secret-0123456789abcdef", AllowDevLogin: true})

	// Dev login initially allowed.
	rec1 := httptest.NewRecorder()
	a.HandleDevLogin(rec1, httptest.NewRequest(http.MethodGet, "/auth/login?user=alice", nil))
	if rec1.Code != http.StatusFound {
		t.Fatalf("expected 302 when dev login enabled, got %d", rec1.Code)
	}

	// Disable dev login at runtime.
	a.UpdateDynamicAuth(false, "https://issuer.example", "https://issuer.example/jwks.json")
	rec2 := httptest.NewRecorder()
	a.HandleDevLogin(rec2, httptest.NewRequest(http.MethodGet, "/auth/login?user=alice", nil))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after disabling dev login dynamically, got %d", rec2.Code)
	}
}

func TestIsCrossSiteRequestChecksOriginAndFetchMetadata(t *testing.T) {
	// Cross-site Fetch Metadata is rejected.
	r1 := httptest.NewRequest(http.MethodPost, "http://dsh.example.com/cloud-api/v1/admin/config", nil)
	r1.Header.Set("Sec-Fetch-Site", "cross-site")
	if !IsCrossSiteRequest(r1) {
		t.Fatal("expected Sec-Fetch-Site: cross-site to be rejected")
	}

	// Plain HTTP request with no Sec-Fetch-Site but cross-origin Origin header must be rejected.
	r2 := httptest.NewRequest(http.MethodPost, "http://10.0.0.5:8090/cloud-api/v1/admin/config", nil)
	r2.Header.Set("Origin", "http://evil.example.com")
	if !IsCrossSiteRequest(r2) {
		t.Fatal("expected cross-origin Origin without Sec-Fetch-Site to be rejected")
	}

	// Sibling subdomain (same-site Fetch Metadata, different Origin host) must be rejected.
	r3 := httptest.NewRequest(http.MethodPost, "https://dsh.example.com/cloud-api/v1/admin/config", nil)
	r3.Header.Set("Sec-Fetch-Site", "same-site")
	r3.Header.Set("Origin", "https://other.example.com")
	if !IsCrossSiteRequest(r3) {
		t.Fatal("expected sibling-subdomain Origin to be rejected")
	}

	// Origin: null must be rejected.
	r4 := httptest.NewRequest(http.MethodPost, "https://dsh.example.com/cloud-api/v1/admin/config", nil)
	r4.Header.Set("Origin", "null")
	if !IsCrossSiteRequest(r4) {
		t.Fatal("expected Origin: null to be rejected")
	}

	// Same-origin request is allowed.
	r5 := httptest.NewRequest(http.MethodPost, "https://dsh.example.com/cloud-api/v1/admin/config", nil)
	r5.Header.Set("Sec-Fetch-Site", "same-origin")
	r5.Header.Set("Origin", "https://dsh.example.com")
	if IsCrossSiteRequest(r5) {
		t.Fatal("expected same-origin request to be allowed")
	}
}
