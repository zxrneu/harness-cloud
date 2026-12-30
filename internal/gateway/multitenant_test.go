package gateway

import (
	"crypto/hmac"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/zxrneu/harness-cloud/internal/auth"
)

func TestMultiTenantDirectProxyZeroColdStartAndHeaderScrubbing(t *testing.T) {
	const hmacSecret = "solution2-gateway-hmac-secret-key"

	var receivedTenant, receivedPath, receivedForged string
	var sigValid bool
	residentHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedTenant = r.Header.Get(MultiTenantHeaderTenantID)
		receivedPath = r.URL.Path
		receivedForged = r.Header.Get("X-DSH-Forged-Evil")
		ts, _ := strconv.ParseInt(r.Header.Get(MultiTenantHeaderTimestamp), 10, 64)
		expected := SignMultiTenantRequest(hmacSecret, r.Method, r.URL.Path, receivedTenant, ts)
		gotBytes, _ := hex.DecodeString(r.Header.Get(MultiTenantHeaderSignature))
		expBytes, _ := hex.DecodeString(expected)
		sigValid = len(gotBytes) > 0 && hmac.Equal(gotBytes, expBytes)

		http.SetCookie(w, &http.Cookie{Name: "dsh_ui", Value: "1", Path: "/"})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"mode":"cloud-multitenant","tenant":"`+receivedTenant+`"}`)
	}))
	defer residentHost.Close()

	authenticator := auth.New(auth.Options{SigningSecret: "test-signing-secret-1234567890"})
	proxy := NewProxy(authenticator, nil, false, 0)
	if err := proxy.SetMultiTenantUpstream(residentHost.URL, hmacSecret); err != nil {
		t.Fatalf("SetMultiTenantUpstream: %v", err)
	}

	aliceTok, _, err := authenticator.IssueSessionToken("alice", "alice")
	if err != nil {
		t.Fatalf("IssueSessionToken: %v", err)
	}
	aliceCookie := &http.Cookie{Name: auth.SessionCookieName, Value: aliceTok}

	// 1. Alice accesses /u/alice/api/sessions with forged X-DSH-* headers -> 200 OK, 0ms direct proxy, forged headers scrubbed.
	req := httptest.NewRequest(http.MethodGet, "/u/alice/api/sessions", nil)
	req.AddCookie(aliceCookie)
	req.Header.Set("X-DSH-Tenant-ID", "bob")
	req.Header.Set("X-DSH-Forged-Evil", "inject")
	rec := httptest.NewRecorder()
	proxy.ServeTenant(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 direct proxy, got %d body=%s", rec.Code, rec.Body.String())
	}
	if receivedTenant != "alice" || receivedPath != "/api/sessions" || receivedForged != "" || !sigValid {
		t.Fatalf("unexpected upstream headers: tenant=%q path=%q forged=%q sigValid=%v", receivedTenant, receivedPath, receivedForged, sigValid)
	}
	if sc := rec.Header().Get("Set-Cookie"); !strings.Contains(sc, "Path=/u/alice/") {
		t.Fatalf("expected rewritten tenant cookie path, got %q", sc)
	}

	// 2. Alice attempts cross-tenant /u/bob/api/sessions -> 403 Forbidden at gateway edge (never hits resident host).
	receivedTenant = ""
	reqCross := httptest.NewRequest(http.MethodGet, "/u/bob/api/sessions", nil)
	reqCross.AddCookie(aliceCookie)
	recCross := httptest.NewRecorder()
	proxy.ServeTenant(recCross, reqCross)
	if recCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-tenant access, got %d", recCross.Code)
	}
	if receivedTenant != "" {
		t.Fatalf("cross-tenant request must never reach resident host")
	}
}
