package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zxrneu/harness-cloud/internal/admin"
	"github.com/zxrneu/harness-cloud/internal/auth"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/gateway"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/orchestrator"
	"github.com/zxrneu/harness-cloud/internal/portal"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/runtime/cubesandbox"
	"github.com/zxrneu/harness-cloud/internal/store"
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

func TestResolveSQLitePathLegacyFallback(t *testing.T) {
	dir := t.TempDir()
	wantNew := filepath.Join(dir, "harness-cloud.sqlite")
	if got := resolveSQLitePath(dir); got != wantNew {
		t.Fatalf("fresh dir: got %q, want %q", got, wantNew)
	}
	legacy := filepath.Join(dir, "dsh-cloud.sqlite")
	if err := os.WriteFile(legacy, []byte("legacy"), 0o600); err != nil {
		t.Fatalf("seed legacy sqlite: %v", err)
	}
	if got := resolveSQLitePath(dir); got != legacy {
		t.Fatalf("upgraded dir with dsh-cloud.sqlite: got %q, want %q", got, legacy)
	}
	if err := os.WriteFile(wantNew, []byte("new"), 0o600); err != nil {
		t.Fatalf("seed new sqlite: %v", err)
	}
	if got := resolveSQLitePath(dir); got != wantNew {
		t.Fatalf("dir with both sqlite files: got %q, want %q", got, wantNew)
	}
}

