package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type saGatewayFakeDriver struct {
	dataDir string
	mu      sync.Mutex
	servers []*httptest.Server
}

func (d *saGatewayFakeDriver) Name() string { return "podman" }

func (d *saGatewayFakeDriver) SupportsAgent(agentType string) bool {
	return agentType == "dsh" || agentType == "pi" || agentType == "superagent"
}

func (d *saGatewayFakeDriver) EnsureVolume(_ context.Context, tenantID string, _ int64) (string, error) {
	return d.EnsureAgentVolume(context.Background(), tenantID, "dsh", 0)
}

func (d *saGatewayFakeDriver) EnsureAgentVolume(_ context.Context, tenantID, agentType string, _ int64) (string, error) {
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

func (d *saGatewayFakeDriver) Start(_ context.Context, spec runtime.StartSpec) (*runtime.InstanceHandle, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(orchestrator.GatewaySecretHeader) != spec.GatewaySecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == orchestrator.GuestStatusPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ready":true,"activeTasks":false,"nextScheduledAt":null,"activity":{}}`))
			return
		}
		if r.URL.Path == orchestrator.GuestPeerRevokePath {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"revoked":1}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"path":  r.URL.Path,
			"actor": r.Header.Get(CloudActorHeader),
			"role":  r.Header.Get(CloudRoleHeader),
			"spoof": r.Header.Get("X-Dsh-Cloud-Spoof"),
		})
	}))
	d.mu.Lock()
	d.servers = append(d.servers, srv)
	d.mu.Unlock()
	return &runtime.InstanceHandle{
		RuntimeID: "fake-" + spec.TenantID + "-" + spec.AgentType,
		Endpoint:  srv.URL,
		Transport: srv.Client().Transport,
	}, nil
}

func (d *saGatewayFakeDriver) Stop(_ context.Context, _, _ string, _ time.Duration) error { return nil }
func (d *saGatewayFakeDriver) StopForAgent(_ context.Context, _, _, _ string, _ time.Duration) error {
	return nil
}
func (d *saGatewayFakeDriver) ReadLogsForAgent(_ context.Context, _, _, _ string, _ int) (string, error) {
	return "", nil
}
func (d *saGatewayFakeDriver) ListManaged(_ context.Context) ([]runtime.ManagedInstance, error) {
	return nil, nil
}
func (d *saGatewayFakeDriver) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.servers {
		s.Close()
	}
}

