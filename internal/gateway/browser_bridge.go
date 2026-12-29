package gateway

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// BrowserBridgeWSPath is the exact tenant-relative pathname for Chrome extension WebSocket connections.
	BrowserBridgeWSPath = "/_browser_bridge/ws"
	// BrowserBridgeTransferPrefix is the tenant-relative prefix for single-use HTTPS file transfer tickets.
	BrowserBridgeTransferPrefix = "/_browser_bridge/transfer/"

	browserBridgeSubprotocol      = "dsh-browser-bridge.v1"
	browserBridgeAuthSubprotoPref = "dsh-bridge-auth."
	browserBridgeTokenHeader      = "X-DSH-Bridge-Token"
	browserBridgeTicketHeader     = "X-DSH-Bridge-Ticket"
	browserBridgeMaxTransferBytes = 100 << 20 // 100 MiB hard cap
)

var (
	browserBridgeTokenRe   = regexp.MustCompile(`^dshbb_v1_[A-Za-z0-9_-]{32,128}$`)
	browserBridgeTicketRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	browserBridgeExtOrigRe = regexp.MustCompile(`^(?:chrome-extension|moz-extension)://[A-Za-z0-9_-]{8,128}$`)
)

func isBrowserBridgeRoute(cleanPath string, wsUpgrade bool) bool {
	if cleanPath == BrowserBridgeWSPath && wsUpgrade {
		return true
	}
	if strings.HasPrefix(cleanPath, BrowserBridgeTransferPrefix) && !wsUpgrade {
		return true
	}
	return false
}

// isAllowedBrowserBridgeOrigin permits Chrome/Firefox extension origins or exact same-origin requests,
// rejecting malformed origins (userinfo/path/query), HTTP downgrades on HTTPS gateways, and third-party web origins.
// When allowMissingOrigin is true (used ONLY for custom-header authenticated transfer routes such as
// chrome.downloads.download), an absent Origin is accepted unless Sec-Fetch-Site is cross-site.
func (p *Proxy) isAllowedBrowserBridgeOrigin(r *http.Request, allowMissingOrigin bool) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return allowMissingOrigin
	}
	if browserBridgeExtOrigRe.MatchString(origin) {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return false
	}
	if p.isPublicHTTPS && parsed.Scheme != "https" {
		return false
	}
	return strings.EqualFold(parsed.Host, strings.TrimSpace(r.Host))
}

func hasValidBrowserBridgeSubprotocols(headerVals []string) bool {
	hasVersion := false
	authCount := 0
	authValid := false
	for _, h := range headerVals {
		for _, part := range strings.Split(h, ",") {
			item := strings.TrimSpace(part)
			if item == "" {
				continue
			}
			if item == browserBridgeSubprotocol {
				hasVersion = true
			} else if strings.HasPrefix(item, browserBridgeAuthSubprotoPref) {
				authCount++
				candidate := strings.TrimPrefix(item, browserBridgeAuthSubprotoPref)
				if browserBridgeTokenRe.MatchString(candidate) {
					authValid = true
				}
			}
		}
	}
	return hasVersion && authCount == 1 && authValid
}

// sanitizeBrowserBridgeUpstreamHeaders strips cookies, authorization headers, and any spoofed
// X-DSH-Cloud-* headers WITHOUT injecting the privileged X-DSH-Cloud-Gateway-Secret.
func sanitizeBrowserBridgeUpstreamHeaders(h http.Header) {
	h.Del("Cookie")
	h.Del("Authorization")
	h.Del("X-Forwarded-User")
	h.Del("X-Forwarded-Email")
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-dsh-cloud-") {
			h.Del(k)
		}
	}
}

// serveBrowserBridge handles the unauthenticated-at-gateway (token-authenticated-by-guest)
// Chrome extension bridge endpoints under /u/{tenant}/_browser_bridge/{ws,transfer/*}.
// Guarantees:
// - Never wakes a stopped/sleeping tenant container (returns 503 Retry-After: 5)
// - Never injects X-DSH-Cloud-Gateway-Secret or forwards browser cookies
// - Rejects non-extension cross-origin requests (403), malformed tokens (401), and abusive bursts (429)
func (p *Proxy) serveBrowserBridge(w http.ResponseWriter, r *http.Request, tenantID, cleanPath, forwardPath string, wsUpgrade bool) {
	w.Header().Set("Cache-Control", "no-store")

	// WS upgrades MUST present a valid extension or same-origin Origin; transfer routes authenticated
	// by two custom headers (X-DSH-Bridge-Token + single-use X-DSH-Bridge-Ticket) permit absent Origin
	// so chrome.downloads.download fallback works natively in Chrome.
	if !p.isAllowedBrowserBridgeOrigin(r, !wsUpgrade) {
		http.Error(w, "browser bridge origin rejected", http.StatusForbidden)
		return
	}

	if wsUpgrade {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "websocket upgrade requires GET", http.StatusMethodNotAllowed)
			return
		}
		if !hasValidBrowserBridgeSubprotocols(r.Header.Values("Sec-WebSocket-Protocol")) {
			http.Error(w, "invalid browser bridge subprotocol or token format", http.StatusUnauthorized)
			return
		}
	} else {
		if r.Method != http.MethodGet && r.Method != http.MethodPut {
			w.Header().Set("Allow", "GET, PUT")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		transferID := strings.TrimPrefix(cleanPath, BrowserBridgeTransferPrefix)
		if !browserBridgeTicketRe.MatchString(transferID) {
			http.Error(w, "invalid transfer id", http.StatusBadRequest)
			return
		}
		tok := strings.TrimSpace(r.Header.Get(browserBridgeTokenHeader))
		ticket := strings.TrimSpace(r.Header.Get(browserBridgeTicketHeader))
		if !browserBridgeTokenRe.MatchString(tok) || !browserBridgeTicketRe.MatchString(ticket) {
			http.Error(w, "invalid browser bridge transfer credentials", http.StatusUnauthorized)
			return
		}
	}

	if p.bridgeLimiter != nil {
		key := p.auth.ClientIP(r) + "|" + tenantID
		if allowed, retryAfter := p.bridgeLimiter.Allow(key); !allowed {
			secs := int(retryAfter.Seconds())
			if secs < 1 {
				secs = 5
			}
			w.Header().Set("Retry-After", fmt.Sprintf("%d", secs))
			http.Error(w, "browser bridge rate limit exceeded", http.StatusTooManyRequests)
			return
		}
	}

	// Strictly preserve scale-to-zero: never wake a stopped instance on extension bridge traffic.
	inst, running := p.manager.GetRunning(tenantID)
	if !running {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "instance stopped; wake tenant workspace before connecting browser bridge", http.StatusServiceUnavailable)
		return
	}

	if wsUpgrade {
		p.proxyBrowserBridgeWS(w, r, tenantID, forwardPath, inst)
		return
	}
	p.proxyBrowserBridgeTransfer(w, r, tenantID, forwardPath, inst)
}

