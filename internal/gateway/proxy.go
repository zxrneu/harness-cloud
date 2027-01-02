package gateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const (
	// WorkspaceCookieName stores the active root-path workspace selection (dsh | pi-web | pi-roam | superagent).
	WorkspaceCookieName = "dsh_cloud_workspace"
	// PiUIHeader tells pi-guest-shim which inner Pi web UI (pi-web | pi-roam) should handle the request.
	PiUIHeader = "x-dsh-cloud-pi-ui"
	// CloudActorHeader carries the gateway-asserted logged-in username to @deepseek-ai/dsh-cloud-guest.
	CloudActorHeader = "x-dsh-cloud-actor"
	// CloudRoleHeader carries the gateway-asserted access tier ("owner" | "collaborator-view" | "collaborator-write").
	CloudRoleHeader = "x-dsh-cloud-role"
)

// Proxy handles authenticated /u/{tenant}/..., /s/{tenant}/..., /w/{workspace}, /r/{tenant}/..., /webhooks/superagent/..., preview subdomains, and root-mounted Pi HTTP and WebSocket routing.
type Proxy struct {
	auth                  *auth.Authenticator
	manager               *orchestrator.Manager
	isPublicHTTPS         bool
	wakeHoldTimeoutNs     atomic.Int64
	workspaceShellEnabled atomic.Bool
	guestWakeLimiter      *guestWakeLimiter
	bridgeLimiter         *auth.RateLimiter
	webhookLimiter        *auth.RateLimiter

	webhookDedupMu sync.Mutex
	webhookDedup   map[string]time.Time

	previewMu           sync.Mutex
	previewTickets      map[[32]byte]previewTicket
	previewShareTouched map[string]time.Time
}

// NewProxy constructs a multi-tenant, multi-workspace reverse proxy.
func NewProxy(a *auth.Authenticator, m *orchestrator.Manager, isPublicHTTPS bool, wakeHoldTimeout time.Duration) *Proxy {
	if wakeHoldTimeout <= 0 {
		wakeHoldTimeout = 25 * time.Second
	}
	p := &Proxy{
		auth:                a,
		manager:             m,
		isPublicHTTPS:       isPublicHTTPS,
		guestWakeLimiter:    newGuestWakeLimiter(guestWakeWindow, guestWakeLimit),
		bridgeLimiter:       auth.NewRateLimiter(60, time.Minute, 4096),
		webhookLimiter:      auth.NewRateLimiter(60, time.Minute, 4096),
		webhookDedup:        make(map[string]time.Time),
		previewTickets:      make(map[[32]byte]previewTicket),
		previewShareTouched: make(map[string]time.Time),
	}
	p.wakeHoldTimeoutNs.Store(int64(wakeHoldTimeout))
	p.workspaceShellEnabled.Store(true)
	return p
}

