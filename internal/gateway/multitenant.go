package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
)

const (
	MultiTenantHeaderTenantID  = "X-DSH-Tenant-ID"
	MultiTenantHeaderUserID    = "X-DSH-User-ID"
	MultiTenantHeaderTimestamp = "X-DSH-Timestamp"
	MultiTenantHeaderSignature = "X-DSH-Signature"
)

// MultiTenantConfig configures zero-cold-start direct routing from the edge gateway to a resident
// multi-tenant DSH Host (--profile cloud-multitenant, Solution 2).
type MultiTenantConfig struct {
	UpstreamURL *url.URL
	HMACSecret  string
}

// SetMultiTenantUpstream enables Solution 2 resident multi-tenant DSH Host routing on /u/{tenant}/*
// (bypassing per-tenant cold start and waking pages while enforcing edge auth, cross-tenant 403,
// forged-header scrubbing, and replay-bounded HMAC-SHA256 tenant identity signing).
func (p *Proxy) SetMultiTenantUpstream(rawURL, hmacSecret string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		p.mtMu.Lock()
		p.mtConfig = nil
		p.mtMu.Unlock()
		return nil
	}
	parsed, err := url.Parse(strings.TrimRight(rawURL, "/"))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("gateway: invalid multitenant host URL %q", rawURL)
	}
	secret := strings.TrimSpace(hmacSecret)
	if len(secret) < 16 {
		return fmt.Errorf("gateway: multitenant HMAC secret must be at least 16 characters")
	}
	p.mtMu.Lock()
	p.mtConfig = &MultiTenantConfig{
		UpstreamURL: parsed,
		HMACSecret:  secret,
	}
	p.mtMu.Unlock()
	return nil
}

func (p *Proxy) multiTenantConfig() *MultiTenantConfig {
	p.mtMu.RLock()
	cfg := p.mtConfig
	p.mtMu.RUnlock()
	return cfg
}

// SignMultiTenantRequest computes hex(HMAC-SHA256(secret, METHOD\nPATH\nTENANT_ID\nTIMESTAMP)).
func SignMultiTenantRequest(secret, method, reqPath, tenantID string, ts int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strings.ToUpper(strings.TrimSpace(method))))
	mac.Write([]byte("\n"))
	mac.Write([]byte(reqPath))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strings.TrimSpace(tenantID)))
	mac.Write([]byte("\n"))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

func scrubAndSignMultiTenantHeaders(h http.Header, cfg *MultiTenantConfig, method, forwardPath string, principal auth.Principal) {
	// Scrub any client-supplied internal/cloud headers so browsers can never spoof another tenant.
	for k := range h {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-dsh-") {
			h.Del(k)
		}
	}
	ts := time.Now().UTC().Unix()
	h.Set(MultiTenantHeaderTenantID, principal.TenantID)
	if principal.Subject != "" {
		h.Set(MultiTenantHeaderUserID, principal.Subject)
	} else {
		h.Set(MultiTenantHeaderUserID, principal.TenantID)
	}
	h.Set(MultiTenantHeaderTimestamp, strconv.FormatInt(ts, 10))
	h.Set(MultiTenantHeaderSignature, SignMultiTenantRequest(cfg.HMACSecret, method, forwardPath, principal.TenantID, ts))
}

// serveMultiTenantDirect proxies an authenticated /u/{tenant}/* HTTP or WebSocket request straight
// to the resident multi-tenant DSH Host with 0ms cold start and strict tenant isolation.
func (p *Proxy) serveMultiTenantDirect(
	w http.ResponseWriter,
	r *http.Request,
	cfg *MultiTenantConfig,
	principal auth.Principal,
	forwardPath string,
	wsUpgrade bool,
) {
	prefix := "/u/" + principal.TenantID + "/"
	if wsUpgrade {
		p.proxyMultiTenantWebSocket(w, r, cfg, principal, forwardPath, prefix)
		return
	}

	targetURL := cfg.UpstreamURL
	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Director: func(out *http.Request) {
			out.URL.Scheme = targetURL.Scheme
			out.URL.Host = targetURL.Host
			out.URL.Path = forwardPath
			out.URL.RawPath = ""
			out.URL.RawQuery = r.URL.RawQuery
			out.Host = r.Host
			scrubAndSignMultiTenantHeaders(out.Header, cfg, r.Method, forwardPath, principal)
		},
		ModifyResponse: func(resp *http.Response) error {
			rewriteSetCookies(resp.Header, prefix, p.isPublicHTTPS)
			rewriteLocationHeader(resp.Header, prefix)
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(rw, "resident multi-tenant DSH host unavailable", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func (p *Proxy) proxyMultiTenantWebSocket(
	w http.ResponseWriter,
	r *http.Request,
	cfg *MultiTenantConfig,
	principal auth.Principal,
	forwardPath string,
	prefix string,
) {
	dialAddr := cfg.UpstreamURL.Host
	if _, _, err := net.SplitHostPort(dialAddr); err != nil {
		if cfg.UpstreamURL.Scheme == "https" {
			dialAddr = net.JoinHostPort(cfg.UpstreamURL.Hostname(), "443")
		} else {
			dialAddr = net.JoinHostPort(cfg.UpstreamURL.Hostname(), "80")
		}
	}
	upstreamConn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(r.Context(), "tcp", dialAddr)
	if err != nil {
		http.Error(w, "resident multi-tenant websocket dial failed", http.StatusBadGateway)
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
	outReq.URL.Path = forwardPath
	outReq.URL.RawPath = ""
	outReq.RequestURI = ""
	outReq.Host = r.Host
	outReq.Body = nil
	outReq.ContentLength = 0
	outReq.TransferEncoding = nil
	scrubAndSignMultiTenantHeaders(outReq.Header, cfg, r.Method, forwardPath, principal)

	_ = upstreamConn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := outReq.Write(upstreamConn); err != nil {
		return
	}
	_ = upstreamConn.SetDeadline(time.Time{})

	if clientBuf != nil && clientBuf.Reader.Buffered() > 0 {
		buf := make([]byte, clientBuf.Reader.Buffered())
		if _, err := io.ReadFull(clientBuf.Reader, buf); err == nil {
			_, _ = upstreamConn.Write(buf)
		}
	}

	_ = prefix
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstreamConn, clientConn)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, upstreamConn)
		done <- struct{}{}
	}()
	<-done
}
