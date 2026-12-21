package runtime

import (
	"context"
	"fmt"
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

func TestLogRingBufferAndLocalReadLogs(t *testing.T) {
	buf := newLogRingBuffer(5, 4096)
	for i := 1; i <= 8; i++ {
		_, _ = fmt.Fprintf(buf, "line-%d\n", i)
	}
	_, _ = buf.Write([]byte("trailing-partial"))

	got := buf.Tail(3)
	lines := strings.Split(got, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 tailed lines, got %d: %q", len(lines), got)
	}
	if !strings.Contains(lines[0], "line-7") || !strings.Contains(lines[1], "line-8") || !strings.Contains(lines[2], "trailing-partial") {
		t.Fatalf("unexpected tailed lines: %q", got)
	}

	drv := NewLocalProcessDriver(LocalConfig{DataDir: t.TempDir()})
	drv.logs["alice"] = buf
	logs, err := drv.ReadLogs(context.Background(), "alice", "", 2)
	if err != nil {
		t.Fatalf("ReadLogs: %v", err)
	}
	if !strings.Contains(logs, "line-8") || !strings.Contains(logs, "trailing-partial") {
		t.Fatalf("unexpected ReadLogs output: %q", logs)
	}
	drv.ClearLogs("alice")
	afterClear, err := drv.ReadLogs(context.Background(), "alice", "", 10)
	if err != nil || afterClear != "" {
		t.Fatalf("expected empty logs after ClearLogs, got %q err=%v", afterClear, err)
	}

	// Giant single line ending in newline must be capped rather than growing unbounded.
	huge := strings.Repeat("x", 64*1024) + "\n"
	capBuf := newLogRingBuffer(10, 64*1024)
	if _, err := capBuf.Write([]byte(huge)); err != nil {
		t.Fatalf("Write huge line: %v", err)
	}
	tailed := capBuf.Tail(1)
	if len(tailed) > 17*1024 {
		t.Fatalf("expected giant line to be capped near 16 KiB, got %d bytes", len(tailed))
	}
}
