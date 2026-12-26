package httputil

import (
	"net/url"
	"strings"
)

// SameOriginURL reports whether raw URLs a and b parse as absolute URLs with
// matching scheme and host (case-insensitive). Empty, relative, or malformed URLs return false.
func SameOriginURL(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	if ua.Scheme == "" || ub.Scheme == "" || ua.Host == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}
