package cubesandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ErrNotFound indicates the requested sandbox or template does not exist on CubeAPI.
var ErrNotFound = errors.New("cubesandbox: resource not found")

// APIError represents a non-2xx response returned by CubeAPI.
type APIError struct {
	StatusCode int
	Method     string
	Path       string
	Body       string
}

func (e *APIError) Error() string {
	msg := strings.TrimSpace(e.Body)
	if len(msg) > 256 {
		msg = msg[:256] + "..."
	}
	if msg == "" {
		return fmt.Sprintf("cubesandbox: %s %s returned HTTP %d", e.Method, e.Path, e.StatusCode)
	}
	return fmt.Sprintf("cubesandbox: %s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, msg)
}

func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.StatusCode == http.StatusNotFound
}

// SandboxNetworkConfig configures CubeSandbox's per-sandbox egress allow/deny CIDR policy.
type SandboxNetworkConfig struct {
	AllowOut []string `json:"allowOut,omitempty"`
	DenyOut  []string `json:"denyOut,omitempty"`
}

// CreateSandboxRequest matches CubeAPI's E2B-compatible POST /sandboxes payload.
type CreateSandboxRequest struct {
	TemplateID string                `json:"templateID"`
	Timeout    int                   `json:"timeout,omitempty"`
	AutoPause  bool                  `json:"autoPause,omitempty"`
	Metadata   map[string]string     `json:"metadata,omitempty"`
	Network    *SandboxNetworkConfig `json:"network,omitempty"`
}

