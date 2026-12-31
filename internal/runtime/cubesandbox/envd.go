package cubesandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const envdPort = 49983

// CommandRequest describes a command executed inside a CubeSandbox MicroVM via envd Connect-RPC.
type CommandRequest struct {
	Cmd  string
	Args []string
	User string
	Cwd  string
	Envs map[string]string
}

// CommandResult captures combined execution output and exit code from envd /process.Process/Start.
type CommandResult struct {
	PID      int
	ExitCode int
	Stdout   string
	Stderr   string
}

// EnvdClient communicates with CubeSandbox's in-VM envd (:49983) via CubeProxy without wildcard DNS.
type EnvdClient struct {
	proxyURL    string // normalized http://host:port or https://host:port
	proxyScheme string
	proxyHost   string // host:port passed directly to TCP dialer
	domain      string
	rootCAs     *x509.CertPool
}

// NewEnvdClient constructs an envd client routed through CubeProxy.
func NewEnvdClient(proxyURL, domain string, rootCAs *x509.CertPool) (*EnvdClient, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(proxyURL), "/")
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("cubesandbox: invalid proxy URL %q", proxyURL)
	}
	host := u.Host
	if _, _, splitErr := net.SplitHostPort(host); splitErr != nil {
		if u.Scheme == "https" {
			host = net.JoinHostPort(u.Hostname(), "443")
		} else {
			host = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = "cube.app"
	}
	return &EnvdClient{
		proxyURL:    trimmed,
		proxyScheme: u.Scheme,
		proxyHost:   host,
		domain:      domain,
		rootCAs:     rootCAs,
	}, nil
}

func (e *EnvdClient) envdHost(sandboxID, domain string) string {
	d := strings.TrimSpace(domain)
	if d == "" {
		d = e.domain
	}
	return fmt.Sprintf("%d-%s.%s", envdPort, sandboxID, d)
}

func (e *EnvdClient) httpClientFor(upstreamHost string, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, e.proxyHost)
		},
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if e.proxyScheme == "https" {
		tr.TLSClientConfig = &tls.Config{
			ServerName: stripPort(upstreamHost),
			RootCAs:    e.rootCAs,
			MinVersion: tls.VersionTLS12,
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}
}

