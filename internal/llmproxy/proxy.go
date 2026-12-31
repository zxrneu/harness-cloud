package llmproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cloudhttputil "github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// maxLLMRequestBodyBytes caps inbound tenant LLM request payloads to prevent proxy OOM.
	maxLLMRequestBodyBytes = 32 << 20 // 32 MiB
	// maxSSEInjectInspectBytes caps request bodies buffered for OpenAI stream_options.include_usage injection.
	maxSSEInjectInspectBytes = 2 << 20 // 2 MiB
	// maxInFlightPerTenant caps concurrent active upstream LLM calls per tenant.
	maxInFlightPerTenant = 16
)

// TokenRecord binds a per-instance virtual token to one tenant, agent engine, and instance generation.
type TokenRecord struct {
	TenantID  string
	AgentType string
	Token     string
	Frozen    bool
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// Proxy authenticates per-instance virtual tokens, short-lived lease-bound dsh_st_* sandbox tokens,
// and resident multi-tenant HMAC headers; enforces tenant quotas; routes legacy single-upstream calls,
// admin-managed `/internal/llm/p/<providerId>/*`, BYOK `/internal/llm/byok/<name>/*`, and credential-injecting
// `/internal/egress/{git,connector}/<name>/*` calls without ever exposing real secrets to sandboxes.
type Proxy struct {
	upstreamURL        *url.URL
	masterAPIKey       string
	store              *store.Store
	reverseProxy       *httputil.ReverseProxy
	transport          *http.Transport
	egressTransport    *http.Transport
	allowAllPaths      atomic.Bool
	allowPrivateEgress atomic.Bool

	inflightMu sync.Mutex
	inFlight   map[string]int

	hmacNonceMu sync.Mutex
	hmacNonces  map[string]time.Time

	mu            sync.RWMutex
	byToken       map[[32]byte]TokenRecord
	byInstance    map[string][32]byte // "<tenantID>:<agentType>" -> sha256(active virtual token)
	providers     map[string]store.LLMProviderRecord
	sandboxTokens *sandboxTokenRegistry
	hmacSecret    []byte
}

func newUpstreamTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// New creates a host-side LLM egress proxy forwarding legacy paths to upstreamBaseURL with masterAPIKey
// and dynamic `/internal/llm/p/<providerId>/*` paths to admin-configured providers stored in st.
func New(upstreamBaseURL, masterAPIKey string, st *store.Store) (*Proxy, error) {
	tr := newUpstreamTransport()
	parsed, rp, err := buildLegacyReverseProxy(upstreamBaseURL, masterAPIKey, tr)
	if err != nil {
		return nil, err
	}
	p := &Proxy{
		upstreamURL:   parsed,
		masterAPIKey:  masterAPIKey,
		store:         st,
		reverseProxy:  rp,
		transport:     tr,
		inFlight:      make(map[string]int),
		hmacNonces:    make(map[string]time.Time),
		byToken:       make(map[[32]byte]TokenRecord),
		byInstance:    make(map[string][32]byte),
		providers:     make(map[string]store.LLMProviderRecord),
		sandboxTokens: newSandboxTokenRegistry(),
	}
	p.egressTransport = newSSRFGuardedTransport(&p.allowPrivateEgress)
	return p, nil
}

// SetAllowPrivateEgress toggles whether tenant BYOK and Egress Connector routes may dial loopback/private IPs.
// Defaults to false (SSRF protection enabled); set true only in unit tests or explicitly trusted private deployments.
func (p *Proxy) SetAllowPrivateEgress(allow bool) {
	p.allowPrivateEgress.Store(allow)
}

// SetAllowAllPaths toggles whether arbitrary upstream subpaths/methods are forwarded (false = strict inference allowlist).
func (p *Proxy) SetAllowAllPaths(allow bool) {
	p.allowAllPaths.Store(allow)
}

// UpdateLegacyUpstream hot-reloads the legacy fallback upstream base URL and master API key.
func (p *Proxy) UpdateLegacyUpstream(upstreamBaseURL, masterAPIKey string) error {
	parsed, rp, err := buildLegacyReverseProxy(upstreamBaseURL, masterAPIKey, p.transport)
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

func buildLegacyReverseProxy(upstreamBaseURL, masterAPIKey string, tr http.RoundTripper) (*url.URL, *httputil.ReverseProxy, error) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(upstreamBaseURL), "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, nil, fmt.Errorf("llmproxy: invalid upstream URL %q", upstreamBaseURL)
	}
	rp := httputil.NewSingleHostReverseProxy(parsed)
	rp.Transport = tr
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
	rp.ErrorHandler = func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
		slog.Warn("llmproxy legacy upstream request failed", "error", proxyErr)
		writeJSONError(rw, http.StatusBadGateway, "upstream LLM request failed")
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

// UpsertProviderCache directly updates one provider entry in the in-memory cache.
func (p *Proxy) UpsertProviderCache(rec store.LLMProviderRecord) {
	if p == nil || rec.ProviderID == "" {
		return
	}
	p.mu.Lock()
	p.providers[rec.ProviderID] = rec
	p.mu.Unlock()
}

// EvictProvider immediately removes providerID from the in-memory cache (fail-safe on delete).
func (p *Proxy) EvictProvider(providerID string) {
	if p == nil || providerID == "" {
		return
	}
	p.mu.Lock()
	delete(p.providers, providerID)
	p.mu.Unlock()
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
	tokHash := sha256.Sum256([]byte(token))
	agent := string(store.NormalizeAgentTypeOrDefault(agentType))
	instKey := tokenInstanceKey(tenantID, agent)
	now := time.Now().UTC()
	var expiresAt time.Time
	if ttl > 0 {
		expiresAt = now.Add(ttl)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if prevHash, ok := p.byInstance[instKey]; ok {
		delete(p.byToken, prevHash)
	}
	p.byToken[tokHash] = TokenRecord{
		TenantID:  tenantID,
		AgentType: agent,
		Token:     token,
		IssuedAt:  now,
		ExpiresAt: expiresAt,
	}
	p.byInstance[instKey] = tokHash
	return token, nil
}

// RevokeInstance immediately invalidates the active virtual token for (tenantID, agentType).
func (p *Proxy) RevokeInstance(tenantID, agentType string) {
	instKey := tokenInstanceKey(tenantID, agentType)
	p.mu.Lock()
	defer p.mu.Unlock()
	if prevHash, ok := p.byInstance[instKey]; ok {
		delete(p.byToken, prevHash)
		delete(p.byInstance, instKey)
	}
}

// RevokeTenant immediately invalidates all active virtual tokens belonging to tenantID across all agent types.
func (p *Proxy) RevokeTenant(tenantID string) {
	prefix := tenantID + ":"
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, tokHash := range p.byInstance {
		if strings.HasPrefix(k, prefix) {
			delete(p.byToken, tokHash)
			delete(p.byInstance, k)
		}
	}
}

// acquireInFlightSlot enforces per-tenant concurrent request caps (tightening when quota is low
// to mitigate concurrent burst TOCTOU bypasses).
func (p *Proxy) acquireInFlightSlot(tenantID string, hasQuota bool, remaining int64) (func(), bool) {
	capLimit := maxInFlightPerTenant
	if hasQuota {
		// Allow 1 concurrent request per 512 remaining tokens (clamped to [1, 8]) so a near-exhausted
		// tenant cannot launch dozens of parallel requests to multiply spend past quota.
		dyn := int(remaining / 512)
		if dyn < 1 {
			dyn = 1
		}
		if dyn > 8 {
			dyn = 8
		}
		capLimit = dyn
	}
	p.inflightMu.Lock()
	cur := p.inFlight[tenantID]
	if cur >= capLimit {
		p.inflightMu.Unlock()
		return nil, false
	}
	p.inFlight[tenantID] = cur + 1
	p.inflightMu.Unlock()
	return func() {
		p.inflightMu.Lock()
		if n := p.inFlight[tenantID]; n <= 1 {
			delete(p.inFlight, tenantID)
		} else {
			p.inFlight[tenantID] = n - 1
		}
		p.inflightMu.Unlock()
	}, true
}

// ServeHTTP verifies virtual/sandbox/HMAC credentials, checks tenant quota, enforces endpoint allowlists, and forwards upstream.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Reject any path traversal segments (raw or decoded) before dispatching.
	if hasPathTraversal(r.URL.Path) || (r.URL.RawPath != "" && hasPathTraversal(r.URL.RawPath)) {
		writeJSONError(w, http.StatusBadRequest, "illegal path traversal in proxy request")
		return
	}

	// Route /internal/egress/* to credential-injecting Git/Connector egress proxy.
	if strings.HasPrefix(r.URL.Path, "/internal/egress/") {
		p.serveEgressConnector(w, r)
		return
	}

	rec, scopes, ok := p.authenticateLLMCaller(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid, frozen, or revoked harness-cloud proxy credential")
		return
	}
	if len(scopes) > 0 && !scopeAllows(scopes, "llm") {
		writeJSONError(w, http.StatusForbidden, "sandbox token lacks required llm scope")
		return
	}

	var hasQuota bool
	var remaining int64
	if p.store != nil {
		tenant, err := p.store.GetTenant(r.Context(), rec.TenantID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSONError(w, http.StatusForbidden, "tenant record not found")
				return
			}
			slog.Warn("llmproxy quota lookup failed (failing closed)", "tenant", rec.TenantID, "error", err)
			writeJSONError(w, http.StatusServiceUnavailable, "quota verification temporarily unavailable")
			return
		}
		if tenant.LLMTokenQuota > 0 {
			hasQuota = true
			remaining = tenant.LLMTokenQuota - tenant.LLMTokensUsed
			if remaining <= 0 {
				writeJSONError(w, http.StatusTooManyRequests, "tenant LLM token quota exceeded")
				return
			}
		}
	}

	releaseSlot, slotOK := p.acquireInFlightSlot(rec.TenantID, hasQuota, remaining)
	if !slotOK {
		writeJSONError(w, http.StatusTooManyRequests, "too many concurrent LLM requests for tenant")
		return
	}
	defer releaseSlot()

	// Bound inbound request payload size to prevent memory/bandwidth exhaustion.
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxLLMRequestBodyBytes)
	}

	// Host-managed per-tenant BYOK provider route: /internal/llm/byok/<secretName>/<rest...>
	const byokPrefix = "/internal/llm/byok/"
	if strings.HasPrefix(r.URL.Path, byokPrefix) {
		p.serveTenantBYOKProvider(w, r, rec.TenantID, strings.TrimPrefix(r.URL.Path, byokPrefix))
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

	subpath := cleanSubpath(strings.TrimPrefix(r.URL.Path, "/internal/llm"))
	if !p.allowAllPaths.Load() && !isAllowedInferenceEndpoint("legacy", r.Method, subpath) {
		writeJSONError(w, http.StatusForbidden, "LLM proxy endpoint or method is not permitted")
		return
	}

	// Legacy single-upstream fallback: strip /internal/llm prefix and normalize path before forwarding.
	r2 := r.Clone(r.Context())
	r2.URL.Path = subpath
	r2.URL.RawPath = ""
	reqBytes := prepareRequestBodyForUsage(r2, "openai-completions", subpath)
	tap := &usageTapResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
	rp.ServeHTTP(tap, r2)
	p.recordRequestUsage(rec.TenantID, r.Method, tap, reqBytes)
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

	cleanedSuffix := cleanSubpath(suffix)
	if !p.allowAllPaths.Load() && !isAllowedInferenceEndpoint(prov.Protocol, r.Method, cleanedSuffix) {
		writeJSONError(w, http.StatusForbidden, "LLM proxy endpoint or method is not permitted for provider protocol")
		return
	}

	target, err := url.Parse(strings.TrimRight(prov.BaseURL, "/"))
	if err != nil || target.Scheme == "" || target.Host == "" {
		writeJSONError(w, http.StatusBadGateway, fmt.Sprintf("invalid upstream base URL for provider %q", providerID))
		return
	}
	targetQuery := target.RawQuery

	reqBytes := prepareRequestBodyForUsage(r, prov.Protocol, cleanedSuffix)

	rp := &httputil.ReverseProxy{
		Transport:     p.transport,
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = joinURLPath(target.Path, cleanedSuffix)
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
			slog.Warn("llmproxy managed upstream request failed", "provider", providerID, "error", proxyErr)
			writeJSONError(rw, http.StatusBadGateway, "upstream LLM request failed")
		},
	}

	tap := &usageTapResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
	rp.ServeHTTP(tap, r)
	p.recordRequestUsage(tenantID, r.Method, tap, reqBytes)
}

