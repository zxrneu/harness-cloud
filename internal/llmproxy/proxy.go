package llmproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	cloudhttputil "github.com/deepseek-ai/dsh-cloud/internal/httputil"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

// TokenRecord binds a per-instance virtual token to one tenant, agent engine, and instance generation.
type TokenRecord struct {
	TenantID  string
	AgentType string
	Token     string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// Proxy authenticates per-instance virtual tokens, enforces tenant quotas, routes both legacy
// single-upstream calls and admin-managed multi-provider `/internal/llm/p/<providerId>/*` calls,
// injects the matching real upstream API key on the host, and streams SSE without buffering.
type Proxy struct {
	upstreamURL  *url.URL
	masterAPIKey string
	store        *store.Store
	reverseProxy *httputil.ReverseProxy

	mu         sync.RWMutex
	byToken    map[string]TokenRecord
	byInstance map[string]string // "<tenantID>:<agentType>" -> active virtual token
	providers  map[string]store.LLMProviderRecord
}

// New creates a host-side LLM egress proxy forwarding legacy paths to upstreamBaseURL with masterAPIKey
// and dynamic `/internal/llm/p/<providerId>/*` paths to admin-configured providers stored in st.
func New(upstreamBaseURL, masterAPIKey string, st *store.Store) (*Proxy, error) {
	parsed, rp, err := buildLegacyReverseProxy(upstreamBaseURL, masterAPIKey)
	if err != nil {
		return nil, err
	}
	return &Proxy{
		upstreamURL:  parsed,
		masterAPIKey: masterAPIKey,
		store:        st,
		reverseProxy: rp,
		byToken:      make(map[string]TokenRecord),
		byInstance:   make(map[string]string),
		providers:    make(map[string]store.LLMProviderRecord),
	}, nil
}

// UpdateLegacyUpstream hot-reloads the legacy fallback upstream base URL and master API key.
func (p *Proxy) UpdateLegacyUpstream(upstreamBaseURL, masterAPIKey string) error {
	parsed, rp, err := buildLegacyReverseProxy(upstreamBaseURL, masterAPIKey)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.upstreamURL = parsed
	p.masterAPIKey = masterAPIKey
	p.reverseProxy = rp
	p.mu.Unlock()
	return nil
}

func buildLegacyReverseProxy(upstreamBaseURL, masterAPIKey string) (*url.URL, *httputil.ReverseProxy, error) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(upstreamBaseURL), "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, nil, fmt.Errorf("llmproxy: invalid upstream URL %q", upstreamBaseURL)
	}
	rp := httputil.NewSingleHostReverseProxy(parsed)
	rp.FlushInterval = -1 // immediate flush for SSE token streams
	origDirector := rp.Director
	rp.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = parsed.Host
		req.Header.Del("Accept-Encoding")
		scrubAuthHeaders(req)
		if masterAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+masterAPIKey)
			req.Header.Set("x-api-key", masterAPIKey)
		}
	}
	return parsed, rp, nil
}

// ReloadProviders refreshes the in-memory provider cache from SQLite so upstream key and endpoint
// changes take effect immediately for all running tenant instances.
func (p *Proxy) ReloadProviders(ctx context.Context) error {
	if p.store == nil {
		return nil
	}
	list, err := p.store.ListLLMProviders(ctx)
	if err != nil {
		return err
	}
	next := make(map[string]store.LLMProviderRecord, len(list))
	for _, rec := range list {
		next[rec.ProviderID] = rec
	}
	p.mu.Lock()
	p.providers = next
	p.mu.Unlock()
	return nil
}

func tokenInstanceKey(tenantID, agentType string) string {
	agent := string(store.NormalizeAgentTypeOrDefault(agentType))
	return tenantID + ":" + agent
}

// IssueVirtualToken mints a fresh per-boot virtual token for tenantID's default (dsh) instance.
// When ttl <= 0, the token remains valid until explicitly revoked.
func (p *Proxy) IssueVirtualToken(tenantID string, ttl time.Duration) (string, error) {
	return p.IssueVirtualTokenForAgent(tenantID, string(store.AgentDSH), ttl)
}

// IssueVirtualTokenForAgent mints a fresh per-boot virtual token for (tenantID, agentType),
// revoking only any prior token for that same (tenantID, agentType) pair so DSH and Pi instances
// belonging to the same user can run concurrently while sharing tenant quota accounting.
func (p *Proxy) IssueVirtualTokenForAgent(tenantID, agentType string, ttl time.Duration) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("llmproxy: generate virtual token: %w", err)
	}
	token := "dsh_vt_" + base64.RawURLEncoding.EncodeToString(raw)
	agent := string(store.NormalizeAgentTypeOrDefault(agentType))
	instKey := tokenInstanceKey(tenantID, agent)
	now := time.Now().UTC()
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = now.Add(ttl)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if prev, ok := p.byInstance[instKey]; ok {
		delete(p.byToken, prev)
	}
	p.byToken[token] = TokenRecord{
		TenantID:  tenantID,
		AgentType: agent,
		Token:     token,
		IssuedAt:  now,
		ExpiresAt: expiresAt,
	}
	p.byInstance[instKey] = token
	return token, nil
}

