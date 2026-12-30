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

	// 5. Resident multi-tenant host authenticates via replay-bounded HMAC to invoke tenant BYOK without seeing real key.
	now := time.Now().Unix()
	byokPath := "/internal/llm/byok/my-openai/chat/completions"
	req = httptest.NewRequest(http.MethodPost, byokPath, strings.NewReader(`{"model":"gpt-4o"}`))
	req.Header.Set(HeaderHMACTenantID, "alice")
	req.Header.Set(HeaderHMACTimestamp, strconv.FormatInt(now, 10))
	req.Header.Set(HeaderHMACSignature, SignInternalHMAC("resident-host-hmac-secret", http.MethodPost, byokPath, "alice", now))
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotBYOKAuth != "Bearer sk-real-byok-key" {
		t.Fatalf("expected BYOK HMAC 200 + real key injected, got code=%d auth=%q body=%s", rec.Code, gotBYOKAuth, rec.Body.String())
	}
}
