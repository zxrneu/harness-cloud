package runtime

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// BuildNoProxyValue constructs a comma-separated NO_PROXY/no_proxy value containing
// loopback defaults, any non-empty extraEntries, and the hostname from llmProxyBaseURL,
// deduplicated case-insensitively while preserving order.
func BuildNoProxyValue(llmProxyBaseURL string, extraEntries ...string) string {
	entries := []string{"localhost", "127.0.0.1", "host.containers.internal"}
	appendUnique := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return
		}
		for _, e := range entries {
			if strings.EqualFold(e, candidate) {
				return
			}
		}
		entries = append(entries, candidate)
	}
	for _, extra := range extraEntries {
		appendUnique(extra)
	}
	if u, err := url.Parse(strings.TrimSpace(llmProxyBaseURL)); err == nil {
		appendUnique(u.Hostname())
	}
	return strings.Join(entries, ",")
}

// WriteFileNoFollow unlinks any pre-existing entry at path and creates a fresh regular file
// with O_CREATE|O_EXCL and mode perm so pre-existing symlinks are never followed.
func WriteFileNoFollow(path string, data []byte, perm os.FileMode) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	return f.Close()
}

// volumeDirChownFunc adjusts ownership of an ensured tenant volume directory.
// On Linux, fd is an open O_DIRECTORY|O_NOFOLLOW descriptor pinned to the directory inode.
// On non-Linux platforms, fd is -1 and path is the direct child path.
type volumeDirChownFunc func(fd int, path string)

func resetCleanDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.MkdirAll(dir, 0o700)
}

func pickFreeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, fmt.Errorf("unexpected listener address %T", ln.Addr())
	}
	return addr.Port, nil
}

func newTCPHandle(runtimeID, addr string) *InstanceHandle {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:  dialer.DialContext,
		MaxIdleConns: 16,
		// Stay below Node.js http.Server's default 5s keepAliveTimeout so pooled connections
		// are retired before the guest closes them and causes EOF on non-idempotent POST RPCs.
		IdleConnTimeout:       3 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &InstanceHandle{
		RuntimeID: runtimeID,
		Endpoint:  "http://" + addr,
		Transport: transport,
		DialRaw: func(ctx context.Context) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", addr)
		},
	}
}