// SetWorkspaceShellEnabled hot-updates whether top-level tenant HTML responses receive the cloud workspace shell script.
func (p *Proxy) SetWorkspaceShellEnabled(enabled bool) {
	p.workspaceShellEnabled.Store(enabled)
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

	// Canonicalize strippedPath (resolving percent-decoded "." and ".." segments) before matching
	// internal routes, passive background polls, shell injection eligibility, or forwarding upstream.
	cleanPath := path.Clean("/" + strippedPath)
	forwardPath := cleanPath
	if forwardPath != "/" && strings.HasSuffix(strippedPath, "/") {
		forwardPath += "/"
	}

	// WebSocket upgrades hijack the raw TCP connection and discard w.Header(), so never slide
	// session expiry on WS handshakes (otherwise SQLite expires_at advances while the browser cookie does not).
	// Passive background polls (e.g. experimental-inspector bootstrap retries from an idle tab)
	// also skip session sliding so idle background tabs do not churn session state.
	wsUpgrade := isWebSocketUpgrade(r)
	if slash >= 0 && isBrowserBridgeRoute(cleanPath, wsUpgrade) {
		p.serveBrowserBridge(w, r, tenantID, cleanPath, forwardPath, wsUpgrade)
		return
	}
	if slash >= 0 && p.tryServePathFallbackPreview(w, r, tenantID, forwardPath, wsUpgrade) {
		return
	}
	passivePoll := !wsUpgrade && slash >= 0 && isPassiveBackgroundPoll(r, cleanPath)
	var (
		principal auth.Principal
		err       error
	)
	if wsUpgrade || passivePoll {
		principal, err = p.auth.AuthenticateRequest(r)
	} else {
		principal, err = p.auth.AuthenticateRequestAndRenew(w, r)
	}
	if err != nil {
		if wantsHTML(r) {
			loginTarget := "/auth/login"
			if next := auth.SanitizeNextURL(r.URL.RequestURI()); next != "" {
				loginTarget += "?next=" + url.QueryEscape(next)
			}
			http.Redirect(w, r, loginTarget, http.StatusFound)
			return
		}
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if principal.TenantID != tenantID {
		http.Error(w, "forbidden: tenant mismatch", http.StatusForbidden)
		return
	}
	if principal.MustChangePassword {
		if wantsHTML(r) {
			http.Redirect(w, r, "/account?forcePasswordChange=1", http.StatusFound)
			return
		}
		http.Error(w, "password change required", http.StatusForbidden)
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

	// Block external browser access to internal orchestrator routes (including dot-segment traversal).
	if cleanPath == orchestrator.GuestStatusPath || cleanPath == "/_dsh_cloud" || strings.HasPrefix(cleanPath, "/_dsh_cloud/") {
		http.NotFound(w, r)
		return
	}

	if wsUpgrade {
		if r.Method != http.MethodGet {
			http.Error(w, "websocket upgrade requires GET", http.StatusMethodNotAllowed)
			return
		}
		if auth.IsCrossSiteRequest(r) {
			http.Error(w, "cross-origin websocket rejected", http.StatusForbidden)
			return
		}
	} else if principal.AuthViaCookie && isUnsafeBrowserCrossOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}

	inst, running := p.manager.GetRunning(tenantID)
	if !running {
		// Background browser tabs run automatic WebSocket reconnect loops and passive polling
		// endpoints (such as experimental-inspector bootstrap retries) even after an instance is
		// idle-reaped; never wake a stopped instance on those so scale-to-zero stays effective.
		// HEAD probes on stopped instances also return 503 without triggering a cold start or body.
		// Any HTML page navigation or interactive HTTP API call will wake the instance.
		if wsUpgrade || passivePoll || r.Method == http.MethodHead {
			w.Header().Set("Retry-After", "5")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "instance stopped; reload or send an HTTP request to wake", http.StatusServiceUnavailable)
			return
		}
		// Top-level HTML GET navigation gets an instant waking screen while boot starts asynchronously.
		if r.Method == http.MethodGet && (cleanPath == "/" || cleanPath == "/index.html") && wantsHTML(r) {
			p.manager.StartWakeAsync(tenantID)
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

	if wsUpgrade {
		p.proxyWebSocket(w, r, tenantID, store.AgentDSH, store.WorkspaceDSH, forwardPath, inst, false)
		return
	}
	p.proxyHTTP(w, r, tenantID, store.AgentDSH, store.WorkspaceDSH, forwardPath, inst, !passivePoll, false)
}

func (p *Proxy) proxyHTTP(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agentType store.AgentType,
	workspaceKind store.WorkspaceKind,
	strippedPath string,
	inst *orchestrator.ActiveInstance,
	touchTraffic bool,
	preserveAuth bool,
) {
	p.proxyHTTPWithShell(w, r, tenantID, agentType, workspaceKind, strippedPath, inst, touchTraffic, preserveAuth, tenantID, "")
}

func (p *Proxy) proxyHTTPWithShell(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agentType store.AgentType,
	workspaceKind store.WorkspaceKind,
	strippedPath string,
	inst *orchestrator.ActiveInstance,
	touchTraffic bool,
	preserveAuth bool,
	shellTenant string,
	collabTarget string,
) {
	p.proxyHTTPWithIdentity(w, r, tenantID, agentType, workspaceKind, strippedPath, inst, touchTraffic, preserveAuth, shellTenant, collabTarget, "", "")
}

func (p *Proxy) proxyHTTPWithIdentity(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agentType store.AgentType,
	workspaceKind store.WorkspaceKind,
	strippedPath string,
	inst *orchestrator.ActiveInstance,
	touchTraffic bool,
	preserveAuth bool,
	shellTenant string,
	collabTarget string,
	cloudActor string,
	cloudRole string,
) {
	targetURL, err := url.Parse(inst.Handle.Endpoint)
	if err != nil {
		http.Error(w, "invalid upstream endpoint", http.StatusBadGateway)
		return
	}
	// When forwarding through an intermediate hostname-routed proxy (e.g. CubeProxy) that requires
	// rewriting Host/Origin, enforce the browser same-origin fence at the outer gateway edge first.
	if inst.Handle.UpstreamHost != "" && r.Header.Get("Origin") != "" && auth.IsCrossSiteRequest(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	prefix := "/"
	switch agentType {
	case store.AgentDSH:
		prefix = "/u/" + tenantID + "/"
	case store.AgentSuperAgent:
		prefix = "/s/" + tenantID + "/"
	}
	injectShell := p.workspaceShellEnabled.Load() && shellTenant != "" && shouldAttemptShellInjection(r, strippedPath)
	injectCryptoPolyfill := !p.isPublicHTTPS && workspaceKind == store.WorkspacePiRoam && shouldAttemptCryptoPolyfill(r, strippedPath)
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
				if out.Header.Get("Origin") != "" {
					scheme := targetURL.Scheme
					if scheme == "" {
						scheme = "http"
					}
					out.Header.Set("Origin", scheme+"://"+inst.Handle.UpstreamHost)
				}
			} else if agentType == store.AgentSuperAgent && (strippedPath == "/orchestrator/api" || strings.HasPrefix(strippedPath, "/orchestrator/api/")) {
				// dsh-superagent's management API enforces Host == 127.0.0.1:<guestPort> and matching Origin.
				// Outer gateway authentication + cross-origin checks already ran in ServeSuperAgent.
				port := ""
				if inst.Handle.GuestPort > 0 {
					port = strconv.Itoa(inst.Handle.GuestPort)
				} else if p := targetURL.Port(); p != "" {
					port = p
				} else {
					port = "3080"
				}
				loopbackHost := "127.0.0.1:" + port
				out.Host = loopbackHost
				if out.Header.Get("Origin") != "" {
					out.Header.Set("Origin", "http://"+loopbackHost)
				}
			} else {
				// Preserve browser-facing Host so DSH Connection trustedHosts & Pi Web Host/Origin validation pass.
				out.Host = r.Host
			}
			prepareUpstreamHeaders(out.Header, inst.GatewaySecret, preserveAuth)
			if cloudActor != "" {
				out.Header.Set(CloudActorHeader, cloudActor)
			}
			if cloudRole != "" {
				out.Header.Set(CloudRoleHeader, cloudRole)
			}
			if agentType == store.AgentPi {
				out.Header.Set(PiUIHeader, string(workspaceKind))
				if p.isPublicHTTPS {
					out.Header.Set("X-Forwarded-Proto", "https")
				} else {
					out.Header.Set("X-Forwarded-Proto", "http")
				}
			}
			if injectShell || injectCryptoPolyfill {
				out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if touchTraffic {
				p.manager.TouchTrafficForAgent(tenantID, agentType)
			}
			rewriteSetCookies(resp.Header, prefix, p.isPublicHTTPS)
			if agentType == store.AgentDSH || agentType == store.AgentSuperAgent {
				rewriteLocationHeader(resp.Header, prefix)
			}
			if injectShell || injectCryptoPolyfill {
				if err := maybeInjectWorkspaceHTMLWithCollab(resp, shellTenant, workspaceKind, injectShell, injectCryptoPolyfill, collabTarget); err != nil {
					return err
				}
			}
			if touchTraffic {
				wrapStreamingBodyTouch(resp, func() { p.manager.TouchTrafficForAgent(tenantID, agentType) })
			}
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

func (p *Proxy) proxyWebSocket(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agentType store.AgentType,
	workspaceKind store.WorkspaceKind,
	strippedPath string,
	inst *orchestrator.ActiveInstance,
	preserveAuth bool,
) {
	p.proxyWebSocketWithIdentity(w, r, tenantID, agentType, workspaceKind, strippedPath, inst, preserveAuth, "", "")
}

func (p *Proxy) proxyWebSocketWithIdentity(
	w http.ResponseWriter,
	r *http.Request,
	tenantID string,
	agentType store.AgentType,
	workspaceKind store.WorkspaceKind,
	strippedPath string,
	inst *orchestrator.ActiveInstance,
	preserveAuth bool,
	cloudActor string,
	cloudRole string,
) {
	upstreamConn, err := inst.Handle.DialRaw(r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			go p.manager.EvictIfUnhealthy(tenantID, inst)
		}
		http.Error(w, "upstream websocket dial failed", http.StatusBadGateway)
		return
	}
	defer upstreamConn.Close()
	p.manager.TouchTrafficForAgent(tenantID, agentType)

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

	prefix := "/"
	switch agentType {
	case store.AgentDSH:
		prefix = "/u/" + tenantID + "/"
	case store.AgentSuperAgent:
		prefix = "/s/" + tenantID + "/"
	}

	outReq := r.Clone(r.Context())
	outReq.URL.Path = strippedPath
	outReq.URL.RawPath = ""
	outReq.RequestURI = ""
	if inst.Handle.UpstreamHost != "" {
		outReq.Host = inst.Handle.UpstreamHost
		if outReq.Header.Get("Origin") != "" {
			scheme := "http"
			if parsed, parseErr := url.Parse(inst.Handle.Endpoint); parseErr == nil && parsed.Scheme != "" {
				scheme = parsed.Scheme
			}
			outReq.Header.Set("Origin", scheme+"://"+inst.Handle.UpstreamHost)
		}
	} else {
		outReq.Host = r.Host
	}
	// Never read from r.Body after Hijack(); WebSocket handshakes are bodyless GET requests.
	outReq.Body = nil
	outReq.ContentLength = 0
	outReq.TransferEncoding = nil
	outReq.Header.Del("Content-Length")
	outReq.Header.Del("Transfer-Encoding")
	prepareUpstreamHeaders(outReq.Header, inst.GatewaySecret, preserveAuth)
	if cloudActor != "" {
		outReq.Header.Set(CloudActorHeader, cloudActor)
	}
	if cloudRole != "" {
		outReq.Header.Set(CloudRoleHeader, cloudRole)
	}
	if agentType == store.AgentPi {
		outReq.Header.Set(PiUIHeader, string(workspaceKind))
		if p.isPublicHTTPS {
			outReq.Header.Set("X-Forwarded-Proto", "https")
		} else {
			outReq.Header.Set("X-Forwarded-Proto", "http")
		}
	}

	// Bound the WebSocket upgrade handshake so a stalled upstream cannot leak handler goroutines.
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

	// Enforce identical Set-Cookie isolation on WebSocket 101 handshakes as HTTP responses.
	rewriteSetCookies(resp.Header, prefix, p.isPublicHTTPS)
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

	// http.ReadResponse above already consumed the 101 Switching Protocols response headers,
	// so both directions start directly on raw RFC 6455 WebSocket frames.
	clientTracker := newWSFrameActivityTracker(false)
	upstreamTracker := newWSFrameActivityTracker(false)

	// Flush any server WebSocket frames already buffered behind the 101 response headers.
	if upReader.Buffered() > 0 {
		buffered := make([]byte, upReader.Buffered())
		if _, err := io.ReadFull(upReader, buffered); err != nil {
			return
		}
		if upstreamTracker.feed(buffered) {
			p.manager.TouchTrafficForAgent(tenantID, agentType)
		}
		if _, err := clientConn.Write(buffered); err != nil {
			return
		}
	}

	// Flush any buffered bytes from the client before bidirectional streaming.
	if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
		buffered := make([]byte, clientBuf.Reader.Buffered())
		if _, err := io.ReadFull(clientBuf.Reader, buffered); err != nil {
			return
		}
		if clientTracker.feed(buffered) {
			p.manager.TouchTrafficForAgent(tenantID, agentType)
		}
		if _, err := upstreamConn.Write(buffered); err != nil {
			return
		}
	}

	// Close both sockets promptly if the server context cancels during graceful shutdown.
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
		copyWSWithTouch(upstreamConn, clientConn, clientTracker, func() { p.manager.TouchTrafficForAgent(tenantID, agentType) })
		done <- struct{}{}
	}()
	go func() {
		copyWSWithTouch(clientConn, upstreamConn, upstreamTracker, func() { p.manager.TouchTrafficForAgent(tenantID, agentType) })
		done <- struct{}{}
	}()
	<-done
}

var streamTouchInterval = 5 * time.Second

func copyWSWithTouch(dst io.Writer, src io.Reader, tracker *wsFrameActivityTracker, touch func()) {
	buf := make([]byte, 32*1024)
	lastTouch := time.Time{}
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return
			}
			if tracker.feed(buf[:n]) && time.Since(lastTouch) >= streamTouchInterval {
				touch()
				lastTouch = time.Now()
			}
		}
		if err != nil {
			return
		}
	}
}

