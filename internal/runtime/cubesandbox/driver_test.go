package cubesandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/runtime"
)

type fakeSandbox struct {
	info  SandboxInfo
	files map[string][]byte
}

type fakeCubeCluster struct {
	mu           sync.Mutex
	seq          int
	sandboxes    map[string]*fakeSandbox
	lastCreate   CreateSandboxRequest
	commands     []CommandRequest
	timeoutCalls int
	pauseCalls   int
	resumeCalls  int
	deleteCalls  int
}

func newFakeCubeCluster() *fakeCubeCluster {
	return &fakeCubeCluster{
		sandboxes: make(map[string]*fakeSandbox),
	}
}

func (f *fakeCubeCluster) apiHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var req CreateSandboxRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.lastCreate = req
			f.seq++
			id := fmt.Sprintf("sb-%03d", f.seq)
			info := SandboxInfo{
				TemplateID:      req.TemplateID,
				SandboxID:       id,
				Domain:          "cube.app",
				EnvdAccessToken: "tok-" + id,
				State:           "running",
				Metadata:        req.Metadata,
			}
			f.sandboxes[id] = &fakeSandbox{
				info:  info,
				files: make(map[string][]byte),
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(info)
			return

		case r.Method == http.MethodGet && (r.URL.Path == "/v2/sandboxes" || r.URL.Path == "/sandboxes"):
			stateFilter := r.URL.Query().Get("state")
			allowed := map[string]bool{}
			if stateFilter != "" {
				for _, s := range strings.Split(stateFilter, ",") {
					allowed[strings.TrimSpace(s)] = true
				}
			}
			var out []SandboxInfo
			for _, sb := range f.sandboxes {
				if len(allowed) > 0 && !allowed[sb.info.State] {
					continue
				}
				out = append(out, sb.info)
			}
			_ = json.NewEncoder(w).Encode(out)
			return

		case strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			rest := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			parts := strings.Split(rest, "/")
			id := parts[0]
			sb, ok := f.sandboxes[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":404,"message":"not found"}`))
				return
			}
			if len(parts) == 1 && r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(sb.info)
				return
			}
			if len(parts) == 1 && r.Method == http.MethodDelete {
				delete(f.sandboxes, id)
				f.deleteCalls++
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if len(parts) == 2 && r.Method == http.MethodPost {
				switch parts[1] {
				case "pause":
					sb.info.State = "paused"
					f.pauseCalls++
					w.WriteHeader(http.StatusNoContent)
					return
				case "resume":
					sb.info.State = "running"
					f.resumeCalls++
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(sb.info)
					return
				case "timeout":
					f.timeoutCalls++
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
		http.NotFound(w, r)
	})
}

