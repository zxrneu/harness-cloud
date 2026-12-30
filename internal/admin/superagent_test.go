package admin

import (
	"context"
	"encoding/json"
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

type saAdminFakeDriver struct {
	dataDir string
}

func (d *saAdminFakeDriver) Name() string { return "podman" }
func (d *saAdminFakeDriver) SupportsAgent(a string) bool {
	return a == "dsh" || a == "pi" || a == "superagent"
}
func (d *saAdminFakeDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	return d.EnsureAgentVolume(context.Background(), tenantID, "dsh", 0)
}
func (d *saAdminFakeDriver) EnsureAgentVolume(_ context.Context, tenantID, agentType string, _ int64) (string, error) {
	sub := "home"
	if agentType == "superagent" {
		sub = "superagent-home"
	} else if agentType == "pi" {
		sub = "pi-home"
	}
	dir := filepath.Join(d.dataDir, "tenants", tenantID, sub)
	_ = os.MkdirAll(filepath.Join(dir, ".dsh"), 0o700)
	_ = os.MkdirAll(filepath.Join(d.dataDir, "tenants", tenantID, "workspaces", "default"), 0o700)
	return dir, nil
}
func (d *saAdminFakeDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	return &runtime.InstanceHandle{RuntimeID: "rt-" + spec.TenantID, Endpoint: "http://127.0.0.1:1"}, nil
}
func (d *saAdminFakeDriver) Stop(_ context.Context, _, _ string, _ time.Duration) error { return nil }
func (d *saAdminFakeDriver) StopForAgent(_ context.Context, _, _, _ string, _ time.Duration) error {
	return nil
}
func (d *saAdminFakeDriver) ReadLogsForAgent(_ context.Context, _, _, _ string, _ int) (string, error) {
	return "", nil
}
func (d *saAdminFakeDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestAdminSuperAgentEndpoints(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	for _, u := range []string{"repo-bot", "alice"} {
		if _, err := st.CreateUser(ctx, store.UserRecord{
			Username:     u,
			PasswordHash: "hash",
			Status:       store.UserActive,
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", u, err)
		}
	}

	lp, err := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	cfg := config.Default()
	cfg.DataDir = dataDir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.AdminToken = "admin-tok-secret"
	cfg.SuperAgentEnabled = true

	mgr := orchestrator.NewManager(cfg, st, &saAdminFakeDriver{dataDir: dataDir}, lp, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{
		SigningSecret: "admin-sa-test-signing-0123456789",
		Store:         st,
		AdminToken:    cfg.AdminToken,
	})
	h := NewHandler(authenticator, st, lp, mgr)
	mux := http.NewServeMux()
	h.Register(mux)

	// 1. Provision superagent instance via POST /cloud-api/v1/admin/instances.
	reqCreate := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/instances", strings.NewReader(`{"tenantId":"repo-bot","agentType":"superagent"}`))
	reqCreate.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
	reqCreate.Header.Set("Content-Type", "application/json")
	recCreate := httptest.NewRecorder()
	mux.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create superagent = %d body=%s", recCreate.Code, recCreate.Body.String())
	}

	// 2. Configure Keep-Alive & Webhook via admin endpoint.
	reqSet := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/admin/instances/repo-bot/superagent/settings", strings.NewReader(`{"keepAlive":true,"webhookEnabled":true,"feishuVerificationTokenAction":"generate"}`))
	reqSet.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
	reqSet.Header.Set("Content-Type", "application/json")
	recSet := httptest.NewRecorder()
	mux.ServeHTTP(recSet, reqSet)
	if recSet.Code != http.StatusOK {
		t.Fatalf("admin PUT superagent settings = %d body=%s", recSet.Code, recSet.Body.String())
	}

	// 3. Add and remove collaborator via admin endpoints.
	reqAdd := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/admin/instances/repo-bot/superagent/collaborators", strings.NewReader(`{"username":"alice","role":"write"}`))
	reqAdd.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
	reqAdd.Header.Set("Content-Type", "application/json")
	recAdd := httptest.NewRecorder()
	mux.ServeHTTP(recAdd, reqAdd)
	if recAdd.Code != http.StatusOK {
		t.Fatalf("admin POST collaborator = %d body=%s", recAdd.Code, recAdd.Body.String())
	}

	// 4. List instances shows superAgentAvailable=true, keepAliveSuperAgents=1, collaboratorCount=1.
	reqList := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/admin/instances", nil)
	reqList.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
	recList := httptest.NewRecorder()
	mux.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET instances = %d body=%s", recList.Code, recList.Body.String())
	}
	var listResp instancesListResponse
	_ = json.Unmarshal(recList.Body.Bytes(), &listResp)
	if !listResp.SuperAgentAvailable || listResp.KeepAliveSuperAgents != 1 {
		t.Fatalf("unexpected instances summary: saAvail=%v ka=%d", listResp.SuperAgentAvailable, listResp.KeepAliveSuperAgents)
	}
	found := false
	for _, it := range listResp.Instances {
		if it.TenantID == "repo-bot" && it.AgentType == store.AgentSuperAgent {
			found = true
			if !it.KeepAlive || !it.WebhookEnabled || it.CollaboratorCount != 1 {
				t.Fatalf("unexpected superagent instance row: %+v", it)
			}
		}
	}
	if !found {
		t.Fatalf("superagent instance row not found in list")
	}

	reqDel := httptest.NewRequest(http.MethodDelete, "/cloud-api/v1/admin/instances/repo-bot/superagent/collaborators/alice", nil)
	reqDel.Header.Set("Authorization", "Bearer "+cfg.AdminToken)
	recDel := httptest.NewRecorder()
	mux.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("admin DELETE collaborator = %d body=%s", recDel.Code, recDel.Body.String())
	}
}
