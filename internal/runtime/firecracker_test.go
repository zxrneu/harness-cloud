package runtime

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFirecrackerVsockHandshakeAndTapRules(t *testing.T) {
	// macOS limits Unix socket paths to 104 bytes, so keep the test socket directory short.
	sockDir, err := os.MkdirTemp("/tmp", "fc-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	udsPath := filepath.Join(sockDir, "v.sock")
	ln, err := net.Listen("unix", udsPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		br := bufio.NewReader(conn)
		line, _ := br.ReadString('\n')
		if line == "CONNECT 3080\n" {
			_, _ = io.WriteString(conn, "OK 10240\n")
			_, _ = io.WriteString(conn, "ready\n")
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := DialFirecrackerVsock(ctx, udsPath, 3080)
	if err != nil {
		t.Fatalf("DialFirecrackerVsock: %v", err)
	}
	defer conn.Close()
	msg, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || msg != "ready\n" {
		t.Fatalf("unexpected vsock payload: %q err=%v", msg, err)
	}

	rules := BuildTapIsolationRules("tap-alice", "172.16.0.1", DefaultNetworkPolicy(18091, ""))
	joined := strings.Join(rules, "\n")
	for _, mustContain := range []string{"169.254.169.254 drop", "10.0.0.0/8 drop", "tcp dport 18091 accept", "iifname \"tap-alice\" accept"} {
		if !strings.Contains(joined, mustContain) {
			t.Fatalf("expected nftables rule %q in:\n%s", mustContain, joined)
		}
	}
}
