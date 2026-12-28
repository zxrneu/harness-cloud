package httputil

import (
	"net"
	"net/url"
	"strings"
)

// SameOriginURL reports whether raw URLs a and b parse as absolute http/https URLs without
// embedded userinfo and with matching scheme, host, and normalized port (case-insensitive).
// Empty, relative, or malformed URLs return false.
func SameOriginURL(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	if ua.User != nil || ub.User != nil {
		return false
	}
	sa := strings.ToLower(ua.Scheme)
	sb := strings.ToLower(ub.Scheme)
	if (sa != "http" && sa != "https") || sa != sb {
		return false
	}
	ha := strings.ToLower(ua.Hostname())
	hb := strings.ToLower(ub.Hostname())
	if ha == "" || hb == "" || ha != hb {
		return false
	}
	return normalizedPort(sa, ua.Port()) == normalizedPort(sb, ub.Port())
}

func normalizedPort(scheme, port string) string {
	if port != "" {
		return port
	}
	if scheme == "https" {
		return "443"
	}
	if scheme == "http" {
		return "80"
	}
	return ""
}

// HostPortOrDefault normalizes a host:port authority by stripping default scheme ports when comparing.
func NormalizeOriginHost(scheme, rawHost string) string {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return strings.ToLower(h)
	}
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		if strings.Contains(host, ":") {
			return "[" + strings.ToLower(host) + "]"
		}
		return strings.ToLower(host)
	}
	return strings.ToLower(h)
}
