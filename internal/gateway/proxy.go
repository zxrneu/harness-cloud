package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
)

// Proxy handles authenticated /u/{tenant}/... HTTP and WebSocket routing to per-tenant DSH instances.
type Proxy struct {
	auth              *auth.Authenticator
	manager           *orchestrator.Manager
	isPublicHTTPS     bool
	wakeHoldTimeoutNs atomic.Int64
}

// NewProxy constructs a path-prefix stripping multi-tenant reverse proxy.
func NewProxy(a *auth.Authenticator, m *orchestrator.Manager, isPublicHTTPS bool, wakeHoldTimeout time.Duration) *Proxy {
	if wakeHoldTimeout <= 0 {
		wakeHoldTimeout = 25 * time.Second
	}
	p := &Proxy{
		auth:          a,
		manager:       m,
		isPublicHTTPS: isPublicHTTPS,
	}
	p.wakeHoldTimeoutNs.Store(int64(wakeHoldTimeout))
	return p
}

// SetWakeHoldTimeout hot-updates the non-HTML cold-start wait timeout for subsequent requests.
func (p *Proxy) SetWakeHoldTimeout(d time.Duration) {
	if d > 0 {
		p.wakeHoldTimeoutNs.Store(int64(d))
	}
}

func (p *Proxy) wakeHoldTimeout() time.Duration {
	if v := p.wakeHoldTimeoutNs.Load(); v > 0 {
		return time.Duration(v)
	}
	return 25 * time.Second
}

// ServeRoot redirects authenticated users to /u/{tenant}/ and unauthenticated browsers to /auth/login.
func (p *Proxy) ServeRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	principal, err := p.auth.AuthenticateRequest(r)
	if err != nil {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/u/"+principal.TenantID+"/", http.StatusFound)
}

// ServeTenant routes /u/{tenant} and /u/{tenant}/* with strict tenant isolation, prefix stripping,
// Cookie Path rewriting, gateway secret injection, and bidirectional WebSocket tunneling.
func (p *Proxy) ServeTenant(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/u/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/u/")
	slash := strings.IndexByte(rest, '/')
	var tenantID, strippedPath string
	if slash < 0 {
		tenantID = rest
	} else {
		tenantID = rest[:slash]
		strippedPath = rest[slash:]
	}
	if err := auth.ValidateTenantID(tenantID); err != nil {
		http.Error(w, "invalid tenant path", http.StatusBadRequest)
		return
	}

	principal, err := p.auth.AuthenticateRequest(r)
	if err != nil {
		if wantsHTML(r) {
			http.Redirect(w, r, "/auth/login", http.StatusFound)
			return
		}
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if principal.TenantID != tenantID {
		http.Error(w, "forbidden: tenant mismatch", http.StatusForbidden)
		return
	}

	// Bare mount /u/<tenant> MUST redirect to /u/<tenant>/ so <base href="./"> anchors cleanly.
	if slash < 0 {
		target := "/u/" + tenantID + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	// Block external browser access to the internal orchestrator status probe route.
	if strippedPath == orchestrator.GuestStatusPath {
		http.NotFound(w, r)
		return
	}

	if isWebSocketUpgrade(r) {
		if r.Method != http.MethodGet {
			http.Error(w, "websocket upgrade requires GET", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-origin websocket rejected", http.StatusForbidden)
			return
		}
	}

	inst, running := p.manager.GetRunning(tenantID)
	if !running {
		// Top-level HTML navigation gets an instant waking screen while boot starts asynchronously.
		if (strippedPath == "/" || strippedPath == "/index.html") && wantsHTML(r) {
			go func() {
				_, _ = p.manager.EnsureRunning(context.Background(), tenantID)
			}()
			serveWakingPage(w, tenantID)
			return
		}
		holdCtx, cancel := context.WithTimeout(r.Context(), p.wakeHoldTimeout())
		defer cancel()
		var bootErr error
		inst, bootErr = p.manager.EnsureRunning(holdCtx, tenantID)
		if bootErr != nil {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "instance waking; retry shortly: "+bootErr.Error(), http.StatusServiceUnavailable)
			return
		}
	}

	if isWebSocketUpgrade(r) {
		p.proxyWebSocket(w, r, tenantID, strippedPath, inst)
		return
	}
	p.proxyHTTP(w, r, tenantID, strippedPath, inst)
}

func (p *Proxy) proxyHTTP(w http.ResponseWriter, r *http.Request, tenantID, strippedPath string, inst *orchestrator.ActiveInstance) {
	targetURL, err := url.Parse(inst.Handle.Endpoint)
	if err != nil {
		http.Error(w, "invalid upstream endpoint", http.StatusBadGateway)
		return
	}
	prefix := "/u/" + tenantID + "/"
	rp := &httputil.ReverseProxy{
		Transport:     inst.Handle.Transport,
		FlushInterval: -1,
		Director: func(out *http.Request) {
			out.URL.Scheme = targetURL.Scheme
			out.URL.Host = targetURL.Host
			out.URL.Path = strippedPath
			out.URL.RawPath = ""
			out.URL.RawQuery = r.URL.RawQuery
			// Preserve browser-facing Host so DSH Connection trustedHosts validation passes.
			out.Host = r.Host
			prepareUpstreamHeaders(out.Header, inst.GatewaySecret)
		},
		ModifyResponse: func(resp *http.Response) error {
			p.manager.TouchTraffic(tenantID)
			rewriteSetCookies(resp.Header, prefix, p.isPublicHTTPS)
			rewriteLocationHeader(resp.Header, prefix)
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, proxyErr error) {
			if !errors.Is(proxyErr, context.Canceled) && req.Context().Err() == nil {
				go p.manager.EvictIfUnhealthy(tenantID, inst)
			}
			http.Error(rw, "upstream instance unavailable", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func (p *Proxy) proxyWebSocket(w http.ResponseWriter, r *http.Request, tenantID, strippedPath string, inst *orchestrator.ActiveInstance) {
	upstreamConn, err := inst.Handle.DialRaw(r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			go p.manager.EvictIfUnhealthy(tenantID, inst)
		}
		http.Error(w, "upstream websocket dial failed", http.StatusBadGateway)
		return
	}
	defer upstreamConn.Close()
	p.manager.TouchTraffic(tenantID)

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, clientBuf, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	outReq := r.Clone(r.Context())
	outReq.URL.Path = strippedPath
	outReq.URL.RawPath = ""
	outReq.RequestURI = ""
	outReq.Host = r.Host
	// Never read from r.Body after Hijack(); WebSocket handshakes are bodyless GET requests.
	outReq.Body = nil
	outReq.ContentLength = 0
	outReq.TransferEncoding = nil
	outReq.Header.Del("Content-Length")
	outReq.Header.Del("Transfer-Encoding")
	prepareUpstreamHeaders(outReq.Header, inst.GatewaySecret)

	if err := outReq.Write(upstreamConn); err != nil {
		return
	}

	// Flush any buffered bytes from the client before bidirectional streaming.
	if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
		if _, err := io.CopyN(upstreamConn, clientBuf.Reader, int64(clientBuf.Reader.Buffered())); err != nil {
			return
		}
	}

	done := make(chan struct{}, 2)
	go func() {
		copyWithTouch(upstreamConn, clientConn, func() { p.manager.TouchTraffic(tenantID) })
		done <- struct{}{}
	}()
	go func() {
		copyWithTouch(clientConn, upstreamConn, func() { p.manager.TouchTraffic(tenantID) })
		done <- struct{}{}
	}()
	<-done
}

func copyWithTouch(dst io.Writer, src io.Reader, touch func()) {
	buf := make([]byte, 32*1024)
	lastTouch := time.Time{}
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return
			}
			if time.Since(lastTouch) >= 5*time.Second {
				touch()
				lastTouch = time.Now()
			}
		}
		if err != nil {
			return
		}
	}
}

// prepareUpstreamHeaders removes spoofed x-dsh-cloud-* headers and outer gateway credentials
// (Authorization and platform session cookies) before injecting the per-boot gateway secret.
func prepareUpstreamHeaders(h http.Header, gatewaySecret string) {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-dsh-cloud-") {
			h.Del(k)
		}
	}
	h.Del("Authorization")
	stripCloudCookies(h)
	h.Set(orchestrator.GatewaySecretHeader, gatewaySecret)
}

