package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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

func main() {
	cfg := config.Default()
	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	if err := parseFlags(fs, &cfg, os.Args[1:]); err != nil {
		os.Exit(2)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ephemeralAuthSecret := cfg.AuthSigningSecret == ""
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	if ephemeralAuthSecret {
		logger.Warn("HARNESS_CLOUD_AUTH_SECRET is not set; using an ephemeral random signing secret (admin sessions will reset on restart)")
	}
	if cfg.AdminPassword == "" && cfg.AdminToken == "" {
		logger.Warn("neither HARNESS_CLOUD_ADMIN_PASSWORD (--admin-password) nor HARNESS_CLOUD_ADMIN_TOKEN is configured; /admin login is disabled until set")
	}

	runtimeCfg, err := config.NewRuntimeStore(cfg)
	if err != nil {
		logger.Error("failed to load runtime config overrides", "path", filepath.Join(cfg.DataDir, config.RuntimeConfigFilename), "error", err)
		os.Exit(1)
	}
	effective := runtimeCfg.Current()

	st, err := store.Open(resolveSQLitePath(effective.DataDir))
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

	driver, cubeDriver, err := initDriver(effective)
	if err != nil {
		logger.Error("failed to initialize runtime driver", "driver", effective.Driver, "error", err)
		os.Exit(1)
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
		PiEnabled:             manager.PiAvailable(),
		DefaultWorkspace:      effective.DefaultWorkspace,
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

	subscribeRuntimeConfig(runtimeCfg, manager, cubeDriver, proxy, portalHandler, authenticator, llmProxy, logger)

	mux := buildPublicMux(authenticator, adminHandler, portalHandler, proxy)
	if err := serveAndShutdown(rootCtx, stopSignals, effective, driver.Name(), mux, llmProxy, manager, logger); err != nil {
		os.Exit(1)
	}
}

func parseFlags(fs *flag.FlagSet, cfg *config.Config, args []string) error {
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "Public gateway HTTP listen address")
	fs.StringVar(&cfg.LLMProxyListenAddr, "llm-proxy-listen", cfg.LLMProxyListenAddr, "Internal host LLM proxy listen address")
	fs.StringVar(&cfg.PublicBaseURL, "public-url", cfg.PublicBaseURL, "Public origin URL advertised to browsers and DSH instances")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Persistent directory for SQLite control-plane DB and tenant home/workspace volumes")
	fs.StringVar(&cfg.HostDataDir, "host-data-dir", cfg.HostDataDir, "Optional host path mapped to --data-dir when dsh-cloud runs inside a container via host socket")
	fs.StringVar(&cfg.ContainerNetwork, "container-network", cfg.ContainerNetwork, "Optional shared container network for sibling tenant containers (direct container DNS instead of loopback -p)")
	fs.StringVar(&cfg.Driver, "driver", cfg.Driver, "Runtime driver: podman, firecracker, cubesandbox, or local")
	fs.StringVar(&cfg.ContainerImage, "image", cfg.ContainerImage, "OCI container image running standard dsh --profile web")
	fs.StringVar(&cfg.PiContainerImage, "pi-image", cfg.PiContainerImage, "OCI container image running Pi Agent (pi-web + Pi Roam)")
	fs.BoolVar(&cfg.PiEnabled, "enable-pi", cfg.PiEnabled, "Enable Pi Agent workspaces (Pi Web & Pi Roam) when supported by the runtime driver")
	fs.BoolVar(&cfg.PiRoamSharingEnabled, "pi-roam-sharing", cfg.PiRoamSharingEnabled, "Allow single-domain Pi Roam invite collaboration (/r/<tenant>/*) including external anonymous guests")
	fs.StringVar(&cfg.DefaultWorkspace, "default-workspace", cfg.DefaultWorkspace, "Default workspace for new users: dsh, pi-web, or pi-roam")
	fs.StringVar(&cfg.CubeSandboxAPIURL, "cube-api-url", cfg.CubeSandboxAPIURL, "CubeSandbox CubeAPI base URL (e.g. http://192.168.110.20:13000)")
	fs.StringVar(&cfg.CubeSandboxProxyURL, "cube-proxy-url", cfg.CubeSandboxProxyURL, "CubeSandbox CubeProxy base URL (e.g. http://192.168.110.20:18080)")
	fs.StringVar(&cfg.CubeSandboxTemplateID, "cube-template-id", cfg.CubeSandboxTemplateID, "CubeSandbox template ID for tenant dsh MicroVMs")
	fs.IntVar(&cfg.MaxRunningInstances, "max-running-instances", cfg.MaxRunningInstances, "Optional global cap on concurrent running/booting tenant instances (0 = unlimited)")
	fs.StringVar(&cfg.CloudRoot, "cloud-root", cfg.CloudRoot, "Standalone dsh-cloud root containing images/ and guest-plugin/")
	fs.StringVar(&cfg.DevRepoMount, "dev-repo-mount", cfg.DevRepoMount, "Optional read-only host deepseek-harness repository mount for local development")
	fs.DurationVar(&cfg.IdleTimeout, "idle-timeout", cfg.IdleTimeout, "Idle duration before scale-to-zero")
	fs.BoolVar(&cfg.AllowSelfRegistration, "allow-self-registration", cfg.AllowSelfRegistration, "Allow public user self-registration at /auth/register")
	fs.BoolVar(&cfg.WorkspaceShellEnabled, "workspace-shell", cfg.WorkspaceShellEnabled, "Inject unobtrusive cloud workspace shell into workspace HTML pages")
	fs.BoolVar(&cfg.AllowUserLogs, "allow-user-logs", cfg.AllowUserLogs, "Allow end users to inspect their own redacted instance logs")
	fs.StringVar(&cfg.AdminUsername, "admin-username", cfg.AdminUsername, "Administrator username for /admin/login")
	fs.StringVar(&cfg.AdminPassword, "admin-password", cfg.AdminPassword, "Administrator password for /admin/login")
	fs.StringVar(&cfg.AdminToken, "admin-token", cfg.AdminToken, "Optional bearer token for headless admin API automation")
	return fs.Parse(args)
}

func initDriver(cfg config.Config) (runtime.RuntimeDriver, *cubesandbox.Driver, error) {
	switch cfg.Driver {
	case "podman":
		return runtime.NewPodmanDriver(runtime.PodmanConfig{
			Binary:           cfg.PodmanBinary,
			Image:            cfg.ContainerImage,
			PiImage:          cfg.PiContainerImage,
			DataDir:          cfg.DataDir,
			HostDataDir:      cfg.HostDataDir,
			ContainerNetwork: cfg.ContainerNetwork,
			DevRepoMount:     cfg.DevRepoMount,
		}), nil, nil
	case "firecracker":
		return runtime.NewFirecrackerDriver(runtime.FirecrackerConfig{
			DataDir:             cfg.DataDir,
			KernelImagePath:     cfg.FirecrackerKernelPath,
			RootfsImagePath:     cfg.FirecrackerRootfsPath,
			JailerBinary:        cfg.FirecrackerJailerPath,
			EnableSnapshotState: cfg.FirecrackerEnableSnap,
		}), nil, nil
	case "cubesandbox":
		cubeDriver, err := cubesandbox.NewDriver(cubesandbox.Config{
			APIURL:            cfg.CubeSandboxAPIURL,
			ProxyURL:          cfg.CubeSandboxProxyURL,
			APIKey:            cfg.CubeSandboxAPIKey,
			TemplateID:        cfg.CubeSandboxTemplateID,
			Domain:            cfg.CubeSandboxDomain,
			CACertPath:        cfg.CubeSandboxCACertPath,
			Timeout:           cfg.CubeSandboxTimeout,
			DataDir:           cfg.DataDir,
			NodeID:            cfg.NodeID,
			LLMProxyBaseURL:   resolveCubeLLMProxyURL(cfg),
			OutboundHTTPProxy: cfg.OutboundHTTPProxy,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to initialize cubesandbox driver: %w", err)
		}
		return cubeDriver, cubeDriver, nil
	case "local":
		cloudRoot := cfg.CloudRoot
		if cloudRoot == "" {
			if wd, wdErr := os.Getwd(); wdErr == nil {
				cloudRoot = wd
			}
		}
		repoRoot := cfg.DevRepoMount
		if repoRoot == "" {
			repoRoot = resolveDefaultRepoRoot(cloudRoot)
		}
		return runtime.NewLocalProcessDriver(runtime.LocalConfig{
			DataDir:   cfg.DataDir,
			RepoRoot:  repoRoot,
			CloudRoot: cloudRoot,
		}), nil, nil
	default:
		return nil, nil, fmt.Errorf("unsupported driver %q", cfg.Driver)
	}
}

func resolveCubeLLMProxyURL(cfg config.Config) string {
	llmPort := 18091
	listenHost := ""
	if h, portStr, err := net.SplitHostPort(cfg.LLMProxyListenAddr); err == nil {
		listenHost = h
		if p, pErr := strconv.Atoi(portStr); pErr == nil && p > 0 {
			llmPort = p
		}
	}
	host := strings.TrimSpace(cfg.LLMProxyContainerHost)
	if host == "" || host == config.DefaultLLMProxyContainerHost {
		if listenHost != "" && listenHost != "0.0.0.0" && listenHost != "::" && listenHost != "127.0.0.1" && listenHost != "localhost" {
			host = listenHost
		}
	}
	if host == "" {
		host = config.DefaultLLMProxyContainerHost
	}
	host = strings.Trim(host, "[]")
	return fmt.Sprintf("http://%s/internal/llm", net.JoinHostPort(host, strconv.Itoa(llmPort)))
}

func subscribeRuntimeConfig(
	runtimeCfg *config.RuntimeStore,
	manager *orchestrator.Manager,
	cubeDriver *cubesandbox.Driver,
	proxy *gateway.Proxy,
	portalHandler *portal.Handler,
	authenticator *auth.Authenticator,
	llmProxy *llmproxy.Proxy,
	logger *slog.Logger,
) {
	runtimeCfg.Subscribe(func(oldCfg, newCfg config.Config) {
		manager.UpdateConfig(newCfg)
		if cubeDriver != nil {
			if oldCfg.CubeSandboxTemplateID != newCfg.CubeSandboxTemplateID {
				cubeDriver.SetDefaultTemplateID(newCfg.CubeSandboxTemplateID)
			}
			if oldCfg.OutboundHTTPProxy != newCfg.OutboundHTTPProxy ||
				oldCfg.LLMProxyContainerHost != newCfg.LLMProxyContainerHost ||
				oldCfg.LLMProxyListenAddr != newCfg.LLMProxyListenAddr {
				cubeDriver.SetNetworkPolicy(resolveCubeLLMProxyURL(newCfg), newCfg.OutboundHTTPProxy)
			}
		}
		proxy.SetWakeHoldTimeout(newCfg.WakeHoldTimeout)
		proxy.SetWorkspaceShellEnabled(newCfg.WorkspaceShellEnabled)
		portalHandler.SetMaxImportBytes(newCfg.MaxImportArchiveBytes)
		portalHandler.SetAllowUserLogs(newCfg.AllowUserLogs)
		authenticator.UpdateDynamicAuth(newCfg.AllowSelfRegistration, newCfg.SessionTTL, newCfg.RememberSessionTTL, newCfg.OIDCIssuer, newCfg.OIDCJWKSURL)
		authenticator.UpdateWorkspaceSettings(manager.PiAvailable(), newCfg.DefaultWorkspace)
		if oldCfg.UpstreamLLMBaseURL != newCfg.UpstreamLLMBaseURL || oldCfg.MasterDeepSeekAPIKey != newCfg.MasterDeepSeekAPIKey {
			if err := llmProxy.UpdateLegacyUpstream(newCfg.UpstreamLLMBaseURL, newCfg.MasterDeepSeekAPIKey); err != nil {
				logger.Warn("failed to hot-reload legacy LLM upstream", "error", err)
			}
		}
		logger.Info("runtime configuration updated", "file", runtimeCfg.FilePath())
	})
}

func buildPublicMux(
	authenticator *auth.Authenticator,
	adminHandler *admin.Handler,
	portalHandler *portal.Handler,
	proxy *gateway.Proxy,
) http.Handler {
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
	mux.HandleFunc("GET /r/{tenant}/_status", proxy.ServeRoamGuestStatus)
	mux.HandleFunc("/r/", proxy.ServeRoamCollaborateEntry)
	mux.HandleFunc("GET /w/dsh", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("GET /w/pi-web", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("GET /w/pi-roam", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("GET /{$}", proxy.ServeRootOrPi)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isReservedPlatformPath(r.URL.Path) {
			mux.ServeHTTP(w, r)
			return
		}
		proxy.ServeRootOrPi(w, r)
	})
}

func isReservedPlatformPath(p string) bool {
	if p == "/healthz" || p == "/w/dsh" || p == "/w/pi-web" || p == "/w/pi-roam" {
		return true
	}
	for _, prefix := range []string{
		"/auth",
		"/admin",
		"/account",
		"/cloud-api",
		"/cloud-assets",
		"/u",
		"/r",
	} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func serveAndShutdown(
	rootCtx context.Context,
	stopSignals context.CancelFunc,
	cfg config.Config,
	driverName string,
	mux http.Handler,
	llmProxy http.Handler,
	manager *orchestrator.Manager,
	logger *slog.Logger,
) error {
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

	errCh := make(chan error, 2)
	go func() {
		logger.Info("dsh-cloud LLM egress proxy listening", "addr", cfg.LLMProxyListenAddr, "upstream", cfg.UpstreamLLMBaseURL)
		if err := llmSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("LLM proxy server failed", "error", err)
			errCh <- fmt.Errorf("llm proxy server: %w", err)
			stopSignals()
		}
	}()

	go func() {
		logger.Info("dsh-cloud gateway listening", "addr", cfg.ListenAddr, "publicUrl", cfg.PublicBaseURL, "driver", driverName, "dataDir", cfg.DataDir)
		if err := publicSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("public gateway server failed", "error", err)
			errCh <- fmt.Errorf("public gateway server: %w", err)
			stopSignals()
		}
	}()

	<-rootCtx.Done()
	logger.Info("shutting down harness-cloud...")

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
	logger.Info("harness-cloud shutdown complete")

	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

// resolveSQLitePath returns <dataDir>/harness-cloud.sqlite for new installations while
// seamlessly reusing an existing <dataDir>/dsh-cloud.sqlite database on upgraded hosts.
func resolveSQLitePath(dataDir string) string {
	newPath := filepath.Join(dataDir, "harness-cloud.sqlite")
	if _, err := os.Stat(newPath); err == nil {
		return newPath
	}
	legacyPath := filepath.Join(dataDir, "dsh-cloud.sqlite")
	if _, err := os.Stat(legacyPath); err == nil {
		return legacyPath
	}
	return newPath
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
