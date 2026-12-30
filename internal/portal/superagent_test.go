package portal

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

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type saPortalFakeDriver struct {
	dataDir string
}

func (d *saPortalFakeDriver) Name() string { return "podman" }
func (d *saPortalFakeDriver) SupportsAgent(a string) bool {
	return a == "dsh" || a == "pi" || a == "superagent"
}
func (d *saPortalFakeDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	return d.EnsureAgentVolume(context.Background(), tenantID, "dsh", 0)
}
func (d *saPortalFakeDriver) EnsureAgentVolume(_ context.Context, tenantID, agentType string, _ int64) (string, error) {
	sub := "home"
	if agentType == "superagent" {
		sub = "superagent-home"
	} else if agentType == "pi" {
		sub = "pi-home"
	}
	dir := filepath.Join(d.dataDir, "tenants", tenantID, sub)
	_ = os.MkdirAll(filepath.Join(dir, ".dsh", "superagent-state"), 0o700)
	_ = os.MkdirAll(filepath.Join(d.dataDir, "tenants", tenantID, "workspaces", "default"), 0o700)
	return dir, nil
}
func (d *saPortalFakeDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	return &runtime.InstanceHandle{RuntimeID: "rt-" + spec.TenantID, Endpoint: "http://127.0.0.1:1"}, nil
}
func (d *saPortalFakeDriver) Stop(_ context.Context, _, _ string, _ time.Duration) error { return nil }
func (d *saPortalFakeDriver) StopForAgent(_ context.Context, _, _, _ string, _ time.Duration) error {
	return nil
}
func (d *saPortalFakeDriver) ReadLogsForAgent(_ context.Context, _, _, _ string, _ int) (string, error) {
	return "sa-log\n", nil
}
func (d *saPortalFakeDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}