// RevokeInstance immediately invalidates the active virtual token for (tenantID, agentType).
func (p *Proxy) RevokeInstance(tenantID, agentType string) {
	instKey := tokenInstanceKey(tenantID, agentType)
	p.mu.Lock()
	defer p.mu.Unlock()
	if prev, ok := p.byInstance[instKey]; ok {
		delete(p.byToken, prev)
		delete(p.byInstance, instKey)
	}
}

// RevokeTenant immediately invalidates all active virtual tokens belonging to tenantID across all agent types.
func (p *Proxy) RevokeTenant(tenantID string) {
	prefix := tenantID + ":"
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, tok := range p.byInstance {
		if strings.HasPrefix(k, prefix) {
			delete(p.byToken, tok)
			delete(p.byInstance, k)
		}
	}
}

// ServeHTTP verifies the container's virtual token, checks tenant quota, and forwards upstream.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	candidate := extractCandidateToken(r)
	rec, ok := p.verifyToken(candidate)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid or revoked dsh-cloud virtual LLM token")
		return
	}

	if p.store != nil {
		tenant, err := p.store.GetTenant(r.Context(), rec.TenantID)
		if err == nil && tenant.LLMTokenQuota > 0 && tenant.LLMTokensUsed >= tenant.LLMTokenQuota {
			writeJSONError(w, http.StatusTooManyRequests, "tenant LLM token quota exceeded")
			return
		}
	}

	// Reject any path traversal segments (raw or decoded) so tenants cannot escape scoped upstream base paths.
	if hasPathTraversal(r.URL.Path) || (r.URL.RawPath != "" && hasPathTraversal(r.URL.RawPath)) {
		writeJSONError(w, http.StatusBadRequest, "illegal path traversal in LLM proxy request")
		return
	}

	// Dynamic admin-managed provider route: /internal/llm/p/<providerId>/<rest...>
	const providerPrefix = "/internal/llm/p/"
	if strings.HasPrefix(r.URL.Path, providerPrefix) {
		p.serveManagedProvider(w, r, rec.TenantID, strings.TrimPrefix(r.URL.Path, providerPrefix))
		return
	}

	// Legacy single-upstream fallback MUST remain under /internal/llm.
	if r.URL.Path != "/internal/llm" && !strings.HasPrefix(r.URL.Path, "/internal/llm/") {
		writeJSONError(w, http.StatusNotFound, "invalid LLM proxy path")
		return
	}

	p.mu.RLock()
	masterKey := p.masterAPIKey
	rp := p.reverseProxy
	p.mu.RUnlock()

	if masterKey == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "platform upstream DEEPSEEK_API_KEY is not configured; ask an administrator to add an LLM in /admin or configure a BYOK key")
		return
	}

	// Legacy single-upstream fallback: strip /internal/llm prefix and normalize path before forwarding.
	r2 := r.Clone(r.Context())
	r2.URL.Path = cleanSubpath(strings.TrimPrefix(r.URL.Path, "/internal/llm"))
	r2.URL.RawPath = ""
	tap := &usageTapResponseWriter{ResponseWriter: w}
	rp.ServeHTTP(tap, r2)
	if tokens := tap.observedTokens(); tokens > 0 {
		_ = p.RecordUsage(context.Background(), rec.TenantID, tokens)
	}
}

func (p *Proxy) serveManagedProvider(w http.ResponseWriter, r *http.Request, tenantID, rest string) {
	slash := strings.IndexByte(rest, '/')
	var providerID, suffix string
	if slash < 0 {
		providerID = rest
		suffix = ""
	} else {
		providerID = rest[:slash]
		suffix = rest[slash:]
	}
	if providerID == "" {
		writeJSONError(w, http.StatusNotFound, "missing provider id")
		return
	}

	prov, found := p.lookupProvider(r.Context(), providerID)
	if !found || !prov.Enabled {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("managed LLM provider %q is unavailable or disabled", providerID))
		return
	}

	target, err := url.Parse(strings.TrimRight(prov.BaseURL, "/"))
	if err != nil || target.Scheme == "" || target.Host == "" {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("invalid upstream base URL for provider %q", providerID))
		return
	}
	targetQuery := target.RawQuery

	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, cleanSubpath(suffix))
			req.URL.RawPath = ""
			if targetQuery == "" || req.URL.RawQuery == "" {
				req.URL.RawQuery = targetQuery + req.URL.RawQuery
			} else {
				req.URL.RawQuery = targetQuery + "&" + req.URL.RawQuery
			}
			req.Host = target.Host
			req.Header.Del("Accept-Encoding")
			scrubAuthHeaders(req)
			applyProtocolAuth(req, prov.Protocol, prov.APIKey)
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			writeJSONError(rw, http.StatusBadGateway, "upstream LLM request failed: "+proxyErr.Error())
		},
	}

	tap := &usageTapResponseWriter{ResponseWriter: w}
	rp.ServeHTTP(tap, r)
	if tokens := tap.observedTokens(); tokens > 0 {
		_ = p.RecordUsage(context.Background(), tenantID, tokens)
	}
}

