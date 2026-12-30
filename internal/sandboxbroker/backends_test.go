package sandboxbroker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/runtime/cubesandbox"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func TestLocalBackendPersistentShellSetsidKillGrandchildPipesReadOnlySkillsAndPorts(t *testing.T) {
	skillsDir := t.TempDir()
	pluginDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(skillsDir, "SKILL.md"), []byte("readonly-skill"), 0o644); err != nil {
		t.Fatalf("write skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "manifest.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatalf("write plugin: %v", err)
	}

	b, _, _, _ := newTestLocalBroker(t, BrokerConfig{
		WarmPoolSize:             1,
		HotWindow:                10 * time.Second,
		DestroyTTL:               30 * time.Second,
		SkillsDir:                skillsDir,
		PluginStoreDir:           pluginDir,
		ExtraBlockedPreviewPorts: []int{18091},
	})
	ctx := context.Background()
	hostStartWD, _ := os.Getwd()

	acqA, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s1"})
	if err != nil {
		t.Fatalf("AcquireLease alice: %v", err)
	}
	acqB, err := b.AcquireLease(ctx, AcquireRequest{TenantID: "bob", SessionID: "s1"})
	if err != nil {
		t.Fatalf("AcquireLease bob: %v", err)
	}

	// 1. Persistent virtualCwd, exported env, and umask across consecutive Exec calls without mutating host CWD!
	r1, err := b.Exec(ctx, "alice", ExecRequest{
		LeaseID: acqA.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", "mkdir -p /workspace/default/sub && cd /workspace/default/sub && export MY_SESSION_VAR=persisted42 && umask 0077"},
	})
	if err != nil || r1.ExitCode != 0 || r1.EffectiveCwd != "/workspace/default/sub" {
		t.Fatalf("Exec 1 failed: %+v err=%v", r1, err)
	}
	if r1.PID <= 1 || r1.PID != r1.PGID {
		t.Fatalf("expected setsid PID == PGID > 1, got pid=%d pgid=%d", r1.PID, r1.PGID)
	}
	r2, err := b.Exec(ctx, "alice", ExecRequest{
		LeaseID: acqA.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", `printf '%s|%s|%s' "$(pwd)" "$MY_SESSION_VAR" "$(umask)"`},
	})
	if err != nil || r2.ExitCode != 0 || r2.Stdout != "/workspace/default/sub|persisted42|0077" {
		t.Fatalf("expected persisted shell context, got %+v err=%v", r2, err)
	}
	if afterWD, _ := os.Getwd(); afterWD != hostStartWD {
		t.Fatalf("control-plane CWD mutated: %s -> %s", hostStartWD, afterWD)
	}

	// 2. Read-only /opt/skills and /opt/dsh-plugin-store MUST reject writes with EROFS / non-zero exit code!
	roCheck, err := b.Exec(ctx, "alice", ExecRequest{
		LeaseID: acqA.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", "touch /opt/skills/pwn.txt"},
	})
	if err != nil || roCheck.ExitCode == 0 {
		t.Fatalf("expected write to /opt/skills to fail with non-zero exit code (EROFS), got %+v err=%v", roCheck, err)
	}
	roPluginCheck, err := b.Exec(ctx, "alice", ExecRequest{
		LeaseID: acqA.LeaseID,
		Cmd:     "bash",
		Args:    []string{"-c", "touch /opt/dsh-plugin-store/pwn.txt"},
	})
	if err != nil || roPluginCheck.ExitCode == 0 {
		t.Fatalf("expected write to /opt/dsh-plugin-store to fail with non-zero exit code (EROFS), got %+v err=%v", roPluginCheck, err)
	}

	// 3. Cascading KillProcessGroup on grandchild holding stdout pipe open (zero cmd.Wait hang!).
	cancelCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = b.Exec(cancelCtx, "alice", ExecRequest{
			LeaseID: acqA.LeaseID,
			Cmd:     "sh",
			Args:    []string{"-c", `sleep 300 & echo $! > /workspace/default/gchild.pid; wait`},
		})
	}()

	var gchildPID int
	pidFile := filepath.Join(b.Config().DataDir, "tenants", "alice", "workspaces", "default", "gchild.pid")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, rErr := os.ReadFile(pidFile); rErr == nil {
			if p, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && p > 1 {
				gchildPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if gchildPID <= 1 {
		cancel()
		t.Fatalf("grandchild PID was not written")
	}

	tCancel := time.Now()
	cancel()
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("Exec hung after context cancel (grandchild pipe deadlock!)")
	}
	if time.Since(tCancel) > 1200*time.Millisecond {
		t.Fatalf("cascading KillProcessGroup took too long: %v", time.Since(tCancel))
	}
	// Poll briefly for OS process table reap of grandchild.
	reapDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(reapDeadline) {
		if errors.Is(syscall.Kill(gchildPID, 0), syscall.ESRCH) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := syscall.Kill(gchildPID, 0); !errors.Is(err, syscall.ESRCH) {
		_ = syscall.Kill(gchildPID, syscall.SIGKILL)
		t.Fatalf("grandchild process %d survived KillProcessGroup!", gchildPID)
	}

	// 4. Sandbox-isolated port discovery: launch python3 HTTP listener inside Alice's sandbox and verify Bob never sees it!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find free port: %v", err)
	}
	freePort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	srvCtx, srvCancel := context.WithCancel(ctx)
	defer srvCancel()
	go func() {
		_, _ = b.Exec(srvCtx, "alice", ExecRequest{
			LeaseID: acqA.LeaseID,
			Cmd:     "python3",
			Args:    []string{"-m", "http.server", strconv.Itoa(freePort), "--bind", "127.0.0.1"},
		})
	}()

	foundAlicePort := false
	portDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(portDeadline) {
		portsA, _ := b.DiscoverPorts(ctx, "alice")
		for _, p := range portsA {
			if p.Port == freePort {
				foundAlicePort = true
				break
			}
		}
		if foundAlicePort {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !foundAlicePort {
		t.Fatalf("expected Alice DiscoverPorts to find %d", freePort)
	}

	portsB, err := b.DiscoverPorts(ctx, "bob")
	if err != nil {
		t.Fatalf("DiscoverPorts bob: %v", err)
	}
	for _, p := range portsB {
		if p.Port == freePort {
			t.Fatalf("PORT ISOLATION VIOLATION: Bob discovered Alice's port %d!", freePort)
		}
	}
	_ = acqB

	// 5. Also verify ForceFallbackMode (non-mountns fallback) enforces read-only /opt/skills write failure!
	fbRoot := t.TempDir()
	fbSkills := filepath.Join(fbRoot, "ro_skills")
	if err := os.MkdirAll(fbSkills, 0o755); err != nil {
		t.Fatalf("mkdir fbSkills: %v", err)
	}
	_ = os.Chmod(fbSkills, 0o555)
	defer func() { _ = os.Chmod(fbSkills, 0o755) }()

	fbBackend, err := NewLocalProcessSandboxBackend(LocalBackendConfig{
		DataDir:           fbRoot,
		SkillsDir:         fbSkills,
		ForceFallbackMode: true,
	})
	if err != nil {
		t.Fatalf("NewLocalProcessSandboxBackend fallback: %v", err)
	}
	defer func() { _ = fbBackend.Destroy(ctx, "sbx_fb_1") }()
	if _, err := fbBackend.CreateForTenant(ctx, "sbx_fb_1", "alice", filepath.Join(fbRoot, "ws")); err != nil {
		t.Fatalf("fallback CreateForTenant: %v", err)
	}
	fbExec, err := fbBackend.Exec(ctx, "sbx_fb_1", BackendExecSpec{
		ExecID: "fb_ro",
		Cmd:    "sh",
		Args:   []string{"-c", "touch " + shellSingleQuote(filepath.Join(fbSkills, "evil.txt"))},
		Cwd:    "/workspace/default",
	})
	if err != nil || fbExec.ExitCode == 0 {
		t.Fatalf("expected fallback read-only skills dir write to fail non-zero, got %+v err=%v", fbExec, err)
	}
}

func TestContainerSandboxBackendMockCLILifecycleAndSecurityFlags(t *testing.T) {
	dataDir := t.TempDir()
	skillsDir := t.TempDir()
	pluginDir := t.TempDir()

	var mu sync.Mutex
	var recordedCalls [][]string
	containers := make(map[string]string) // name -> "running"|"paused"
	containerLabels := make(map[string]map[string]string)

	runner := func(_ context.Context, spec ContainerCommandSpec) (ContainerCommandOutput, error) {
		mu.Lock()
		defer mu.Unlock()
		argsCopy := append([]string{spec.Binary}, spec.Args...)
		recordedCalls = append(recordedCalls, argsCopy)

		if len(spec.Args) == 0 {
			return ContainerCommandOutput{ExitCode: 1}, nil
		}
		sub := spec.Args[0]
		switch sub {
		case "create":
			var cname string
			labels := make(map[string]string)
			for i := 1; i < len(spec.Args); i++ {
				if spec.Args[i] == "--name" && i+1 < len(spec.Args) {
					cname = spec.Args[i+1]
					i++
				} else if spec.Args[i] == "--label" && i+1 < len(spec.Args) {
					k, v, ok := strings.Cut(spec.Args[i+1], "=")
					if ok {
						labels[k] = v
					}
					i++
				}
			}
			containers[cname] = "created"
			containerLabels[cname] = labels
			return ContainerCommandOutput{ExitCode: 0, Stdout: cname + "\n"}, nil
		case "start":
			containers[spec.Args[1]] = "running"
			return ContainerCommandOutput{ExitCode: 0}, nil
		case "pause":
			containers[spec.Args[1]] = "paused"
			return ContainerCommandOutput{ExitCode: 0}, nil
		case "unpause":
			if _, ok := containers[spec.Args[1]]; !ok {
				return ContainerCommandOutput{ExitCode: 1, Stderr: "No such container"}, nil
			}
			containers[spec.Args[1]] = "running"
			return ContainerCommandOutput{ExitCode: 0}, nil
		case "rm":
			cname := spec.Args[len(spec.Args)-1]
			delete(containers, cname)
			delete(containerLabels, cname)
			return ContainerCommandOutput{ExitCode: 0}, nil
		case "exec":
			return ContainerCommandOutput{ExitCode: 0, Stdout: "container-exec-ok\n"}, nil
		case "ps":
			var lines []string
			for cname, st := range containers {
				lblParts := make([]string, 0)
				for k, v := range containerLabels[cname] {
					lblParts = append(lblParts, k+"="+v)
				}
				raw, _ := json.Marshal(map[string]any{
					"Names":  cname,
					"State":  st,
					"Status": st,
					"Labels": strings.Join(lblParts, ","),
				})
				lines = append(lines, string(raw))
			}
			return ContainerCommandOutput{ExitCode: 0, Stdout: strings.Join(lines, "\n")}, nil
		default:
			return ContainerCommandOutput{ExitCode: 0}, nil
		}
	}

	cb, err := NewContainerSandboxBackend(ContainerBackendConfig{
		Binary:         "podman",
		Image:          "ghcr.io/zxrneu/dsh-sandbox:test",
		DataDir:        dataDir,
		NodeID:         "node-a",
		SkillsDir:      skillsDir,
		PluginStoreDir: pluginDir,
		CPUs:           "1.0",
		Memory:         "512m",
		Runner:         runner,
	})
	if err != nil {
		t.Fatalf("NewContainerSandboxBackend: %v", err)
	}
	if cb.Name() != "podman" {
		t.Fatalf("Name() = %q, want podman", cb.Name())
	}

	ctx := context.Background()
	wsDir := filepath.Join(dataDir, "tenants", "alice", "workspaces")
	if err := os.MkdirAll(filepath.Join(wsDir, "default"), 0o755); err != nil {
		t.Fatalf("mkdir wsDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "default", "seed.txt"), []byte("from-host"), 0o644); err != nil {
		t.Fatalf("write seed.txt: %v", err)
	}

	info, err := cb.CreateWarm(ctx, "sbx_cont_1")
	if err != nil {
		t.Fatalf("CreateWarm: %v", err)
	}
	if info.BackendRuntimeID != "dsh-sbx-sbx_cont_1" {
		t.Fatalf("unexpected runtimeID: %+v", info)
	}

	// Verify hardening CLI flags & dsh.cloud.role=tool-sandbox (and absence of dsh.cloud.tenant!)
	mu.Lock()
	createCmd := strings.Join(recordedCalls[0], " ")
	lbls := containerLabels["dsh-sbx-sbx_cont_1"]
	mu.Unlock()
	for _, flag := range []string{
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=512",
		"--label dsh.cloud.role=tool-sandbox",
		":/opt/skills:ro",
		":/opt/dsh-plugin-store:ro",
	} {
		if !strings.Contains(createCmd, flag) {
			t.Fatalf("missing expected flag %q in create command: %s", flag, createCmd)
		}
	}
	if _, hasMonolithicTenantLabel := lbls["dsh.cloud.tenant"]; hasMonolithicTenantLabel {
		t.Fatalf("tool sandbox must NOT carry dsh.cloud.tenant label (would collide with PodmanDriver.ListManaged)")
	}

	// BindTenant syncs host workspace into warm container slot.
	if err := cb.BindTenant(ctx, "sbx_cont_1", "alice", wsDir); err != nil {
		t.Fatalf("BindTenant: %v", err)
	}
	fsRead, err := cb.FS(ctx, "sbx_cont_1", BackendFSRequest{Op: FSOpRead, Path: "/workspace/default/seed.txt"})
	if err != nil || string(fsRead.Content) != "from-host" {
		t.Fatalf("expected seed.txt synced into container workspace-slot, got %q err=%v", string(fsRead.Content), err)
	}

	// Mutate inside container slot -> Pause flushes back to host workspace!
	if _, err := cb.FS(ctx, "sbx_cont_1", BackendFSRequest{
		Op:            FSOpWrite,
		Path:          "/workspace/default/from_container.txt",
		Content:       []byte("written-in-container"),
		CreateParents: true,
	}); err != nil {
		t.Fatalf("container FS write: %v", err)
	}
	if err := cb.Pause(ctx, "sbx_cont_1"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	hostSynced, err := os.ReadFile(filepath.Join(wsDir, "default", "from_container.txt"))
	if err != nil || string(hostSynced) != "written-in-container" {
		t.Fatalf("expected Pause to flush workspace-slot back to host, got %q err=%v", string(hostSynced), err)
	}

	// Mutate host workspace while paused -> Resume(hostWorkspaceDirty=true) re-hydrates slot!
	if err := os.WriteFile(filepath.Join(wsDir, "default", "while_paused.txt"), []byte("cold-upload"), 0o644); err != nil {
		t.Fatalf("write while_paused.txt: %v", err)
	}
	if err := cb.Resume(ctx, "sbx_cont_1", wsDir, true); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	fsRead2, err := cb.FS(ctx, "sbx_cont_1", BackendFSRequest{Op: FSOpRead, Path: "/workspace/default/while_paused.txt"})
	if err != nil || string(fsRead2.Content) != "cold-upload" {
		t.Fatalf("expected Resume to re-hydrate cold host upload, got %q err=%v", string(fsRead2.Content), err)
	}

	execOut, err := cb.Exec(ctx, "sbx_cont_1", BackendExecSpec{ExecID: "e1", Cmd: "echo", Args: []string{"hi"}})
	if err != nil || strings.TrimSpace(execOut.Stdout) != "container-exec-ok" {
		t.Fatalf("Exec: %+v err=%v", execOut, err)
	}
	if err := cb.KillProcessGroup(ctx, "sbx_cont_1", 42, 50*time.Millisecond); err != nil {
		t.Fatalf("KillProcessGroup: %v", err)
	}

	managed, err := cb.ListManaged(ctx)
	if err != nil || len(managed) != 1 || managed[0].SandboxID != "sbx_cont_1" {
		t.Fatalf("ListManaged: %+v err=%v", managed, err)
	}
	if err := cb.Destroy(ctx, "sbx_cont_1"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
}

type mockCubeSandboxServer struct {
	t         *testing.T
	mu        sync.Mutex
	rootDir   string
	vms       map[string]*mockCubeVM
	apiSrv    *httptest.Server
	proxySrv  *httptest.Server
	timeoutCt int
}

type mockCubeVM struct {
	id       string
	state    string
	metadata map[string]string
	network  *cubesandbox.SandboxNetworkConfig
	token    string
	fsRoot   string
}

func newMockCubeSandboxServer(t *testing.T) *mockCubeSandboxServer {
	t.Helper()
	m := &mockCubeSandboxServer{
		t:       t,
		rootDir: t.TempDir(),
		vms:     make(map[string]*mockCubeVM),
	}

	m.apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			var req cubesandbox.CreateSandboxRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			id := fmt.Sprintf("cube_%d", len(m.vms)+1)
			vmDir := filepath.Join(m.rootDir, id)
			_ = os.MkdirAll(filepath.Join(vmDir, "workspace", "default"), 0o755)
			_ = os.MkdirAll(filepath.Join(vmDir, "artifacts"), 0o755)
			_ = os.MkdirAll(filepath.Join(vmDir, "tmp"), 0o755)
			vm := &mockCubeVM{
				id:       id,
				state:    "running",
				metadata: req.Metadata,
				network:  req.Network,
				token:    "envd_tok_" + id,
				fsRoot:   vmDir,
			}
			m.vms[id] = vm
			_ = json.NewEncoder(w).Encode(cubesandbox.SandboxInfo{
				TemplateID:      req.TemplateID,
				SandboxID:       id,
				EnvdAccessToken: vm.token,
				Domain:          "cube.local",
				State:           "running",
				Metadata:        vm.metadata,
			})

		case r.Method == http.MethodGet && (r.URL.Path == "/v2/sandboxes" || r.URL.Path == "/sandboxes"):
			out := make([]cubesandbox.SandboxInfo, 0, len(m.vms))
			for _, vm := range m.vms {
				out = append(out, cubesandbox.SandboxInfo{
					SandboxID:       vm.id,
					EnvdAccessToken: vm.token,
					Domain:          "cube.local",
					State:           vm.state,
					Metadata:        vm.metadata,
				})
			}
			_ = json.NewEncoder(w).Encode(out)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/pause")
			vm, ok := m.vms[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			vm.state = "paused"
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), "/resume")
			vm, ok := m.vms[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			vm.state = "running"
			_ = json.NewEncoder(w).Encode(cubesandbox.SandboxInfo{
				SandboxID:       vm.id,
				EnvdAccessToken: vm.token,
				Domain:          "cube.local",
				State:           "running",
			})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/timeout"):
			m.timeoutCt++
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			delete(m.vms, id)
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	}))

	m.proxySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Host header is "<port>-<cubeID>.cube.local"
		hostOnly := strings.Split(r.Host, ".")[0]
		portStr, cubeID, ok := strings.Cut(hostOnly, "-")
		if !ok {
			http.Error(w, "bad host", http.StatusBadRequest)
			return
		}
		if portStr != "49983" {
			// App preview port routed via CubeProxy!
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "cube-app-port-"+portStr+"-on-"+cubeID)
			return
		}

		m.mu.Lock()
		vm, exists := m.vms[cubeID]
		m.mu.Unlock()
		if !exists {
			http.NotFound(w, r)
			return
		}

		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNoContent)

		case "/files":
			remotePath := r.URL.Query().Get("path")
			localPath := filepath.Join(vm.fsRoot, filepath.FromSlash(strings.TrimPrefix(remotePath, "/")))
			if r.Method == http.MethodPost {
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
				data, _ := io.ReadAll(part)
				_ = os.MkdirAll(filepath.Dir(localPath), 0o755)
				_ = os.WriteFile(localPath, data, 0o644)
				w.WriteHeader(http.StatusOK)
				return
			}
			data, err := os.ReadFile(localPath)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)

		case "/process.Process/Start":
			var hdr [5]byte
			_, _ = io.ReadFull(r.Body, hdr[:])
			n := binary.BigEndian.Uint32(hdr[1:5])
			body := make([]byte, n)
			_, _ = io.ReadFull(r.Body, body)
			var req struct {
				Process struct {
					Cmd  string            `json:"cmd"`
					Args []string          `json:"args"`
					Cwd  string            `json:"cwd"`
					Envs map[string]string `json:"envs"`
				} `json:"process"`
			}
			_ = json.Unmarshal(body, &req)

			// Rewrite virtual paths (/workspace, /tmp, /artifacts) in shell script to vm.fsRoot for real local tar/sh execution!
			pathReplacer := strings.NewReplacer(
				"/workspace", filepath.Join(vm.fsRoot, "workspace"),
				"/artifacts", filepath.Join(vm.fsRoot, "artifacts"),
				"/tmp", filepath.Join(vm.fsRoot, "tmp"),
			)
			rewrittenArgs := make([]string, len(req.Process.Args))
			for i, a := range req.Process.Args {
				rewrittenArgs[i] = pathReplacer.Replace(a)
			}
			cmdBin := req.Process.Cmd
			if cmdBin == "setsid" && len(rewrittenArgs) > 0 {
				cmdBin = rewrittenArgs[0]
				rewrittenArgs = rewrittenArgs[1:]
			}

			var outBuf, errBuf bytes.Buffer
			exitCode := 0
			c := execCommandInMockVM(cmdBin, rewrittenArgs, vm.fsRoot, req.Process.Envs, &outBuf, &errBuf)
			if err := c; err != nil {
				exitCode = 1
			}
			cleanStdout := strings.ReplaceAll(outBuf.String(), vm.fsRoot+"/", "/")

			w.Header().Set("Content-Type", "application/connect+json")
			w.WriteHeader(http.StatusOK)
			writeConnectFrame(w, 0x00, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 321}}})
			if len(cleanStdout) > 0 || errBuf.Len() > 0 {
				writeConnectFrame(w, 0x00, map[string]any{"event": map[string]any{"data": map[string]any{
					"stdout": base64.StdEncoding.EncodeToString([]byte(cleanStdout)),
					"stderr": base64.StdEncoding.EncodeToString(errBuf.Bytes()),
				}}})
			}
			writeConnectFrame(w, 0x00, map[string]any{"event": map[string]any{"end": map[string]any{"exitCode": exitCode, "exited": true}}})
			writeConnectFrame(w, 0x02, map[string]any{})
		}
	}))

	t.Cleanup(func() {
		m.apiSrv.Close()
		m.proxySrv.Close()
	})
	return m
}