func wrapStreamingBodyTouch(resp *http.Response, touch func()) {
	if resp == nil || resp.Body == nil || touch == nil {
		return
	}
	isSSE := strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), "text/event-stream")
	if !isSSE && resp.ContentLength >= 0 {
		return
	}
	resp.Body = &httpStreamTouchReader{
		rc:          resp.Body,
		isSSE:       isSSE,
		atLineStart: true,
		touch:       touch,
	}
}

// httpStreamTouchReader refreshes tenant activity while long-lived streaming HTTP/SSE
// responses emit real payload data, while ignoring SSE comment keepalives (": ping\n\n")
// so idle browser tabs do not defeat scale-to-zero.
type httpStreamTouchReader struct {
	rc            io.ReadCloser
	isSSE         bool
	atLineStart   bool
	inCommentLine bool
	lastTouch     time.Time
	touch         func()
}

func (r *httpStreamTouchReader) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 && r.recordActivity(p[:n]) && time.Since(r.lastTouch) >= streamTouchInterval {
		r.touch()
		r.lastTouch = time.Now()
	}
	return n, err
}

func (r *httpStreamTouchReader) Close() error {
	return r.rc.Close()
}

func (r *httpStreamTouchReader) recordActivity(data []byte) bool {
	if !r.isSSE {
		return len(data) > 0
	}
	activity := false
	for _, b := range data {
		if b == '\r' || b == '\n' {
			r.atLineStart = true
			r.inCommentLine = false
			continue
		}
		if r.atLineStart {
			r.atLineStart = false
			if b == ':' {
				r.inCommentLine = true
				continue
			}
			r.inCommentLine = false
			activity = true
			continue
		}
		if !r.inCommentLine {
			activity = true
		}
	}
	return activity
}

