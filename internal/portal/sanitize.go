package portal

import (
	"path/filepath"
	"regexp"
	"strings"
)

var (
	reVirtualToken  = regexp.MustCompile(`dsh_vt_[A-Za-z0-9_-]+`)
	reGatewaySecret = regexp.MustCompile(`(?i)(x-dsh-cloud-gateway-secret\s*[:=]\s*)\S+`)
	reAPIKeyHeader  = regexp.MustCompile(`(?i)((?:x-api-key|x-goog-api-key)\s*[:=]\s*)\S+`)
	reBearerAuth    = regexp.MustCompile(`(?i)(\bBearer\s+)[A-Za-z0-9._~+/-]{12,}=*`)
	reSessionCookie = regexp.MustCompile(`(?i)(\bdsh_cloud_(?:admin_)?session\s*=\s*)[^\s;"',]+`)
	reEnvSecret     = regexp.MustCompile(`(?i)(\b(?:DEEPSEEK_API_KEY|DSH_CLOUD_AUTH_SECRET|DSH_CLOUD_ADMIN_PASSWORD|DSH_CLOUD_ADMIN_TOKEN|DSH_CLOUD_CUBE_API_KEY)\s*=\s*)[^\s"';]+`)
	rePrefixedKey   = regexp.MustCompile(`\b(?:sk-(?:ant-|proj-)?[A-Za-z0-9_-]{12,}|AIza[0-9A-Za-z_-]{20,})\b`)
)

// sanitizeTenantLogs redacts host-only secrets, per-boot virtual tokens, bearer credentials,
// session cookies, and host control-plane data directory prefixes before returning logs to end users.
func sanitizeTenantLogs(raw string, hostDirs ...string) string {
	if raw == "" {
		return ""
	}
	out := raw
	out = reVirtualToken.ReplaceAllString(out, "dsh_vt_[REDACTED]")
	out = reGatewaySecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reAPIKeyHeader.ReplaceAllString(out, "${1}[REDACTED]")
	out = reBearerAuth.ReplaceAllString(out, "${1}[REDACTED]")
	out = reSessionCookie.ReplaceAllString(out, "${1}[REDACTED]")
	out = reEnvSecret.ReplaceAllString(out, "${1}[REDACTED]")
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
