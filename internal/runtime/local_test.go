package runtime

import (
	"strings"
	"testing"
)

func TestFilteredHostEnvStripsControlPlaneSecrets(t *testing.T) {
	input := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"LANG=en_US.UTF-8",
		"HOME=/Users/host",
		"DSH_HOME=/Users/host/.dsh",
		"DSH_CLOUD_AUTH_SECRET=super-secret",
		"DSH_CLOUD_ADMIN_PASSWORD=admin-pw",
		"DSH_CLOUD_ADMIN_TOKEN=admin-tok",
		"DEEPSEEK_API_KEY=sk-master-secret",
		"DEEPSEEK_BASE_URL=https://api.deepseek.com",
	}
	got := filteredHostEnv(input)
	joined := strings.Join(got, "\n")
	for _, forbidden := range []string{
		"DSH_CLOUD_AUTH_SECRET",
		"DSH_CLOUD_ADMIN_PASSWORD",
		"DSH_CLOUD_ADMIN_TOKEN",
		"DEEPSEEK_API_KEY",
		"DEEPSEEK_BASE_URL",
		"HOME=",
		"DSH_HOME=",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("expected %q to be stripped from child env, got:\n%s", forbidden, joined)
		}
	}
	if !strings.Contains(joined, "PATH=/usr/local/bin:/usr/bin") || !strings.Contains(joined, "LANG=en_US.UTF-8") {
		t.Fatalf("expected safe host env vars preserved, got:\n%s", joined)
	}
}
