package auth

import (
	"net/http"
	"net/http/httptest"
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