// SandboxInfo captures the fields returned by CubeAPI sandbox creation, inspection, and listing endpoints.
type SandboxInfo struct {
	TemplateID      string            `json:"templateID"`
	SandboxID       string            `json:"sandboxID"`
	Alias           string            `json:"alias,omitempty"`
	ClientID        string            `json:"clientID,omitempty"`
	EnvdVersion     string            `json:"envdVersion,omitempty"`
	EnvdAccessToken string            `json:"envdAccessToken,omitempty"`
	Domain          string            `json:"domain,omitempty"`
	State           string            `json:"state,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	CPUCount        int               `json:"cpuCount,omitempty"`
	CPUMilli        int               `json:"cpuMilli,omitempty"`
	MemoryMB        int               `json:"memoryMB,omitempty"`
}

// APIClient is a zero-dependency HTTP client for CubeSandbox's E2B-compatible CubeAPI.
type APIClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

// NewAPIClient constructs an APIClient using an isolated Transport (never hijacked by ambient shell proxies).
func NewAPIClient(apiURL, apiKey string, rootCAs *x509.CertPool) (*APIClient, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("cubesandbox: invalid API URL %q", apiURL)
	}
	if strings.TrimSpace(apiKey) == "" {
		apiKey = "e2b_000000"
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 nil, // direct connection to internal/LAN CubeAPI
		DialContext:           dialer.DialContext,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if rootCAs != nil {
		tr.TLSClientConfig = &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12}
	}
	return &APIClient{
		baseURL: trimmed,
		apiKey:  strings.TrimSpace(apiKey),
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   60 * time.Second,
		},
	}, nil
}

// CreateSandbox provisions a new MicroVM sandbox from req.TemplateID.
func (c *APIClient) CreateSandbox(ctx context.Context, req CreateSandboxRequest) (SandboxInfo, error) {
	var out SandboxInfo
	if err := c.doJSON(ctx, http.MethodPost, "/sandboxes", req, &out); err != nil {
		return SandboxInfo{}, err
	}
	if strings.TrimSpace(out.SandboxID) == "" {
		return SandboxInfo{}, errors.New("cubesandbox: create sandbox returned empty sandboxID")
	}
	return out, nil
}

// GetSandbox fetches live metadata and state ("running" / "paused") for sandboxID.
func (c *APIClient) GetSandbox(ctx context.Context, sandboxID string) (SandboxInfo, error) {
	var out SandboxInfo
	path := "/sandboxes/" + url.PathEscape(sandboxID)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return SandboxInfo{}, err
	}
	return out, nil
}

// ListSandboxes returns sandboxes matching the requested states (e.g. ["running"] or ["running","paused"]).
func (c *APIClient) ListSandboxes(ctx context.Context, states []string) ([]SandboxInfo, error) {
	path := "/v2/sandboxes"
	if len(states) > 0 {
		q := url.Values{}
		q.Set("state", strings.Join(states, ","))
		path += "?" + q.Encode()
	}
	var out []SandboxInfo
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	if err != nil && errors.Is(err, ErrNotFound) {
		// Fallback to legacy v1 endpoint if /v2/sandboxes is unavailable.
		out = nil
		err = c.doJSON(ctx, http.MethodGet, "/sandboxes", nil, &out)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PauseSandbox suspends a running sandbox into a CubeCoW snapshot, releasing vCPU and RAM.
func (c *APIClient) PauseSandbox(ctx context.Context, sandboxID string) error {
	path := "/sandboxes/" + url.PathEscape(sandboxID) + "/pause"
	err := c.doJSON(ctx, http.MethodPost, path, nil, nil)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
			// Already paused or pausing.
			return nil
		}
		return err
	}
	return nil
}

// ResumeSandbox restores a paused sandbox back to running state with timeoutSec TTL.
func (c *APIClient) ResumeSandbox(ctx context.Context, sandboxID string, timeoutSec int) (SandboxInfo, error) {
	body := map[string]any{}
	if timeoutSec > 0 {
		body["timeout"] = timeoutSec
	}
	var out SandboxInfo
	resumePath := "/sandboxes/" + url.PathEscape(sandboxID) + "/resume"
	err := c.doJSON(ctx, http.MethodPost, resumePath, body, &out)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusMethodNotAllowed) {
			// Fallback to E2B v2 /connect endpoint if /resume is not exposed on another CubeSandbox version.
			connectPath := "/sandboxes/" + url.PathEscape(sandboxID) + "/connect"
			if connErr := c.doJSON(ctx, http.MethodPost, connectPath, body, &out); connErr == nil {
				return out, nil
			}
		}
		return SandboxInfo{}, err
	}
	return out, nil
}

// SetTimeout renews a running sandbox's TTL so CubeMaster never reaps an active tenant.
func (c *APIClient) SetTimeout(ctx context.Context, sandboxID string, timeoutSec int) error {
	if timeoutSec <= 0 {
		timeoutSec = 1800
	}
	path := "/sandboxes/" + url.PathEscape(sandboxID) + "/timeout"
	return c.doJSON(ctx, http.MethodPost, path, map[string]int{"timeout": timeoutSec}, nil)
}

// DeleteSandbox permanently destroys a sandbox and its CubeCoW writable layer (idempotent on 404).
func (c *APIClient) DeleteSandbox(ctx context.Context, sandboxID string) error {
	path := "/sandboxes/" + url.PathEscape(sandboxID)
	err := c.doJSON(ctx, http.MethodDelete, path, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (c *APIClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("cubesandbox: encode request %s %s: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("cubesandbox: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("cubesandbox: read response %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{
			StatusCode: resp.StatusCode,
			Method:     method,
			Path:       path,
			Body:       string(rawResp),
		}
	}
	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respOut); err != nil {
			return fmt.Errorf("cubesandbox: decode response %s %s: %w", method, path, err)
		}
	}
	return nil
}

// loadCertPool loads an optional PEM CA bundle (e.g. mkcert rootCA.pem) merged onto system roots.
func loadCertPool(caCertPath string) (*x509.CertPool, error) {
	trimmed := strings.TrimSpace(caCertPath)
	if trimmed == "" {
		return nil, nil
	}
	pemBytes, err := os.ReadFile(trimmed)
	if err != nil {
		return nil, fmt.Errorf("cubesandbox: read CA cert %q: %w", trimmed, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("cubesandbox: no valid PEM certificates in %q", trimmed)
	}
	return pool, nil
}