func execCommandInMockVM(cmdBin string, args []string, vmRoot string, envs map[string]string, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := newMockExecCmd(ctx, cmdBin, args)
	cmd.Dir = filepath.Join(vmRoot, "workspace", "default")
	_ = os.MkdirAll(cmd.Dir, 0o755)
	cmd.Env = sortedEnvSlice(buildSanitizedSandboxEnv("mock_cube", envs))
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func writeConnectFrame(w io.Writer, flags byte, v any) {
	raw, _ := json.Marshal(v)
	var hdr [5]byte
	hdr[0] = flags
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(raw)))
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(raw)
}

func TestCubeSandboxBackendMockClusterFullLifecycle(t *testing.T) {
	cluster := newMockCubeSandboxServer(t)
	apiClient, err := cubesandbox.NewAPIClient(cluster.apiSrv.URL, "e2b_test", nil)
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	envdClient, err := cubesandbox.NewEnvdClient(cluster.proxySrv.URL, "cube.local", nil)
	if err != nil {
		t.Fatalf("NewEnvdClient: %v", err)
	}

	cubeBackend, err := NewCubeSandboxBackend(CubeBackendConfig{
		API:           apiClient,
		Envd:          envdClient,
		TemplateID:    "dsh-tool-v1",
		Domain:        "cube.local",
		NodeID:        "node-cube",
		HardTTL:       90 * time.Millisecond, // triggers keepalive every 30ms!
		AllowOutCIDRs: []string{"127.0.0.1/32"},
	})
	if err != nil {
		t.Fatalf("NewCubeSandboxBackend: %v", err)
	}

	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "cube.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	as, err := artifactstore.New(artifactstore.Options{DataDir: dataDir, Store: st})
	if err != nil {
		t.Fatalf("artifactstore.New: %v", err)
	}

	broker, err := NewBroker(BrokerOptions{
		Config: BrokerConfig{
			DataDir:      dataDir,
			NodeID:       "node-cube",
			WarmPoolSize: 1,
			HotWindow:    80 * time.Millisecond,
			DestroyTTL:   5 * time.Second,
			HardTTL:      90 * time.Millisecond,
		},
		Backend:   cubeBackend,
		Store:     st,
		Artifacts: as,
	})
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	defer func() { _ = broker.Shutdown(context.Background()) }()

	ctx := context.Background()
	waitForWarmPoolCount(t, broker, 1, 3*time.Second)

	// Verify denyOut RFC1918/CGNAT/IMDS rules were configured on CubeAPI CreateSandbox!
	cluster.mu.Lock()
	var firstVM *mockCubeVM
	for _, vm := range cluster.vms {
		firstVM = vm
		break
	}
	cluster.mu.Unlock()
	if firstVM == nil || firstVM.network == nil || len(firstVM.network.DenyOut) < 5 {
		t.Fatalf("expected denyOut network config on CubeSandbox VM, got %+v", firstVM)
	}

	// Upload a cold file via WorkspaceCoordinator BEFORE claiming sandbox (0 wake!).
	wh, err := broker.WorkspaceCoordinator().OpenFS(ctx, "alice")
	if err != nil {
		t.Fatalf("OpenFS: %v", err)
	}
	if _, err := wh.SaveFile("/default/pre_upload.csv", strings.NewReader("col1,col2\n1,2\n"), DefaultSaveOpts()); err != nil {
		t.Fatalf("cold SaveFile: %v", err)
	}
	_ = wh.Close()

	// Claim Warm Pool CubeSandbox VM -> verifies /workspace/default/pre_upload.csv was hydrated into VM!
	acq, err := broker.AcquireLease(ctx, AcquireRequest{TenantID: "alice", SessionID: "s1"})
	if err != nil || !acq.FromWarmPool {
		t.Fatalf("AcquireLease cube: %+v err=%v", acq, err)
	}

	// Exec with MaxOutputBytes truncation + writing VM file + emitting /artifacts/out.txt!
	execRes, err := broker.Exec(ctx, "alice", ExecRequest{
		LeaseID:        acq.LeaseID,
		Cmd:            "sh",
		Args:           []string{"-c", "cat /workspace/default/pre_upload.csv && echo FROM_VM > /workspace/default/vm_out.txt && echo ARTIFACT_OK > /artifacts/out.txt && head -c 4096 /dev/zero | tr '\\0' 'X'"},
		MaxOutputBytes: 512,
	})
	if err != nil || !execRes.Truncated || len(execRes.Stdout) > 512 {
		t.Fatalf("expected streaming truncation <=512 bytes on CubeSandboxBackend, got len=%d truncated=%v err=%v", len(execRes.Stdout), execRes.Truncated, err)
	}
	if len(execRes.PromotedArtifacts) != 1 || execRes.PromotedArtifacts[0].Filename != "out.txt" {
		t.Fatalf("expected auto-promoted /artifacts/out.txt from CubeSandbox VM, got %+v", execRes.PromotedArtifacts)
	}

	// Verify HardTTL/3 keepalive fired at least once.
	time.Sleep(80 * time.Millisecond)
	cluster.mu.Lock()
	kaCount := cluster.timeoutCt
	cluster.mu.Unlock()
	if kaCount == 0 {
		t.Fatalf("expected HardTTL/3 keepalive SetTimeout calls > 0")
	}

	// Verify CubeProxy port tunneling via DialTenantPort.
	conn, upHost, err := broker.DialTenantPort(ctx, "alice", 5173)
	if err != nil {
		t.Fatalf("DialTenantPort cube: %v", err)
	}
	_, _ = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", upHost)
	rawProxyResp, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(rawProxyResp), "cube-app-port-5173") {
		t.Fatalf("unexpected CubeProxy tunnel response: %s", string(rawProxyResp))
	}

	// Release lease -> auto-Pause flushes /workspace/default/vm_out.txt back to host for zero-wake reading!
	_, _ = broker.ReleaseLease(ctx, "alice", acq.LeaseID)
	waitForTenantState(t, broker, "alice", "s1", "paused", 2*time.Second)

	wh2, _ := broker.WorkspaceCoordinator().OpenFS(ctx, "alice")
	rc, _, err := wh2.OpenFileForDownload("/default/vm_out.txt")
	if err != nil {
		t.Fatalf("zero-wake read of VM-written file after CubeSandbox Pause failed: %v", err)
	}
	vmBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	_ = wh2.Close()
	if strings.TrimSpace(string(vmBytes)) != "FROM_VM" {
		t.Fatalf("expected FROM_VM flushed on CubeSandbox Pause, got %q", string(vmBytes))
	}
}
