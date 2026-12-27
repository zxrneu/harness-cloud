package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

type multiAgentAdminDriver struct {
	adminTestDriver
}

func (d *multiAgentAdminDriver) SupportsAgent(agentType string) bool {
	return agentType == "dsh" || agentType == "pi"
}

func (d *multiAgentAdminDriver) EnsureAgentVolume(_ context.Context, tenantID, agentType string, _ int64) (string, error) {
	sub := "home"
	if agentType == "pi" {
		sub = "pi-home"
	}
	p := filepath.Join(d.dataDir, "tenants", tenantID, sub)
	if err := os.MkdirAll(p, 0o700); err != nil {
		return "", err
	}
	return p, nil
}

func (d *multiAgentAdminDriver) StopForAgent(ctx context.Context, tenantID, _, runtimeID string, grace time.Duration) error {
	return d.Stop(ctx, tenantID, runtimeID, grace)
}

func (d *multiAgentAdminDriver) ReadLogsForAgent(_ context.Context, tenantID, agentType, _ string, _ int) (string, error) {
	return "2026-12-27T00:00:00Z logs " + tenantID + " " + agentType, nil
}

func TestAdminPiMultiAgentInstancesAndConfigValidation(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.BootTimeout = 5 * time.Second
	cfg.PiEnabled = true
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "pw"
	cfg.AdminToken = "adm-pi-token"
	_ = cfg.Validate()

	rs, err := config.NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "admin-pi.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	drv := &multiAgentAdminDriver{adminTestDriver: adminTestDriver{dataDir: dir}}
	lp, _ := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	mgr := orchestrator.NewManager(cfg, st, drv, lp, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
	})

	h := NewHandler(authenticator, st, lp, mgr)
	h.SetRuntimeConfig(rs)
	mux := http.NewServeMux()
	h.Register(mux)

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer adm-pi-token")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Provision alice (DSH), then add Pi instance for alice, add 500 shared tokens, and verify list deduplicates totalTokensUsed.
	if rec := doReq(http.MethodPost, "/cloud-api/v1/admin/instances", `{"tenantId":"alice","agentType":"dsh","startNow":true}`); rec.Code != http.StatusCreated {
		t.Fatalf("create dsh expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodPost, "/cloud-api/v1/admin/instances", `{"tenantId":"alice","agentType":"pi","startNow":true}`); rec.Code != http.StatusCreated {
		t.Fatalf("create pi on existing tenant expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = st.AddLLMTokens(context.Background(), "alice", 500)

	listRec := doReq(http.MethodGet, "/cloud-api/v1/admin/instances", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET instances expected 200, got %d", listRec.Code)
	}
	var listResp instancesListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode instancesListResponse: %v", err)
	}
	if listResp.Total != 2 || listResp.Running != 2 || listResp.TotalTokensUsed != 500 || !listResp.PiAvailable {
		t.Fatalf("expected total=2 running=2 deduplicated totalTokensUsed=500 piAvailable=true, got %+v", listResp)
	}

	// 2. Agent-scoped logs & quota update (?agent=pi) work cleanly.
	logsRec := doReq(http.MethodGet, "/cloud-api/v1/admin/instances/alice/logs?agent=pi&tail=50", "")
	if logsRec.Code != http.StatusOK || !strings.Contains(logsRec.Body.String(), "logs alice pi") {
		t.Fatalf("GET pi logs unexpected: code=%d body=%s", logsRec.Code, logsRec.Body.String())
	}
	quotaRec := doReq(http.MethodPatch, "/cloud-api/v1/admin/instances/alice/quotas?agent=pi", `{"llmTokenQuota":123456}`)
	if quotaRec.Code != http.StatusOK || !strings.Contains(quotaRec.Body.String(), `"agentType":"pi"`) {
		t.Fatalf("PATCH pi quotas unexpected: code=%d body=%s", quotaRec.Code, quotaRec.Body.String())
	}

	// 3. PUT /admin/config cross-field validation: piEnabled=false with defaultWorkspace=pi-web must fail with 400.
	badCfg := doReq(http.MethodPut, "/cloud-api/v1/admin/config", `{"overrides":{"piEnabled":false,"defaultWorkspace":"pi-web"}}`)
	if badCfg.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when piEnabled=false and defaultWorkspace=pi-web, got %d: %s", badCfg.Code, badCfg.Body.String())
	}
	goodCfg := doReq(http.MethodPut, "/cloud-api/v1/admin/config", `{"overrides":{"piEnabled":true,"piContainerImage":"ghcr.io/example/pi:v1","defaultWorkspace":"pi-roam"}}`)
	if goodCfg.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid Pi config overrides, got %d: %s", goodCfg.Code, goodCfg.Body.String())
	}
}
