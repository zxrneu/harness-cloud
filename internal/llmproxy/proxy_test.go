package llmproxy

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/store"
)

func TestVirtualTokenSwapRevocationAndQuota(t *testing.T) {
	var seenAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"ok\":true}\n\n")
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	_, err = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID:       "alice",
		NodeID:         "node-1",
		Driver:         "podman",
		VolumePath:     t.TempDir(),
		DiskQuotaBytes: 1024,
		LLMTokenQuota:  100,
	})
	if err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}

	proxy, err := New(upstream.URL, "sk-master-secret", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}

	vtok, err := proxy.IssueVirtualToken("alice", time.Hour)
	if err != nil {
		t.Fatalf("IssueVirtualToken: %v", err)
	}
	if !strings.HasPrefix(vtok, "dsh_vt_") || strings.Contains(vtok, "sk-master-secret") {
		t.Fatalf("unexpected virtual token format: %q", vtok)
	}

	// Valid virtual token swaps to master key upstream.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if seenAuth != "Bearer sk-master-secret" {
		t.Fatalf("expected upstream master key, got %q", seenAuth)
	}

	// Exhausting quota blocks subsequent calls with 429.
	if err := proxy.RecordUsage(context.Background(), "alice", 100); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	recQuota := httptest.NewRecorder()
	reqQuota := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/messages", strings.NewReader(`{}`))
	reqQuota.Header.Set("x-api-key", vtok)
	proxy.ServeHTTP(recQuota, reqQuota)
	if recQuota.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on quota exhaustion, got %d", recQuota.Code)
	}

	// Revocation immediately invalidates the virtual token.
	proxy.RevokeTenant("alice")
	recRevoked := httptest.NewRecorder()
	reqRevoked := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/messages", strings.NewReader(`{}`))
	reqRevoked.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(recRevoked, reqRevoked)
	if recRevoked.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after revocation, got %d", recRevoked.Code)
	}
}

func TestStreamingSSEAutoAccountsUsageAndTripsQuota(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":40}}}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"usage\":{\"output_tokens\":60}}\n\n")
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "quota.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID:       "bob",
		NodeID:         "node-1",
		Driver:         "podman",
		VolumePath:     t.TempDir(),
		DiskQuotaBytes: 1024,
		LLMTokenQuota:  100,
	})

	proxy, err := New(upstream.URL, "sk-master", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	vtok, err := proxy.IssueVirtualToken("bob", time.Hour)
	if err != nil {
		t.Fatalf("IssueVirtualToken: %v", err)
	}

	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/messages", strings.NewReader(`{}`))
	req1.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 on first call, got %d", rec1.Code)
	}

	tenant, err := st.GetTenant(context.Background(), "bob")
	if err != nil || tenant.LLMTokensUsed != 100 {
		t.Fatalf("expected automatic usage accounting to record 100 tokens, got %+v err=%v", tenant, err)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/messages", strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on second call after automatic usage reached quota, got %d", rec2.Code)
	}
}

