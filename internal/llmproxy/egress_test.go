package llmproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/sandboxbroker"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func TestFreezeUnfreezeVirtualTokenPlanC(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer real-master-key" {
			t.Errorf("expected real master key injected, got %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","usage":{"total_tokens":12}}`)
	}))
	defer upstream.Close()

	p, err := New(upstream.URL, "real-master-key", nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	tok, err := p.IssueVirtualToken("alice", 0)
	if err != nil {
		t.Fatalf("IssueVirtualToken: %v", err)
	}

	doCall := func() int {
		req := httptest.NewRequest(http.MethodPost, "/internal/llm/chat/completions", strings.NewReader(`{"model":"deepseek-chat"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec.Code
	}

	if code := doCall(); code != http.StatusOK {
		t.Fatalf("active token expected 200, got %d", code)
	}
	if !p.FreezeInstance("alice", "dsh") {
		t.Fatalf("expected FreezeInstance to return true")
	}
	if exists, frozen := p.HasActiveToken("alice", "dsh"); !exists || !frozen {
		t.Fatalf("expected exists=true frozen=true, got %v/%v", exists, frozen)
	}
	if code := doCall(); code != http.StatusUnauthorized {
		t.Fatalf("frozen token must be rejected with 401, got %d", code)
	}
	if !p.UnfreezeInstance("alice", "dsh") {
		t.Fatalf("expected UnfreezeInstance to return true")
	}
	if code := doCall(); code != http.StatusOK {
		t.Fatalf("unfrozen token expected 200, got %d", code)
	}
}

func TestSandboxEgressTokensScopesAndCredentialInjection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := st.EnsureTenant(ctx, store.TenantRecord{TenantID: "alice", NodeID: "n1", Driver: "local"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	var gotGitAuth, gotConnAuth, gotBYOKAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repo.git"):
			gotGitAuth = r.Header.Get("Authorization")
			_, _ = io.WriteString(w, "git-ok")
		case strings.HasPrefix(r.URL.Path, "/api/v1/items"):
			gotConnAuth = r.Header.Get("Authorization")
			_, _ = io.WriteString(w, "conn-ok")
		case strings.HasPrefix(r.URL.Path, "/v1/chat/completions"):
			gotBYOKAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"byok","usage":{"total_tokens":5}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
		TenantID: "alice", Kind: store.TenantSecretKindEgress, Name: "github",
		Protocol: "git-basic", BaseURL: upstream.URL, SecretValue: "ghp_super_secret_real_pat",
		Metadata: map[string]string{"username": "octocat"}, Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertTenantSecret git: %v", err)
	}
	if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
		TenantID: "alice", Kind: store.TenantSecretKindEgress, Name: "jira",
		Protocol: "bearer", BaseURL: upstream.URL, SecretValue: "jira_real_api_secret", Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertTenantSecret jira: %v", err)
	}
	if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
		TenantID: "alice", Kind: store.TenantSecretKindBYOK, Name: "my-openai",
		Protocol: "openai-completions", BaseURL: upstream.URL + "/v1", SecretValue: "sk-real-byok-key", Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertTenantSecret byok: %v", err)
	}

	p, err := New(upstream.URL, "master-key", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.SetAllowPrivateEgress(true)
	p.SetHMACSecret("resident-host-hmac-secret")

	// Mint lease-bound dsh_st_* token scoped ONLY to git:github and connector:jira (NO llm scope!).
	sbxTok, err := p.IssueSandboxToken(sandboxbroker.EgressTokenIssueRequest{
		TenantID:  "alice",
		SessionID: "sess-1",
		SandboxID: "sbx-1",
		LeaseID:   "lease-1",
		Scopes:    []string{"git:github", "connector:jira"},
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("IssueSandboxToken: %v", err)
	}

	// 1. Git egress succeeds and injects Basic auth (never exposes PAT to sandbox).
	req := httptest.NewRequest(http.MethodGet, "/internal/egress/git/github/repo.git/info/refs", nil)
	req.Header.Set("Authorization", "Bearer "+sbxTok)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.HasPrefix(gotGitAuth, "Basic ") {
		t.Fatalf("expected git 200 + Basic auth, got code=%d auth=%q body=%s", rec.Code, gotGitAuth, rec.Body.String())
	}

	// 2. Connector egress succeeds with real bearer secret injected.
	req = httptest.NewRequest(http.MethodGet, "/internal/egress/connector/jira/api/v1/items", nil)
	req.Header.Set("Authorization", "Bearer "+sbxTok)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotConnAuth != "Bearer jira_real_api_secret" {
		t.Fatalf("expected jira 200 + injected secret, got code=%d auth=%q", rec.Code, gotConnAuth)
	}

	// 3. Sandbox token WITHOUT llm scope is denied 403 on LLM route.
	req = httptest.NewRequest(http.MethodPost, "/internal/llm/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+sbxTok)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for sandbox token without llm scope, got %d", rec.Code)
	}

	// 4. Synchronous revocation on sandbox Pause/Release immediately returns 401.
	p.RevokeSandboxTokens("sbx-1")
	req = httptest.NewRequest(http.MethodGet, "/internal/egress/connector/jira/api/v1/items", nil)
	req.Header.Set("Authorization", "Bearer "+sbxTok)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 immediately after RevokeSandboxTokens, got %d", rec.Code)
	}

	// 5. Resident multi-tenant host authenticates via replay-bounded HMAC (query + body digest + nonce).
	now := time.Now().Unix()
	byokPath := "/internal/llm/byok/my-openai/chat/completions"
	byokBody := `{"model":"gpt-4o"}`
	bodyHash := SHA256Hex([]byte(byokBody))
	nonce := "nonce-byok-1"
	req = httptest.NewRequest(http.MethodPost, byokPath, strings.NewReader(byokBody))
	req.Header.Set(HeaderHMACTenantID, "alice")
	req.Header.Set(HeaderHMACTimestamp, strconv.FormatInt(now, 10))
	req.Header.Set(HeaderHMACNonce, nonce)
	req.Header.Set(HeaderHMACBodySHA256, bodyHash)
	req.Header.Set(HeaderHMACSignature, SignInternalHMAC("resident-host-hmac-secret", http.MethodPost, byokPath, "", "alice", now, nonce, bodyHash))
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotBYOKAuth != "Bearer sk-real-byok-key" {
		t.Fatalf("expected BYOK HMAC 200 + real key injected, got code=%d auth=%q body=%s", rec.Code, gotBYOKAuth, rec.Body.String())
	}
}