func (p *Proxy) recordRequestUsage(tenantID, method string, tap *usageTapResponseWriter, reqBytes int64) {
	tokens := tap.observedTokens()
	if tokens <= 0 && method == http.MethodPost && tap.statusCode >= 200 && tap.statusCode < 300 {
		// Fallback conservative estimate when streaming omitted usage or client aborted mid-stream.
		totalBytes := reqBytes + tap.respBytes
		if totalBytes > 0 {
			tokens = totalBytes / 4
			if tokens < 1 {
				tokens = 1
			}
		}
	}
	if tokens > 0 {
		if err := p.RecordUsage(context.Background(), tenantID, tokens); err != nil {
			slog.Warn("llmproxy failed to record tenant token usage", "tenant", tenantID, "tokens", tokens, "error", err)
		}
	}
}

// isAllowedInferenceEndpoint enforces a per-protocol allowlist of standard LLM inference paths/methods
// so tenant containers cannot abuse the platform's master API key against management/storage endpoints
// such as /v1/files, /v1/batches, /v1/fine_tuning, or DELETE routes.
func isAllowedInferenceEndpoint(protocol, method, subpath string) bool {
	p := strings.TrimRight(cleanSubpath(subpath), "/")
	if p == "" {
		p = "/"
	}
	// Normalize optional /v1 or /v1beta prefix.
	norm := p
	if strings.HasPrefix(norm, "/v1/") {
		norm = strings.TrimPrefix(norm, "/v1")
	} else if norm == "/v1" {
		norm = "/"
	} else if strings.HasPrefix(norm, "/v1beta/") {
		norm = strings.TrimPrefix(norm, "/v1beta")
	}

	switch protocol {
	case "anthropic-messages":
		switch method {
		case http.MethodGet:
			return norm == "/models"
		case http.MethodPost:
			return norm == "/messages" || norm == "/messages/count_tokens"
		default:
			return false
		}
	case "google-generative-ai":
		switch method {
		case http.MethodGet:
			return norm == "/models" || (strings.HasPrefix(norm, "/models/") && !strings.Contains(strings.TrimPrefix(norm, "/models/"), "/"))
		case http.MethodPost:
			if !strings.HasPrefix(norm, "/models/") {
				return false
			}
			tail := strings.TrimPrefix(norm, "/models/")
			if strings.Contains(tail, "/") {
				return false
			}
			return strings.HasSuffix(tail, ":generateContent") ||
				strings.HasSuffix(tail, ":streamGenerateContent") ||
				strings.HasSuffix(tail, ":countTokens") ||
				strings.HasSuffix(tail, ":embedContent") ||
				strings.HasSuffix(tail, ":batchEmbedContents")
		default:
			return false
		}
	case "legacy":
		switch method {
		case http.MethodGet:
			return norm == "/models"
		case http.MethodPost:
			return norm == "/chat/completions" ||
				norm == "/responses" ||
				norm == "/completions" ||
				norm == "/embeddings" ||
				norm == "/messages" ||
				norm == "/messages/count_tokens"
		default:
			return false
		}
	default:
		// openai-completions, openai-responses, and compatible providers
		switch method {
		case http.MethodGet:
			return norm == "/models"
		case http.MethodPost:
			return norm == "/chat/completions" ||
				norm == "/responses" ||
				norm == "/completions" ||
				norm == "/embeddings"
		default:
			return false
		}
	}
}