func TestMultiProviderDynamicRoutingAndHotKeyReload(t *testing.T) {
	var seenPath, seenAuth, seenAnthropicKey, seenGeminiKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenAuth = r.Header.Get("Authorization")
		seenAnthropicKey = r.Header.Get("x-api-key")
		seenGeminiKey = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"usage":{"total_tokens":25}}`)
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "multi.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID: "alice", NodeID: "n1", Driver: "local", VolumePath: t.TempDir(),
	})

	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID: "corp-openai", DisplayName: "Corp OpenAI", Protocol: "openai-completions",
		BaseURL: upstream.URL + "/v1", APIKey: "sk-openai-v1", Enabled: true,
		Models: []store.LLMModelSpec{{ID: "gpt-4o"}},
	})
	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID: "corp-gemini", DisplayName: "Corp Gemini", Protocol: "google-generative-ai",
		BaseURL: upstream.URL + "/v1beta", APIKey: "AIza-gemini-key", Enabled: true,
		Models: []store.LLMModelSpec{{ID: "gemini-2.5-pro"}},
	})

	proxy, _ := New("https://api.deepseek.com", "", st)
	_ = proxy.ReloadProviders(context.Background())
	vtok, _ := proxy.IssueVirtualToken("alice", time.Hour)

	// OpenAI route injects Bearer key and joins /v1 + /chat/completions.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/internal/llm/p/corp-openai/chat/completions", strings.NewReader(`{}`))
	req1.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || seenPath != "/v1/chat/completions" || seenAuth != "Bearer sk-openai-v1" || seenAnthropicKey != "" {
		t.Fatalf("openai route mismatch: code=%d path=%q auth=%q x-api-key=%q", rec1.Code, seenPath, seenAuth, seenAnthropicKey)
	}

	// Hot key update takes effect immediately without restarting tenant instance.
	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID: "corp-openai", DisplayName: "Corp OpenAI", Protocol: "openai-completions",
		BaseURL: upstream.URL + "/v1", APIKey: "sk-openai-v2", Enabled: true,
		Models: []store.LLMModelSpec{{ID: "gpt-4o"}},
	})
	_ = proxy.ReloadProviders(context.Background())

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/internal/llm/p/corp-openai/chat/completions", strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || seenAuth != "Bearer sk-openai-v2" {
		t.Fatalf("expected hot-reloaded key sk-openai-v2, got code=%d auth=%q", rec2.Code, seenAuth)
	}

	// Gemini route accepts x-goog-api-key virtual token and injects real Gemini key.
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/internal/llm/p/corp-gemini/models/gemini-2.5-pro:generateContent", strings.NewReader(`{}`))
	req3.Header.Set("x-goog-api-key", vtok)
	proxy.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || seenGeminiKey != "AIza-gemini-key" || seenPath != "/v1beta/models/gemini-2.5-pro:generateContent" {
		t.Fatalf("gemini route mismatch: code=%d path=%q key=%q", rec3.Code, seenPath, seenGeminiKey)
	}
}

func TestUsageAccountingGeminiAssistantTextIsolationAndNonExpiringToken(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "generateContent") {
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":30,"candidatesTokenCount":20,"totalTokenCount":50}}`)
			return
		}
		// Assistant text mentions a huge fake total_tokens value; only real top-level usage (15) must be counted.
		// Compress response with gzip when upstream sees Accept-Encoding: gzip to verify transparent decompression.
		body := `{"choices":[{"message":{"role":"assistant","content":"example: {\"total_tokens\": 9999999}"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = io.WriteString(gz, body)
			_ = gz.Close()
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID: "alice", NodeID: "n1", Driver: "local", VolumePath: t.TempDir(), LLMTokenQuota: 65,
	})
	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID: "corp-openai", DisplayName: "OpenAI", Protocol: "openai-completions",
		BaseURL: upstream.URL + "/v1", APIKey: "sk-1", Enabled: true,
		Models: []store.LLMModelSpec{{ID: "gpt-4o"}},
	})
	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID: "corp-gemini", DisplayName: "Gemini", Protocol: "google-generative-ai",
		BaseURL: upstream.URL + "/v1beta", APIKey: "AIza-1", Enabled: true,
		Models: []store.LLMModelSpec{{ID: "gemini-2.5-pro"}},
	})

	proxy, _ := New(upstream.URL, "sk-master", st)
	_ = proxy.ReloadProviders(context.Background())

	// ttl=0 issues a boot-scoped non-expiring token valid until RevokeTenant.
	vtok, err := proxy.IssueVirtualToken("alice", 0)
	if err != nil {
		t.Fatalf("IssueVirtualToken: %v", err)
	}

	// 1. Gzipped OpenAI response with fake "total_tokens": 9999999 in prose still decompresses and only charges 15.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/internal/llm/p/corp-openai/chat/completions", strings.NewReader(`{}`))
	req1.Header.Set("Authorization", "Bearer "+vtok)
	req1.Header.Set("Accept-Encoding", "gzip, br")
	proxy.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec1.Code)
	}
	tenant, _ := st.GetTenant(context.Background(), "alice")
	if tenant.LLMTokensUsed != 15 {
		t.Fatalf("expected exactly 15 tokens counted from gzipped response (ignoring assistant prose), got %d", tenant.LLMTokensUsed)
	}

	// 2. Gemini usageMetadata charges 50 tokens (total 65 -> trips quota on next call).
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/internal/llm/p/corp-gemini/models/gemini-2.5-pro:generateContent", strings.NewReader(`{}`))
	req2.Header.Set("x-goog-api-key", vtok)
	proxy.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on gemini call, got %d", rec2.Code)
	}
	tenant, _ = st.GetTenant(context.Background(), "alice")
	if tenant.LLMTokensUsed != 65 {
		t.Fatalf("expected 65 cumulative tokens after gemini call, got %d", tenant.LLMTokensUsed)
	}

	// 3. Next call is blocked by quota (429).
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/internal/llm/p/corp-gemini/models/gemini-2.5-pro:generateContent", strings.NewReader(`{}`))
	req3.Header.Set("x-goog-api-key", vtok)
	proxy.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after gemini quota reached, got %d", rec3.Code)
	}
}

func TestUpdateLegacyUpstreamHotReload(t *testing.T) {
	var seenKey string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv2.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "legacy.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID: "alice", NodeID: "node-1", Driver: "local", VolumePath: t.TempDir(),
	})

	proxy, err := New("https://api.deepseek.com", "", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	vtok, err := proxy.IssueVirtualToken("alice", time.Hour)
	if err != nil {
		t.Fatalf("IssueVirtualToken: %v", err)
	}

	// Initially returns 503 because master API key is empty.
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/chat/completions", strings.NewReader(`{}`))
	req1.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when master key empty, got %d", rec1.Code)
	}

	// Hot-reload legacy upstream URL and master key.
	if err := proxy.UpdateLegacyUpstream(srv2.URL, "sk-reloaded-key"); err != nil {
		t.Fatalf("UpdateLegacyUpstream: %v", err)
	}
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/chat/completions", strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || seenKey != "Bearer sk-reloaded-key" {
		t.Fatalf("expected 200 with reloaded key, got status=%d auth=%q", rec2.Code, seenKey)
	}
}

func TestLLMProxyBlocksPathTraversalAndScrubsMultiKeyQuery(t *testing.T) {
	var seenRawQuery string
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		seenRawQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "trav.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID: "alice", NodeID: "n1", Driver: "local", VolumePath: t.TempDir(),
	})
	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID: "corp-openai", DisplayName: "OpenAI", Protocol: "openai-completions",
		BaseURL: upstream.URL + "/scoped/v1", APIKey: "sk-secret", Enabled: true,
		Models: []store.LLMModelSpec{{ID: "gpt-4o"}},
	})

	proxy, err := New(upstream.URL+"/scoped", "sk-master", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_ = proxy.ReloadProviders(context.Background())
	vtok, _ := proxy.IssueVirtualToken("alice", time.Hour)

	for _, badPath := range []string{
		"/internal/llm/p/corp-openai/../../admin/keys",
		"/internal/llm/p/corp-openai/%2e%2e/admin/keys",
		"/internal/llm/../../admin/keys",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, badPath, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+vtok)
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for traversal path %q, got %d: %s", badPath, rec.Code, rec.Body.String())
		}
	}

	// Request outside /internal/llm must return 404.
	recOutside := httptest.NewRecorder()
	reqOutside := httptest.NewRequest(http.MethodGet, "/admin/keys", nil)
	reqOutside.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(recOutside, reqOutside)
	if recOutside.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-/internal/llm path, got %d", recOutside.Code)
	}
	if upstreamHits != 0 {
		t.Fatalf("expected 0 upstream hits for rejected paths, got %d", upstreamHits)
	}

	// Multi-value ?key=... query must scrub virtual tokens while preserving other values.
	recMulti := httptest.NewRecorder()
	reqMulti := httptest.NewRequest(http.MethodPost, "/internal/llm/p/corp-openai/chat/completions?key=keepme&key="+vtok, strings.NewReader(`{}`))
	reqMulti.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(recMulti, reqMulti)
	if recMulti.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid managed call, got %d", recMulti.Code)
	}
	if strings.Contains(seenRawQuery, "dsh_vt_") || !strings.Contains(seenRawQuery, "key=keepme") {
		t.Fatalf("expected virtual token scrubbed and safe key preserved, got query=%q", seenRawQuery)
	}
}

func TestManagedProviderQueryMergeAndMultiChunkJSONUsageTap(t *testing.T) {
	var seenPath, seenQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		// Flush two chunks where chunk 2 starts with "data:" inside a JSON string.
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"example\n`)
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, `data: hello"}}],"usage":{"prompt_tokens":12,"completion_tokens":30,"total_tokens":42}}`)
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "query-tap.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID: "azure-user", NodeID: "n1", Driver: "local", VolumePath: t.TempDir(),
	})
	_, _ = st.UpsertLLMProvider(context.Background(), store.LLMProviderRecord{
		ProviderID:  "azure",
		DisplayName: "Azure OpenAI",
		Protocol:    "openai-completions",
		BaseURL:     upstream.URL + "/openai/deployments/gpt4?api-version=2024-06-01",
		APIKey:      "sk-azure-real",
		Enabled:     true,
		Models:      []store.LLMModelSpec{{ID: "gpt-4o"}},
	})

	proxy, err := New(upstream.URL, "sk-master", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_ = proxy.ReloadProviders(context.Background())
	vtok, _ := proxy.IssueVirtualToken("azure-user", time.Hour)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/internal/llm/p/azure/chat/completions?foo=bar", strings.NewReader(`{"model":"gpt-4o"}`))
	req.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("managed azure call: got %d body=%s", rec.Code, rec.Body.String())
	}
	if seenPath != "/openai/deployments/gpt4/chat/completions" {
		t.Fatalf("upstream path = %q, want /openai/deployments/gpt4/chat/completions", seenPath)
	}
	if seenQuery != "api-version=2024-06-01&foo=bar" {
		t.Fatalf("upstream query = %q, want api-version=2024-06-01&foo=bar", seenQuery)
	}

	tenant, err := st.GetTenant(context.Background(), "azure-user")
	if err != nil {
		t.Fatalf("GetTenant: %v", err)
	}
	if tenant.LLMTokensUsed != 42 {
		t.Fatalf("LLMTokensUsed = %d, want 42 (multi-chunk JSON containing data: must not switch to SSE mode)", tenant.LLMTokensUsed)
	}
}