func TestEgressSSRFBlockingAndForbiddenHeaders(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ssrf.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := st.EnsureTenant(ctx, store.TenantRecord{TenantID: "alice", NodeID: "n1", Driver: "local"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	upstreamHit := false
	var gotCustomHeader string
	loopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHit = true
		gotCustomHeader = r.Header.Get("X-Custom-Auth")
		_, _ = io.WriteString(w, "reached")
	}))
	defer loopbackSrv.Close()

	// Default proxy MUST have SSRF protection enabled (allowPrivateEgress == false).
	p, err := New(loopbackSrv.URL, "master-key", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sbxTok, err := p.IssueSandboxToken(sandboxbroker.EgressTokenIssueRequest{
		TenantID:  "alice",
		SessionID: "s1",
		SandboxID: "sbx-ssrf",
		LeaseID:   "lease-ssrf",
		Scopes:    []string{"*"},
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("IssueSandboxToken: %v", err)
	}

	ssrfTargets := []struct {
		name    string
		baseURL string
	}{
		{"loopback-v4", loopbackSrv.URL},
		{"cloud-metadata", "http://169.254.169.254"},
		{"rfc1918-private", "http://10.0.0.1"},
		{"cgnat-metadata", "http://100.100.100.200"},
		{"file-scheme", "file:///etc/passwd"},
		{"gopher-scheme", "gopher://example.com:70/1"},
	}
	for _, tc := range ssrfTargets {
		if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
			TenantID: "alice", Kind: store.TenantSecretKindEgress, Name: tc.name,
			Protocol: "bearer", BaseURL: tc.baseURL, SecretValue: "secret", Enabled: true,
		}); err != nil {
			t.Fatalf("UpsertTenantSecret %s: %v", tc.name, err)
		}
		req := httptest.NewRequest(http.MethodGet, "/internal/egress/connector/"+tc.name+"/probe", nil)
		req.Header.Set("Authorization", "Bearer "+sbxTok)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("SSRF target %s (%s): expected 403 Forbidden, got %d body=%s", tc.name, tc.baseURL, rec.Code, rec.Body.String())
		}
	}
	// Also verify BYOK blocks loopback/metadata targets!
	if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
		TenantID: "alice", Kind: store.TenantSecretKindBYOK, Name: "evil-byok",
		Protocol: "openai-completions", BaseURL: loopbackSrv.URL + "/v1", SecretValue: "sk-evil", Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertTenantSecret evil-byok: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/llm/byok/evil-byok/chat/completions", strings.NewReader(`{"model":"x"}`))
	req.Header.Set("Authorization", "Bearer "+sbxTok)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("BYOK SSRF loopback target: expected 403 Forbidden, got %d body=%s", rec.Code, rec.Body.String())
	}
	if upstreamHit {
		t.Fatalf("SSRF guard failed: loopback upstream server was reached!")
	}

	// Now allow private egress solely to verify custom header allow/deny enforcement against loopbackSrv.
	p.SetAllowPrivateEgress(true)
	forbiddenHeaders := []string{
		"Host",
		"host",
		"Content-Length",
		"Transfer-Encoding",
		"Connection",
		"X-Forwarded-For",
		"X-DSH-Tenant-ID",
		"Proxy-Authorization",
		"Bad Header",
		"Injected\r\nX-Evil: 1",
	}
	for i, badHdr := range forbiddenHeaders {
		name := "badhdr-" + strconv.Itoa(i)
		if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
			TenantID: "alice", Kind: store.TenantSecretKindEgress, Name: name,
			Protocol: "header", BaseURL: loopbackSrv.URL, SecretValue: "val",
			Metadata: map[string]string{"header": badHdr}, Enabled: true,
		}); err != nil {
			t.Fatalf("UpsertTenantSecret %s: %v", name, err)
		}
		req := httptest.NewRequest(http.MethodGet, "/internal/egress/connector/"+name+"/test", nil)
		req.Header.Set("Authorization", "Bearer "+sbxTok)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("forbidden header %q: expected 400 Bad Request, got %d body=%s", badHdr, rec.Code, rec.Body.String())
		}
	}
	if upstreamHit {
		t.Fatalf("forbidden header request should not reach upstream server")
	}

	// Valid custom header succeeds and injects the secret.
	if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
		TenantID: "alice", Kind: store.TenantSecretKindEgress, Name: "goodhdr",
		Protocol: "header", BaseURL: loopbackSrv.URL, SecretValue: "custom-secret-val",
		Metadata: map[string]string{"header": "X-Custom-Auth"}, Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertTenantSecret goodhdr: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/internal/egress/connector/goodhdr/test", nil)
	req.Header.Set("Authorization", "Bearer "+sbxTok)
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotCustomHeader != "custom-secret-val" {
		t.Fatalf("valid custom header failed: code=%d got=%q body=%s", rec.Code, gotCustomHeader, rec.Body.String())
	}
}