// WaitReady polls envd GET /health until it returns 200 or 204.
func (e *EnvdClient) WaitReady(ctx context.Context, sandboxID, domain, token string) error {
	host := e.envdHost(sandboxID, domain)
	client := e.httpClientFor(host, 5*time.Second)
	defer closeTransport(client)

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	var lastErr error
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, e.proxyURL+"/health", nil)
		if err != nil {
			cancel()
			return err
		}
		req.Host = host
		if token != "" {
			req.Header.Set("X-Access-Token", token)
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
				return nil
			}
			lastErr = fmt.Errorf("envd /health returned HTTP %d", resp.StatusCode)
		} else {
			cancel()
			lastErr = err
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("cubesandbox: wait envd ready: %w (last error: %v)", ctx.Err(), lastErr)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// WriteFile uploads content to remotePath inside the sandbox via envd POST /files.
func (e *EnvdClient) WriteFile(ctx context.Context, sandboxID, domain, token, username, remotePath string, content []byte) error {
	if username == "" {
		username = "root"
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", path.Base(remotePath))
	if err != nil {
		return err
	}
	if _, err := part.Write(content); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	q := url.Values{}
	q.Set("path", remotePath)
	q.Set("username", username)

	host := e.envdHost(sandboxID, domain)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.proxyURL+"/files?"+q.Encode(), &body)
	if err != nil {
		return err
	}
	req.Host = host
	req.Header.Set("Content-Type", mw.FormDataContentType())
	applyEnvdAuth(req.Header, username, token)

	client := e.httpClientFor(host, 2*time.Minute)
	defer closeTransport(client)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cubesandbox: envd write %s: %w", remotePath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cubesandbox: envd write %s returned HTTP %d: %s", remotePath, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// ReadFile streams remotePath from the sandbox into dst via envd GET /files.
func (e *EnvdClient) ReadFile(ctx context.Context, sandboxID, domain, token, username, remotePath string, dst io.Writer) error {
	if username == "" {
		username = "root"
	}
	q := url.Values{}
	q.Set("path", remotePath)
	q.Set("username", username)

	host := e.envdHost(sandboxID, domain)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.proxyURL+"/files?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Host = host
	applyEnvdAuth(req.Header, username, token)

	client := e.httpClientFor(host, 10*time.Minute)
	defer closeTransport(client)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cubesandbox: envd read %s: %w", remotePath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cubesandbox: envd read %s returned HTTP %d: %s", remotePath, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	_, err = io.Copy(dst, resp.Body)
	return err
}

// DialPort establishes a TCP (or TLS when CubeProxy uses https) connection to CubeProxy
// and returns the upstream Host header ("<port>-<sandboxID>.<domain>") required to route traffic to port inside the MicroVM.
func (e *EnvdClient) DialPort(ctx context.Context, sandboxID, domain string, port int) (net.Conn, string, error) {
	d := strings.TrimSpace(domain)
	if d == "" {
		d = e.domain
	}
	upstreamHost := fmt.Sprintf("%d-%s.%s", port, sandboxID, d)
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	rawConn, err := dialer.DialContext(ctx, "tcp", e.proxyHost)
	if err != nil {
		return nil, "", err
	}
	if e.proxyScheme == "https" {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: stripPort(upstreamHost),
			RootCAs:    e.rootCAs,
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, "", err
		}
		return tlsConn, upstreamHost, nil
	}
	return rawConn, upstreamHost, nil
}

// RunCommand executes a command synchronously via envd Connect-RPC /process.Process/Start.
func (e *EnvdClient) RunCommand(ctx context.Context, sandboxID, domain, token string, cmdReq CommandRequest) (CommandResult, error) {
	var res CommandResult
	var stdoutBuf, stderrBuf bytes.Buffer
	exitCode, err := e.StartProcessStream(
		ctx,
		sandboxID,
		domain,
		token,
		cmdReq,
		func(pid int) { res.PID = pid },
		&stdoutBuf,
		&stderrBuf,
	)
	res.ExitCode = exitCode
	res.Stdout = stdoutBuf.String()
	res.Stderr = stderrBuf.String()
	return res, err
}

// StartProcessStream executes a command via envd Connect-RPC /process.Process/Start, invoking onStart as soon
// as the remote PID is reported and streaming decoded stdout/stderr chunks directly into stdoutW/stderrW.
func (e *EnvdClient) StartProcessStream(
	ctx context.Context,
	sandboxID, domain, token string,
	cmdReq CommandRequest,
	onStart func(pid int),
	stdoutW, stderrW io.Writer,
) (int, error) {
	if cmdReq.Cmd == "" {
		return 0, errors.New("cubesandbox: command cmd is required")
	}
	user := strings.TrimSpace(cmdReq.User)
	if user == "" {
		user = "root"
	}

	procObj := map[string]any{
		"cmd":  cmdReq.Cmd,
		"args": cmdReq.Args,
	}
	if cmdReq.Cwd != "" {
		procObj["cwd"] = cmdReq.Cwd
	}
	if len(cmdReq.Envs) > 0 {
		procObj["envs"] = cmdReq.Envs
	}
	payload, err := json.Marshal(map[string]any{
		"process": procObj,
	})
	if err != nil {
		return 0, err
	}

	// Connect streaming envelope: 1-byte flags (0x00 = data frame) + 4-byte big-endian length + JSON payload.
	var frame bytes.Buffer
	frame.Grow(5 + len(payload))
	frame.WriteByte(0)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	frame.Write(lenBuf[:])
	frame.Write(payload)

	host := e.envdHost(sandboxID, domain)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.proxyURL+"/process.Process/Start", &frame)
	if err != nil {
		return 0, err
	}
	req.Host = host
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	applyEnvdAuth(req.Header, user, token)

	client := e.httpClientFor(host, 5*time.Minute)
	defer closeTransport(client)

	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("cubesandbox: envd process start: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("cubesandbox: envd process start returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	return decodeConnectProcessStreamTo(resp.Body, onStart, stdoutW, stderrW)
}

type connectStartEvent struct {
	Event struct {
		Start *struct {
			PID int `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout string `json:"stdout"`
			Stderr string `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode int    `json:"exitCode"`
			Exited   bool   `json:"exited"`
			Status   string `json:"status"`
			Error    string `json:"error"`
		} `json:"end"`
	} `json:"event"`
}

type connectEndStream struct {
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeConnectProcessStream(r io.Reader) (CommandResult, error) {
	var res CommandResult
	var stdoutBuf, stderrBuf bytes.Buffer
	exitCode, err := decodeConnectProcessStreamTo(
		r,
		func(pid int) { res.PID = pid },
		&stdoutBuf,
		&stderrBuf,
	)
	res.ExitCode = exitCode
	res.Stdout = stdoutBuf.String()
	res.Stderr = stderrBuf.String()
	return res, err
}

func decodeConnectProcessStreamTo(r io.Reader, onStart func(pid int), stdoutW, stderrW io.Writer) (int, error) {
	var header [5]byte
	exitCode := 0
	sawEnd := false
	sawTrailer := false

	const maxFrameBytes = 16 << 20
	for {
		_, err := io.ReadFull(r, header[:])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return exitCode, fmt.Errorf("cubesandbox: decode envd frame header: %w", err)
		}
		flags := header[0]
		frameLen := binary.BigEndian.Uint32(header[1:5])
		if frameLen > maxFrameBytes {
			return exitCode, fmt.Errorf("cubesandbox: envd frame exceeds limit (%d bytes)", frameLen)
		}
		msg := make([]byte, frameLen)
		if _, err := io.ReadFull(r, msg); err != nil {
			return exitCode, fmt.Errorf("cubesandbox: decode envd frame body: %w", err)
		}

		// flags & 0x02 marks the Connect EndStreamResponse trailer.
		if (flags & 0x02) != 0 {
			sawTrailer = true
			var end connectEndStream
			if len(bytes.TrimSpace(msg)) > 0 {
				if err := json.Unmarshal(msg, &end); err == nil && end.Error != nil {
					return exitCode, fmt.Errorf("cubesandbox: envd rpc error (%s): %s", end.Error.Code, end.Error.Message)
				}
			}
			break
		}

		var ev connectStartEvent
		if err := json.Unmarshal(msg, &ev); err != nil {
			continue
		}
		if ev.Event.Start != nil && onStart != nil {
			onStart(ev.Event.Start.PID)
		}
		if ev.Event.Data != nil {
			if ev.Event.Data.Stdout != "" && stdoutW != nil {
				if decoded, decErr := base64.StdEncoding.DecodeString(ev.Event.Data.Stdout); decErr == nil {
					_, _ = stdoutW.Write(decoded)
				}
			}
			if ev.Event.Data.Stderr != "" && stderrW != nil {
				if decoded, decErr := base64.StdEncoding.DecodeString(ev.Event.Data.Stderr); decErr == nil {
					_, _ = stderrW.Write(decoded)
				}
			}
		}
		if ev.Event.End != nil {
			sawEnd = true
			exitCode = ev.Event.End.ExitCode
			if ev.Event.End.Error != "" && exitCode == 0 {
				exitCode = 1
			}
			if ev.Event.End.Error != "" && stderrW != nil {
				_, _ = io.WriteString(stderrW, ev.Event.End.Error)
			}
		}
	}
	if !sawEnd && !sawTrailer {
		return exitCode, errors.New("cubesandbox: envd process stream ended unexpectedly without completion frame")
	}
	return exitCode, nil
}

func applyEnvdAuth(h http.Header, username, token string) {
	if token != "" {
		h.Set("X-Access-Token", token)
	}
	if username != "" {
		creds := base64.StdEncoding.EncodeToString([]byte(username + ":"))
		h.Set("Authorization", "Basic "+creds)
	}
}

func closeTransport(c *http.Client) {
	if c == nil {
		return
	}
	if tr, ok := c.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

func stripPort(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}