type wsParseState uint8

const (
	wsStateHTTPHeader wsParseState = iota
	wsStateByte0
	wsStateByte1
	wsStateExtLen
	wsStateMask
	wsStatePayload
	wsStateDisabled
)

// wsFrameActivityTracker passively parses RFC 6455 frame headers on a raw TCP WebSocket
// tunnel to distinguish real data frames (text/binary/continuation, opcode < 0x8) from
// transport keepalive control frames (close 0x8, ping 0x9, pong 0xA). It never mutates the
// stream and ignores Ping/Pong heartbeats so idle browser tabs do not defeat scale-to-zero.
type wsFrameActivityTracker struct {
	state         wsParseState
	httpLineBuf   [16]byte
	httpLineLen   int
	crlfMatched   int
	currentIsData bool
	maskRem       int
	extLenRem     int
	payloadRem    uint64
}

func newWSFrameActivityTracker(skipHTTPResponseHeader bool) *wsFrameActivityTracker {
	st := wsStateByte0
	if skipHTTPResponseHeader {
		st = wsStateHTTPHeader
	}
	return &wsFrameActivityTracker{state: st}
}

func (t *wsFrameActivityTracker) feed(data []byte) bool {
	activity := false
	i := 0
	for i < len(data) {
		switch t.state {
		case wsStateDisabled:
			return activity

		case wsStateHTTPHeader:
			b := data[i]
			i++
			if t.httpLineLen < len(t.httpLineBuf) {
				t.httpLineBuf[t.httpLineLen] = b
				t.httpLineLen++
			}
			switch t.crlfMatched {
			case 0:
				if b == '\r' {
					t.crlfMatched = 1
				}
			case 1:
				if b == '\n' {
					t.crlfMatched = 2
				} else if b == '\r' {
					t.crlfMatched = 1
				} else {
					t.crlfMatched = 0
				}
			case 2:
				if b == '\r' {
					t.crlfMatched = 3
				} else {
					t.crlfMatched = 0
				}
			case 3:
				if b == '\n' {
					statusPrefix := string(t.httpLineBuf[:t.httpLineLen])
					if strings.HasPrefix(statusPrefix, "HTTP/") && strings.Contains(statusPrefix, " 101") {
						t.state = wsStateByte0
					} else {
						t.state = wsStateDisabled
					}
				} else if b == '\r' {
					t.crlfMatched = 1
				} else {
					t.crlfMatched = 0
				}
			}

		case wsStateByte0:
			opcode := data[i] & 0x0f
			i++
			// RFC 6455: opcodes 0x0..0x7 are data frames; 0x8..0xF are control frames (close/ping/pong).
			t.currentIsData = (opcode & 0x08) == 0
			if t.currentIsData {
				activity = true
			}
			t.state = wsStateByte1

		case wsStateByte1:
			b := data[i]
			i++
			if (b & 0x80) != 0 {
				t.maskRem = 4
			} else {
				t.maskRem = 0
			}
			len7 := b & 0x7f
			switch {
			case len7 < 126:
				t.payloadRem = uint64(len7)
				t.advanceAfterLength()
			case len7 == 126:
				t.extLenRem = 2
				t.payloadRem = 0
				t.state = wsStateExtLen
			default:
				t.extLenRem = 8
				t.payloadRem = 0
				t.state = wsStateExtLen
			}

		case wsStateExtLen:
			t.payloadRem = (t.payloadRem << 8) | uint64(data[i])
			i++
			t.extLenRem--
			if t.extLenRem == 0 {
				t.payloadRem &= (1 << 63) - 1
				t.advanceAfterLength()
			}

		case wsStateMask:
			skip := len(data) - i
			if skip > t.maskRem {
				skip = t.maskRem
			}
			i += skip
			t.maskRem -= skip
			if t.maskRem == 0 {
				if t.payloadRem > 0 {
					t.state = wsStatePayload
				} else {
					t.state = wsStateByte0
				}
			}

		case wsStatePayload:
			avail := uint64(len(data) - i)
			skip := avail
			if skip > t.payloadRem {
				skip = t.payloadRem
			}
			i += int(skip)
			t.payloadRem -= skip
			if t.currentIsData && skip > 0 {
				activity = true
			}
			if t.payloadRem == 0 {
				t.state = wsStateByte0
			}
		}
	}
	return activity
}