func (f *fakeCubeCluster) proxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		// Parse <port>-<sandboxID>.cube.app
		dot := strings.IndexByte(host, '.')
		if dot < 0 {
			http.NotFound(w, r)
			return
		}
		prefix := host[:dot]
		dash := strings.IndexByte(prefix, '-')
		if dash < 0 {
			http.NotFound(w, r)
			return
		}
		port := prefix[:dash]
		sbID := prefix[dash+1:]

		f.mu.Lock()
		sb, ok := f.sandboxes[sbID]
		if !ok || sb.info.State != "running" {
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		f.mu.Unlock()

		if port == "3080" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"host":%q,"path":%q,"secret":%q}`, r.Host, r.URL.Path, r.Header.Get("x-dsh-cloud-gateway-secret"))
			return
		}

		if port != "49983" {
			http.NotFound(w, r)
			return
		}

		// Verify token when present on sandbox
		if sb.info.EnvdAccessToken != "" && r.Header.Get("X-Access-Token") != sb.info.EnvdAccessToken {
			http.Error(w, "unauthorized envd token", http.StatusUnauthorized)
			return
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			w.WriteHeader(http.StatusNoContent)
			return

		case r.Method == http.MethodPost && r.URL.Path == "/files":
			targetPath := r.URL.Query().Get("path")
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			part, err := mr.NextPart()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			data, err := io.ReadAll(part)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			f.mu.Lock()
			sb.files[targetPath] = data
			f.mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"path":"` + targetPath + `"}]`))
			return

		case r.Method == http.MethodGet && r.URL.Path == "/files":
			targetPath := r.URL.Query().Get("path")
			f.mu.Lock()
			data, exists := sb.files[targetPath]
			f.mu.Unlock()
			if !exists {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return

		case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
			var hdr [5]byte
			if _, err := io.ReadFull(r.Body, hdr[:]); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			n := binary.BigEndian.Uint32(hdr[1:5])
			body := make([]byte, n)
			if _, err := io.ReadFull(r.Body, body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var envelope struct {
				Process struct {
					Cmd  string            `json:"cmd"`
					Args []string          `json:"args"`
					Cwd  string            `json:"cwd"`
					Envs map[string]string `json:"envs"`
				} `json:"process"`
			}
			_ = json.Unmarshal(body, &envelope)

			f.mu.Lock()
			f.commands = append(f.commands, CommandRequest{
				Cmd:  envelope.Process.Cmd,
				Args: envelope.Process.Args,
				Cwd:  envelope.Process.Cwd,
				Envs: envelope.Process.Envs,
			})
			stdout := ""
			script := strings.Join(envelope.Process.Args, " ")
			switch {
			case strings.Contains(script, "for DIR in /home/harness /workspace"):
				stdout = "1 4096 7\n"
			case strings.Contains(script, "tail -n"):
				stdout = "line1\nline2\n"
			case strings.Contains(script, "tar -czf /tmp/dsh-home-export.tar.gz"):
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				tw := tar.NewWriter(gz)
				content := []byte("hello-dsh-config")
				_ = tw.WriteHeader(&tar.Header{Name: "config.yml", Mode: 0o600, Size: int64(len(content))})
				_, _ = tw.Write(content)
				_ = tw.Close()
				_ = gz.Close()
				sb.files["/tmp/dsh-home-export.tar.gz"] = buf.Bytes()
			}
			f.mu.Unlock()

			w.Header().Set("Content-Type", "application/connect+json")
			writeConnectFrame(w, 0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 42}}})
			if stdout != "" {
				writeConnectFrame(w, 0, map[string]any{"event": map[string]any{"data": map[string]any{"stdout": base64.StdEncoding.EncodeToString([]byte(stdout))}}})
			}
			writeConnectFrame(w, 0, map[string]any{"event": map[string]any{"end": map[string]any{"exited": true, "exitCode": 0}}})
			writeConnectFrame(w, 2, map[string]any{})
			return
		}
		http.NotFound(w, r)
	})
}

func writeConnectFrame(w io.Writer, flags byte, payload any) {
	raw, _ := json.Marshal(payload)
	var hdr [5]byte
	hdr[0] = flags
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(raw)))
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(raw)
}

