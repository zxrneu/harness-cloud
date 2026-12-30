package sandboxbroker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zxrneu/harness-cloud/internal/httputil"
)

const previewErrorHeader = "x-harness-preview-error"

var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

func extractRequestLocalPort(r *http.Request) int {
	if r == nil {
		return 0
	}
	if v := r.Context().Value(http.LocalAddrContextKey); v != nil {
		switch addr := v.(type) {
		case *net.TCPAddr:
			if addr.Port > 0 {
				return addr.Port
			}
		case net.Addr:
			if _, portStr, err := net.SplitHostPort(addr.String()); err == nil {
				if p, pErr := strconv.Atoi(portStr); pErr == nil && p > 0 {
					return p
				}
			}
		}
	}
	return 0
}

func (b *Broker) handleDiscoverPorts(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodGet {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	tenantID, ok := authorizeTenantParam(w, authedTenantID, r.URL.Query().Get("tenantId"))
	if !ok {
		return
	}
	ports, err := b.DiscoverPorts(r.Context(), tenantID)
	if err != nil {
		writeBrokerError(w, err)
		return
	}
	localPort := extractRequestLocalPort(r)
	if localPort > 0 && len(ports) > 0 {
		filtered := make([]DiscoveredPort, 0, len(ports))
		for _, p := range ports {
			if p.Port != localPort {
				filtered = append(filtered, p)
			}
		}
		ports = filtered
	}
	if ports == nil {
		ports = make([]DiscoveredPort, 0)
	}
	httputil.WriteJSON(w, http.StatusOK, PortsSnapshot{Ports: ports})
}

func (b *Broker) handlePortHTTPProxy(w http.ResponseWriter, r *http.Request, authedTenantID, tail string) {
	tenantID, ok := authorizeTenantParam(w, authedTenantID, r.URL.Query().Get("tenantId"))
	if !ok {
		return
	}

	portPart, restPath, hasSlash := strings.Cut(tail, "/")
	port, err := strconv.Atoi(strings.TrimSpace(portPart))
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid preview port")
		return
	}

	localPort := extractRequestLocalPort(r)
	b.cfgMu.RLock()
	extraBlocked := b.extraBlockedPorts
	b.cfgMu.RUnlock()
	if (localPort > 0 && port == localPort) || !ValidateSandboxPreviewPort(port, extraBlocked) {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "preview port is outside allowed range")
		return
	}

	targetPath := "/"
	if hasSlash {
		targetPath = "/" + restPath
	}
	// Strip internal broker control query param tenantId if present while preserving user app query parameters.
	q := r.URL.Query()
	q.Del("tenantId")
	targetURI := targetPath
	if encodedQ := q.Encode(); encodedQ != "" {
		targetURI += "?" + encodedQ
	}

	if isWebSocketUpgradeRequest(r) {
		b.proxyRawPortUpgrade(w, r, tenantID, port, targetURI)
		return
	}

	upstreamConn, upstreamHost, err := b.DialTenantPort(r.Context(), tenantID, port)
	if err != nil {
		if errors.Is(err, ErrDisallowedPreviewPort) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		w.Header().Set(previewErrorHeader, "upstream_refused")
		httputil.WriteAPIError(w, http.StatusBadGateway, httputil.ErrCodeServiceUnavailable, "sandbox port is not listening")
		return
	}

	var (
		dialMu    sync.Mutex
		handedOff bool
	)
	defer func() {
		dialMu.Lock()
		needClose := !handedOff
		dialMu.Unlock()
		if needClose {
			_ = upstreamConn.Close()
		}
	}()

	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			dialMu.Lock()
			defer dialMu.Unlock()
			if handedOff {
				return nil, errors.New("upstream preview connection already consumed")
			}
			handedOff = true
			return upstreamConn, nil
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	outURL := &url.URL{
		Scheme:   "http",
		Host:     upstreamHost,
		Path:     targetPath,
		RawQuery: q.Encode(),
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), r.Body)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	outReq.Host = upstreamHost
	outReq.ContentLength = r.ContentLength

	scrubPreviewRequestHeaders(outReq.Header, r.Header, r.Host, port)

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(outReq)
	if err != nil {
		w.Header().Set(previewErrorHeader, "upstream_refused")
		httputil.WriteAPIError(w, http.StatusBadGateway, httputil.ErrCodeServiceUnavailable, "upstream preview request failed")
		return
	}
	defer resp.Body.Close()

	copyPreviewResponseHeaders(w.Header(), resp.Header, r, port)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (b *Broker) handlePortWebSocketUpgrade(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	tenantID, ok := authorizeTenantParam(w, authedTenantID, r.URL.Query().Get("tenantId"))
	if !ok {
		return
	}

	portRaw := strings.TrimSpace(r.Header.Get("x-dsh-cloud-preview-port"))
	if portRaw == "" {
		portRaw = strings.TrimSpace(r.URL.Query().Get("port"))
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "missing or invalid x-dsh-cloud-preview-port")
		return
	}

	localPort := extractRequestLocalPort(r)
	b.cfgMu.RLock()
	extraBlocked := b.extraBlockedPorts
	b.cfgMu.RUnlock()
	if (localPort > 0 && port == localPort) || !ValidateSandboxPreviewPort(port, extraBlocked) {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "preview port is outside allowed range")
		return
	}

	targetURI := strings.TrimSpace(r.Header.Get("x-dsh-cloud-preview-path"))
	if targetURI == "" {
		targetURI = strings.TrimSpace(r.URL.Query().Get("path"))
	}
	if targetURI == "" {
		targetURI = "/"
	}
	if !strings.HasPrefix(targetURI, "/") || strings.ContainsAny(targetURI, " \t\r\n\x00") {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid preview target path")
		return
	}

	b.proxyRawPortUpgrade(w, r, tenantID, port, targetURI)
}