func TestInternalHMACQueryBodyTamperingAndNonceReplay(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "hmac.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := st.EnsureTenant(ctx, store.TenantRecord{TenantID: "alice", NodeID: "n1", Driver: "local"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderHMACSignature) != "" || r.Header.Get(HeaderHMACNonce) != "" {
			t.Errorf("internal HMAC headers leaked to upstream!")
		}
		_, _ = io.WriteString(w, "ok:"+r.URL.RawQuery)
	}))
	defer upstream.Close()

	if _, err := st.UpsertTenantSecret(ctx, store.TenantSecretRecord{
		TenantID: "alice", Kind: store.TenantSecretKindEgress, Name: "svc",
		Protocol: "bearer", BaseURL: upstream.URL, SecretValue: "tok", Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertTenantSecret: %v", err)
	}

	p, err := New(upstream.URL, "master-key", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.SetAllowPrivateEgress(true)
	secret := "super-hmac-secret"
	p.SetHMACSecret(secret)

	makeSigned := func(targetURL, body, nonce string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, targetURL, strings.NewReader(body))
		now := time.Now().Unix()
		bodyHash := SHA256Hex([]byte(body))
		req.Header.Set(HeaderHMACTenantID, "alice")
		req.Header.Set(HeaderHMACTimestamp, strconv.FormatInt(now, 10))
		req.Header.Set(HeaderHMACNonce, nonce)
		req.Header.Set(HeaderHMACBodySHA256, bodyHash)
		req.Header.Set(HeaderHMACSignature, SignInternalHMAC(secret, http.MethodPost, req.URL.Path, req.URL.RawQuery, "alice", now, nonce, bodyHash))
		return req
	}

	// 1. Valid request succeeds.
	req1 := makeSigned("/internal/egress/connector/svc/items?op=read", `{"a":1}`, "nonce-1")
	rec1 := httptest.NewRecorder()
	p.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || rec1.Body.String() != "ok:op=read" {
		t.Fatalf("expected valid signed request 200, got %d %q", rec1.Code, rec1.Body.String())
	}

	// 2. Exact replay with same nonce MUST be rejected with 401!
	reqReplay := makeSigned("/internal/egress/connector/svc/items?op=read", `{"a":1}`, "nonce-1")
	recReplay := httptest.NewRecorder()
	p.ServeHTTP(recReplay, reqReplay)
	if recReplay.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on HMAC nonce replay, got %d", recReplay.Code)
	}

	// 3. Query string tampering MUST be rejected with 401!
	reqTamperQ := makeSigned("/internal/egress/connector/svc/items?op=read", `{"a":1}`, "nonce-2")
	reqTamperQ.URL.RawQuery = "op=delete"
	recTamperQ := httptest.NewRecorder()
	p.ServeHTTP(recTamperQ, reqTamperQ)
	if recTamperQ.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on query tampering, got %d", recTamperQ.Code)
	}

	// 4. Body tampering MUST be rejected with 401!
	reqTamperB := makeSigned("/internal/egress/connector/svc/items?op=read", `{"a":1}`, "nonce-3")
	reqTamperB.Body = io.NopCloser(strings.NewReader(`{"a":999}`))
	recTamperB := httptest.NewRecorder()
	p.ServeHTTP(recTamperB, reqTamperB)
	if recTamperB.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on body tampering, got %d", recTamperB.Code)
	}
}
