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
	if err := run(os.Args[0], os.Args[1:]); err != nil {
		var exitErr exitCodeError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.code)
		}
		os.Exit(1)
	}
}

type exitCodeError struct {
	code int
	err  error
}

func (e exitCodeError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

func (e exitCodeError) Unwrap() error { return e.err }

func parseSlogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func run(progName string, args []string) error {
	cfg := config.Default()
	fs := flag.NewFlagSet(progName, flag.ContinueOnError)
	if err := parseFlags(fs, &cfg, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitCodeError{code: 2, err: err}
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: parseSlogLevel(cfg.LogLevel)}))
	ephemeralAuthSecret := cfg.AuthSigningSecret == ""
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "error", err)
		return err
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
		return err
	}
	effective := runtimeCfg.Current()

	st, err := store.Open(resolveSQLitePath(effective.DataDir))
	if err != nil {
		logger.Error("failed to open sqlite store", "error", err)
		return err
	}
	defer st.Close()

	llmProxy, err := llmproxy.New(effective.UpstreamLLMBaseURL, effective.MasterDeepSeekAPIKey, st)
	if err != nil {
		logger.Error("failed to initialize LLM egress proxy", "error", err)
		return err
	}
	llmProxy.SetAllowAllPaths(effective.LLMProxyAllowAllPaths)

	if err := llmProxy.ReloadProviders(context.Background()); err != nil {
		logger.Warn("failed to preload managed LLM providers", "error", err)
	}

	driver, cubeDriver, err := initDriver(effective)
	if err != nil {
		logger.Error("failed to initialize runtime driver", "driver", effective.Driver, "error", err)
		return err
	}

	manager := orchestrator.NewManager(effective, st, driver, llmProxy, logger)
	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	if err := manager.ReconcileOnStartup(rootCtx); err != nil {
		logger.Error("startup reconciliation failed", "error", err)
		return err
	}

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
		OIDCAudience:          effective.OIDCAudience,
		TrustedProxies:        effective.TrustedProxies,
		SecureCookie:          effective.IsPublicHTTPS(),
		AllowSelfRegistration: effective.AllowSelfRegistration,
		PiEnabled:             manager.PiAvailable(),
		DefaultWorkspace:      effective.DefaultWorkspace,
		SessionTTL:            effective.SessionTTL,
		RememberSessionTTL:    effective.RememberSessionTTL,
	})

	proxy := gateway.NewProxy(authenticator, manager, effective.IsPublicHTTPS(), effective.WakeHoldTimeout)
	proxy.SetWorkspaceShellEnabled(effective.WorkspaceShellEnabled)
	if effective.MultiTenantHostURL != "" {
		mtSecret := effective.MultiTenantHMACSecret
		if mtSecret == "" {
			mtSecret = effective.AuthSigningSecret
		}
		if err := proxy.SetMultiTenantUpstream(effective.MultiTenantHostURL, mtSecret); err != nil {
			logger.Error("failed to configure multitenant resident host upstream", "error", err)
			return err
		}
		logger.Info("gateway multitenant direct routing enabled (0ms cold start)", "upstream", effective.MultiTenantHostURL)
	}
	portalHandler := portal.NewHandler(authenticator, manager, effective.MaxImportArchiveBytes)
	portalHandler.SetMaxWorkspaceUploadBytes(effective.MaxWorkspaceUploadBytes)
	portalHandler.SetAllowUserLogs(effective.AllowUserLogs)

	artStore, err := initArtifactStore(effective, st)
	if err != nil {
		logger.Error("failed to initialize artifact store", "error", err)
		return err
	}
	portalHandler.SetArtifactStore(artStore)

	broker, err := initSandboxBroker(rootCtx, effective, st, artStore, llmProxy, logger)
	if err != nil {
		logger.Error("failed to initialize sandbox broker", "error", err)
		return err
	}
	if broker != nil {
		defer func() {
			sCtx, sCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = broker.Shutdown(sCtx)
			sCancel()
		}()
	}

	adminHandler := admin.NewHandler(authenticator, st, llmProxy, manager)
	adminHandler.SetRuntimeConfig(runtimeCfg)

	subscribeRuntimeConfig(runtimeCfg, manager, cubeDriver, proxy, portalHandler, authenticator, llmProxy, logger)

	mux := buildPublicMux(authenticator, adminHandler, portalHandler, proxy)
	internalHandler := buildInternalHandler(llmProxy, broker)

	// Pre-bind both HTTP listeners synchronously before starting background wake/reap loops so
	// port conflicts fail immediately without leaking goroutines or attempting container wakes.
	llmLn, err := net.Listen("tcp", effective.LLMProxyListenAddr)
	if err != nil {
		logger.Error("failed to bind LLM proxy listener", "addr", effective.LLMProxyListenAddr, "error", err)
		return fmt.Errorf("bind llm proxy %s: %w", effective.LLMProxyListenAddr, err)
	}
	publicLn, err := net.Listen("tcp", effective.ListenAddr)
	if err != nil {
		_ = llmLn.Close()
		logger.Error("failed to bind public gateway listener", "addr", effective.ListenAddr, "error", err)
		return fmt.Errorf("bind public gateway %s: %w", effective.ListenAddr, err)
	}

	manager.StartBackgroundLoops(rootCtx)
	authenticator.StartSessionCleanupLoop(rootCtx)

	return serveListenersAndShutdown(rootCtx, stopSignals, effective, driver.Name(), publicLn, llmLn, mux, internalHandler, manager, logger)
}