func TestParseFlagsAll21FlagsAndDefaults(t *testing.T) {
	clearFlagEnv := func(t *testing.T) {
		t.Helper()
		for _, suffix := range []string{
			"LISTEN",
			"LLM_PROXY_LISTEN",
			"PUBLIC_URL",
			"DATA_DIR",
			"HOST_DATA_DIR",
			"CONTAINER_NETWORK",
			"DRIVER",
			"IMAGE",
			"PI_IMAGE",
			"PI_ENABLED",
			"DEFAULT_WORKSPACE",
			"CUBE_API_URL",
			"CUBE_PROXY_URL",
			"CUBE_TEMPLATE_ID",
			"MAX_RUNNING_INSTANCES",
			"ROOT",
			"DEV_REPO_MOUNT",
			"IDLE_TIMEOUT",
			"ALLOW_SELF_REGISTRATION",
			"WORKSPACE_SHELL_ENABLED",
			"ALLOW_USER_LOGS",
			"ADMIN_USERNAME",
			"ADMIN_PASSWORD",
			"ADMIN_TOKEN",
			"TRUSTED_PROXIES",
			"LOG_LEVEL",
			"OIDC_AUDIENCE",
			"LLM_PROXY_ALLOW_ALL_PATHS",
		} {
			t.Setenv("HARNESS_CLOUD_"+suffix, "")
			t.Setenv("DSH_CLOUD_"+suffix, "")
		}
	}

	t.Run("registers all 29 flags with expected defaults when env unset", func(t *testing.T) {
		clearFlagEnv(t)
		wantDefault := config.Default()
		cfg := config.Default()
		fs := flag.NewFlagSet("dsh-cloud", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if err := parseFlags(fs, &cfg, nil); err != nil {
			t.Fatalf("parseFlags(nil): %v", err)
		}

		expectedNames := []string{
			"listen", "llm-proxy-listen", "public-url", "data-dir", "host-data-dir",
			"container-network", "driver", "image", "pi-image", "enable-pi", "pi-roam-sharing", "default-workspace",
			"cube-api-url", "cube-proxy-url",
			"cube-template-id", "cube-freeze-mode", "cube-stale-pause-age",
			"sandbox-mode", "sandbox-backend", "sandbox-warm-pool", "sandbox-hot-window", "sandbox-destroy-ttl",
			"sandbox-max-running", "sandbox-max-per-tenant", "sandbox-image", "sandbox-cube-template-id",
			"sandbox-skills-dir", "sandbox-plugin-store-dir",
			"multitenant-host-url", "multitenant-hmac-secret",
			"max-running-instances", "cloud-root", "dev-repo-mount",
			"idle-timeout", "allow-self-registration", "workspace-shell", "allow-user-logs",
			"preview-base-domain", "preview-path-fallback", "preview-sharing",
			"admin-username", "admin-password", "admin-token",
			"trusted-proxies", "log-level", "oidc-audience", "llm-proxy-allow-all-paths",
		}
		seen := make(map[string]bool)
		fs.VisitAll(func(f *flag.Flag) {
			seen[f.Name] = true
		})
		if len(seen) != len(expectedNames) {
			t.Fatalf("expected %d registered CLI flags, got %d", len(expectedNames), len(seen))
		}
		for _, name := range expectedNames {
			if !seen[name] {
				t.Fatalf("missing expected CLI flag %q", name)
			}
		}

		if cfg.ListenAddr != wantDefault.ListenAddr ||
			cfg.LLMProxyListenAddr != wantDefault.LLMProxyListenAddr ||
			cfg.PublicBaseURL != wantDefault.PublicBaseURL ||
			cfg.DataDir != wantDefault.DataDir ||
			cfg.Driver != wantDefault.Driver ||
			cfg.ContainerImage != wantDefault.ContainerImage ||
			cfg.PiContainerImage != wantDefault.PiContainerImage ||
			cfg.PiEnabled != wantDefault.PiEnabled ||
			cfg.DefaultWorkspace != wantDefault.DefaultWorkspace ||
			cfg.IdleTimeout != wantDefault.IdleTimeout ||
			cfg.AllowSelfRegistration != wantDefault.AllowSelfRegistration ||
			cfg.WorkspaceShellEnabled != wantDefault.WorkspaceShellEnabled ||
			cfg.AllowUserLogs != wantDefault.AllowUserLogs ||
			cfg.PreviewBaseDomain != wantDefault.PreviewBaseDomain ||
			cfg.PreviewPathFallbackEnabled != wantDefault.PreviewPathFallbackEnabled ||
			cfg.PreviewSharingEnabled != wantDefault.PreviewSharingEnabled ||
			cfg.AdminUsername != wantDefault.AdminUsername ||
			cfg.LogLevel != wantDefault.LogLevel ||
			cfg.OIDCAudience != wantDefault.OIDCAudience ||
			cfg.LLMProxyAllowAllPaths != wantDefault.LLMProxyAllowAllPaths {
			t.Fatalf("defaults mismatch: got %+v, want %+v", cfg, wantDefault)
		}
	})

	t.Run("inherits env defaults and applies explicit CLI overrides for all 29 flags", func(t *testing.T) {
		clearFlagEnv(t)
		t.Setenv("DSH_CLOUD_DRIVER", "local")
		t.Setenv("DSH_CLOUD_IDLE_TIMEOUT", "20m")
		t.Setenv("DSH_CLOUD_MAX_RUNNING_INSTANCES", "7")
		t.Setenv("DSH_CLOUD_ALLOW_USER_LOGS", "false")

		envCfg := config.Default()
		fsEnv := flag.NewFlagSet("dsh-cloud", flag.ContinueOnError)
		fsEnv.SetOutput(io.Discard)
		if err := parseFlags(fsEnv, &envCfg, nil); err != nil {
			t.Fatalf("parseFlags env: %v", err)
		}
		if envCfg.Driver != "local" || envCfg.IdleTimeout != 20*time.Minute || envCfg.MaxRunningInstances != 7 || envCfg.AllowUserLogs {
			t.Fatalf("env defaults not inherited: %+v", envCfg)
		}

		cliCfg := config.Default()
		fsCLI := flag.NewFlagSet("dsh-cloud", flag.ContinueOnError)
		fsCLI.SetOutput(io.Discard)
		args := []string{
			"-listen=:19080",
			"-llm-proxy-listen=127.0.0.1:19091",
			"-public-url=https://cloud.example.com",
			"-data-dir=/tmp/cloud-data",
			"-host-data-dir=/host/cloud-data",
			"-container-network=dsh-net",
			"-driver=cubesandbox",
			"-image=custom/dsh:v2",
			"-pi-image=custom/pi:v2",
			"-enable-pi=false",
			"-default-workspace=dsh",
			"-cube-api-url=http://10.0.0.2:13000",
			"-cube-proxy-url=http://10.0.0.2:18080",
			"-cube-template-id=tpl-prod",
			"-max-running-instances=42",
			"-cloud-root=/opt/dsh-cloud",
			"-dev-repo-mount=/opt/dsh-src",
			"-idle-timeout=15m",
			"-allow-self-registration=false",
			"-workspace-shell=false",
			"-allow-user-logs=true",
			"-admin-username=rootadmin",
			"-admin-password=super-secret",
			"-admin-token=tok-12345",
			"-trusted-proxies=127.0.0.1/32,10.0.0.0/8",
			"-log-level=debug",
			"-oidc-audience=harness-cloud-api",
			"-llm-proxy-allow-all-paths=true",
		}
		if err := parseFlags(fsCLI, &cliCfg, args); err != nil {
			t.Fatalf("parseFlags CLI overrides: %v", err)
		}
		if cliCfg.ListenAddr != ":19080" ||
			cliCfg.LLMProxyListenAddr != "127.0.0.1:19091" ||
			cliCfg.PublicBaseURL != "https://cloud.example.com" ||
			cliCfg.DataDir != "/tmp/cloud-data" ||
			cliCfg.HostDataDir != "/host/cloud-data" ||
			cliCfg.ContainerNetwork != "dsh-net" ||
			cliCfg.Driver != "cubesandbox" ||
			cliCfg.ContainerImage != "custom/dsh:v2" ||
			cliCfg.PiContainerImage != "custom/pi:v2" ||
			cliCfg.PiEnabled != false ||
			cliCfg.DefaultWorkspace != "dsh" ||
			cliCfg.CubeSandboxAPIURL != "http://10.0.0.2:13000" ||
			cliCfg.CubeSandboxProxyURL != "http://10.0.0.2:18080" ||
			cliCfg.CubeSandboxTemplateID != "tpl-prod" ||
			cliCfg.MaxRunningInstances != 42 ||
			cliCfg.CloudRoot != "/opt/dsh-cloud" ||
			cliCfg.DevRepoMount != "/opt/dsh-src" ||
			cliCfg.IdleTimeout != 15*time.Minute ||
			cliCfg.AllowSelfRegistration != false ||
			cliCfg.WorkspaceShellEnabled != false ||
			cliCfg.AllowUserLogs != true ||
			cliCfg.AdminUsername != "rootadmin" ||
			cliCfg.AdminPassword != "super-secret" ||
			cliCfg.AdminToken != "tok-12345" ||
			len(cliCfg.TrustedProxies) != 2 ||
			cliCfg.TrustedProxies[0] != "127.0.0.1/32" ||
			cliCfg.TrustedProxies[1] != "10.0.0.0/8" ||
			cliCfg.LogLevel != "debug" ||
			cliCfg.OIDCAudience != "harness-cloud-api" ||
			!cliCfg.LLMProxyAllowAllPaths {
			t.Fatalf("CLI override mismatch: %+v", cliCfg)
		}
	})

	t.Run("invalid flags and -h", func(t *testing.T) {
		clearFlagEnv(t)
		for _, badArgs := range [][]string{
			{"-unknown-flag"},
			{"-idle-timeout=bogus"},
			{"-max-running-instances=abc"},
		} {
			cfg := config.Default()
			fs := flag.NewFlagSet("dsh-cloud", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			if err := parseFlags(fs, &cfg, badArgs); err == nil {
				t.Fatalf("expected error for args %v", badArgs)
			}
		}

		cfg := config.Default()
		fs := flag.NewFlagSet("dsh-cloud", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if err := parseFlags(fs, &cfg, []string{"-h"}); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("expected flag.ErrHelp for -h, got %v", err)
		}
	})
}

func TestInitDriver(t *testing.T) {
	t.Run("podman", func(t *testing.T) {
		cfg := config.Default()
		cfg.Driver = "podman"
		cfg.DataDir = t.TempDir()
		drv, cube, err := initDriver(cfg)
		if err != nil || drv == nil || drv.Name() != "podman" || cube != nil {
			t.Fatalf("podman initDriver: drv=%v cube=%v err=%v", drv, cube, err)
		}
	})

	t.Run("firecracker", func(t *testing.T) {
		cfg := config.Default()
		cfg.Driver = "firecracker"
		cfg.DataDir = t.TempDir()
		drv, cube, err := initDriver(cfg)
		if err != nil || drv == nil || drv.Name() != "firecracker" || cube != nil {
			t.Fatalf("firecracker initDriver: drv=%v cube=%v err=%v", drv, cube, err)
		}
	})

	t.Run("local explicit and empty paths", func(t *testing.T) {
		for _, emptyPaths := range []bool{false, true} {
			cfg := config.Default()
			cfg.Driver = "local"
			cfg.DataDir = t.TempDir()
			if emptyPaths {
				cfg.CloudRoot = ""
				cfg.DevRepoMount = ""
			} else {
				cfg.CloudRoot = t.TempDir()
				cfg.DevRepoMount = t.TempDir()
			}
			drv, cube, err := initDriver(cfg)
			if err != nil || drv == nil || drv.Name() != "local" || cube != nil {
				t.Fatalf("local (empty=%v) initDriver: drv=%v cube=%v err=%v", emptyPaths, drv, cube, err)
			}
		}
	})

	t.Run("cubesandbox valid", func(t *testing.T) {
		cfg := config.Default()
		cfg.Driver = "cubesandbox"
		cfg.DataDir = t.TempDir()
		cfg.CubeSandboxAPIURL = "http://127.0.0.1:13000"
		cfg.CubeSandboxProxyURL = "http://127.0.0.1:18080"
		cfg.CubeSandboxTemplateID = "tpl-1"
		drv, cube, err := initDriver(cfg)
		if err != nil || drv == nil || cube == nil || drv != cube || drv.Name() != "cubesandbox" {
			t.Fatalf("cubesandbox valid initDriver: drv=%v cube=%v err=%v", drv, cube, err)
		}
	})

	t.Run("cubesandbox error paths", func(t *testing.T) {
		// Missing CA cert file.
		cfgMissingCA := config.Default()
		cfgMissingCA.Driver = "cubesandbox"
		cfgMissingCA.DataDir = t.TempDir()
		cfgMissingCA.CubeSandboxAPIURL = "http://127.0.0.1:13000"
		cfgMissingCA.CubeSandboxProxyURL = "http://127.0.0.1:18080"
		cfgMissingCA.CubeSandboxCACertPath = filepath.Join(t.TempDir(), "nonexistent.pem")
		if drv, cube, err := initDriver(cfgMissingCA); err == nil || drv != nil || cube != nil {
			t.Fatalf("expected missing CA cert error, got drv=%v cube=%v err=%v", drv, cube, err)
		}

		// Empty API URL.
		cfgEmptyAPI := config.Default()
		cfgEmptyAPI.Driver = "cubesandbox"
		cfgEmptyAPI.DataDir = t.TempDir()
		cfgEmptyAPI.CubeSandboxAPIURL = ""
		cfgEmptyAPI.CubeSandboxProxyURL = "http://127.0.0.1:18080"
		if drv, cube, err := initDriver(cfgEmptyAPI); err == nil || drv != nil || cube != nil {
			t.Fatalf("expected empty API URL error, got drv=%v cube=%v err=%v", drv, cube, err)
		}
	})

	t.Run("unsupported driver", func(t *testing.T) {
		cfg := config.Default()
		cfg.Driver = "bogus"
		if drv, cube, err := initDriver(cfg); err == nil || drv != nil || cube != nil || !strings.Contains(err.Error(), "unsupported driver") {
			t.Fatalf("expected unsupported driver error, got drv=%v cube=%v err=%v", drv, cube, err)
		}
	})
}

func TestSubscribeRuntimeConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.IdleTimeout = 10 * time.Minute
	cfg.AllowSelfRegistration = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}

	runtimeCfg, err := config.NewRuntimeStore(cfg)
	if err != nil {
		t.Fatalf("NewRuntimeStore: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "sub.sqlite"))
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
		Store:                 st,
		AllowSelfRegistration: effective.AllowSelfRegistration,
		SessionTTL:            effective.SessionTTL,
		RememberSessionTTL:    effective.RememberSessionTTL,
	})
	proxy := gateway.NewProxy(authenticator, manager, effective.IsPublicHTTPS(), effective.WakeHoldTimeout)
	portalHandler := portal.NewHandler(authenticator, manager, effective.MaxImportArchiveBytes)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var (
		mu              sync.Mutex
		gotTemplateID   string
		gotUpstreamAuth string
	)
	cubeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/sandboxes" {
			var req struct {
				TemplateID string `json:"templateID"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			gotTemplateID = req.TemplateID
			mu.Unlock()
			http.Error(w, "stop after capturing templateID", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer cubeSrv.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotUpstreamAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer llmSrv.Close()

	cubeDriver, err := cubesandbox.NewDriver(cubesandbox.Config{
		APIURL:     cubeSrv.URL,
		ProxyURL:   cubeSrv.URL,
		TemplateID: "tpl-initial",
		DataDir:    dir,
	})
	if err != nil {
		t.Fatalf("cubesandbox.NewDriver: %v", err)
	}

	subscribeRuntimeConfig(runtimeCfg, manager, cubeDriver, proxy, portalHandler, authenticator, llmProxy, logger)

	newIdle := "25m"
	allowReg := false
	newTemplateID := "tpl-hot-reloaded"
	newUpstreamURL := llmSrv.URL
	newMasterKey := "sk-hot-reloaded-master"
	if _, _, err := runtimeCfg.Update(func(cur config.RuntimeSnapshot) (config.DynamicOverrides, error) {
		next := cur.Overrides.Clone()
		next.IdleTimeout = &newIdle
		next.AllowSelfRegistration = &allowReg
		next.CubeSandboxTemplateID = &newTemplateID
		next.UpstreamLLMBaseURL = &newUpstreamURL
		next.MasterDeepSeekAPIKey = &newMasterKey
		return next, nil
	}); err != nil {
		t.Fatalf("runtimeCfg.Update: %v", err)
	}

	if got := manager.ConfigSnapshot().IdleTimeout; got != 25*time.Minute {
		t.Fatalf("expected manager IdleTimeout=25m, got %v", got)
	}
	if authenticator.AllowSelfRegistration() {
		t.Fatalf("expected authenticator AllowSelfRegistration=false after hot-reload")
	}

	// Verify cubeDriver received the updated fallback template ID.
	_, _ = cubeDriver.Start(context.Background(), runtime.StartSpec{TenantID: "alice"})
	mu.Lock()
	tpl := gotTemplateID
	mu.Unlock()
	if tpl != newTemplateID {
		t.Fatalf("expected cubeDriver templateID=%q after hot-reload, got %q", newTemplateID, tpl)
	}

	// Verify llmProxy forwarded to the hot-reloaded upstream with the updated master key.
	if _, err := st.EnsureTenant(context.Background(), store.TenantRecord{TenantID: "alice"}); err != nil {
		t.Fatalf("EnsureTenant: %v", err)
	}
	vtok, err := llmProxy.IssueVirtualToken("alice", time.Minute)
	if err != nil {
		t.Fatalf("IssueVirtualToken: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/internal/llm/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+vtok)
	llmProxy.ServeHTTP(rec, req)
	mu.Lock()
	authHdr := gotUpstreamAuth
	mu.Unlock()
	if rec.Code != http.StatusOK || authHdr != "Bearer "+newMasterKey {
		t.Fatalf("expected llmProxy hot-reload to forward with updated key, got code=%d auth=%q body=%s", rec.Code, authHdr, rec.Body.String())
	}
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

	// Mount every surface via production buildPublicMux — must NOT panic.
	mux := buildPublicMux(authenticator, adminHandler, portalHandler, proxy)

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
	if rec := do(http.MethodHead, "/healthz", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("HEAD /healthz: got %d, want 200", rec.Code)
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
		{http.MethodPost, "/account/assets/account.js"},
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
	for _, assetPath := range []string{
		"/cloud-assets/workspace-shell.js",
		"/auth/assets/auth.css",
		"/admin/assets/app.js",
		"/admin/assets/css/tokens.css",
		"/account/assets/account.css",
		"/account/assets/cloud-common.js",
		"/account/assets/account.js",
		"/account/assets/account-backup.js",
	} {
		if rec := do(http.MethodGet, assetPath, nil, nil); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("GET %s: got %d len=%d", assetPath, rec.Code, rec.Body.Len())
		}
	}
	if rec := do(http.MethodGet, "/account/assets/secret.txt", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /account/assets/secret.txt: got %d, want 404", rec.Code)
	}
	if rec := do(http.MethodGet, "/admin/logout", nil, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `method="POST"`) {
		t.Fatalf("GET /admin/logout: got %d body=%q", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "/admin/logout", nil, nil); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/admin/login" {
		t.Fatalf("POST /admin/logout: got %d loc=%q", rec.Code, rec.Header().Get("Location"))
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
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if rec := do(method, "/", userCookie, nil); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /: got %d, want 405", method, rec.Code)
		}
	}
}

func TestServeAndShutdownReturnsErrorOnOccupiedPort(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer occupied.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.ListenAddr = occupied.Addr().String()
	cfg.LLMProxyListenAddr = "127.0.0.1:0"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "bind.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	lp, err := llmproxy.New(cfg.UpstreamLLMBaseURL, "", st)
	if err != nil {
		t.Fatalf("llmproxy.New: %v", err)
	}
	mgr := orchestrator.NewManager(cfg, st, nil, lp, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	serveErr := serveAndShutdown(ctx, cancel, cfg, "local", http.NewServeMux(), lp, mgr, logger)
	if serveErr == nil {
		t.Fatal("expected serveAndShutdown to return non-nil error when ListenAddr is already in use")
	}
}

func TestResolveCubeLLMProxyURL(t *testing.T) {
	cases := []struct {
		name          string
		containerHost string
		listenAddr    string
		want          string
	}{
		{
			name:          "ipv4_container_host",
			containerHost: "10.0.0.5",
			listenAddr:    "0.0.0.0:18091",
			want:          "http://10.0.0.5:18091/internal/llm",
		},
		{
			name:          "hostname_with_custom_port",
			containerHost: "host.docker.internal",
			listenAddr:    "127.0.0.1:19091",
			want:          "http://host.docker.internal:19091/internal/llm",
		},
		{
			name:          "bare_ipv6_container_host",
			containerHost: "fd00::1",
			listenAddr:    ":18091",
			want:          "http://[fd00::1]:18091/internal/llm",
		},
		{
			name:          "bracketed_ipv6_container_host",
			containerHost: "[fd00::1]",
			listenAddr:    ":18091",
			want:          "http://[fd00::1]:18091/internal/llm",
		},
		{
			name:          "ipv6_listen_addr_fallback",
			containerHost: "",
			listenAddr:    "[fd00::2]:19092",
			want:          "http://[fd00::2]:19092/internal/llm",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.LLMProxyContainerHost = tc.containerHost
			cfg.LLMProxyListenAddr = tc.listenAddr
			if got := resolveCubeLLMProxyURL(cfg); got != tc.want {
				t.Fatalf("resolveCubeLLMProxyURL() = %q, want %q", got, tc.want)
			}
		})
	}
}