func (t *wsFrameActivityTracker) advanceAfterLength() {
	switch {
	case t.maskRem > 0:
		t.state = wsStateMask
	case t.payloadRem > 0:
		t.state = wsStatePayload
	default:
		t.state = wsStateByte0
	}
}

// prepareUpstreamHeaders removes spoofed x-dsh-cloud-* headers and outer gateway credentials
// (platform session cookies and, unless preserveAuth is true for Cookie-authenticated Pi Roam,
// Authorization) before injecting the per-boot gateway secret.
func prepareUpstreamHeaders(h http.Header, gatewaySecret string, preserveAuth bool) {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-dsh-cloud-") {
			h.Del(k)
		}
	}
	h.Del("X-Forwarded-For")
	h.Del("X-Forwarded-Host")
	h.Del("X-Forwarded-Proto")
	h.Del("X-Real-IP")
	if !preserveAuth {
		h.Del("Authorization")
	}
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
			if name == auth.SessionCookieName || name == auth.AdminCookieName || name == WorkspaceCookieName || name == RoamTargetCookieName || name == PreviewOwnerCookieName || name == PreviewShareCookieName {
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
	if loc == "" || !strings.HasPrefix(loc, "/") || strings.HasPrefix(loc, "//") || strings.ContainsAny(loc, "\\\r\n\x00") {
		return
	}
	trimmedPrefix := strings.TrimRight(tenantPrefix, "/")
	if trimmedPrefix == "" || loc == trimmedPrefix || strings.HasPrefix(loc, tenantPrefix) {
		return
	}
	h.Set("Location", trimmedPrefix+loc)
}