func TestMultiAgentVirtualTokensAndSharedQuota(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":10,"completion_tokens":15,"total_tokens":25}}`)
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "multi-agent.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	_, _ = st.EnsureTenant(context.Background(), store.TenantRecord{
		TenantID: "alice", NodeID: "n1", Driver: "podman", VolumePath: t.TempDir(), LLMTokenQuota: 50,
	})

	proxy, err := New(upstream.URL, "sk-master", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	dshTok, err := proxy.IssueVirtualTokenForAgent("alice", string(store.AgentDSH), 0)
	if err != nil {
		t.Fatalf("IssueVirtualTokenForAgent dsh: %v", err)
	}
	piTok, err := proxy.IssueVirtualTokenForAgent("alice", string(store.AgentPi), 0)
	if err != nil {
		t.Fatalf("IssueVirtualTokenForAgent pi: %v", err)
	}
	if dshTok == piTok {
		t.Fatal("expected distinct virtual tokens for dsh and pi")
	}

	// Both DSH and Pi tokens work concurrently and charge the same tenant quota (25 + 25 = 50).
	call := func(tok string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/internal/llm/v1/chat/completions", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		proxy.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := call(dshTok); code != http.StatusOK {
		t.Fatalf("dsh call expected 200, got %d", code)
	}
	if code := call(piTok); code != http.StatusOK {
		t.Fatalf("pi call expected 200, got %d", code)
	}
	// Shared quota (50) is now exhausted for BOTH agents.
	if code := call(dshTok); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for dsh after shared quota hit, got %d", code)
	}
	if code := call(piTok); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for pi after shared quota hit, got %d", code)
	}

	// Raise quota, then verify RevokeInstance only revokes pi while leaving dsh valid.
	bigQuota := int64(1000)
	_, _ = st.UpdateTenantQuotas(context.Background(), "alice", &bigQuota, nil, false)
	proxy.RevokeInstance("alice", string(store.AgentPi))
	if code := call(piTok); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked pi token, got %d", code)
	}
	if code := call(dshTok); code != http.StatusOK {
		t.Fatalf("expected dsh token to remain valid after pi revoke, got %d", code)
	}

	// Re-issue pi token, then verify RevokeTenant invalidates both.
	piTok2, _ := proxy.IssueVirtualTokenForAgent("alice", string(store.AgentPi), 0)
	proxy.RevokeTenant("alice")
	if code := call(dshTok); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for dsh after RevokeTenant, got %d", code)
	}
	if code := call(piTok2); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for pi after RevokeTenant, got %d", code)
	}
}