func parseFlags(fs *flag.FlagSet, cfg *config.Config, args []string) error {
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "Public gateway HTTP listen address")
	fs.StringVar(&cfg.LLMProxyListenAddr, "llm-proxy-listen", cfg.LLMProxyListenAddr, "Internal host LLM/Egress/SandboxBroker proxy listen address")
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
	fs.StringVar(&cfg.CubeSandboxFreezeMode, "cube-freeze-mode", cfg.CubeSandboxFreezeMode, "CubeSandbox pause mode: plan-a (stop dsh then pause) or plan-c (hot-freeze dsh in RAM)")
	fs.DurationVar(&cfg.CubeSandboxStalePauseAge, "cube-stale-pause-age", cfg.CubeSandboxStalePauseAge, "Plan C+ pause age after which snapshots are demoted to thin snapshots")
	fs.StringVar(&cfg.SandboxMode, "sandbox-mode", cfg.SandboxMode, "Sandbox-as-Tool architecture mode: off, slim-host (Solution 1), or multitenant (Solution 2)")
	fs.StringVar(&cfg.SandboxBackend, "sandbox-backend", cfg.SandboxBackend, "SandboxBroker execution backend: local, podman, or cubesandbox")
	fs.IntVar(&cfg.SandboxWarmPoolSize, "sandbox-warm-pool", cfg.SandboxWarmPoolSize, "Pre-warmed untainted sandbox count maintained by SandboxBroker")
	fs.DurationVar(&cfg.SandboxHotWindow, "sandbox-hot-window", cfg.SandboxHotWindow, "Active post-lease hot window before auto-pausing an idle tool sandbox")
	fs.DurationVar(&cfg.SandboxDestroyTTL, "sandbox-destroy-ttl", cfg.SandboxDestroyTTL, "Paused tool sandbox retention duration before Destroy")
	fs.IntVar(&cfg.SandboxMaxRunning, "sandbox-max-running", cfg.SandboxMaxRunning, "Global maximum concurrent active tool sandboxes")
	fs.IntVar(&cfg.SandboxMaxPerTenant, "sandbox-max-per-tenant", cfg.SandboxMaxPerTenant, "Maximum concurrent active tool sandboxes per tenant")
	fs.StringVar(&cfg.SandboxImage, "sandbox-image", cfg.SandboxImage, "OCI container image for decoupled tool sandboxes")
	fs.StringVar(&cfg.SandboxCubeTemplateID, "sandbox-cube-template-id", cfg.SandboxCubeTemplateID, "CubeSandbox template ID for decoupled tool sandboxes")
	fs.StringVar(&cfg.SandboxSkillsDir, "sandbox-skills-dir", cfg.SandboxSkillsDir, "Host skills directory mounted read-only at /opt/skills inside tool sandboxes")
	fs.StringVar(&cfg.SandboxPluginStoreDir, "sandbox-plugin-store-dir", cfg.SandboxPluginStoreDir, "Host plugin store directory mounted read-only at /opt/dsh-plugin-store inside tool sandboxes")
	fs.StringVar(&cfg.MultiTenantHostURL, "multitenant-host-url", cfg.MultiTenantHostURL, "Resident multi-tenant DSH Host upstream URL (Solution 2)")
	fs.StringVar(&cfg.MultiTenantHMACSecret, "multitenant-hmac-secret", cfg.MultiTenantHMACSecret, "Shared HMAC secret for resident multi-tenant Host <-> Gateway/Broker/Egress auth")
	fs.IntVar(&cfg.MaxRunningInstances, "max-running-instances", cfg.MaxRunningInstances, "Optional global cap on concurrent running/booting tenant instances (0 = unlimited)")
	fs.StringVar(&cfg.CloudRoot, "cloud-root", cfg.CloudRoot, "Standalone dsh-cloud root containing images/ and guest-plugin/")
	fs.StringVar(&cfg.DevRepoMount, "dev-repo-mount", cfg.DevRepoMount, "Optional read-only host deepseek-harness repository mount for local development")
	fs.DurationVar(&cfg.IdleTimeout, "idle-timeout", cfg.IdleTimeout, "Idle duration before scale-to-zero")
	fs.BoolVar(&cfg.AllowSelfRegistration, "allow-self-registration", cfg.AllowSelfRegistration, "Allow public user self-registration at /auth/register")
	fs.BoolVar(&cfg.WorkspaceShellEnabled, "workspace-shell", cfg.WorkspaceShellEnabled, "Inject unobtrusive cloud workspace shell into workspace HTML pages")
	fs.BoolVar(&cfg.AllowUserLogs, "allow-user-logs", cfg.AllowUserLogs, "Allow end users to inspect their own redacted instance logs")
	fs.StringVar(&cfg.PreviewBaseDomain, "preview-base-domain", cfg.PreviewBaseDomain, "Optional wildcard DNS base domain for isolated app port preview subdomains (e.g. preview.example.com)")
	fs.BoolVar(&cfg.PreviewPathFallbackEnabled, "preview-path-fallback", cfg.PreviewPathFallbackEnabled, "Allow same-origin /u/<tenant>/p/[pi/]<port>/ path-prefix preview fallback when no wildcard preview domain is configured")
	fs.BoolVar(&cfg.PreviewSharingEnabled, "preview-sharing", cfg.PreviewSharingEnabled, "Allow tenants to mint revocable time-limited external preview share links")
	fs.StringVar(&cfg.AdminUsername, "admin-username", cfg.AdminUsername, "Administrator username for /admin/login")
	fs.StringVar(&cfg.AdminPassword, "admin-password", cfg.AdminPassword, "Administrator password for /admin/login")
	fs.StringVar(&cfg.AdminToken, "admin-token", cfg.AdminToken, "Optional bearer token for headless admin API automation")
	fs.Func("trusted-proxies", "Comma-separated CIDR/IP list of trusted reverse proxies for client IP extraction", func(v string) error {
		var out []string
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		cfg.TrustedProxies = out
		return nil
	})
	fs.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "Log verbosity level: debug, info, warn, or error")
	fs.StringVar(&cfg.OIDCAudience, "oidc-audience", cfg.OIDCAudience, "Optional expected OIDC JWT audience (aud) claim")
	fs.BoolVar(&cfg.LLMProxyAllowAllPaths, "llm-proxy-allow-all-paths", cfg.LLMProxyAllowAllPaths, "Allow arbitrary upstream LLM paths instead of the strict inference endpoint allowlist")
	return fs.Parse(args)
}

