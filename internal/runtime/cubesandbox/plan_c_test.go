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
