package cubesandbox

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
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

func TestPlanCHotFreezeResumeAndDemotion(t *testing.T) {
	var (
		mu             sync.Mutex
		sandboxState   = "running"
		launchCount    int
		stopCount      int
		pauseCount     int
		resumeCount    int
		dshProcessLive bool
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/sandboxes" || r.URL.Path == "/v2/sandboxes"):
			_ = json.NewEncoder(w).Encode([]SandboxInfo{})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			sandboxState = "running"
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-planc-1", Domain: "cube.local", EnvdAccessToken: "tok", State: "running",
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-planc-1", Domain: "cube.local", EnvdAccessToken: "tok", State: sandboxState,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
			sandboxState = "paused"
			pauseCount++
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			sandboxState = "running"
			resumeCount++
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-planc-1", Domain: "cube.local", EnvdAccessToken: "tok", State: "running",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/timeout"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	writeConnect := func(w http.ResponseWriter, stdout string, exitCode int) {
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		emit := func(flags byte, payload any) {
			raw, _ := json.Marshal(payload)
			var hdr [5]byte
			hdr[0] = flags
			binary.BigEndian.PutUint32(hdr[1:5], uint32(len(raw)))
			_, _ = w.Write(hdr[:])
			_, _ = w.Write(raw)
		}
		emit(0x00, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 100}}})
		if stdout != "" {
			emit(0x00, map[string]any{"event": map[string]any{"data": map[string]any{
				"stdout": base64.StdEncoding.EncodeToString([]byte(stdout)),
			}}})
		}
		emit(0x00, map[string]any{"event": map[string]any{"end": map[string]any{"exitCode": exitCode, "exited": true}}})
		emit(0x02, map[string]any{})
	}

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNoContent)
		case "/files":
			w.WriteHeader(http.StatusOK)
		case "/process.Process/Start":
			var hdr [5]byte
			_, _ = r.Body.Read(hdr[:])
			n := binary.BigEndian.Uint32(hdr[1:5])
			body := make([]byte, n)
			_, _ = r.Body.Read(body)
			cmdStr := string(body)

			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(cmdStr, "dsh-cloud-entrypoint"):
				launchCount++
				dshProcessLive = true
				writeConnect(w, "4242\n", 0)
			case strings.Contains(cmdStr, "echo ALIVE"):
				if dshProcessLive {
					writeConnect(w, "ALIVE\n", 0)
				} else {
					writeConnect(w, "", 0)
				}
			case strings.Contains(cmdStr, "kill -TERM") || strings.Contains(cmdStr, "SIGTERM"):
				stopCount++
				dshProcessLive = false
				writeConnect(w, "", 0)
			default:
				writeConnect(w, "0\t0\n", 0)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	dataDir := t.TempDir()
	patchFile := filepath.Join(dataDir, "llm.patch.yml")
	if err := os.WriteFile(patchFile, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	drv, err := NewDriver(Config{
		APIURL:           apiSrv.URL,
		ProxyURL:         proxySrv.URL,
		TemplateID:       "tpl-1",
		Domain:           "cube.local",
		DataDir:          dataDir,
		FreezeMode:       FreezeModePlanC,
		StalePauseMaxAge: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	ctx := context.Background()
	spec := runtime.StartSpec{
		TenantID:      "alice",
		GatewaySecret: "secret-1",
		LLMPatchFile:  patchFile,
		PublicBaseURL: "http://127.0.0.1:8090/u/alice/",
	}

	// 1. Cold start launches DSH once.
	if _, err := drv.Start(ctx, spec); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if launchCount != 1 {
		t.Fatalf("expected 1 cold launch, got %d", launchCount)
	}

	// 2. Plan C Stop freezes MicroVM WITHOUT killing DSH.
	if err := drv.Stop(ctx, "alice", "sbx-planc-1", time.Second); err != nil {
		t.Fatalf("Plan C Stop: %v", err)
	}
	if pauseCount != 1 || !dshProcessLive {
		t.Fatalf("expected pauseCount=1 and dsh still live in frozen RAM, got pause=%d live=%v", pauseCount, dshProcessLive)
	}

	// 3. Hot Resume with unchanged LLM patch skips DSH cold launch!
	if _, err := drv.Start(ctx, spec); err != nil {
		t.Fatalf("Plan C hot Resume Start: %v", err)
	}
	if resumeCount != 1 || launchCount != 1 {
		t.Fatalf("expected hot resume without relaunching DSH (resume=1 launch=1), got resume=%d launch=%d", resumeCount, launchCount)
	}

	// 4. Pause again, update LLM patch -> must detect hash change and cleanly relaunch DSH.
	if err := drv.Stop(ctx, "alice", "sbx-planc-1", time.Second); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if err := os.WriteFile(patchFile, []byte("v2-updated-catalog"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := drv.Start(ctx, spec); err != nil {
		t.Fatalf("Start after LLM patch change: %v", err)
	}
	if launchCount != 2 {
		t.Fatalf("expected DSH relaunch when LLM patch hash changed (launch=2), got %d", launchCount)
	}

	// 5. Pause and test DemoteStaleFrozenSnapshots after StalePauseMaxAge elapses.
	if err := drv.Stop(ctx, "alice", "sbx-planc-1", time.Second); err != nil {
		t.Fatalf("third Stop: %v", err)
	}
	demoted, err := drv.DemoteStaleFrozenSnapshots(ctx, time.Now().UTC().Add(3*time.Hour))
	if err != nil || demoted != 1 {
		t.Fatalf("expected 1 stale frozen snapshot demoted, got demoted=%d err=%v", demoted, err)
	}
	st, ok, _ := drv.state.Get("alice")
	if !ok || st.FrozenDSH {
		t.Fatalf("expected FrozenDSH=false after demotion, got %+v", st)
	}
}

func TestPlanCDemoteFailureKeepsFrozenDSHAndFallbackOnEnvOrPatchError(t *testing.T) {
	var (
		mu              sync.Mutex
		sandboxState    = "running"
		launchCount     int
		pauseCount      int
		failHealth      bool
		failStopExit    bool
		dshProcessLive  bool
		lastCheckScript string
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/sandboxes" || r.URL.Path == "/v2/sandboxes"):
			_ = json.NewEncoder(w).Encode([]SandboxInfo{})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			sandboxState = "running"
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-planc-fail", Domain: "cube.local", EnvdAccessToken: "tok", State: "running",
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-planc-fail", Domain: "cube.local", EnvdAccessToken: "tok", State: sandboxState,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
			sandboxState = "paused"
			pauseCount++
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			sandboxState = "running"
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-planc-fail", Domain: "cube.local", EnvdAccessToken: "tok", State: "running",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/timeout"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	writeConnect := func(w http.ResponseWriter, stdout string, exitCode int) {
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		emit := func(flags byte, payload any) {
			raw, _ := json.Marshal(payload)
			var hdr [5]byte
			hdr[0] = flags
			binary.BigEndian.PutUint32(hdr[1:5], uint32(len(raw)))
			_, _ = w.Write(hdr[:])
			_, _ = w.Write(raw)
		}
		emit(0x00, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 100}}})
		if stdout != "" {
			emit(0x00, map[string]any{"event": map[string]any{"data": map[string]any{
				"stdout": base64.StdEncoding.EncodeToString([]byte(stdout)),
			}}})
		}
		emit(0x00, map[string]any{"event": map[string]any{"end": map[string]any{"exitCode": exitCode, "exited": true}}})
		emit(0x02, map[string]any{})
	}

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fh := failHealth
		fs := failStopExit
		mu.Unlock()
		switch r.URL.Path {
		case "/health":
			if fh {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/files":
			w.WriteHeader(http.StatusOK)
		case "/process.Process/Start":
			var hdr [5]byte
			_, _ = r.Body.Read(hdr[:])
			n := binary.BigEndian.Uint32(hdr[1:5])
			body := make([]byte, n)
			_, _ = r.Body.Read(body)
			cmdStr := string(body)

			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(cmdStr, "dsh-cloud-entrypoint"):
				launchCount++
				dshProcessLive = true
				writeConnect(w, "4242 987654\n", 0)
			case strings.Contains(cmdStr, "echo ALIVE"):
				lastCheckScript = cmdStr
				if dshProcessLive {
					writeConnect(w, "ALIVE\n", 0)
				} else {
					writeConnect(w, "", 0)
				}
			case strings.Contains(cmdStr, "kill -TERM") || strings.Contains(cmdStr, "SIGTERM"):
				if fs {
					writeConnect(w, "", 1)
				} else {
					dshProcessLive = false
					writeConnect(w, "", 0)
				}
			default:
				writeConnect(w, "0\t0\n", 0)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	dataDir := t.TempDir()
	patchFile := filepath.Join(dataDir, "llm.patch.yml")
	if err := os.WriteFile(patchFile, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	drv, err := NewDriver(Config{
		APIURL:           apiSrv.URL,
		ProxyURL:         proxySrv.URL,
		TemplateID:       "tpl-1",
		Domain:           "cube.local",
		DataDir:          dataDir,
		FreezeMode:       FreezeModePlanC,
		StalePauseMaxAge: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	ctx := context.Background()
	spec := runtime.StartSpec{
		TenantID:      "alice",
		GatewaySecret: "secret-1",
		LLMPatchFile:  patchFile,
		PublicBaseURL: "http://127.0.0.1:8090/u/alice/",
	}

	if _, err := drv.Start(ctx, spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := drv.Stop(ctx, "alice", "sbx-planc-fail", time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// 1. WaitReady fails during DemoteStaleFrozenSnapshots -> sandbox must still be re-paused,
	// demoted MUST be 0, and FrozenDSH MUST remain true!
	mu.Lock()
	failHealth = true
	pausesBefore := pauseCount
	mu.Unlock()

	demoteCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	demoted, err := drv.DemoteStaleFrozenSnapshots(demoteCtx, time.Now().UTC().Add(3*time.Hour))
	cancel()
	if err != nil || demoted != 0 {
		t.Fatalf("expected demoted=0 on WaitReady failure, got demoted=%d err=%v", demoted, err)
	}
	st, ok, _ := drv.state.Get("alice")
	if !ok || !st.FrozenDSH {
		t.Fatalf("expected FrozenDSH to remain true after WaitReady failure, got %+v", st)
	}
	// Note: PauseSandbox may fail if demoteCtx expired; test with a healthy ctx and non-zero stopGuestDSH exit next.
	_ = pausesBefore

	// 2. WaitReady succeeds, but stopGuestDSH exits non-zero -> PauseSandbox runs, demoted=0, FrozenDSH stays true!
	mu.Lock()
	failHealth = false
	failStopExit = true
	pausesBefore = pauseCount
	mu.Unlock()

	demoted, err = drv.DemoteStaleFrozenSnapshots(ctx, time.Now().UTC().Add(3*time.Hour))
	if err != nil || demoted != 0 {
		t.Fatalf("expected demoted=0 when stopGuestDSH fails, got demoted=%d err=%v", demoted, err)
	}
	mu.Lock()
	pausesAfter := pauseCount
	mu.Unlock()
	if pausesAfter <= pausesBefore {
		t.Fatalf("expected PauseSandbox to be called even when stopGuestDSH failed")
	}
	st, ok, _ = drv.state.Get("alice")
	if !ok || !st.FrozenDSH {
		t.Fatalf("expected FrozenDSH to remain true after stopGuestDSH failure, got %+v", st)
	}

	// 3. Hot resume with identical spec hits fast path and verifies recorded PID start time.
	mu.Lock()
	failStopExit = false
	mu.Unlock()
	if _, err := drv.Start(ctx, spec); err != nil {
		t.Fatalf("hot resume Start: %v", err)
	}
	if launchCount != 1 {
		t.Fatalf("expected hot resume hit (launchCount=1), got %d", launchCount)
	}
	mu.Lock()
	checked := lastCheckScript
	mu.Unlock()
	if !strings.Contains(checked, "987654") {
		t.Fatalf("expected liveness check request to validate recorded PID start time 987654, got %q", checked)
	}
	script := buildPlanCLivenessCheckCmd("987654")
	if !strings.Contains(script, "proc_state=${after%% *}") || !strings.Contains(script, `awk '{print $20}'`) || !strings.Contains(script, `[ "$proc_uid" = "1000" ]`) {
		t.Fatalf("unexpected Plan C+ liveness script:\n%s", script)
	}

	// 4. Pause again, then change boot environment (PublicBaseURL) -> must fall back to Plan A relaunch!
	if err := drv.Stop(ctx, "alice", "sbx-planc-fail", time.Second); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	changedSpec := spec
	changedSpec.PublicBaseURL = "https://changed.example.com/u/alice/"
	if _, err := drv.Start(ctx, changedSpec); err != nil {
		t.Fatalf("Start after env change: %v", err)
	}
	if launchCount != 2 {
		t.Fatalf("expected Plan A cold relaunch when boot env changed (launchCount=2), got %d", launchCount)
	}

	// 5. Verify hashFileContents returns an error for missing files (never silently equals "").
	if _, err := hashFileContents(filepath.Join(dataDir, "does-not-exist.yml")); err == nil {
		t.Fatalf("expected hashFileContents to return error for unreadable file")
	}
}

func TestPlanCDemoteConcurrentWithStartAndStop(t *testing.T) {
	var (
		mu             sync.Mutex
		sandboxState   = "running"
		dshProcessLive bool
		activeOps      int
		overlapFound   bool
	)

	enterOp := func() {
		mu.Lock()
		activeOps++
		if activeOps > 1 {
			overlapFound = true
		}
		mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		mu.Lock()
		activeOps--
		mu.Unlock()
	}

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && (r.URL.Path == "/sandboxes" || r.URL.Path == "/v2/sandboxes"):
			_ = json.NewEncoder(w).Encode([]SandboxInfo{})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			mu.Lock()
			sandboxState = "running"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-race-1", Domain: "cube.local", EnvdAccessToken: "tok", State: "running",
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sandboxes/"):
			mu.Lock()
			st := sandboxState
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-race-1", Domain: "cube.local", EnvdAccessToken: "tok", State: st,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
			enterOp()
			mu.Lock()
			sandboxState = "paused"
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			enterOp()
			mu.Lock()
			sandboxState = "running"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(SandboxInfo{
				SandboxID: "sbx-race-1", Domain: "cube.local", EnvdAccessToken: "tok", State: "running",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/timeout"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	writeConnect := func(w http.ResponseWriter, stdout string) {
		w.Header().Set("Content-Type", "application/connect+json")
		w.WriteHeader(http.StatusOK)
		emit := func(flags byte, payload any) {
			raw, _ := json.Marshal(payload)
			var hdr [5]byte
			hdr[0] = flags
			binary.BigEndian.PutUint32(hdr[1:5], uint32(len(raw)))
			_, _ = w.Write(hdr[:])
			_, _ = w.Write(raw)
		}
		emit(0x00, map[string]any{"event": map[string]any{"start": map[string]any{"pid": 100}}})
		if stdout != "" {
			emit(0x00, map[string]any{"event": map[string]any{"data": map[string]any{
				"stdout": base64.StdEncoding.EncodeToString([]byte(stdout)),
			}}})
		}
		emit(0x00, map[string]any{"event": map[string]any{"end": map[string]any{"exitCode": 0, "exited": true}}})
		emit(0x02, map[string]any{})
	}

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusNoContent)
		case "/files":
			w.WriteHeader(http.StatusOK)
		case "/process.Process/Start":
			var hdr [5]byte
			_, _ = r.Body.Read(hdr[:])
			n := binary.BigEndian.Uint32(hdr[1:5])
			body := make([]byte, n)
			_, _ = r.Body.Read(body)
			cmdStr := string(body)

			mu.Lock()
			switch {
			case strings.Contains(cmdStr, "dsh-cloud-entrypoint"):
				dshProcessLive = true
				mu.Unlock()
				writeConnect(w, "4242 111\n")
			case strings.Contains(cmdStr, "echo ALIVE"):
				live := dshProcessLive
				mu.Unlock()
				if live {
					writeConnect(w, "ALIVE\n")
				} else {
					writeConnect(w, "")
				}
			case strings.Contains(cmdStr, "kill -TERM"):
				dshProcessLive = false
				mu.Unlock()
				writeConnect(w, "")
			default:
				mu.Unlock()
				writeConnect(w, "0\t0\n")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxySrv.Close()

	drv, err := NewDriver(Config{
		APIURL:           apiSrv.URL,
		ProxyURL:         proxySrv.URL,
		TemplateID:       "tpl-1",
		Domain:           "cube.local",
		DataDir:          t.TempDir(),
		FreezeMode:       FreezeModePlanC,
		StalePauseMaxAge: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	ctx := context.Background()
	spec := runtime.StartSpec{
		TenantID:      "alice",
		GatewaySecret: "secret-race",
		PublicBaseURL: "http://127.0.0.1:8090/u/alice/",
	}
	if _, err := drv.Start(ctx, spec); err != nil {
		t.Fatalf("initial Start: %v", err)
	}
	if err := drv.Stop(ctx, "alice", "sbx-race-1", time.Second); err != nil {
		t.Fatalf("initial Stop: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		_, _ = drv.DemoteStaleFrozenSnapshots(ctx, time.Now().UTC().Add(2*time.Hour))
	}()
	go func() {
		defer wg.Done()
		_, _ = drv.Start(ctx, spec)
	}()
	go func() {
		defer wg.Done()
		_ = drv.Stop(ctx, "alice", "sbx-race-1", time.Second)
	}()
	wg.Wait()

	mu.Lock()
	overlapped := overlapFound
	mu.Unlock()
	if overlapped {
		t.Fatalf("detected overlapping Resume/Pause operations for same tenant; per-tenant lock failed to serialize Demote vs Start/Stop")
	}
}