func setupSuperAgentGatewayTest(t *testing.T) (*Proxy, *orchestrator.Manager, *auth.Authenticator, *store.Store, func()) {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	for _, u := range []string{"repo-bot", "alice", "bob", "mallory"} {
		if _, err := st.CreateUser(ctx, store.UserRecord{
			Username:     u,
			PasswordHash: "hash",
			Status:       store.UserActive,
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", u, err)
		}
	}
	llmP, err := llmproxy.New("https://api.deepseek.com", "sk-test", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	drv := &saGatewayFakeDriver{dataDir: dataDir}
	cfg := config.Default()
	cfg.DataDir = dataDir
	cfg.PublicBaseURL = "https://cloud.example.com"
	cfg.SuperAgentEnabled = true
	cfg.SuperAgentWebhookMinAwake = 2 * time.Minute

	mgr := orchestrator.NewManager(cfg, st, drv, llmP, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret: "test-signing-secret-0123456789abcdef",
		Store:         st,
		SessionTTL:    time.Hour,
	})
	proxy := NewProxy(authenticator, mgr, false, 5*time.Second)

	cleanup := func() {
		mgr.Shutdown(context.Background())
		drv.Close()
		_ = st.Close()
	}
	return proxy, mgr, authenticator, st, cleanup
}

func issueTestUserBearer(t *testing.T, authenticator *auth.Authenticator, username string) string {
	t.Helper()
	tok, _, err := authenticator.IssueSessionToken(username, username)
	if err != nil {
		t.Fatalf("IssueSessionToken(%s): %v", username, err)
	}
	return "Bearer " + tok
}

func TestSuperAgentRoutingOwnerAndCollaboratorRoles(t *testing.T) {
	proxy, mgr, authenticator, _, cleanup := setupSuperAgentGatewayTest(t)
	defer cleanup()

	ctx := context.Background()
	if _, err := mgr.ProvisionTenantForAgent(ctx, "repo-bot", store.AgentSuperAgent, nil, nil, true); err != nil {
		t.Fatalf("ProvisionTenantForAgent: %v", err)
	}
	if _, err := mgr.UpsertSuperAgentCollaborator(ctx, "repo-bot", "alice", store.SuperAgentRoleView, "repo-bot"); err != nil {
		t.Fatalf("add alice view: %v", err)
	}
	if _, err := mgr.UpsertSuperAgentCollaborator(ctx, "repo-bot", "bob", store.SuperAgentRoleWrite, "repo-bot"); err != nil {
		t.Fatalf("add bob write: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/s/", proxy.ServeSuperAgent)
	mux.HandleFunc("GET /w/{workspace}", proxy.ServeWorkspaceSwitch)

	// 1. Bare /s/repo-bot redirects to /s/repo-bot/.
	reqBare := httptest.NewRequest(http.MethodGet, "/s/repo-bot", nil)
	reqBare.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "repo-bot"))
	recBare := httptest.NewRecorder()
	mux.ServeHTTP(recBare, reqBare)
	if recBare.Code != http.StatusFound || recBare.Header().Get("Location") != "/s/repo-bot/" {
		t.Fatalf("bare redirect = %d loc=%q", recBare.Code, recBare.Header().Get("Location"))
	}

	// 2. Owner receives actor=repo-bot, role=owner; spoofed X-Dsh-Cloud-* headers stripped.
	reqOwner := httptest.NewRequest(http.MethodGet, "/s/repo-bot/api/test", nil)
	reqOwner.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "repo-bot"))
	reqOwner.Header.Set("X-Dsh-Cloud-Spoof", "evil")
	reqOwner.Header.Set(CloudRoleHeader, "collaborator-view")
	recOwner := httptest.NewRecorder()
	mux.ServeHTTP(recOwner, reqOwner)
	if recOwner.Code != http.StatusOK {
		t.Fatalf("owner GET = %d body=%s", recOwner.Code, recOwner.Body.String())
	}
	var got map[string]string
	_ = json.Unmarshal(recOwner.Body.Bytes(), &got)
	if got["actor"] != "repo-bot" || got["role"] != "owner" || got["spoof"] != "" || got["path"] != "/api/test" {
		t.Fatalf("unexpected owner upstream headers: %+v", got)
	}

	// 3. View collaborator receives actor=alice, role=collaborator-view (even if trying to spoof owner!).
	reqAlice := httptest.NewRequest(http.MethodGet, "/s/repo-bot/api/test", nil)
	reqAlice.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "alice"))
	reqAlice.Header.Set(CloudRoleHeader, "owner")
	recAlice := httptest.NewRecorder()
	mux.ServeHTTP(recAlice, reqAlice)
	if recAlice.Code != http.StatusOK {
		t.Fatalf("alice GET = %d body=%s", recAlice.Code, recAlice.Body.String())
	}
	got = nil
	_ = json.Unmarshal(recAlice.Body.Bytes(), &got)
	if got["actor"] != "alice" || got["role"] != "collaborator-view" {
		t.Fatalf("unexpected alice upstream headers: %+v", got)
	}

	// 4. Write collaborator receives actor=bob, role=collaborator-write.
	reqBob := httptest.NewRequest(http.MethodGet, "/s/repo-bot/api/test", nil)
	reqBob.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "bob"))
	recBob := httptest.NewRecorder()
	mux.ServeHTTP(recBob, reqBob)
	if recBob.Code != http.StatusOK {
		t.Fatalf("bob GET = %d body=%s", recBob.Code, recBob.Body.String())
	}
	got = nil
	_ = json.Unmarshal(recBob.Body.Bytes(), &got)
	if got["actor"] != "bob" || got["role"] != "collaborator-write" {
		t.Fatalf("unexpected bob upstream headers: %+v", got)
	}

	// 5. Unauthorized user mallory gets 403 Forbidden.
	reqMallory := httptest.NewRequest(http.MethodGet, "/s/repo-bot/api/test", nil)
	reqMallory.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "mallory"))
	recMallory := httptest.NewRecorder()
	mux.ServeHTTP(recMallory, reqMallory)
	if recMallory.Code != http.StatusForbidden {
		t.Fatalf("mallory GET = %d, want 403", recMallory.Code)
	}

	// 6. /w/superagent switches workspace cookie and redirects to /s/<self>/.
	reqSwitch := httptest.NewRequest(http.MethodGet, "/w/superagent", nil)
	reqSwitch.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "alice"))
	recSwitch := httptest.NewRecorder()
	mux.ServeHTTP(recSwitch, reqSwitch)
	if recSwitch.Code != http.StatusFound || recSwitch.Header().Get("Location") != "/s/alice/" {
		t.Fatalf("/w/superagent = %d loc=%q", recSwitch.Code, recSwitch.Header().Get("Location"))
	}

	// 7. Collaborator-view cannot POST any orchestrator API; collaborator-write can retry tickets
	//    but is blocked from owner-only settings/prompts/pause mutations.
	reqViewPost := httptest.NewRequest(http.MethodPost, "/s/repo-bot/orchestrator/api/tickets/t1/retry", nil)
	reqViewPost.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "alice"))
	recViewPost := httptest.NewRecorder()
	mux.ServeHTTP(recViewPost, reqViewPost)
	if recViewPost.Code != http.StatusForbidden {
		t.Fatalf("view collaborator POST retry = %d, want 403", recViewPost.Code)
	}

	reqWriteRetry := httptest.NewRequest(http.MethodPost, "/s/repo-bot/orchestrator/api/tickets/t1/retry", nil)
	reqWriteRetry.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "bob"))
	recWriteRetry := httptest.NewRecorder()
	mux.ServeHTTP(recWriteRetry, reqWriteRetry)
	if recWriteRetry.Code != http.StatusOK {
		t.Fatalf("write collaborator POST retry = %d, want 200 body=%s", recWriteRetry.Code, recWriteRetry.Body.String())
	}

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPut, "/s/repo-bot/orchestrator/api/settings/source:gitlab"},
		{http.MethodPost, "/s/repo-bot/orchestrator/api/prompts"},
		{http.MethodPost, "/s/repo-bot/orchestrator/api/executor/pause"},
		{http.MethodPost, "/s/repo-bot/orchestrator/api/setup/check"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "bob"))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("write collaborator %s %s = %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	reqOwnerPut := httptest.NewRequest(http.MethodPut, "/s/repo-bot/orchestrator/api/settings/source:gitlab", nil)
	reqOwnerPut.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "repo-bot"))
	recOwnerPut := httptest.NewRecorder()
	mux.ServeHTTP(recOwnerPut, reqOwnerPut)
	if recOwnerPut.Code != http.StatusOK {
		t.Fatalf("owner PUT settings = %d, want 200", recOwnerPut.Code)
	}

	// 8. GET /s/{tenant}/_status serves target SuperAgent status to owner & collaborators, 403 to unauthorized users.
	mux.HandleFunc("GET /s/{tenant}/_status", proxy.ServeSuperAgentGuestStatus)
	reqStatusBob := httptest.NewRequest(http.MethodGet, "/s/repo-bot/_status", nil)
	reqStatusBob.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "bob"))
	recStatusBob := httptest.NewRecorder()
	mux.ServeHTTP(recStatusBob, reqStatusBob)
	if recStatusBob.Code != http.StatusOK {
		t.Fatalf("collaborator _status = %d, want 200 body=%s", recStatusBob.Code, recStatusBob.Body.String())
	}
	reqStatusMallory := httptest.NewRequest(http.MethodGet, "/s/repo-bot/_status", nil)
	reqStatusMallory.Header.Set("Authorization", issueTestUserBearer(t, authenticator, "mallory"))
	recStatusMallory := httptest.NewRecorder()
	mux.ServeHTTP(recStatusMallory, reqStatusMallory)
	if recStatusMallory.Code != http.StatusForbidden {
		t.Fatalf("mallory _status = %d, want 403", recStatusMallory.Code)
	}

	// 9. GET /orchestrator/api/* without X-Orchestrator-Interactive: 1 is a passive background poll;
	//    interactive GET navigation (with X-Orchestrator-Interactive: 1) and POST mutations are active.
	if !isPassiveBackgroundPoll(httptest.NewRequest(http.MethodGet, "/orchestrator/api/state", nil), "/orchestrator/api/state") {
		t.Fatalf("expected GET /orchestrator/api/state without interactive header to be a passive background poll")
	}
	reqInteractiveGet := httptest.NewRequest(http.MethodGet, "/orchestrator/api/tickets", nil)
	reqInteractiveGet.Header.Set("X-Orchestrator-Interactive", "1")
	if isPassiveBackgroundPoll(reqInteractiveGet, "/orchestrator/api/tickets") {
		t.Fatalf("expected interactive GET /orchestrator/api/tickets NOT to be a passive background poll")
	}
	if isPassiveBackgroundPoll(httptest.NewRequest(http.MethodPost, "/orchestrator/api/tickets/t1/retry", nil), "/orchestrator/api/tickets/t1/retry") {
		t.Fatalf("expected POST /orchestrator/api/tickets/t1/retry NOT to be a passive background poll")
	}
}
