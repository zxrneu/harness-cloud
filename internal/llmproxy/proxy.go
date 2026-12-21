package llmproxy

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

// TokenRecord binds a per-instance virtual token to one tenant and instance generation.
type TokenRecord struct {
	TenantID  string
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

	mu        sync.RWMutex
	byToken   map[string]TokenRecord
	byTenant  map[string]string
	providers map[string]store.LLMProviderRecord
}

// New creates a host-side LLM egress proxy forwarding legacy paths to upstreamBaseURL with masterAPIKey
// and dynamic `/internal/llm/p/<providerId>/*` paths to admin-configured providers stored in st.
func New(upstreamBaseURL, masterAPIKey string, st *store.Store) (*Proxy, error) {
	parsed, err := url.Parse(strings.TrimRight(upstreamBaseURL, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("llmproxy: invalid upstream URL %q", upstreamBaseURL)
	}
	p := &Proxy{
		upstreamURL:  parsed,
		masterAPIKey: masterAPIKey,
		store:        st,
		byToken:      make(map[string]TokenRecord),
		byTenant:     make(map[string]string),
		providers:    make(map[string]store.LLMProviderRecord),
	}
	rp := httputil.NewSingleHostReverseProxy(parsed)
	rp.FlushInterval = -1 // immediate flush for SSE token streams
	origDirector := rp.Director
	rp.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = parsed.Host
		scrubAuthHeaders(req)
		if p.masterAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+p.masterAPIKey)
			req.Header.Set("x-api-key", p.masterAPIKey)
		}
	}
	p.reverseProxy = rp
	return p, nil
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

// IssueVirtualToken mints a fresh per-boot virtual token for tenantID, revoking any prior token.
func (p *Proxy) IssueVirtualToken(tenantID string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("llmproxy: generate virtual token: %w", err)
	}
	token := "dsh_vt_" + base64.RawURLEncoding.EncodeToString(raw)
	now := time.Now().UTC()

	p.mu.Lock()
	defer p.mu.Unlock()
	if prev, ok := p.byTenant[tenantID]; ok {
		delete(p.byToken, prev)
	}
	p.byToken[token] = TokenRecord{
		TenantID:  tenantID,
		Token:     token,
		IssuedAt:  now,
		ExpiresAt: now.Add(ttl),
	}
	p.byTenant[tenantID] = token
	return token, nil
}

// RevokeTenant immediately invalidates the active virtual token for tenantID.
func (p *Proxy) RevokeTenant(tenantID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if prev, ok := p.byTenant[tenantID]; ok {
		delete(p.byToken, prev)
		delete(p.byTenant, tenantID)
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

	// Dynamic admin-managed provider route: /internal/llm/p/<providerId>/<rest...>
	const providerPrefix = "/internal/llm/p/"
	if strings.HasPrefix(r.URL.Path, providerPrefix) {
		p.serveManagedProvider(w, r, rec.TenantID, strings.TrimPrefix(r.URL.Path, providerPrefix))
		return
	}

	if p.masterAPIKey == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "platform upstream DEEPSEEK_API_KEY is not configured; ask an administrator to add an LLM in /admin or configure a BYOK key")
		return
	}

	// Legacy single-upstream fallback: strip /internal/llm prefix before forwarding.
	r2 := r.Clone(r.Context())
	r2.URL.Path = strings.TrimPrefix(r.URL.Path, "/internal/llm")
	if r2.URL.Path == "" {
		r2.URL.Path = "/"
	}
	tap := &usageTapResponseWriter{ResponseWriter: w}
	p.reverseProxy.ServeHTTP(tap, r2)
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

	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, suffix)
			req.URL.RawPath = ""
			req.Host = target.Host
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
	if q := req.URL.Query(); strings.HasPrefix(q.Get("key"), "dsh_vt_") {
		q.Del("key")
		req.URL.RawQuery = q.Encode()
	}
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

var (
	reTotalTokens  = regexp.MustCompile(`"total_tokens"\s*:\s*(\d+)`)
	reInputTokens  = regexp.MustCompile(`"input_tokens"\s*:\s*(\d+)`)
	reOutputTokens = regexp.MustCompile(`"output_tokens"\s*:\s*(\d+)`)
)

// usageTapResponseWriter streams bytes immediately to the client while retaining a small tail window
// to extract token usage from OpenAI or Messages API JSON/SSE payloads.
type usageTapResponseWriter struct {
	http.ResponseWriter
	tail      []byte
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
	const maxWindow = 8192
	w.tail = append(w.tail, chunk...)
	if len(w.tail) > maxWindow {
		w.tail = w.tail[len(w.tail)-maxWindow:]
	}
	if v := maxCapturedInt64(reTotalTokens, w.tail); v > w.maxTotal {
		w.maxTotal = v
	}
	if v := maxCapturedInt64(reInputTokens, w.tail); v > w.maxInput {
		w.maxInput = v
	}
	if v := maxCapturedInt64(reOutputTokens, w.tail); v > w.maxOutput {
		w.maxOutput = v
	}
}

func (w *usageTapResponseWriter) observedTokens() int64 {
	if w.maxTotal > 0 {
		return w.maxTotal
	}
	return w.maxInput + w.maxOutput
}

func maxCapturedInt64(re *regexp.Regexp, data []byte) int64 {
	var best int64
	for _, m := range re.FindAllSubmatch(data, -1) {
		if len(m) < 2 {
			continue
		}
		if v, err := strconv.ParseInt(string(m[1]), 10, 64); err == nil && v > best {
			best = v
		}
	}
	return best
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
			if now.After(rec.ExpiresAt) {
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
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "dsh_cloud_llm_proxy_error",
			"message": msg,
		},
	})
}