func TestCubeSandboxDriverLifecycleAndParity(t *testing.T) {
	cluster := newFakeCubeCluster()
	apiSrv := httptest.NewServer(cluster.apiHandler())
	defer apiSrv.Close()
	proxySrv := httptest.NewServer(cluster.proxyHandler())
	defer proxySrv.Close()

	dataDir := t.TempDir()
	patchFile := filepath.Join(dataDir, "patch.yml")
	if err := os.WriteFile(patchFile, []byte("- id: managed-llm\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	drv, err := NewDriver(Config{
		APIURL:     apiSrv.URL,
		ProxyURL:   proxySrv.URL,
		APIKey:     "e2b_test",
		TemplateID: "tpl-dsh-1",
		Domain:     "cube.app",
		Timeout:    2 * time.Minute,
		DataDir:    dataDir,
		NodeID:     "node-test-1",
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	ctx := context.Background()
	vol, err := drv.EnsureVolume(ctx, "alice", 20<<30)
	if err != nil || vol != "cubesandbox://alice" {
		t.Fatalf("EnsureVolume = %q, %v", vol, err)
	}
	// EnsureVolume must NOT eagerly create a sandbox.
	if len(cluster.sandboxes) != 0 {
		t.Fatalf("EnsureVolume unexpectedly created sandbox")
	}

	// 1. First Start creates sandbox, injects secret & patch, launches dsh with dual trusted hosts.
	handle, err := drv.Start(ctx, runtime.StartSpec{
		TenantID:         "alice",
		VolumePath:       vol,
		PublicBaseURL:    "https://cloud.example.com/u/alice/",
		TrustedAuthority: "cloud.example.com",
		GatewaySecret:    "secret-boot-1-abcdefghijklmnopqrstuvwxyz123456",
		LLMVirtualToken:  "dsh_vt_1",
		LLMProxyBaseURL:  "http://192.168.110.20:18091/internal/llm",
		LLMPatchFile:     patchFile,
		Network:          runtime.DefaultNetworkPolicy(18091, ""),
		CPUMilli:         2000,
		MemoryBytes:      2 << 30,
	})
	if err != nil {
		t.Fatalf("Start 1: %v", err)
	}
	if cluster.lastCreate.Network == nil || len(cluster.lastCreate.Network.AllowOut) != 1 || cluster.lastCreate.Network.AllowOut[0] != "192.168.110.20/32" {
		t.Fatalf("expected network.allowOut=[192.168.110.20/32], got %+v", cluster.lastCreate.Network)
	}
	if len(cluster.lastCreate.Network.DenyOut) < 4 {
		t.Fatalf("expected RFC1918+IMDS denyOut rules, got %+v", cluster.lastCreate.Network.DenyOut)
	}
	if handle.RuntimeID != "sb-001" {
		t.Fatalf("expected RuntimeID sb-001, got %q", handle.RuntimeID)
	}
	if handle.UpstreamHost != "3080-sb-001.cube.app" {
		t.Fatalf("expected UpstreamHost 3080-sb-001.cube.app, got %q", handle.UpstreamHost)
	}

	// Verify HTTP routing through InstanceHandle hits port 3080 with UpstreamHost.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, handle.Endpoint+"/_dsh_cloud/status", nil)
	req.Host = handle.UpstreamHost
	req.Header.Set("x-dsh-cloud-gateway-secret", "secret-boot-1-abcdefghijklmnopqrstuvwxyz123456")
	resp, err := (&http.Client{Transport: handle.Transport}).Do(req)
	if err != nil {
		t.Fatalf("guest request via handle failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(bodyBytes), `"host":"3080-sb-001.cube.app"`) {
		t.Fatalf("unexpected guest proxy response: %s", string(bodyBytes))
	}

	// Verify secret & LLM patch uploaded via envd.
	sb := cluster.sandboxes["sb-001"]
	if strings.TrimSpace(string(sb.files[guestSecretPath])) != "secret-boot-1-abcdefghijklmnopqrstuvwxyz123456" {
		t.Fatalf("gateway secret not uploaded properly: %q", string(sb.files[guestSecretPath]))
	}
	if string(sb.files[guestLLMPatch]) != "- id: managed-llm\n" {
		t.Fatalf("llm patch not uploaded properly: %q", string(sb.files[guestLLMPatch]))
	}

	// Verify ListManaged discovers running sandbox.
	managed, err := drv.ListManaged(ctx)
	if err != nil || len(managed) != 1 || managed[0].TenantID != "alice" || managed[0].RuntimeID != "sb-001" {
		t.Fatalf("ListManaged = %+v, err=%v", managed, err)
	}

	// Verify ReadLogs works while running.
	logs, err := drv.ReadLogs(ctx, "alice", "sb-001", 50)
	if err != nil || !strings.Contains(logs, "line1") {
		t.Fatalf("ReadLogs = %q, err=%v", logs, err)
	}

	// 2. Stop pauses sandbox (does NOT delete) and caches disk usage.
	if err := drv.Stop(ctx, "alice", "sb-001", 3*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if cluster.pauseCalls != 1 || cluster.deleteCalls != 0 {
		t.Fatalf("expected 1 pause and 0 deletes, got pause=%d delete=%d", cluster.pauseCalls, cluster.deleteCalls)
	}

	// Verify ComputeDiskUsage serves cached usage while paused without resuming.
	usage, err := drv.ComputeDiskUsage(ctx, "alice")
	if err != nil || !usage.Exists || usage.UsedBytes != 4096 || usage.FileCount != 7 {
		t.Fatalf("ComputeDiskUsage (paused) = %+v, err=%v", usage, err)
	}
	if cluster.resumeCalls != 0 {
		t.Fatalf("ComputeDiskUsage unexpectedly resumed paused sandbox")
	}

	// 3. Second Start resumes existing sandbox (does NOT create a new one) and rotates secret.
	handle2, err := drv.Start(ctx, runtime.StartSpec{
		TenantID:         "alice",
		VolumePath:       vol,
		PublicBaseURL:    "https://cloud.example.com/u/alice/",
		TrustedAuthority: "cloud.example.com",
		GatewaySecret:    "secret-boot-2-abcdefghijklmnopqrstuvwxyz123456",
		LLMVirtualToken:  "dsh_vt_2",
		LLMProxyBaseURL:  "http://10.100.0.1:18091/internal/llm",
	})
	if err != nil {
		t.Fatalf("Start 2 (resume): %v", err)
	}
	if handle2.RuntimeID != "sb-001" || cluster.resumeCalls != 1 || len(cluster.sandboxes) != 1 {
		t.Fatalf("expected resume of sb-001, got runtime=%q resumes=%d count=%d", handle2.RuntimeID, cluster.resumeCalls, len(cluster.sandboxes))
	}
	if strings.TrimSpace(string(sb.files[guestSecretPath])) != "secret-boot-2-abcdefghijklmnopqrstuvwxyz123456" {
		t.Fatalf("gateway secret was not rotated on resume")
	}

	// 4. Stop, ExportDshHome, and ImportDshHome (reject symlink archive, accept clean archive).
	if err := drv.Stop(ctx, "alice", "sb-001", 2*time.Second); err != nil {
		t.Fatalf("Stop 2: %v", err)
	}
	var exported bytes.Buffer
	if err := drv.ExportDshHome(ctx, "alice", &exported); err != nil {
		t.Fatalf("ExportDshHome: %v", err)
	}
	if exported.Len() == 0 {
		t.Fatalf("expected non-empty exported tar.gz")
	}
	if sb.info.State != "paused" {
		t.Fatalf("expected sandbox re-paused after export, got %q", sb.info.State)
	}

	// Symlink archive must be rejected on control plane before touching sandbox.
	var badArchive bytes.Buffer
	bgz := gzip.NewWriter(&badArchive)
	btw := tar.NewWriter(bgz)
	_ = btw.WriteHeader(&tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	_ = btw.Close()
	_ = bgz.Close()
	if err := drv.ImportDshHome(ctx, "alice", &badArchive, 10<<20); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("expected ErrInvalidArchive for symlink tar, got %v", err)
	}

	// Clean exported archive imports cleanly and re-pauses.
	if err := drv.ImportDshHome(ctx, "alice", bytes.NewReader(exported.Bytes()), 10<<20); err != nil {
		t.Fatalf("ImportDshHome: %v", err)
	}
	if sb.info.State != "paused" {
		t.Fatalf("expected sandbox re-paused after import, got %q", sb.info.State)
	}

	// 5. DeleteVolume permanently deletes sandbox and local state.
	if err := drv.DeleteVolume(ctx, "alice"); err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}
	if cluster.deleteCalls != 1 || len(cluster.sandboxes) != 0 {
		t.Fatalf("expected sandbox deleted, calls=%d remaining=%d", cluster.deleteCalls, len(cluster.sandboxes))
	}
}

func TestCubeSandboxStartFailurePausesSandboxAndDetectsTruncatedEnvdStream(t *testing.T) {
	cluster := newFakeCubeCluster()
	apiSrv := httptest.NewServer(cluster.apiHandler())
	defer apiSrv.Close()
	// Proxy returns 500 on /files so Start fails after creating sandbox.
	brokenProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/process.Process/Start" {
			w.Header().Set("Content-Type", "application/connect+json")
			writeConnectFrame(w, 0, map[string]any{"event": map[string]any{"end": map[string]any{"exited": true, "exitCode": 0}}})
			writeConnectFrame(w, 2, map[string]any{})
			return
		}
		http.Error(w, "injected write failure", http.StatusInternalServerError)
	}))
	defer brokenProxy.Close()

	drv, err := NewDriver(Config{
		APIURL:     apiSrv.URL,
		ProxyURL:   brokenProxy.URL,
		TemplateID: "tpl-dsh-1",
		Domain:     "cube.app",
		DataDir:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	_, err = drv.Start(context.Background(), runtime.StartSpec{
		TenantID:      "bob",
		GatewaySecret: "secret-boot-fail-abcdefghijklmnopqrstuvwxyz123",
	})
	if err == nil {
		t.Fatal("expected Start to fail on /files error")
	}
	if cluster.pauseCalls != 1 {
		t.Fatalf("expected failed Start to auto-pause sandbox to prevent RAM leak, pauseCalls=%d", cluster.pauseCalls)
	}

	// Verify decodeConnectProcessStream rejects truncated stream with no end/trailer frame.
	var partial bytes.Buffer
	writeConnectFrame(&partial, 0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 9}}})
	if _, err := decodeConnectProcessStream(&partial); err == nil {
		t.Fatal("expected error for truncated Connect-RPC process stream")
	}
}

