package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/config"
	"github.com/zxrneu/harness-cloud/internal/llmproxy"
	"github.com/zxrneu/harness-cloud/internal/runtime/cubesandbox"
	"github.com/zxrneu/harness-cloud/internal/sandboxbroker"
	"github.com/zxrneu/harness-cloud/internal/store"
)

func initArtifactStore(cfg config.Config, st *store.Store) (*artifactstore.Store, error) {
	return artifactstore.New(artifactstore.Options{
		DataDir:               cfg.DataDir,
		Store:                 st,
		DefaultDiskQuotaBytes: cfg.DefaultDiskQuotaBytes,
	})
}

func initSandboxBroker(
	ctx context.Context,
	cfg config.Config,
	st *store.Store,
	artStore *artifactstore.Store,
	llmProxy *llmproxy.Proxy,
	logger *slog.Logger,
) (*sandboxbroker.Broker, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.SandboxMode))
	if mode == "" || mode == "off" {
		return nil, nil
	}

	hmacSecret := strings.TrimSpace(cfg.MultiTenantHMACSecret)
	if hmacSecret == "" {
		hmacSecret = cfg.AuthSigningSecret
	}
	if llmProxy != nil && hmacSecret != "" {
		llmProxy.SetHMACSecret(hmacSecret)
	}

	var backend sandboxbroker.SandboxBackend
	var err error
	switch strings.ToLower(strings.TrimSpace(cfg.SandboxBackend)) {
	case "", "local":
		backend, err = sandboxbroker.NewLocalProcessSandboxBackend(sandboxbroker.LocalBackendConfig{
			DataDir:        cfg.DataDir,
			NodeID:         cfg.NodeID,
			SkillsDir:      cfg.SandboxSkillsDir,
			PluginStoreDir: cfg.SandboxPluginStoreDir,
		})
	case "podman", "docker":
		backend, err = sandboxbroker.NewContainerSandboxBackend(sandboxbroker.ContainerBackendConfig{
			Binary:         cfg.PodmanBinary,
			Image:          cfg.SandboxImage,
			DataDir:        cfg.DataDir,
			HostDataDir:    cfg.HostDataDir,
			NodeID:         cfg.NodeID,
			SkillsDir:      cfg.SandboxSkillsDir,
			PluginStoreDir: cfg.SandboxPluginStoreDir,
		})
	case "cubesandbox":
		tplID := strings.TrimSpace(cfg.SandboxCubeTemplateID)
		if tplID == "" {
			tplID = cfg.CubeSandboxTemplateID
		}
		apiClient, cErr := cubesandbox.NewAPIClient(cfg.CubeSandboxAPIURL, cfg.CubeSandboxAPIKey, nil)
		if cErr != nil {
			return nil, fmt.Errorf("sandboxbroker cubesandbox api client: %w", cErr)
		}
		envdClient, eErr := cubesandbox.NewEnvdClient(cfg.CubeSandboxProxyURL, cfg.CubeSandboxDomain, nil)
		if eErr != nil {
			return nil, fmt.Errorf("sandboxbroker cubesandbox envd client: %w", eErr)
		}
		backend, err = sandboxbroker.NewCubeSandboxBackend(sandboxbroker.CubeBackendConfig{
			API:        apiClient,
			Envd:       envdClient,
			TemplateID: tplID,
			Domain:     cfg.CubeSandboxDomain,
			NodeID:     cfg.NodeID,
			HardTTL:    cfg.CubeSandboxTimeout,
		})
	default:
		return nil, fmt.Errorf("unsupported --sandbox-backend %q (expected local, podman, or cubesandbox)", cfg.SandboxBackend)
	}
	if err != nil {
		return nil, err
	}

	brokerAuth := sandboxbroker.NewBrokerAuthenticator(hmacSecret)
	broker, err := sandboxbroker.NewBroker(sandboxbroker.BrokerOptions{
		Config: sandboxbroker.BrokerConfig{
			DataDir:             cfg.DataDir,
			NodeID:              cfg.NodeID,
			WarmPoolSize:        cfg.SandboxWarmPoolSize,
			HotWindow:           cfg.SandboxHotWindow,
			DestroyTTL:          cfg.SandboxDestroyTTL,
			MaxRunningSandboxes: cfg.SandboxMaxRunning,
			MaxPerTenant:        cfg.SandboxMaxPerTenant,
			SkillsDir:           cfg.SandboxSkillsDir,
			PluginStoreDir:      cfg.SandboxPluginStoreDir,
			EgressProxyBaseURL:  "http://" + cfg.LLMProxyListenAddr,
		},
		Backend:       backend,
		Store:         st,
		Artifacts:     artStore,
		EgressTokens:  llmProxy,
		Authenticator: brokerAuth,
	})
	if err != nil {
		return nil, err
	}
	if err := broker.Reconcile(ctx); err != nil {
		logger.Warn("sandboxbroker startup reconcile warning", "error", err)
	}
	logger.Info("sandboxbroker initialized", "mode", cfg.SandboxMode, "backend", cfg.SandboxBackend, "warmPool", cfg.SandboxWarmPoolSize, "hotWindow", cfg.SandboxHotWindow)
	return broker, nil
}

// buildInternalHandler multiplexes /internal/sandbox/v1/* (SandboxBroker) alongside
// /internal/llm/* and /internal/egress/* (Egress Credential Proxy) on the internal :18091 listener.
func buildInternalHandler(llmProxy http.Handler, broker *sandboxbroker.Broker) http.Handler {
	if broker == nil {
		return llmProxy
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/internal/sandbox/v1/") {
			broker.ServeHTTP(w, r)
			return
		}
		llmProxy.ServeHTTP(w, r)
	})
}
