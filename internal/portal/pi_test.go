package portal

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type piPortalDriver struct {
	noopDriver
	srv *httptest.Server
}

func (d *piPortalDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	if d.srv == nil {
		d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == orchestrator.GuestStatusPath {
				_ = json.NewEncoder(w).Encode(orchestrator.GuestStatus{Ready: true})
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
	}
	return &runtime.InstanceHandle{
		RuntimeID: "cid-" + spec.TenantID + "-" + spec.AgentType,
		Endpoint:  d.srv.URL,
		Transport: d.srv.Client().Transport,
	}, nil
}

func (d *piPortalDriver) StopForAgent(_ context.Context, _, _, _ string, _ time.Duration) error {
	return nil
}

func (d *piPortalDriver) ReadLogsForAgent(_ context.Context, _, _, _ string, _ int) (string, error) {
	return "", nil
}

func (d *piPortalDriver) SupportsAgent(agentType string) bool {
	return agentType == "dsh" || agentType == "pi"
}

func (d *piPortalDriver) EnsureAgentVolume(_ context.Context, tenantID, agentType string, _ int64) (string, error) {
	sub := "home"
	if agentType == "pi" {
		sub = "pi-home"
	}
	p := filepath.Join(d.dataDir, "tenants", tenantID, sub)
	if agentType == "pi" {
		if err := os.MkdirAll(filepath.Join(p, ".pi", "agent"), 0o700); err != nil {
			return "", err
		}
	} else {
		if err := os.MkdirAll(filepath.Join(p, ".dsh"), 0o700); err != nil {
			return "", err
		}
	}
	return p, nil
}

func TestPortalPiStatusProfileAndBackupRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.PiEnabled = false
	_ = cfg.Validate()

	st, err := store.Open(filepath.Join(dir, "portal-pi.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	lp, _ := llmproxy.New("https://api.deepseek.com", "", st)
	drv := &piPortalDriver{noopDriver: noopDriver{dataDir: dir}}
	defer func() {
		if drv.srv != nil {
			drv.srv.Close()
		}
	}()
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		Store:         st,
		SessionTTL:    time.Hour,
	})
	h := NewHandler(authenticator, mgr, 10*1024*1024)
	mux := http.NewServeMux()
	h.Register(mux)

	cookie, _ := createPortalUserSession(t, st, authenticator, "alice", false)

	// 1. When PiEnabled=false, ?agent=pi status/disk/logs return 503 and MUST NOT create a stray pi row in SQLite.
	for _, path := range []string{"/cloud-api/v1/me/status?agent=pi", "/cloud-api/v1/me/disk-usage?agent=pi", "/cloud-api/v1/me/logs?agent=pi"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s with Pi disabled: got %d, want 503", path, rec.Code)
		}
	}
	if _, err := st.GetInstanceForAgent(context.Background(), "alice", store.AgentPi); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected no stray pi instance row when Pi disabled, got err=%v", err)
	}

	// Updating profile defaultWorkspace to pi-web while Pi disabled is rejected with 400.
	recBadWS := httptest.NewRecorder()
	reqBadWS := httptest.NewRequest(http.MethodPatch, "/cloud-api/v1/me/profile", strings.NewReader(`{"defaultWorkspace":"pi-web"}`))
	reqBadWS.Header.Set("Content-Type", "application/json")
	reqBadWS.AddCookie(cookie)
	mux.ServeHTTP(recBadWS, reqBadWS)
	if recBadWS.Code != http.StatusBadRequest {
		t.Fatalf("PATCH profile defaultWorkspace=pi-web while Pi disabled: got %d, want 400", recBadWS.Code)
	}

	// 2. Enable Pi -> status?agent=pi returns 200 with piEnabled=true and workspaces map.
	cfgOn := cfg
	cfgOn.PiEnabled = true
	mgr.UpdateConfig(cfgOn)

	recSt := httptest.NewRecorder()
	reqSt := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/status?agent=pi", nil)
	reqSt.AddCookie(cookie)
	mux.ServeHTTP(recSt, reqSt)
	if recSt.Code != http.StatusOK {
		t.Fatalf("GET status?agent=pi: got %d body=%s", recSt.Code, recSt.Body.String())
	}
	var stView meStatusView
	if err := json.Unmarshal(recSt.Body.Bytes(), &stView); err != nil {
		t.Fatalf("decode meStatusView: %v", err)
	}
	if !stView.PiEnabled || stView.AgentType != store.AgentPi || stView.Workspaces["pi"] != store.StateStopped {
		t.Fatalf("unexpected Pi status view: %+v", stView)
	}

	// 3. PATCH /me/profile defaultWorkspace=pi-roam and piRoamSharingEnabled persist cleanly,
	//    and piRestartRecommended reflects whether Pi is running when displayName changes.
	recProf := httptest.NewRecorder()
	reqProf := httptest.NewRequest(http.MethodPatch, "/cloud-api/v1/me/profile", strings.NewReader(`{"displayName":"Alice Pi","defaultWorkspace":"pi-roam","piRoamSharingEnabled":false}`))
	reqProf.Header.Set("Content-Type", "application/json")
	reqProf.AddCookie(cookie)
	mux.ServeHTTP(recProf, reqProf)
	if recProf.Code != http.StatusOK ||
		!strings.Contains(recProf.Body.String(), `"defaultWorkspace":"pi-roam"`) ||
		!strings.Contains(recProf.Body.String(), `"piRoamSharingEnabled":false`) ||
		!strings.Contains(recProf.Body.String(), `"piRestartRecommended":false`) {
		t.Fatalf("PATCH profile while Pi stopped: got %d body=%s", recProf.Code, recProf.Body.String())
	}

	// Start Pi -> changing displayName returns piRestartRecommended=true; unchanged displayName returns false.
	if _, err := mgr.EnsureRunningForAgent(context.Background(), "alice", store.AgentPi); err != nil {
		t.Fatalf("EnsureRunningForAgent alice pi: %v", err)
	}
	recProfRun := httptest.NewRecorder()
	reqProfRun := httptest.NewRequest(http.MethodPatch, "/cloud-api/v1/me/profile", strings.NewReader(`{"displayName":"Alice Updated","piRoamSharingEnabled":true}`))
	reqProfRun.Header.Set("Content-Type", "application/json")
	reqProfRun.AddCookie(cookie)
	mux.ServeHTTP(recProfRun, reqProfRun)
	if recProfRun.Code != http.StatusOK ||
		!strings.Contains(recProfRun.Body.String(), `"piRoamSharingEnabled":true`) ||
		!strings.Contains(recProfRun.Body.String(), `"piRestartRecommended":true`) {
		t.Fatalf("PATCH profile displayName while Pi running: got %d body=%s", recProfRun.Code, recProfRun.Body.String())
	}

	recProfSame := httptest.NewRecorder()
	reqProfSame := httptest.NewRequest(http.MethodPatch, "/cloud-api/v1/me/profile", strings.NewReader(`{"displayName":"Alice Updated","email":"alice@example.com"}`))
	reqProfSame.Header.Set("Content-Type", "application/json")
	reqProfSame.AddCookie(cookie)
	mux.ServeHTTP(recProfSame, reqProfSame)
	if recProfSame.Code != http.StatusOK || !strings.Contains(recProfSame.Body.String(), `"piRestartRecommended":false`) {
		t.Fatalf("PATCH profile unchanged displayName while Pi running: got %d body=%s", recProfSame.Code, recProfSame.Body.String())
	}
	if err := mgr.StopInstanceForAgent(context.Background(), "alice", store.AgentPi, true); err != nil {
		t.Fatalf("stop alice pi: %v", err)
	}

	// 4. Pi Home (.pi) export & import round-trip.
	piVol, err := drv.EnsureAgentVolume(context.Background(), "alice", "pi", 0)
	if err != nil {
		t.Fatalf("EnsureAgentVolume pi: %v", err)
	}
	settingsPath := filepath.Join(piVol, ".pi", "agent", "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"defaultModel":"deepseek-chat"}`), 0o600); err != nil {
		t.Fatalf("write pi settings.json: %v", err)
	}

	recExp := httptest.NewRecorder()
	reqExp := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/pi-home/export", nil)
	reqExp.AddCookie(cookie)
	mux.ServeHTTP(recExp, reqExp)
	if recExp.Code != http.StatusOK || !strings.Contains(recExp.Header().Get("Content-Disposition"), "pi-home-alice.tar.gz") {
		t.Fatalf("GET pi-home/export: got %d disp=%q body=%s", recExp.Code, recExp.Header().Get("Content-Disposition"), recExp.Body.String())
	}
	archiveBytes := recExp.Body.Bytes()

	// Wipe settings.json and restore via POST /me/pi-home/import.
	if err := os.Remove(settingsPath); err != nil {
		t.Fatalf("remove settings.json: %v", err)
	}
	recImp := httptest.NewRecorder()
	reqImp := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/pi-home/import", bytes.NewReader(archiveBytes))
	reqImp.AddCookie(cookie)
	mux.ServeHTTP(recImp, reqImp)
	if recImp.Code != http.StatusOK {
		t.Fatalf("POST pi-home/import: got %d body=%s", recImp.Code, recImp.Body.String())
	}
	restored, err := os.ReadFile(settingsPath)
	if err != nil || string(restored) != `{"defaultModel":"deepseek-chat"}` {
		t.Fatalf("expected restored settings.json, got %q err=%v", string(restored), err)
	}
}