// TestCubeSandboxLiveSmoke runs an opt-in end-to-end protocol smoke check against a real CubeSandbox node.
// Example:
//
//	DSH_CLOUD_CUBE_LIVE_TEST=1 DSH_CLOUD_CUBE_API_URL=http://192.168.110.20:13000 \
//	DSH_CLOUD_CUBE_PROXY_URL=http://192.168.110.20:18080 DSH_CLOUD_CUBE_TEMPLATE_ID=tpl-... \
//	go test -v -run TestCubeSandboxLiveSmoke ./internal/runtime/cubesandbox
func TestCubeSandboxLiveSmoke(t *testing.T) {
	if os.Getenv("DSH_CLOUD_CUBE_LIVE_TEST") != "1" {
		t.Skip("set DSH_CLOUD_CUBE_LIVE_TEST=1 to run live CubeSandbox smoke test")
	}
	apiURL := os.Getenv("DSH_CLOUD_CUBE_API_URL")
	proxyURL := os.Getenv("DSH_CLOUD_CUBE_PROXY_URL")
	tplID := os.Getenv("DSH_CLOUD_CUBE_TEMPLATE_ID")
	if apiURL == "" || proxyURL == "" || tplID == "" {
		t.Fatal("DSH_CLOUD_CUBE_API_URL, DSH_CLOUD_CUBE_PROXY_URL, and DSH_CLOUD_CUBE_TEMPLATE_ID are required")
	}

	api, err := NewAPIClient(apiURL, os.Getenv("DSH_CLOUD_CUBE_API_KEY"), nil)
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	envd, err := NewEnvdClient(proxyURL, "cube.app", nil)
	if err != nil {
		t.Fatalf("NewEnvdClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sb, err := api.CreateSandbox(ctx, CreateSandboxRequest{
		TemplateID: tplID,
		Timeout:    120,
		AutoPause:  true,
		Metadata:   map[string]string{metaManaged: "true", metaTenant: "_go_live_smoke", metaNode: "smoke"},
	})
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	defer func() {
		delCtx, delCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer delCancel()
		if delErr := api.DeleteSandbox(delCtx, sb.SandboxID); delErr != nil {
			t.Errorf("cleanup DeleteSandbox(%s): %v", sb.SandboxID, delErr)
		}
	}()

	if err := envd.WaitReady(ctx, sb.SandboxID, sb.Domain, sb.EnvdAccessToken); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	wantPayload := []byte("dsh-cloud-go-envd-smoke\n")
	if err := envd.WriteFile(ctx, sb.SandboxID, sb.Domain, sb.EnvdAccessToken, "root", "/tmp/go-smoke.txt", wantPayload); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var gotBuf bytes.Buffer
	if err := envd.ReadFile(ctx, sb.SandboxID, sb.Domain, sb.EnvdAccessToken, "root", "/tmp/go-smoke.txt", &gotBuf); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(gotBuf.Bytes(), wantPayload) {
		t.Fatalf("ReadFile mismatch: got %q want %q", gotBuf.String(), string(wantPayload))
	}
	cmdRes, err := envd.RunCommand(ctx, sb.SandboxID, sb.Domain, sb.EnvdAccessToken, CommandRequest{
		Cmd:  "/bin/sh",
		Args: []string{"-c", "echo ok && cat /tmp/go-smoke.txt"},
		User: "root",
	})
	if err != nil || cmdRes.ExitCode != 0 || !strings.Contains(cmdRes.Stdout, "dsh-cloud-go-envd-smoke") {
		t.Fatalf("RunCommand unexpected: res=%+v err=%v", cmdRes, err)
	}
	if err := api.SetTimeout(ctx, sb.SandboxID, 180); err != nil {
		t.Fatalf("SetTimeout: %v", err)
	}
	if err := api.PauseSandbox(ctx, sb.SandboxID); err != nil {
		t.Fatalf("PauseSandbox: %v", err)
	}
	if _, err := api.ResumeSandbox(ctx, sb.SandboxID, 120); err != nil {
		t.Fatalf("ResumeSandbox: %v", err)
	}
	if err := envd.WaitReady(ctx, sb.SandboxID, sb.Domain, sb.EnvdAccessToken); err != nil {
		t.Fatalf("WaitReady after resume: %v", err)
	}
	var afterResume bytes.Buffer
	if err := envd.ReadFile(ctx, sb.SandboxID, sb.Domain, sb.EnvdAccessToken, "root", "/tmp/go-smoke.txt", &afterResume); err != nil {
		t.Fatalf("ReadFile after resume: %v", err)
	}
	if !bytes.Equal(afterResume.Bytes(), wantPayload) {
		t.Fatalf("file did not persist across pause/resume: got %q", afterResume.String())
	}
}