func (p *Proxy) lookupProvider(ctx context.Context, providerID string) (store.LLMProviderRecord, bool) {
	p.mu.RLock()
	rec, ok := p.providers[providerID]
	p.mu.RUnlock()
	if ok {
		return rec, true
	}
	if p.store == nil {
		return store.LLMProviderRecord{}, false
	}
	loaded, err := p.store.GetLLMProvider(ctx, providerID)
	if err != nil {
		return store.LLMProviderRecord{}, false
	}
	p.mu.Lock()
	p.providers[providerID] = loaded
	p.mu.Unlock()
	return loaded, true
}

func scrubAuthHeaders(req *http.Request) {
	req.Header.Del("Authorization")
	req.Header.Del("x-api-key")
	req.Header.Del("x-goog-api-key")
	if q := req.URL.Query(); len(q["key"]) > 0 {
		kept := make([]string, 0, len(q["key"]))
		changed := false
		for _, v := range q["key"] {
			if strings.HasPrefix(v, "dsh_vt_") {
				changed = true
				continue
			}
			kept = append(kept, v)
		}
		if changed {
			if len(kept) == 0 {
				q.Del("key")
			} else {
				q["key"] = kept
			}
			req.URL.RawQuery = q.Encode()
		}
	}
}

func hasPathTraversal(p string) bool {
	if strings.Contains(p, "\\") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
		if decoded, err := url.PathUnescape(seg); err == nil && (decoded == ".." || strings.ContainsAny(decoded, "/\\")) {
			return true
		}
	}
	return false
}

