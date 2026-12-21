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
	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

func main() {
	cfg := config.Default()
	flag.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "Public gateway HTTP listen address")
	flag.StringVar(&cfg.LLMProxyListenAddr, "llm-proxy-listen", cfg.LLMProxyListenAddr, "Internal host LLM proxy listen address")
	flag.StringVar(&cfg.PublicBaseURL, "public-url", cfg.PublicBaseURL, "Public origin URL advertised to browsers and DSH instances")
	flag.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Persistent directory for SQLite control-plane DB and tenant /home/dsh volumes")
	flag.StringVar(&cfg.Driver, "driver", cfg.Driver, "Runtime driver: podman, firecracker, or local")
	flag.StringVar(&cfg.ContainerImage, "image", cfg.ContainerImage, "OCI container image running standard dsh --profile web")
	flag.StringVar(&cfg.CloudRoot, "cloud-root", cfg.CloudRoot, "Standalone dsh-cloud root containing images/ and guest-plugin/")
	flag.StringVar(&cfg.DevRepoMount, "dev-repo-mount", cfg.DevRepoMount, "Optional read-only host deepseek-harness repository mount for local development")
	flag.DurationVar(&cfg.IdleTimeout, "idle-timeout", cfg.IdleTimeout, "Idle duration before scale-to-zero")
	flag.BoolVar(&cfg.AllowDevLogin, "allow-dev-login", cfg.AllowDevLogin, "Enable /auth/login?user=<tenant> local sign-in flow")
	flag.StringVar(&cfg.AdminUsername, "admin-username", cfg.AdminUsername, "Administrator username for /admin/login")
	flag.StringVar(&cfg.AdminPassword, "admin-password", cfg.AdminPassword, "Administrator password for /admin/login")
	flag.StringVar(&cfg.AdminToken, "admin-token", cfg.AdminToken, "Optional bearer token for headless admin API automation")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	if cfg.AllowDevLogin {
		logger.Warn("dev login is enabled (/auth/login?user=<tenant>); disable with --allow-dev-login=false in production")
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "dsh-cloud.sqlite"))
	if err != nil {
		logger.Error("failed to open sqlite store", "error", err)
		os.Exit(1)
	}
	defer st.Close()

	llmProxy, err := llmproxy.New(cfg.UpstreamLLMBaseURL, cfg.MasterDeepSeekAPIKey, st)
	if err != nil {
		logger.Error("failed to initialize LLM egress proxy", "error", err)
		os.Exit(1)
	}

	if err := llmProxy.ReloadProviders(context.Background()); err != nil {
		logger.Warn("failed to preload managed LLM providers", "error", err)
	}

	var driver runtime.RuntimeDriver
	switch cfg.Driver {
	case "podman":
		driver = runtime.NewPodmanDriver(runtime.PodmanConfig{
			Binary:       cfg.PodmanBinary,
			Image:        cfg.ContainerImage,
			DataDir:      cfg.DataDir,
			DevRepoMount: cfg.DevRepoMount,
		})
	case "firecracker":
		driver = runtime.NewFirecrackerDriver(runtime.FirecrackerConfig{
			DataDir:             cfg.DataDir,
			KernelImagePath:     cfg.FirecrackerKernelPath,
			RootfsImagePath:     cfg.FirecrackerRootfsPath,
			JailerBinary:        cfg.FirecrackerJailerPath,
			EnableSnapshotState: cfg.FirecrackerEnableSnap,
		})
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
		driver = runtime.NewLocalProcessDriver(runtime.LocalConfig{
			DataDir:   cfg.DataDir,
			RepoRoot:  repoRoot,
			CloudRoot: cloudRoot,
		})
	}

	manager := orchestrator.NewManager(cfg, st, driver, llmProxy, logger)
	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	if err := manager.ReconcileOnStartup(rootCtx); err != nil {
		logger.Error("startup reconciliation failed", "error", err)
		os.Exit(1)
	}
	manager.StartBackgroundLoops(rootCtx)

	authenticator := auth.New(auth.Options{
		SigningSecret: cfg.AuthSigningSecret,
		AdminUsername: cfg.AdminUsername,
		AdminPassword: cfg.AdminPassword,
		AdminToken:    cfg.AdminToken,
		OIDCIssuer:    cfg.OIDCIssuer,
		OIDCJWKSURL:   cfg.OIDCJWKSURL,
		SecureCookie:  cfg.IsPublicHTTPS(),
		AllowDevLogin: cfg.AllowDevLogin,
	})

	proxy := gateway.NewProxy(authenticator, manager, cfg.IsPublicHTTPS(), cfg.WakeHoldTimeout)
	portalHandler := portal.NewHandler(authenticator, manager, cfg.MaxImportArchiveBytes)
	adminHandler := admin.NewHandler(authenticator, st, llmProxy, manager)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/auth/login", authenticator.HandleDevLogin)
	mux.HandleFunc("/auth/logout", authenticator.HandleLogout)
	adminHandler.Register(mux)
	portalHandler.Register(mux)
	mux.HandleFunc("/u/", proxy.ServeTenant)
	mux.HandleFunc("/", proxy.ServeRoot)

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
		logger.Info("dsh-cloud LLM egress proxy listening", "addr", cfg.LLMProxyListenAddr, "upstream", cfg.UpstreamLLMBaseURL)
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

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = publicSrv.Shutdown(shutdownCtx)
	_ = llmSrv.Shutdown(shutdownCtx)
	manager.Shutdown(shutdownCtx)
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
