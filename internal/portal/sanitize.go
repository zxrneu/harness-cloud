package portal

import "github.com/deepseek-ai/dsh-cloud/internal/httputil"

// sanitizeTenantLogs redacts host-only secrets, per-boot virtual tokens, bearer credentials,
// session cookies, and host control-plane data directory prefixes before returning logs to end users.
func sanitizeTenantLogs(raw string, hostDirs ...string) string {
	return httputil.SanitizeLogs(raw, hostDirs...)
}