// rewriteSetCookies drops platform session/workspace/preview cookies, strips Domain attributes (preventing
// subdomain cookie tossing, including RFC 6265 whitespace around '='), scopes Path to tenantPrefix when non-empty,
// and enforces Secure on HTTPS.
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
		if cookieName == "" ||
			cookieName == auth.SessionCookieName ||
			cookieName == auth.AdminCookieName ||
			cookieName == WorkspaceCookieName ||
			cookieName == RoamTargetCookieName ||
			cookieName == PreviewOwnerCookieName ||
			cookieName == PreviewShareCookieName {
			continue
		}
		filtered := make([]string, 0, len(parts)+2)
		filtered = append(filtered, parts[0])
		hasPath := false
		hasSecure := false
		for i := 1; i < len(parts); i++ {
			trimmed := strings.TrimSpace(parts[i])
			attrName, _, hasEq := strings.Cut(trimmed, "=")
			attrName = strings.ToLower(strings.TrimSpace(attrName))
			if hasEq && attrName == "domain" {
				continue
			}
			if hasEq && attrName == "path" && tenantPrefix != "" {
				if !hasPath {
					filtered = append(filtered, " Path="+tenantPrefix)
					hasPath = true
				}
				continue
			}
			if !hasEq && attrName == "secure" {
				hasSecure = true
			}
			filtered = append(filtered, parts[i])
		}
		if tenantPrefix != "" && !hasPath {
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

// isPassiveBackgroundPoll reports whether an HTTP request is a known client background polling
// endpoint emitted automatically by an open idle DSH/Super-agent browser tab. Such requests are
// still proxied normally when the tenant instance is running, but they do not refresh
// LastTrafficAt, do not slide login session expiry, and do not wake a stopped instance — preventing
// idle tabs (especially with the experimental-inspector or Super-agent dashboard) from defeating
// scale-to-zero.
func isPassiveBackgroundPoll(r *http.Request, strippedPath string) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if strippedPath == "/api/experimental-inspector/bootstrap" {
			return true
		}
		if strippedPath == "/orchestrator/api" || strings.HasPrefix(strippedPath, "/orchestrator/api/") {
			// Active user navigation, search, and manual reloads in the Super-agent UI set
			// X-Orchestrator-Interactive: 1 so browsing refreshes LastTrafficAt, while periodic
			// background polls (and older clients omitting the header) remain passive.
			return strings.TrimSpace(r.Header.Get("X-Orchestrator-Interactive")) != "1"
		}
	}
	switch strippedPath {
	case "/api/account/getNotifications",
		"/api/remoteConnection/pairingRequests",
		"/api/remoteConnection/status":
		return r.Method == http.MethodPost
	default:
		return false
	}
}

// isUnsafeBrowserCrossOrigin returns true for state-changing HTTP requests (anything other than
// GET, HEAD, OPTIONS) carrying cross-site or same-site cross-origin browser metadata/Origin/Referer.
func isUnsafeBrowserCrossOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if auth.IsCrossSiteRequest(r) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-site")
}

// isUnsafeBrowserCrossOriginForRequest honors the Authenticator's trusted proxy configuration when
// validating state-changing browser requests behind reverse proxies.
func (p *Proxy) isUnsafeBrowserCrossOriginForRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if p != nil && p.auth != nil {
		if p.auth.IsCrossSiteRequest(r) {
			return true
		}
	} else if auth.IsCrossSiteRequest(r) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-site")
}
