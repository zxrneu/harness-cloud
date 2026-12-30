package httputil

import (
	"path/filepath"
	"regexp"
	"strings"
)

var (
	reVirtualToken  = regexp.MustCompile(`dsh_vt_[A-Za-z0-9_-]+`)
	reBrokerToken   = regexp.MustCompile(`dsh_bt_[A-Za-z0-9_-]+`)
	reSandboxToken  = regexp.MustCompile(`dsh_st_[A-Za-z0-9_-]+`)
	reGatewaySecret = regexp.MustCompile(`(?i)((?:x-dsh-cloud-gateway-secret|x-dsh-broker-signature|x-dsh-turn-signature|x-dsh-signature)"?\s*[:=]\s*"?)[^\s"',}]+`)
	reAPIKeyHeader  = regexp.MustCompile(`(?i)((?:x-api-key|x-goog-api-key)"?\s*[:=]\s*"?)[^\s"',}]+`)
	reBearerAuth    = regexp.MustCompile(`(?i)(\bBearer\s+)[A-Za-z0-9._~+/-]{12,}=*`)
	reBasicAuth     = regexp.MustCompile(`(?i)(\bBasic\s+)[A-Za-z0-9+/]{8,}={0,2}`)
	reSessionCookie = regexp.MustCompile(`(?i)(\bdsh_cloud_(?:admin_)?session\s*=\s*)[^\s;"',]+`)
	reEnvSecret     = regexp.MustCompile(`(?i)(\b(?:(?:DEEPSEEK|OPENAI|ANTHROPIC|GEMINI)_API_KEY|(?:HARNESS|DSH)_CLOUD_(?:AUTH_SECRET|ADMIN_PASSWORD|ADMIN_TOKEN|CUBE_API_KEY|MASTER_KEY|MULTITENANT_HMAC_SECRET))\s*=\s*)[^\s"';]+`)
	reQueryKey      = regexp.MustCompile(`(?i)([?&](?:api_)?key=)[^&\s"'<>]+`)
	reProxyCreds    = regexp.MustCompile(`(?i)(https?://|socks5h?://)([^/\s:@]+):([^/\s@]+)@`)
	rePrefixedKey   = regexp.MustCompile(`\b(?:sk-(?:ant-|proj-)?[A-Za-z0-9_-]{12,}|AIza[0-9A-Za-z_-]{20,})\b`)
)

// SanitizeLogs redacts host-only secrets, per-boot virtual tokens, bearer credentials,
// session cookies, query keys, proxy credentials, and optional host control-plane directory
// prefixes before returning logs.
func SanitizeLogs(raw string, hostDirs ...string) string {
	if raw == "" {
		return ""
	}
	out := raw
	out = reVirtualToken.ReplaceAllString(out, "dsh_vt_[REDACTED]")
	out = reBrokerToken.ReplaceAllString(out, "dsh_bt_[REDACTED]")
	out = reSandboxToken.ReplaceAllString(out, "dsh_st_[REDACTED]")
	out = reGatewaySecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reAPIKeyHeader.ReplaceAllString(out, "${1}[REDACTED]")
	out = reBearerAuth.ReplaceAllString(out, "${1}[REDACTED]")
	out = reBasicAuth.ReplaceAllString(out, "${1}[REDACTED]")
	out = reSessionCookie.ReplaceAllString(out, "${1}[REDACTED]")
	out = reEnvSecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reQueryKey.ReplaceAllString(out, "${1}[REDACTED]")
	out = reProxyCreds.ReplaceAllString(out, "${1}[REDACTED]:[REDACTED]@")
	out = rePrefixedKey.ReplaceAllString(out, "[REDACTED]")
	for _, dir := range hostDirs {
		cleanDir := strings.TrimSpace(dir)
		if cleanDir == "" {
			continue
		}
		cleanDir = filepath.Clean(cleanDir)
		if cleanDir != "/" && cleanDir != "." {
			out = strings.ReplaceAll(out, cleanDir, "<data-dir>")
		}
	}
	return out
}