func (p *Proxy) proxyBrowserBridgeWS(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	strippedPath string,
	inst *orchestrator.ActiveInstance,
) {
	upstreamConn, err := inst.Handle.DialRaw(r.Context())
	if err != nil {
		http.Error(w, "upstream websocket dial failed", http.StatusBadGateway)
		return
	}
	defer upstreamConn.Close()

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
	if inst.Handle.UpstreamHost != "" {
		outReq.Host = inst.Handle.UpstreamHost
	} else {
		outReq.Host = r.Host
	}
	outReq.Body = nil
	outReq.ContentLength = 0
	outReq.TransferEncoding = nil
	outReq.Header.Del("Content-Length")
	outReq.Header.Del("Transfer-Encoding")
	sanitizeBrowserBridgeUpstreamHeaders(outReq.Header)

	_ = upstreamConn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := outReq.Write(upstreamConn); err != nil {
		return
	}

	upReader := bufio.NewReader(upstreamConn)
	resp, err := http.ReadResponse(upReader, outReq)
	if err != nil {
		return
	}
	_ = upstreamConn.SetDeadline(time.Time{})

	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		_ = resp.Write(clientConn)
		return
	}
	if _, err := fmt.Fprintf(clientConn, "HTTP/%d.%d %s\r\n", resp.ProtoMajor, resp.ProtoMinor, resp.Status); err != nil {
		return
	}
	if err := resp.Header.Write(clientConn); err != nil {
		return
	}
	if _, err := io.WriteString(clientConn, "\r\n"); err != nil {
		return
	}

	clientTracker := newWSFrameActivityTracker(false)
	upstreamTracker := newWSFrameActivityTracker(false)

	if upReader.Buffered() > 0 {
		buffered := make([]byte, upReader.Buffered())
		if _, err := io.ReadFull(upReader, buffered); err != nil {
			return
		}
		if upstreamTracker.feed(buffered) {
			p.manager.TouchTrafficForAgent(tenantID, store.AgentDSH)
		}
		if _, err := clientConn.Write(buffered); err != nil {
			return
		}
	}
	if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
		buffered := make([]byte, clientBuf.Reader.Buffered())
		if _, err := io.ReadFull(clientBuf.Reader, buffered); err != nil {
			return
		}
		if clientTracker.feed(buffered) {
			p.manager.TouchTrafficForAgent(tenantID, store.AgentDSH)
		}
		if _, err := upstreamConn.Write(buffered); err != nil {
			return
		}
	}

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-r.Context().Done():
			_ = clientConn.Close()
			_ = upstreamConn.Close()
		case <-stopWatch:
		}
	}()

	done := make(chan struct{}, 2)
	go func() {
		copyWSWithTouch(upstreamConn, clientConn, clientTracker, func() { p.manager.TouchTrafficForAgent(tenantID, store.AgentDSH) })
		done <- struct{}{}
	}()
	go func() {
		copyWSWithTouch(clientConn, upstreamConn, upstreamTracker, func() { p.manager.TouchTrafficForAgent(tenantID, store.AgentDSH) })
		done <- struct{}{}
	}()
	<-done
	_ = clientConn.Close()
	_ = upstreamConn.Close()
	<-done
}

func (p *Proxy) proxyBrowserBridgeTransfer(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	strippedPath string,
	inst *orchestrator.ActiveInstance,
) {
	targetURL, err := url.Parse(inst.Handle.Endpoint)
	if err != nil {
		http.Error(w, "invalid upstream endpoint", http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodPut && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, browserBridgeMaxTransferBytes)
	}
	rp := &httputil.ReverseProxy{
		Transport:     inst.Handle.Transport,
		FlushInterval: -1,
		Director: func(out *http.Request) {
			out.URL.Scheme = targetURL.Scheme
			out.URL.Host = targetURL.Host
			out.URL.Path = strippedPath
			out.URL.RawPath = ""
			out.URL.RawQuery = r.URL.RawQuery
			if inst.Handle.UpstreamHost != "" {
				out.Host = inst.Handle.UpstreamHost
			} else {
				out.Host = r.Host
			}
			sanitizeBrowserBridgeUpstreamHeaders(out.Header)
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(rw, "upstream transfer proxy failed", http.StatusBadGateway)
		},
	}
	p.manager.TouchTrafficForAgent(tenantID, store.AgentDSH)
	rp.ServeHTTP(w, r)
}
