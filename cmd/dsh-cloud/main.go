package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/deepseek-ai/dsh-cloud/internal/admin"
	"github.com/deepseek-ai/dsh-cloud/internal/auth"
	"github.com/deepseek-ai/dsh-cloud/internal/config"
	"github.com/deepseek-ai/dsh-cloud/internal/gateway"
	"github.com/deepseek-ai/dsh-cloud/internal/llmproxy"
	"github.com/deepseek-ai/dsh-cloud/internal/orchestrator"
	"github.com/deepseek-ai/dsh-cloud/internal/portal"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime"
	"github.com/deepseek-ai/dsh-cloud/internal/runtime/cubesandbox"
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

func main() {
	cfg := config.Default()
	flag.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "Public gateway HTTP listen address")
	flag.StringVar(&cfg.LLMProxyListenAddr, "llm-proxy-listen", cfg.LLMProxyListenAddr, "Internal host LLM proxy listen address")
	flag.StringVar(&cfg.PublicBaseURL, "public-url", cfg.PublicBaseURL, "Public origin URL advertised to browsers and DSH instances")
	flag.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Persistent directory for SQLite control-plane DB and tenant /home/dsh volumes")
	flag.StringVar(&cfg.HostDataDir, "host-data-dir", cfg.HostDataDir, "Optional host path mapped to --data-dir when dsh-cloud runs inside a container via host socket")
	flag.StringVar(&cfg.ContainerNetwork, "container-network", cfg.ContainerNetwork, "Optional shared container network for sibling tenant containers (direct container DNS instead of loopback -p)")
	flag.StringVar(&cfg.Driver, "driver", cfg.Driver, "Runtime driver: podman, firecracker, cubesandbox, or local")
	flag.StringVar(&cfg.ContainerImage, "image", cfg.ContainerImage, "OCI container image running standard dsh --profile web")
	flag.StringVar(&cfg.CubeSandboxAPIURL, "cube-api-url", cfg.CubeSandboxAPIURL, "CubeSandbox CubeAPI base URL (e.g. http://192.168.110.20:13000)")
	flag.StringVar(&cfg.CubeSandboxProxyURL, "cube-proxy-url", cfg.CubeSandboxProxyURL, "CubeSandbox CubeProxy base URL (e.g. http://192.168.110.20:18080)")
	flag.StringVar(&cfg.CubeSandboxTemplateID, "cube-template-id", cfg.CubeSandboxTemplateID, "CubeSandbox template ID for tenant dsh MicroVMs")
	flag.IntVar(&cfg.MaxRunningInstances, "max-running-instances", cfg.MaxRunningInstances, "Optional global cap on concurrent running/booting tenant instances (0 = unlimited)")
	flag.StringVar(&cfg.CloudRoot, "cloud-root", cfg.CloudRoot, "Standalone dsh-cloud root containing images/ and guest-plugin/")
	flag.StringVar(&cfg.DevRepoMount, "dev-repo-mount", cfg.DevRepoMount, "Optional read-only host deepseek-harness repository mount for local development")
	flag.DurationVar(&cfg.IdleTimeout, "idle-timeout", cfg.IdleTimeout, "Idle duration before scale-to-zero")
	flag.BoolVar(&cfg.AllowSelfRegistration, "allow-self-registration", cfg.AllowSelfRegistration, "Allow public user self-registration at /auth/register")
	flag.BoolVar(&cfg.WorkspaceShellEnabled, "workspace-shell", cfg.WorkspaceShellEnabled, "Inject unobtrusive cloud workspace shell into /u/<tenant>/ HTML pages")
	flag.BoolVar(&cfg.AllowUserLogs, "allow-user-logs", cfg.AllowUserLogs, "Allow end users to inspect their own redacted instance logs")
	flag.StringVar(&cfg.AdminUsername, "admin-username", cfg.AdminUsername, "Administrator username for /admin/login")
	flag.StringVar(&cfg.AdminPassword, "admin-password", cfg.AdminPassword, "Administrator password for /admin/login")
	flag.StringVar(&cfg.AdminToken, "admin-token", cfg.AdminToken, "Optional bearer token for headless admin API automation")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ephemeralAuthSecret := cfg.AuthSigningSecret == ""
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	if ephemeralAuthSecret {
		logger.Warn("DSH_CLOUD_AUTH_SECRET is not set; using an ephemeral random signing secret (admin sessions will reset on restart)")
	}
	if cfg.AdminPassword == "" && cfg.AdminToken == "" {
		logger.Warn("neither DSH_CLOUD_ADMIN_PASSWORD (--admin-password) nor DSH_CLOUD_ADMIN_TOKEN is configured; /admin login is disabled until set")
	}

	runtimeCfg, err := config.NewRuntimeStore(cfg)
	if err != nil {
		logger.Error("failed to load runtime config overrides", "path", filepath.Join(cfg.DataDir, config.RuntimeConfigFilename), "error", err)
		os.Exit(1)
	}
	effective := runtimeCfg.Current()

	st, err := store.Open(filepath.Join(effective.DataDir, "dsh-cloud.sqlite"))
	if err != nil {
		logger.Error("failed to open sqlite store", "error", err)
		os.Exit(1)
	}
	defer st.Close()

	llmProxy, err := llmproxy.New(effective.UpstreamLLMBaseURL, effective.MasterDeepSeekAPIKey, st)
	if err != nil {
		logger.Error("failed to initialize LLM egress proxy", "error", err)
		os.Exit(1)
	}

	if err := llmProxy.ReloadProviders(context.Background()); err != nil {
		logger.Warn("failed to preload managed LLM providers", "error", err)
	}

	var driver runtime.RuntimeDriver
	var cubeDriver *cubesandbox.Driver
	switch effective.Driver {
	case "podman":
		driver = runtime.NewPodmanDriver(runtime.PodmanConfig{
			Binary:           effective.PodmanBinary,
			Image:            effective.ContainerImage,
			DataDir:          effective.DataDir,
			HostDataDir:      effective.HostDataDir,
			ContainerNetwork: effective.ContainerNetwork,
			DevRepoMount:     effective.DevRepoMount,
		})
	case "firecracker":
		driver = runtime.NewFirecrackerDriver(runtime.FirecrackerConfig{
			DataDir:             effective.DataDir,
			KernelImagePath:     effective.FirecrackerKernelPath,
			RootfsImagePath:     effective.FirecrackerRootfsPath,
			JailerBinary:        effective.FirecrackerJailerPath,
			EnableSnapshotState: effective.FirecrackerEnableSnap,
		})
	case "cubesandbox":
		var cubeErr error
		cubeDriver, cubeErr = cubesandbox.NewDriver(cubesandbox.Config{
			APIURL:     effective.CubeSandboxAPIURL,
			ProxyURL:   effective.CubeSandboxProxyURL,
			APIKey:     effective.CubeSandboxAPIKey,
			TemplateID: effective.CubeSandboxTemplateID,
			Domain:     effective.CubeSandboxDomain,
			CACertPath: effective.CubeSandboxCACertPath,
			Timeout:    effective.CubeSandboxTimeout,
			DataDir:    effective.DataDir,
			NodeID:     effective.NodeID,
		})
		if cubeErr != nil {
			logger.Error("failed to initialize cubesandbox driver", "error", cubeErr)
			os.Exit(1)
		}
		driver = cubeDriver
	case "local":
		cloudRoot := effective.CloudRoot
		if cloudRoot == "" {
			if wd, wdErr := os.Getwd(); wdErr == nil {
				cloudRoot = wd
			}
		}
		repoRoot := effective.DevRepoMount
		if repoRoot == "" {
			repoRoot = resolveDefaultRepoRoot(cloudRoot)
		}
		driver = runtime.NewLocalProcessDriver(runtime.LocalConfig{
			DataDir:   effective.DataDir,
			RepoRoot:  repoRoot,
			CloudRoot: cloudRoot,
		})
	}

	manager := orchestrator.NewManager(effective, st, driver, llmProxy, logger)
	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	if err := manager.ReconcileOnStartup(rootCtx); err != nil {
		logger.Error("startup reconciliation failed", "error", err)
		os.Exit(1)
	}
	manager.StartBackgroundLoops(rootCtx)

	authenticator := auth.New(auth.Options{
		SigningSecret: effective.AuthSigningSecret,
		Store:         st,
		BuildTenantRecord: func(ctx context.Context, username string) (store.TenantRecord, error) {
			return manager.PrepareTenantRecord(ctx, username, nil, nil)
		},
		AdminUsername:         effective.AdminUsername,
		AdminPassword:         effective.AdminPassword,
		AdminToken:            effective.AdminToken,
		OIDCIssuer:            effective.OIDCIssuer,
		OIDCJWKSURL:           effective.OIDCJWKSURL,
		SecureCookie:          effective.IsPublicHTTPS(),
		AllowSelfRegistration: effective.AllowSelfRegistration,
		SessionTTL:            effective.SessionTTL,
		RememberSessionTTL:    effective.RememberSessionTTL,
	})
	authenticator.StartSessionCleanupLoop(rootCtx)

	proxy := gateway.NewProxy(authenticator, manager, effective.IsPublicHTTPS(), effective.WakeHoldTimeout)
	proxy.SetWorkspaceShellEnabled(effective.WorkspaceShellEnabled)
	portalHandler := portal.NewHandler(authenticator, manager, effective.MaxImportArchiveBytes)
	portalHandler.SetAllowUserLogs(effective.AllowUserLogs)
	adminHandler := admin.NewHandler(authenticator, st, llmProxy, manager)
	adminHandler.SetRuntimeConfig(runtimeCfg)

	runtimeCfg.Subscribe(func(oldCfg, newCfg config.Config) {
		manager.UpdateConfig(newCfg)
		if cubeDriver != nil && oldCfg.CubeSandboxTemplateID != newCfg.CubeSandboxTemplateID {
			cubeDriver.SetDefaultTemplateID(newCfg.CubeSandboxTemplateID)
		}
		proxy.SetWakeHoldTimeout(newCfg.WakeHoldTimeout)
		proxy.SetWorkspaceShellEnabled(newCfg.WorkspaceShellEnabled)
		portalHandler.SetMaxImportBytes(newCfg.MaxImportArchiveBytes)
		portalHandler.SetAllowUserLogs(newCfg.AllowUserLogs)
		authenticator.UpdateDynamicAuth(newCfg.AllowSelfRegistration, newCfg.SessionTTL, newCfg.RememberSessionTTL, newCfg.OIDCIssuer, newCfg.OIDCJWKSURL)
		if oldCfg.UpstreamLLMBaseURL != newCfg.UpstreamLLMBaseURL || oldCfg.MasterDeepSeekAPIKey != newCfg.MasterDeepSeekAPIKey {
			if err := llmProxy.UpdateLegacyUpstream(newCfg.UpstreamLLMBaseURL, newCfg.MasterDeepSeekAPIKey); err != nil {
				logger.Warn("failed to hot-reload legacy LLM upstream", "error", err)
			}
		}
		logger.Info("runtime configuration updated", "file", runtimeCfg.FilePath())
	})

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

	publicSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	llmSrv := &http.Server{
		Addr:              cfg.LLMProxyListenAddr,
		Handler:           llmProxy,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("dsh-cloud LLM egress proxy listening", "addr", effective.LLMProxyListenAddr, "upstream", effective.UpstreamLLMBaseURL)
		if err := llmSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("LLM proxy server failed", "error", err)
			stopSignals()
		}
	}()

	go func() {
		logger.Info("dsh-cloud gateway listening", "addr", cfg.ListenAddr, "publicUrl", cfg.PublicBaseURL, "driver", driver.Name(), "dataDir", cfg.DataDir)
		if err := publicSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("public gateway server failed", "error", err)
			stopSignals()
		}
	}()

	<-rootCtx.Done()
	logger.Info("shutting down dsh-cloud...")

	// Stop accepting new public gateway requests first, then gracefully stop tenant instances
	// with a dedicated budget, and finally shut down the internal LLM egress proxy.
	pubCtx, pubCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = publicSrv.Shutdown(pubCtx)
	pubCancel()

	mgrCtx, mgrCancel := context.WithTimeout(context.Background(), 15*time.Second)
	manager.Shutdown(mgrCtx)
	mgrCancel()

	llmCtx, llmCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = llmSrv.Shutdown(llmCtx)
	llmCancel()
	logger.Info("dsh-cloud shutdown complete")
}

// resolveDefaultRepoRoot locates the unmodified deepseek-harness checkout for local driver mode.
// It prefers the Git submodule at <cloudRoot>/third_party/deepseek-harness and falls back to a
// sibling ../deepseek-harness checkout if the submodule has not been initialized.
func resolveDefaultRepoRoot(cloudRoot string) string {
	submodulePath := filepath.Join(cloudRoot, "third_party", "deepseek-harness")
	if _, err := os.Stat(filepath.Join(submodulePath, "package.json")); err == nil {
		return submodulePath
	}
	siblingPath := filepath.Join(filepath.Dir(cloudRoot), "deepseek-harness")
	if _, err := os.Stat(filepath.Join(siblingPath, "package.json")); err == nil {
		return siblingPath
	}
	return submodulePath
}
