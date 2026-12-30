package cubesandbox

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
)

func (d *Driver) buildGuestHandle(sandboxID, upstreamHost string) *runtime.InstanceHandle {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	proxyHost := d.proxyHost
	var tlsCfg *tls.Config
	if d.proxyIsTLS {
		tlsCfg = &tls.Config{
			ServerName: stripPort(upstreamHost),
			RootCAs:    d.rootCAs,
			MinVersion: tls.VersionTLS12,
		}
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, proxyHost)
		},
		TLSClientConfig: tlsCfg,
		MaxIdleConns:    16,
		// Stay below Node.js http.Server's default 5s keepAliveTimeout to avoid stale-conn EOFs on POST RPCs.
		IdleConnTimeout:       3 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	dialRaw := func(ctx context.Context) (net.Conn, error) {
		rawConn, err := dialer.DialContext(ctx, "tcp", proxyHost)
		if err != nil {
			return nil, err
		}
		if tlsCfg == nil {
			return rawConn, nil
		}
		tlsConn := tls.Client(rawConn, tlsCfg.Clone())
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, err
		}
		return tlsConn, nil
	}
	return &runtime.InstanceHandle{
		RuntimeID:    sandboxID,
		Endpoint:     strings.TrimRight(strings.TrimSpace(d.cfg.ProxyURL), "/"),
		UpstreamHost: upstreamHost,
		Transport:    transport,
		DialRaw:      dialRaw,
	}
}

// buildSandboxNetworkConfig builds a least-privilege CubeSandbox egress policy that blocks RFC1918
// and link-local/IMDS ranges while punching explicit /32 holes for the host LLM proxy and optional
// outbound HTTP proxy (verified against CubeSandbox v0.8.0 where allowOut overrides denyOut).
func buildSandboxNetworkConfig(spec runtime.StartSpec) *SandboxNetworkConfig {
	var allow []string
	addHostIP := func(rawURL string) {
		u, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil {
			return
		}
		host := strings.TrimSpace(u.Hostname())
		if host == "" {
			return
		}
		ip := net.ParseIP(host)
		if ip == nil {
			if addrs, rErr := net.LookupIP(host); rErr == nil {
				for _, a := range addrs {
					if v4 := a.To4(); v4 != nil {
						ip = v4
						break
					}
				}
			}
		}
		if ip == nil {
			return
		}
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() {
			return
		}
		cidr := v4.String() + "/32"
		for _, existing := range allow {
			if existing == cidr {
				return
			}
		}
		allow = append(allow, cidr)
	}
	addHostIP(spec.LLMProxyBaseURL)
	addHostIP(spec.Network.OutboundHTTPProxy)

	var deny []string
	if spec.Network.BlockRFC1918 || spec.Network.BlockEastWest {
		deny = append(deny, "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
	}
	if spec.Network.BlockCloudMetadata {
		deny = append(deny, "169.254.0.0/16")
	}
	if len(allow) == 0 && len(deny) == 0 {
		return nil
	}
	return &SandboxNetworkConfig{
		AllowOut: allow,
		DenyOut:  deny,
	}
}

func (d *Driver) defaultNetworkConfig() *SandboxNetworkConfig {
	d.mu.Lock()
	llmURL := d.defaultLLMProxyBaseURL
	outboundProxy := d.defaultOutboundHTTPProxy
	d.mu.Unlock()
	return buildSandboxNetworkConfig(runtime.StartSpec{
		LLMProxyBaseURL: llmURL,
		Network:         runtime.DefaultNetworkPolicy(0, outboundProxy),
	})
}