func stripCloudCookies(h http.Header) {
	rawCookies := h.Values("Cookie")
	if len(rawCookies) == 0 {
		return
	}
	h.Del("Cookie")
	kept := make([]string, 0, len(rawCookies))
	for _, headerVal := range rawCookies {
		for _, part := range strings.Split(headerVal, ";") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			name, _, _ := strings.Cut(trimmed, "=")
			name = strings.TrimSpace(name)
			if name == auth.SessionCookieName || name == auth.AdminCookieName {
				continue
			}
			kept = append(kept, trimmed)
		}
	}
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

// rewriteLocationHeader scopes root-relative upstream redirects inside /u/<tenant>/.
func rewriteLocationHeader(h http.Header, tenantPrefix string) {
	loc := strings.TrimSpace(h.Get("Location"))
	if loc == "" || !strings.HasPrefix(loc, "/") || strings.HasPrefix(loc, "//") {
		return
	}
	trimmedPrefix := strings.TrimRight(tenantPrefix, "/")
	if loc == trimmedPrefix || strings.HasPrefix(loc, tenantPrefix) {
		return
	}
	h.Set("Location", trimmedPrefix+loc)
}

// rewriteSetCookies drops platform session cookies, strips Domain attributes (preventing subdomain
// cookie tossing), scopes Path to /u/<tenant>/, and enforces Secure on HTTPS.
func rewriteSetCookies(h http.Header, tenantPrefix string, secure bool) {
	raw := h.Values("Set-Cookie")
	if len(raw) == 0 {
		return
	}
	h.Del("Set-Cookie")
	for _, entry := range raw {
		parts := strings.Split(entry, ";")
		if len(parts) == 0 {
			continue
		}
		cookieName, _, _ := strings.Cut(strings.TrimSpace(parts[0]), "=")
		cookieName = strings.TrimSpace(cookieName)
		if cookieName == "" || cookieName == auth.SessionCookieName || cookieName == auth.AdminCookieName {
			continue
		}
		filtered := make([]string, 0, len(parts)+2)
		filtered = append(filtered, parts[0])
		hasPath := false
		hasSecure := false
		for i := 1; i < len(parts); i++ {
			trimmed := strings.TrimSpace(parts[i])
			lower := strings.ToLower(trimmed)
			if strings.HasPrefix(lower, "domain=") {
				continue
			}
			if strings.HasPrefix(lower, "path=") {
				if !hasPath {
					filtered = append(filtered, " Path="+tenantPrefix)
					hasPath = true
				}
				continue
			}
			if lower == "secure" {
				hasSecure = true
			}
			filtered = append(filtered, parts[i])
		}
		if !hasPath {
			filtered = append(filtered, " Path="+tenantPrefix)
		}
		if secure && !hasSecure {
			filtered = append(filtered, " Secure")
		}
		h.Add("Set-Cookie", strings.Join(filtered, ";"))
	}
}

func wantsHTML(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}