func initDriver(cfg config.Config) (runtime.RuntimeDriver, *cubesandbox.Driver, error) {
	switch cfg.Driver {
	case "podman":
		return runtime.NewPodmanDriver(runtime.PodmanConfig{
			Binary:           cfg.PodmanBinary,
			Image:            cfg.ContainerImage,
			PiImage:          cfg.PiContainerImage,
			NodeID:           cfg.NodeID,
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
		portalHandler.SetMaxWorkspaceUploadBytes(newCfg.MaxWorkspaceUploadBytes)
		portalHandler.SetAllowUserLogs(newCfg.AllowUserLogs)
		authenticator.UpdateDynamicAuth(newCfg.AllowSelfRegistration, newCfg.SessionTTL, newCfg.RememberSessionTTL, newCfg.OIDCIssuer, newCfg.OIDCJWKSURL)
		authenticator.UpdateOIDCAudience(newCfg.OIDCAudience)
		authenticator.UpdateWorkspaceSettings(manager.PiAvailable(), newCfg.DefaultWorkspace)
		llmProxy.SetAllowAllPaths(newCfg.LLMProxyAllowAllPaths)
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
	mux.HandleFunc("GET /preview/open", proxy.ServePreviewOpen)
	mux.HandleFunc("/u/", proxy.ServeTenant)
	mux.HandleFunc("GET /r/{tenant}/_status", proxy.ServeRoamGuestStatus)
	mux.HandleFunc("/r/", proxy.ServeRoamCollaborateEntry)
	mux.HandleFunc("GET /w/dsh", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("GET /w/pi-web", proxy.ServeWorkspaceSwitch)
	mux.HandleFunc("GET /w/pi-roam", proxy.ServeWorkspaceSwitch)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if match, ok := proxy.MatchPreviewSubdomain(r.Host); ok {
			proxy.ServePreviewSubdomain(w, r, match)
			return
		}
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
		"/files",
		"/preview",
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
	llmLn, err := net.Listen("tcp", cfg.LLMProxyListenAddr)
	if err != nil {
		logger.Error("LLM proxy listener bind failed", "addr", cfg.LLMProxyListenAddr, "error", err)
		return fmt.Errorf("llm proxy listen: %w", err)
	}
	publicLn, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		_ = llmLn.Close()
		logger.Error("public gateway listener bind failed", "addr", cfg.ListenAddr, "error", err)
		return fmt.Errorf("public gateway listen: %w", err)
	}
	return serveListenersAndShutdown(rootCtx, stopSignals, cfg, driverName, publicLn, llmLn, mux, llmProxy, manager, logger)
}

func serveListenersAndShutdown(
	rootCtx context.Context,
	stopSignals context.CancelFunc,
	cfg config.Config,
	driverName string,
	publicLn net.Listener,
	llmLn net.Listener,
	mux http.Handler,
	llmProxy http.Handler,
	manager *orchestrator.Manager,
	logger *slog.Logger,
) error {
	baseCtx := func(net.Listener) context.Context { return rootCtx }
	publicSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       baseCtx,
	}
	llmSrv := &http.Server{
		Addr:              cfg.LLMProxyListenAddr,
		Handler:           llmProxy,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       baseCtx,
	}

	errCh := make(chan error, 2)
	go func() {
		logger.Info("dsh-cloud LLM egress proxy listening", "addr", llmLn.Addr().String(), "upstream", cfg.UpstreamLLMBaseURL)
		if err := llmSrv.Serve(llmLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("LLM proxy server failed", "error", err)
			errCh <- fmt.Errorf("llm proxy server: %w", err)
			stopSignals()
		}
	}()

	go func() {
		logger.Info("dsh-cloud gateway listening", "addr", publicLn.Addr().String(), "publicUrl", cfg.PublicBaseURL, "driver", driverName, "dataDir", cfg.DataDir)
		if err := publicSrv.Serve(publicLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("public gateway server failed", "error", err)
			errCh <- fmt.Errorf("public gateway server: %w", err)
			stopSignals()
		}
	}()

	<-rootCtx.Done()
	// Release signal interception immediately so a second SIGINT/SIGTERM can force-exit if shutdown hangs.
	stopSignals()
	logger.Info("shutting down harness-cloud...")

	// Stop accepting new public gateway requests first, then gracefully stop tenant instances
	// with a dedicated budget, and finally shut down the internal LLM egress proxy.
	pubCtx, pubCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := publicSrv.Shutdown(pubCtx); err != nil {
		logger.Warn("public gateway shutdown error", "error", err)
	}
	pubCancel()

	mgrCtx, mgrCancel := context.WithTimeout(context.Background(), 15*time.Second)
	manager.Shutdown(mgrCtx)
	mgrCancel()

	llmCtx, llmCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := llmSrv.Shutdown(llmCtx); err != nil {
		logger.Warn("LLM proxy shutdown error", "error", err)
	}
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