func TestCubeSandboxDriverHelpers(t *testing.T) {
	t.Run("buildGuestEnvs with outbound proxy and leading-dot domain", func(t *testing.T) {
		spec := runtime.StartSpec{
			PublicBaseURL:     "https://cloud.example.com/u/alice/",
			TrustedAuthority:  "cloud.example.com",
			LLMVirtualToken:   "dsh_vt_test",
			LLMProxyBaseURL:   "http://192.168.110.20:18091/internal/llm",
			NodeMaxOldSpaceMB: 2048,
			Network: runtime.NetworkPolicy{
				OutboundHTTPProxy: "http://proxy.internal:3128",
			},
		}
		envs := buildGuestEnvs(spec, "..cube.app", "3080-sb-1.cube.app", true)
		wantNoProxy := runtime.BuildNoProxyValue(spec.LLMProxyBaseURL, ".cube.app")

		if envs["HTTP_PROXY"] != "http://proxy.internal:3128" || envs["HTTPS_PROXY"] != "http://proxy.internal:3128" {
			t.Fatalf("unexpected proxy envs: HTTP_PROXY=%q HTTPS_PROXY=%q", envs["HTTP_PROXY"], envs["HTTPS_PROXY"])
		}
		if envs["NO_PROXY"] != wantNoProxy || envs["no_proxy"] != wantNoProxy {
			t.Fatalf("NO_PROXY=%q no_proxy=%q, want %q", envs["NO_PROXY"], envs["no_proxy"], wantNoProxy)
		}
		if !strings.Contains(envs["NO_PROXY"], ".cube.app") || strings.Contains(envs["NO_PROXY"], "..cube.app") || !strings.Contains(envs["NO_PROXY"], "192.168.110.20") {
			t.Fatalf("NO_PROXY missing normalized domain or LLM proxy host: %q", envs["NO_PROXY"])
		}
		if envs["DSH_CLOUD_NODE_MAX_OLD_SPACE_MB"] != "2048" {
			t.Fatalf("DSH_CLOUD_NODE_MAX_OLD_SPACE_MB=%q, want 2048", envs["DSH_CLOUD_NODE_MAX_OLD_SPACE_MB"])
		}
		if envs["DSH_CLOUD_LLM_PATCH"] != guestLLMPatch {
			t.Fatalf("DSH_CLOUD_LLM_PATCH=%q, want %q", envs["DSH_CLOUD_LLM_PATCH"], guestLLMPatch)
		}
	})

	t.Run("backfillStateFromInfo", func(t *testing.T) {
		// Nil state is a safe no-op.
		backfillStateFromInfo(nil, SandboxInfo{Domain: "cube.app", EnvdAccessToken: "tok-nil"})

		// Empty/whitespace fields are filled from trimmed info values.
		st := TenantState{Domain: "   ", EnvdAccessToken: "\t"}
		backfillStateFromInfo(&st, SandboxInfo{Domain: " cube.app ", EnvdAccessToken: " tok-123 "})
		if st.Domain != "cube.app" || st.EnvdAccessToken != "tok-123" {
			t.Fatalf("backfill empty state: got %+v", st)
		}

		// Already-populated fields are preserved even when info differs or is empty.
		backfillStateFromInfo(&st, SandboxInfo{Domain: "other.app", EnvdAccessToken: "tok-other"})
		backfillStateFromInfo(&st, SandboxInfo{})
		if st.Domain != "cube.app" || st.EnvdAccessToken != "tok-123" {
			t.Fatalf("backfill overwrote populated state: got %+v", st)
		}
	})

	t.Run("SetDefaultTemplateID", func(t *testing.T) {
		drv, err := NewDriver(Config{
			APIURL:     "http://127.0.0.1:13000",
			ProxyURL:   "http://127.0.0.1:18080",
			TemplateID: "tpl-initial",
			DataDir:    t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewDriver: %v", err)
		}
		drv.SetDefaultTemplateID("  tpl-updated  ")
		if got := drv.fallbackTemplateID(); got != "tpl-updated" {
			t.Fatalf("fallbackTemplateID()=%q, want tpl-updated", got)
		}
	})
}

func TestMaintenanceSandboxEnforcesNetworkPolicyTemplateFallbackAndStateSync(t *testing.T) {
	cluster := newFakeCubeCluster()
	apiSrv := httptest.NewServer(cluster.apiHandler())
	defer apiSrv.Close()
	proxySrv := httptest.NewServer(cluster.proxyHandler())
	defer proxySrv.Close()

	drv, err := NewDriver(Config{
		APIURL:            apiSrv.URL,
		ProxyURL:          proxySrv.URL,
		TemplateID:        "dsh-tpl-v1",
		Domain:            "cube.app",
		Timeout:           10 * time.Minute,
		DataDir:           t.TempDir(),
		NodeID:            "node-net-1",
		LLMProxyBaseURL:   "http://10.20.30.40:18091/internal/llm",
		OutboundHTTPProxy: "http://10.20.30.50:3128",
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	// Build a minimal valid tar.gz archive for ImportDshHome.
	var tarBuf bytes.Buffer
	gzw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gzw)
	body := []byte("hello: world\n")
	_ = tw.WriteHeader(&tar.Header{Name: "config.yml", Mode: 0o600, Size: int64(len(body))})
	_, _ = tw.Write(body)
	_ = tw.Close()
	_ = gzw.Close()

	// 1. Fresh tenant ImportDshHome MUST pass full RFC1918/IMDS DenyOut + AllowOut to CreateSandbox.
	if err := drv.ImportDshHome(context.Background(), "alice", bytes.NewReader(tarBuf.Bytes()), 1<<20); err != nil {
		t.Fatalf("ImportDshHome fresh tenant: %v", err)
	}
	cluster.mu.Lock()
	createNet := cluster.lastCreate.Network
	cluster.mu.Unlock()
	if createNet == nil {
		t.Fatal("expected non-nil Network on maintenance-created sandbox")
	}
	for _, wantDeny := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16"} {
		if !containsString(createNet.DenyOut, wantDeny) {
			t.Fatalf("missing DenyOut %q in %+v", wantDeny, createNet.DenyOut)
		}
	}
	for _, wantAllow := range []string{"10.20.30.40/32", "10.20.30.50/32"} {
		if !containsString(createNet.AllowOut, wantAllow) {
			t.Fatalf("missing AllowOut %q in %+v", wantAllow, createNet.AllowOut)
		}
	}

	// 2. Hot-update network policy + clear default template ID + externally delete sandbox:
	//    404 recreation must fall back to st.TemplateID and apply the updated network policy.
	drv.SetDefaultTemplateID("")
	drv.SetNetworkPolicy("http://10.99.0.1:18091/internal/llm", "")
	cluster.mu.Lock()
	for id := range cluster.sandboxes {
		delete(cluster.sandboxes, id)
	}
	cluster.mu.Unlock()

	if err := drv.ImportDshHome(context.Background(), "alice", bytes.NewReader(tarBuf.Bytes()), 1<<20); err != nil {
		t.Fatalf("ImportDshHome after 404 with st.TemplateID fallback: %v", err)
	}
	cluster.mu.Lock()
	recreateReq := cluster.lastCreate
	cluster.mu.Unlock()
	if recreateReq.TemplateID != "dsh-tpl-v1" {
		t.Fatalf("expected 404 recreation to fall back to st.TemplateID=dsh-tpl-v1, got %q", recreateReq.TemplateID)
	}
	if recreateReq.Network == nil || !containsString(recreateReq.Network.AllowOut, "10.99.0.1/32") || !containsString(recreateReq.Network.DenyOut, "169.254.0.0/16") {
		t.Fatalf("unexpected recreated network config: %+v", recreateReq.Network)
	}

	// 3. When both fallbackTemplateID and st.TemplateID are empty on 404, return clear validation error.
	if err := drv.state.Save(TenantState{TenantID: "empty-tpl", SandboxID: "sb-gone"}); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	if err := drv.ImportDshHome(context.Background(), "empty-tpl", bytes.NewReader(tarBuf.Bytes()), 1<<20); err == nil || !strings.Contains(err.Error(), "template ID is required") {
		t.Fatalf("expected template ID required error, got %v", err)
	}

	// 4. When sandbox is already "running" with empty local EnvdAccessToken, withMaintenanceSandbox
	//    must sync EnvdAccessToken/Domain from GetSandbox and persist it.
	cluster.mu.Lock()
	var aliceSB *fakeSandbox
	for _, sb := range cluster.sandboxes {
		aliceSB = sb
	}
	aliceSB.info.State = "running"
	aliceSB.info.Domain = "synced.cube.app"
	aliceSB.info.EnvdAccessToken = "tok-synced-running"
	sbID := aliceSB.info.SandboxID
	cluster.mu.Unlock()

	if err := drv.state.Save(TenantState{TenantID: "alice", SandboxID: sbID, TemplateID: "dsh-tpl-v1"}); err != nil {
		t.Fatalf("state.Save partial: %v", err)
	}
	st, cleanup, err := drv.withMaintenanceSandbox(context.Background(), "alice", false)
	if err != nil {
		t.Fatalf("withMaintenanceSandbox running sync: %v", err)
	}
	cleanup()
	if st.Domain != "synced.cube.app" || st.EnvdAccessToken != "tok-synced-running" {
		t.Fatalf("expected synced state from running sandbox, got %+v", st)
	}
	persisted, ok, err := drv.state.Get("alice")
	if err != nil || !ok || persisted.EnvdAccessToken != "tok-synced-running" || persisted.Domain != "synced.cube.app" {
		t.Fatalf("expected persisted synced state, got ok=%v st=%+v err=%v", ok, persisted, err)
	}
}

func TestEnvdWaitReadyReusesKeepAliveAcrossPolls(t *testing.T) {
	var attempts int
	remoteAddrs := make(map[string]int)
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		cur := attempts
		remoteAddrs[r.RemoteAddr]++
		mu.Unlock()
		if cur == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("booting"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	envd, err := NewEnvdClient(srv.URL, "cube.app", nil)
	if err != nil {
		t.Fatalf("NewEnvdClient: %v", err)
	}
	if err := envd.WaitReady(context.Background(), "sb-ka", "cube.app", "tok"); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	mu.Lock()
	gotAttempts := attempts
	uniqueConns := len(remoteAddrs)
	mu.Unlock()
	if gotAttempts != 2 {
		t.Fatalf("expected 2 poll attempts, got %d", gotAttempts)
	}
	if uniqueConns != 1 {
		t.Fatalf("expected HTTP keep-alive connection reuse across WaitReady polls, saw %d distinct client sockets", uniqueConns)
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