func cleanSubpath(p string) string {
	if p == "" {
		return ""
	}
	trailingSlash := strings.HasSuffix(p, "/")
	cleaned := path.Clean("/" + p)
	if trailingSlash && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

func applyProtocolAuth(req *http.Request, protocol, apiKey string) {
	if apiKey == "" {
		return
	}
	switch protocol {
	case "anthropic-messages":
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Authorization", "Bearer "+apiKey)
	case "google-generative-ai":
		req.Header.Set("x-goog-api-key", apiKey)
	default:
		// openai-completions, openai-responses, and compatible gateways
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

func joinURLPath(basePath, suffix string) string {
	b := strings.TrimRight(basePath, "/")
	s := strings.TrimLeft(suffix, "/")
	if b == "" && s == "" {
		return "/"
	}
	if b == "" {
		return "/" + s
	}
	if s == "" {
		return b
	}
	return b + "/" + s
}

type usageBlock struct {
	TotalTokens      int64 `json:"total_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

type geminiUsageMetadata struct {
	TotalTokenCount      int64 `json:"totalTokenCount"`
	PromptTokenCount     int64 `json:"promptTokenCount"`
	CandidatesTokenCount int64 `json:"candidatesTokenCount"`
}

type usageEnvelope struct {
	Usage   *usageBlock `json:"usage"`
	Message *struct {
		Usage *usageBlock `json:"usage"`
	} `json:"message"`
	Response *struct {
		Usage *usageBlock `json:"usage"`
	} `json:"response"`
	UsageMetadata *geminiUsageMetadata `json:"usageMetadata"`
}

// usageTapResponseWriter streams bytes immediately to the client while extracting structured token
// usage from OpenAI, Anthropic Messages, or Gemini JSON/SSE payloads without matching assistant prose.
type usageTapResponseWriter struct {
	http.ResponseWriter
	sseMode   bool
	lineBuf   []byte
	jsonBuf   []byte
	jsonLimit bool
	maxTotal  int64
	maxInput  int64
	maxOutput int64
}

func (w *usageTapResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.observeChunk(p[:n])
	}
	return n, err
}

func (w *usageTapResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *usageTapResponseWriter) observeChunk(chunk []byte) {
	const (
		maxSSELineBytes  = 256 * 1024
		maxJSONBodyBytes = 2 * 1024 * 1024
	)

	if !w.sseMode {
		ct := strings.ToLower(w.Header().Get("Content-Type"))
		if strings.Contains(ct, "text/event-stream") {
			w.sseMode = true
			if len(w.jsonBuf) > 0 {
				w.lineBuf = append(w.lineBuf, w.jsonBuf...)
				w.jsonBuf = nil
			}
		} else if len(w.jsonBuf) == 0 && !w.jsonLimit && !strings.Contains(ct, "application/json") {
			trimmed := bytes.TrimSpace(chunk)
			if bytes.HasPrefix(trimmed, []byte("event:")) || bytes.HasPrefix(trimmed, []byte("data:")) {
				w.sseMode = true
			}
		}
	}

	if w.sseMode {
		w.lineBuf = append(w.lineBuf, chunk...)
		for {
			idx := bytes.IndexByte(w.lineBuf, '\n')
			if idx < 0 {
				if len(w.lineBuf) > maxSSELineBytes {
					w.lineBuf = nil
				}
				return
			}
			line := bytes.TrimSpace(w.lineBuf[:idx])
			w.lineBuf = w.lineBuf[idx+1:]
			w.parseSSELine(line)
		}
	}

	if !w.jsonLimit {
		if len(w.jsonBuf)+len(chunk) <= maxJSONBodyBytes {
			w.jsonBuf = append(w.jsonBuf, chunk...)
		} else {
			w.jsonBuf = nil
			w.jsonLimit = true
		}
	}
}

func (w *usageTapResponseWriter) parseSSELine(line []byte) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || payload[0] != '{' {
		return
	}
	w.parseUsageJSON(payload)
}

func (w *usageTapResponseWriter) parseUsageJSON(payload []byte) {
	var env usageEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		return
	}
	w.recordUsageBlock(env.Usage)
	if env.Message != nil {
		w.recordUsageBlock(env.Message.Usage)
	}
	if env.Response != nil {
		w.recordUsageBlock(env.Response.Usage)
	}
	if env.UsageMetadata != nil {
		if env.UsageMetadata.TotalTokenCount > w.maxTotal {
			w.maxTotal = env.UsageMetadata.TotalTokenCount
		}
		if env.UsageMetadata.PromptTokenCount > w.maxInput {
			w.maxInput = env.UsageMetadata.PromptTokenCount
		}
		if env.UsageMetadata.CandidatesTokenCount > w.maxOutput {
			w.maxOutput = env.UsageMetadata.CandidatesTokenCount
		}
	}
}

func (w *usageTapResponseWriter) recordUsageBlock(u *usageBlock) {
	if u == nil {
		return
	}
	if u.TotalTokens > w.maxTotal {
		w.maxTotal = u.TotalTokens
	}
	in := u.InputTokens
	if u.PromptTokens > in {
		in = u.PromptTokens
	}
	if in > w.maxInput {
		w.maxInput = in
	}
	out := u.OutputTokens
	if u.CompletionTokens > out {
		out = u.CompletionTokens
	}
	if out > w.maxOutput {
		w.maxOutput = out
	}
}

func (w *usageTapResponseWriter) observedTokens() int64 {
	if w.sseMode && len(w.lineBuf) > 0 {
		w.parseSSELine(bytes.TrimSpace(w.lineBuf))
		w.lineBuf = nil
	} else if len(w.jsonBuf) > 0 {
		trimmed := bytes.TrimSpace(w.jsonBuf)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			w.parseUsageJSON(trimmed)
		}
		w.jsonBuf = nil
	}
	if w.maxTotal > 0 {
		return w.maxTotal
	}
	return w.maxInput + w.maxOutput
}

// RecordUsage increments durable token accounting for tenantID.
func (p *Proxy) RecordUsage(ctx context.Context, tenantID string, tokens int64) error {
	if p.store == nil || tokens <= 0 {
		return nil
	}
	return p.store.AddLLMTokens(ctx, tenantID, tokens)
}

func (p *Proxy) verifyToken(candidate string) (TokenRecord, bool) {
	if !strings.HasPrefix(candidate, "dsh_vt_") {
		return TokenRecord{}, false
	}
	now := time.Now().UTC()
	p.mu.RLock()
	defer p.mu.RUnlock()
	for tok, rec := range p.byToken {
		if len(tok) == len(candidate) && subtle.ConstantTimeCompare([]byte(tok), []byte(candidate)) == 1 {
			if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
				return TokenRecord{}, false
			}
			return rec, true
		}
	}
	return TokenRecord{}, false
}

func extractCandidateToken(r *http.Request) string {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
		return strings.TrimSpace(authz[len("bearer "):])
	}
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	if k := strings.TrimSpace(r.Header.Get("x-goog-api-key")); k != "" {
		return k
	}
	return strings.TrimSpace(r.URL.Query().Get("key"))
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	cloudhttputil.WriteJSON(w, status, map[string]any{
		"error": map[string]any{
			"type":    "dsh_cloud_llm_proxy_error",
			"message": msg,
		},
	})
}