func TestPortalSuperAgentSettingsCollaboratorsAndBackup(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	for _, u := range []string{"alice", "bob"} {
		if _, err := st.CreateUser(ctx, store.UserRecord{
			Username:     u,
			DisplayName:  u,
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
	cfg.SuperAgentEnabled = true
	cfg.SuperAgentMaxKeepAlive = 1

	mgr := orchestrator.NewManager(cfg, st, &saPortalFakeDriver{dataDir: dataDir}, lp, nil)
	defer mgr.Shutdown(context.Background())

	authenticator := auth.New(auth.Options{
		SigningSecret: "portal-superagent-secret-0123456789",
		Store:         st,
		SessionTTL:    time.Hour,
	})
	h := NewHandler(authenticator, mgr, 32<<20)
	mux := http.NewServeMux()
	h.Register(mux)

	aliceTok, _, err := authenticator.IssueSessionToken("alice", "alice")
	if err != nil {
		t.Fatalf("IssueSessionToken alice: %v", err)
	}
	bobTok, _, err := authenticator.IssueSessionToken("bob", "bob")
	if err != nil {
		t.Fatalf("IssueSessionToken bob: %v", err)
	}

	// 1. Update Super-agent settings: enable keep_alive & webhook, generate GitHub secret once.
	putBody := `{"keepAlive":true,"webhookEnabled":true,"githubWebhookSecretAction":"generate"}`
	reqPut := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/me/superagent/settings", strings.NewReader(putBody))
	reqPut.Header.Set("Authorization", "Bearer "+aliceTok)
	reqPut.Header.Set("Content-Type", "application/json")
	recPut := httptest.NewRecorder()
	mux.ServeHTTP(recPut, reqPut)
	if recPut.Code != http.StatusOK {
		t.Fatalf("PUT superagent/settings = %d body=%s", recPut.Code, recPut.Body.String())
	}
	var putResp struct {
		Settings superAgentSettingsView `json:"settings"`
	}
	_ = json.Unmarshal(recPut.Body.Bytes(), &putResp)
	if !putResp.Settings.KeepAlive || !putResp.Settings.WebhookEnabled || !putResp.Settings.HasGitHubWebhookSecret || putResp.Settings.GeneratedGitHubSecret == "" {
		t.Fatalf("unexpected PUT settings resp: %+v", putResp.Settings)
	}

	// 2. Subsequent GET MUST NOT leak the generated plaintext secret.
	reqGet := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/superagent/settings", nil)
	reqGet.Header.Set("Authorization", "Bearer "+aliceTok)
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK || strings.Contains(recGet.Body.String(), putResp.Settings.GeneratedGitHubSecret) {
		t.Fatalf("GET settings leaked secret or failed: %d body=%s", recGet.Code, recGet.Body.String())
	}

	// 3. Second user hits SuperAgentMaxKeepAlive=1 -> 409 Conflict.
	reqCap := httptest.NewRequest(http.MethodPut, "/cloud-api/v1/me/superagent/settings", strings.NewReader(`{"keepAlive":true}`))
	reqCap.Header.Set("Authorization", "Bearer "+bobTok)
	reqCap.Header.Set("Content-Type", "application/json")
	recCap := httptest.NewRecorder()
	mux.ServeHTTP(recCap, reqCap)
	if recCap.Code != http.StatusConflict {
		t.Fatalf("keep_alive limit = %d, want 409 body=%s", recCap.Code, recCap.Body.String())
	}

	// 4. Add bob as view collaborator, verify bob's /me/profile lists sharedSuperAgents.
	reqCollab := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/superagent/collaborators", strings.NewReader(`{"username":"bob","role":"view"}`))
	reqCollab.Header.Set("Authorization", "Bearer "+aliceTok)
	reqCollab.Header.Set("Content-Type", "application/json")
	recCollab := httptest.NewRecorder()
	mux.ServeHTTP(recCollab, reqCollab)
	if recCollab.Code != http.StatusOK {
		t.Fatalf("POST collaborator = %d body=%s", recCollab.Code, recCollab.Body.String())
	}

	reqBobProf := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/profile", nil)
	reqBobProf.Header.Set("Authorization", "Bearer "+bobTok)
	recBobProf := httptest.NewRecorder()
	mux.ServeHTTP(recBobProf, reqBobProf)
	if recBobProf.Code != http.StatusOK || !strings.Contains(recBobProf.Body.String(), `"/s/alice/"`) {
		t.Fatalf("bob profile missing shared superagent: %d body=%s", recBobProf.Code, recBobProf.Body.String())
	}

	// 5. Export and re-import superagent-home backup archive.
	stateFile := filepath.Join(dataDir, "tenants", "alice", "superagent-home", ".dsh", "superagent-state", "state.json")
	if err := os.WriteFile(stateFile, []byte(`{"cursor":42}`), 0o600); err != nil {
		t.Fatalf("write state.json: %v", err)
	}
	reqExp := httptest.NewRequest(http.MethodGet, "/cloud-api/v1/me/superagent-home/export", nil)
	reqExp.Header.Set("Authorization", "Bearer "+aliceTok)
	recExp := httptest.NewRecorder()
	mux.ServeHTTP(recExp, reqExp)
	if recExp.Code != http.StatusOK || !strings.Contains(recExp.Header().Get("Content-Disposition"), "superagent-home-alice.tar.gz") {
		t.Fatalf("export superagent-home = %d disp=%q", recExp.Code, recExp.Header().Get("Content-Disposition"))
	}
	_ = os.Remove(stateFile)

	reqImp := httptest.NewRequest(http.MethodPost, "/cloud-api/v1/me/superagent-home/import", bytes.NewReader(recExp.Body.Bytes()))
	reqImp.Header.Set("Authorization", "Bearer "+aliceTok)
	recImp := httptest.NewRecorder()
	mux.ServeHTTP(recImp, reqImp)
	if recImp.Code != http.StatusOK {
		t.Fatalf("import superagent-home = %d body=%s", recImp.Code, recImp.Body.String())
	}
	restored, err := os.ReadFile(stateFile)
	if err != nil || string(restored) != `{"cursor":42}` {
		t.Fatalf("restored state.json = %q, %v", string(restored), err)
	}
}