// prepareRequestBodyForUsage injects stream_options.include_usage=true for OpenAI chat completion
// streaming requests (so upstream returns exact token usage on the final SSE frame) and returns
// the request byte count for fallback quota accounting.
func prepareRequestBodyForUsage(r *http.Request, protocol, subpath string) int64 {
	if r == nil || r.Body == nil || r.Method != http.MethodPost {
		return 0
	}
	isOpenAIChat := (protocol == "" || protocol == "openai-completions") &&
		strings.HasSuffix(strings.TrimRight(subpath, "/"), "/chat/completions")
	if !isOpenAIChat || r.ContentLength > maxSSEInjectInspectBytes {
		if r.ContentLength > 0 {
			return r.ContentLength
		}
		return 0
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxSSEInjectInspectBytes+1))
	if err != nil {
		return 0
	}
	if int64(len(raw)) > maxSSEInjectInspectBytes {
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(raw), r.Body))
		return int64(len(raw))
	}
	_ = r.Body.Close()
	out := raw
	if len(bytes.TrimSpace(raw)) > 0 && bytes.Contains(raw, []byte(`"stream"`)) {
		var obj map[string]any
		if json.Unmarshal(raw, &obj) == nil {
			if streamVal, ok := obj["stream"].(bool); ok && streamVal {
				opts, _ := obj["stream_options"].(map[string]any)
				if opts == nil {
					opts = map[string]any{}
				}
				if _, exists := opts["include_usage"]; !exists {
					opts["include_usage"] = true
					obj["stream_options"] = opts
					if patched, mErr := json.Marshal(obj); mErr == nil {
						out = patched
					}
				}
			}
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(out))
	r.ContentLength = int64(len(out))
	r.Header.Del("Content-Length")
	return int64(len(out))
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
	TotalTokens              int64 `json:"total_tokens"`
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	PromptTokens             int64 `json:"prompt_tokens"`
	CompletionTokens         int64 `json:"completion_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

type geminiUsageMetadata struct {
	TotalTokenCount      int64 `json:"totalTokenCount"`
	PromptTokenCount     int64 `json:"promptTokenCount"`
	CandidatesTokenCount int64 `json:"candidatesTokenCount"`
	ThoughtsTokenCount   int64 `json:"thoughtsTokenCount"`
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
	statusCode int
	respBytes  int64
	sseMode    bool
	lineBuf    []byte
	jsonBuf    []byte
	jsonLimit  bool
	maxTotal   int64
	maxInput   int64
	maxOutput  int64
}

func (w *usageTapResponseWriter) WriteHeader(code int) {
	w.statusCode = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *usageTapResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.respBytes += int64(n)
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
		out := env.UsageMetadata.CandidatesTokenCount + env.UsageMetadata.ThoughtsTokenCount
		if out > w.maxOutput {
			w.maxOutput = out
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
	in += u.CacheCreationInputTokens + u.CacheReadInputTokens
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
	candHash := sha256.Sum256([]byte(candidate))
	now := time.Now().UTC()
	p.mu.RLock()
	rec, ok := p.byToken[candHash]
	p.mu.RUnlock()
	if !ok || rec.Frozen {
		return TokenRecord{}, false
	}
	if len(rec.Token) != len(candidate) || subtle.ConstantTimeCompare([]byte(rec.Token), []byte(candidate)) != 1 {
		return TokenRecord{}, false
	}
	if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
		return TokenRecord{}, false
	}
	return rec, true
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
			"message": msg,
			"type":    "harness_cloud_proxy_error",
		},
	})
}
