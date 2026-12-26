package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deepseek-ai/dsh-cloud/internal/admin"
	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/gateway"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/portal"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

func TestResolveDefaultRepoRoot(t *testing.T) {
	t.Run("prefers initialized submodule over sibling", func(t *testing.T) {
		base := t.TempDir()
		cloudRoot := filepath.Join(base, "dsh-cloud")
		submodule := filepath.Join(cloudRoot, "third_party", "deepseek-harness")
		sibling := filepath.Join(base, "deepseek-harness")
		for _, dir := range []string{submodule, sibling} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := resolveDefaultRepoRoot(cloudRoot); got != submodule {
			t.Fatalf("got %q, want %q", got, submodule)
		}
	})

	t.Run("falls back to sibling when submodule is empty", func(t *testing.T) {
		base := t.TempDir()
		cloudRoot := filepath.Join(base, "dsh-cloud")
		submodule := filepath.Join(cloudRoot, "third_party", "deepseek-harness")
		sibling := filepath.Join(base, "deepseek-harness")
		if err := os.MkdirAll(submodule, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(sibling, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sibling, "package.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := resolveDefaultRepoRoot(cloudRoot); got != sibling {
			t.Fatalf("got %q, want %q", got, sibling)
		}
	})

	t.Run("defaults to submodule path when neither exists", func(t *testing.T) {
		base := t.TempDir()
		cloudRoot := filepath.Join(base, "dsh-cloud")
		want := filepath.Join(cloudRoot, "third_party", "deepseek-harness")
		if got := resolveDefaultRepoRoot(cloudRoot); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestCombinedPublicMuxRoutingAndStatusMatrix(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.AdminUsername = "admin"
	cfg.AdminPassword = "secret-admin-password"
	cfg.AdminToken = "adm-secret-token"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	runtimeCfg, err := config.NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "combined.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	effective := runtimeCfg.Current()
	llmProxy, err := llmproxy.New(effective.UpstreamLLMBaseURL, effective.MasterDeepSeekAPIKey, st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	manager := orchestrator.NewManager(effective, st, nil, llmProxy, nil)
	authenticator := auth.New(auth.Options{
		SigningSecret:         effective.AuthSigningSecret,
		AdminUsername:         effective.AdminUsername,
		AdminPassword:         effective.AdminPassword,
		AdminToken:            effective.AdminToken,
		Store:                 st,
		AllowSelfRegistration: effective.AllowSelfRegistration,
		SessionTTL:            effective.SessionTTL,
		RememberSessionTTL:    effective.RememberSessionTTL,
	})
	proxy := gateway.NewProxy(authenticator, manager, effective.IsPublicHTTPS(), effective.WakeHoldTimeout)
	portalHandler := portal.NewHandler(authenticator, manager, effective.MaxImportArchiveBytes)
	adminHandler := admin.NewHandler(authenticator, st, llmProxy, manager)
	adminHandler.SetRuntimeConfig(runtimeCfg)

	// Mount every surface in exact production registration order — must NOT panic.
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	authenticator.Register(mux)
	adminHandler.Register(mux)
	portalHandler.Register(mux)
	proxy.RegisterAssets(mux)
	mux.HandleFunc("/u/", proxy.ServeTenant)
	mux.HandleFunc("/{$}", proxy.ServeRoot)

	// Seed a real user and session cookie for authenticated probes.
	pwHash, err := auth.HashPassword("alice-password-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if _, err := st.CreateUser(context.Background(), store.UserRecord{
		Username:     "alice",
		PasswordHash: pwHash,
		Status:       store.UserActive,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	userTok, _, err := authenticator.CreateUserSession(context.Background(), "alice", "test-ua", "127.0.0.1", false)
	if err != nil {
		t.Fatalf("CreateUserSession: %v", err)
	}
	userCookie := &http.Cookie{Name: auth.SessionCookieName, Value: userTok}

	do := func(method, target string, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. /healthz, exact root /{$} (unauthed & authed), and unknown paths -> 404.
	if rec := do(http.MethodGet, "/healthz", nil, nil); rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Fatalf("GET /healthz: got %d %q", rec.Code, rec.Body.String())
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := do(method, "/", nil, nil)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/auth/login" {
			t.Fatalf("%s / unauthed: got %d loc=%q", method, rec.Code, rec.Header().Get("Location"))
		}
		recAuth := do(method, "/", userCookie, nil)
		if recAuth.Code != http.StatusFound || recAuth.Header().Get("Location") != "/u/alice/" {
			t.Fatalf("%s / authed: got %d loc=%q", method, recAuth.Code, recAuth.Header().Get("Location"))
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if rec := do(method, "/no-such-route", nil, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("%s /no-such-route: got %d, want 404", method, rec.Code)
		}
	}

	// 2. Trap 1: /{$} preserves 405 Method Not Allowed across every surface.
	wrongMethods := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/cloud-api/v1/me/status"},
		{http.MethodDelete, "/cloud-api/v1/admin/config"},
		{http.MethodGet, "/cloud-api/v1/admin/config/reload"},
		{http.MethodDelete, "/auth/login"},
		{http.MethodPost, "/account"},
		{http.MethodPost, "/admin"},
		{http.MethodPost, "/admin/"},
		{http.MethodDelete, "/admin/logout"},
		{http.MethodPost, "/admin/assets/app.js"},
		{http.MethodPost, "/cloud-assets/workspace-shell.js"},
	}
	for _, tc := range wrongMethods {
		rec := do(tc.method, tc.path, nil, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: got %d, want 405", tc.method, tc.path, rec.Code)
		}
	}

	// 3. Cross-package assets & trap invariants on the combined mux.
	for _, assetPath := range []string{"/cloud-assets/workspace-shell.js", "/auth/assets/auth.css", "/admin/assets/app.js"} {
		if rec := do(http.MethodGet, assetPath, nil, nil); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s: got %d len=%d", assetPath, rec.Code, rec.Body.Len())
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		rec := do(method, "/admin/logout", nil, nil)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/admin/login" {
			t.Fatalf("%s /admin/logout: got %d loc=%q", method, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := do(http.MethodDelete, "/cloud-api/v1/me/sessions/revoke-others", userCookie, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE .../sessions/revoke-others: got %d, want 405", rec.Code)
	}
	if rec := do(http.MethodGet, "/cloud-api/v1/me/dsh-home/export", userCookie, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site GET .../dsh-home/export: got %d, want 403", rec.Code)
	}
	recTenant := do(http.MethodGet, "/u/alice/", nil, map[string]string{"Accept": "text/html"})
	if recTenant.Code != http.StatusFound || !strings.HasPrefix(recTenant.Header().Get("Location"), "/auth/login?next=%2Fu%2Falice%2F") {
		t.Fatalf("unauthed GET /u/alice/: got %d loc=%q", recTenant.Code, recTenant.Header().Get("Location"))
	}
}