func TestLLMProxyHardeningEndpointAllowlistAndSSEFallback(t *testing.T) {
	var seenBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seenBody = string(raw)
		if strings.HasSuffix(r.URL.Path, "/messages") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"usage":{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":20,"output_tokens":15}}`)
			return
		}
		// Simulate an OpenAI SSE response that omits the final usage chunk.
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello world from stream\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "hardening.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	_, _ = st.EnsureTenant(ctx, store.TenantRecord{
		TenantID: "alice", NodeID: "n1", Driver: "local", VolumePath: t.TempDir(), LLMTokenQuota: 1000,
	})
	_, _ = st.UpsertLLMProvider(ctx, store.LLMProviderRecord{
		ProviderID: "oai", DisplayName: "OpenAI", Protocol: "openai-completions",
		BaseURL: upstream.URL + "/v1", APIKey: "sk-oai", Enabled: true,
	})
	_, _ = st.UpsertLLMProvider(ctx, store.LLMProviderRecord{
		ProviderID: "ant", DisplayName: "Anthropic", Protocol: "anthropic-messages",
		BaseURL: upstream.URL + "/v1", APIKey: "sk-ant", Enabled: true,
	})

	proxy, err := New(upstream.URL, "sk-master", st)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_ = proxy.ReloadProviders(ctx)
	vtok, _ := proxy.IssueVirtualToken("alice", time.Hour)

	// 1. Non-inference endpoints (/v1/files, DELETE) must be rejected with 403 by default.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/internal/llm/p/oai/files"},
		{http.MethodPost, "/internal/llm/p/oai/batches"},
		{http.MethodDelete, "/internal/llm/p/oai/models/gpt-4o"},
		{http.MethodPost, "/internal/llm/p/ant/chat/completions"},
		{http.MethodGet, "/internal/llm/v1/files"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+vtok)
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s: got %d, want 403 (body=%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 2. OpenAI streaming call auto-injects stream_options.include_usage=true AND falls back to byte estimation when upstream omits usage.
	recStream := httptest.NewRecorder()
	reqStream := httptest.NewRequest(http.MethodPost, "/internal/llm/p/oai/chat/completions", strings.NewReader(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqStream.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(recStream, reqStream)
	if recStream.Code != http.StatusOK {
		t.Fatalf("streaming chat/completions: got %d body=%s", recStream.Code, recStream.Body.String())
	}
	if !strings.Contains(seenBody, `"include_usage":true`) {
		t.Fatalf("expected stream_options.include_usage=true injected, got body=%s", seenBody)
	}
	tenantAfterStream, err := st.GetTenant(ctx, "alice")
	if err != nil || tenantAfterStream.LLMTokensUsed <= 0 {
		t.Fatalf("expected fallback token estimation > 0 when SSE omitted usage, got used=%d err=%v", tenantAfterStream.LLMTokensUsed, err)
	}

	// 3. Anthropic cache_creation_input_tokens and cache_read_input_tokens must be counted.
	beforeAnt := tenantAfterStream.LLMTokensUsed
	recAnt := httptest.NewRecorder()
	reqAnt := httptest.NewRequest(http.MethodPost, "/internal/llm/p/ant/messages", strings.NewReader(`{"model":"claude"}`))
	reqAnt.Header.Set("x-api-key", vtok)
	proxy.ServeHTTP(recAnt, reqAnt)
	if recAnt.Code != http.StatusOK {
		t.Fatalf("anthropic messages: got %d body=%s", recAnt.Code, recAnt.Body.String())
	}
	tenantAfterAnt, _ := st.GetTenant(ctx, "alice")
	if delta := tenantAfterAnt.LLMTokensUsed - beforeAnt; delta != 75 {
		t.Fatalf("expected 10+30+20+15=75 tokens counted for Anthropic cache usage, got delta=%d", delta)
	}

	// 4. Escape hatch SetAllowAllPaths(true) permits custom paths when admin opts in.
	proxy.SetAllowAllPaths(true)
	recAllow := httptest.NewRecorder()
	reqAllow := httptest.NewRequest(http.MethodGet, "/internal/llm/p/oai/files", nil)
	reqAllow.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(recAllow, reqAllow)
	if recAllow.Code != http.StatusOK {
		t.Fatalf("expected 200 when SetAllowAllPaths(true), got %d", recAllow.Code)
	}

	// 5. Fail-closed (503) when DB is closed / unreadable instead of failing open.
	_ = st.Close()
	recClosed := httptest.NewRecorder()
	reqClosed := httptest.NewRequest(http.MethodPost, "/internal/llm/p/oai/chat/completions", strings.NewReader(`{}`))
	reqClosed.Header.Set("Authorization", "Bearer "+vtok)
	proxy.ServeHTTP(recClosed, reqClosed)
	if recClosed.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 fail-closed when store is unavailable, got %d body=%s", recClosed.Code, recClosed.Body.String())
	}
}