func (b *Broker) proxyRawPortUpgrade(w http.ResponseWriter, r *http.Request, tenantID string, port int, targetURI string) {
	// Dial upstream BEFORE Hijack so refused ports return HTTP 502 with x-harness-preview-error: upstream_refused!
	upstreamConn, upstreamHost, err := b.DialTenantPort(r.Context(), tenantID, port)
	if err != nil {
		if errors.Is(err, ErrDisallowedPreviewPort) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
			return
		}
		w.Header().Set(previewErrorHeader, "upstream_refused")
		httputil.WriteAPIError(w, http.StatusBadGateway, httputil.ErrCodeServiceUnavailable, "sandbox port is not listening")
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstreamConn.Close()
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "response writer does not support hijacking")
		return
	}
	clientConn, clientBuf, err := hj.Hijack()
	if err != nil {
		_ = upstreamConn.Close()
		return
	}
	defer func() {
		_ = clientConn.Close()
		_ = upstreamConn.Close()
	}()

	// Construct clean HTTP/1.1 Upgrade request forwarded to upstreamConn.
	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "%s %s HTTP/1.1\r\n", r.Method, targetURI)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", upstreamHost)

	fwdHeaders := make(http.Header)
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "host" || strings.HasPrefix(lk, "x-dsh-") {
			continue
		}
		for _, v := range vals {
			fwdHeaders.Add(k, v)
		}
	}
	if r.Host != "" {
		fwdHeaders.Set("X-Forwarded-Host", r.Host)
	}
	fwdHeaders.Set("Origin", fmt.Sprintf("http://localhost:%d", port))
	for k, vals := range fwdHeaders {
		for _, v := range vals {
			cleanV := strings.ReplaceAll(strings.ReplaceAll(v, "\r", ""), "\n", "")
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, cleanV)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(upstreamConn, reqBuf.String()); err != nil {
		return
	}
	if buffered := clientBuf.Reader.Buffered(); buffered > 0 {
		if preBytes, pErr := clientBuf.Reader.Peek(buffered); pErr == nil && len(preBytes) > 0 {
			_, _ = upstreamConn.Write(preBytes)
			_, _ = clientBuf.Reader.Discard(len(preBytes))
		}
	}

	_ = clientConn.SetDeadline(time.Time{})
	_ = upstreamConn.SetDeadline(time.Time{})

	done := make(chan struct{}, 2)
	halfClose := func(c net.Conn) {
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}

	go func() {
		_, _ = io.Copy(upstreamConn, clientConn)
		halfClose(upstreamConn)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, upstreamConn)
		halfClose(clientConn)
		done <- struct{}{}
	}()

	select {
	case <-done:
		drainDeadline := time.Now().Add(2 * time.Second)
		_ = clientConn.SetDeadline(drainDeadline)
		_ = upstreamConn.SetDeadline(drainDeadline)
		<-done
	case <-b.shutdownCtx.Done():
	}
}

func scrubPreviewRequestHeaders(dst, src http.Header, origHost string, port int) {
	for k, vals := range src {
		lk := strings.ToLower(k)
		if _, hop := hopByHopHeaders[lk]; hop {
			continue
		}
		if lk == "authorization" || lk == "host" || strings.HasPrefix(lk, "x-dsh-") {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
	if origHost != "" {
		dst.Set("X-Forwarded-Host", origHost)
	}
	if dst.Get("X-Forwarded-Proto") == "" {
		dst.Set("X-Forwarded-Proto", "http")
	}
	if orig := dst.Get("Origin"); orig != "" {
		dst.Set("Origin", fmt.Sprintf("http://localhost:%d", port))
	}
}

func copyPreviewResponseHeaders(dst, src http.Header, r *http.Request, port int) {
	for k, vals := range src {
		lk := strings.ToLower(k)
		if _, hop := hopByHopHeaders[lk]; hop {
			continue
		}
		for _, v := range vals {
			if lk == "location" && r.Host != "" {
				v = rewriteLoopbackLocation(v, r, port)
			}
			dst.Add(k, v)
		}
	}
}

func rewriteLoopbackLocation(loc string, r *http.Request, port int) string {
	prefixes := []string{
		fmt.Sprintf("http://127.0.0.1:%d", port),
		fmt.Sprintf("http://localhost:%d", port),
		fmt.Sprintf("http://[::1]:%d", port),
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = "http"
	}
	for _, p := range prefixes {
		if strings.HasPrefix(loc, p) {
			suffix := strings.TrimPrefix(loc, p)
			if suffix == "" {
				suffix = "/"
			}
			return proto + "://" + r.Host + suffix
		}
	}
	return loc
}

var _ = bufio.NewReader
