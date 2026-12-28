# Harness Cloud (`harness-cloud`) — Lightweight Multi-Agent Cloud Orchestrator

English | [中文](README.zh.md)

## Summary

`harness-cloud` (formerly `dsh-cloud`) is a single-binary Go control plane, reverse proxy gateway, and host-side LLM egress proxy that runs multiple Coding Agent Harnesses on demand inside per-tenant isolated runtimes:

- **DeepSeek Harness (`dsh`)**: Runs unmodified standard `dsh --profile web` mounted under `/u/<tenant>/`, with a dedicated persistent `/home/harness` volume (`.dsh/`) and shared `/workspace` project root.
- **Pi Agent (`pi`)**: Preinstalls `@earendil-works/pi-coding-agent` (`pi` CLI), `@agegr/pi-web` (`/w/pi-web`), and official **Pi Roam** (`/w/pi-roam` with seamless owner SSO) inside an isolated per-tenant `pi-home` volume (`/home/harness` containing `.pi/agent` + `.config/pi`) while sharing the tenant's `/workspace` directory and quotas alongside DSH.

Supported execution backends:
- **Phase 1 — Podman / Docker (`--driver podman`)**: Rootless per-tenant containers supporting both DSH and Pi Agent with cgroup limits, pasta network isolation, and inner sandboxing.
- **Phase 2 — Firecracker MicroVM (`--driver firecracker`)**: Linux KVM MicroVMs with read-only `ext4` rootfs, per-tenant sparse `ext4` `/home/harness` and optional `/workspace`, `virtio-vsock` ingress, and `nftables` TAP egress isolation (`bwrap` + `Landlock`).
- **CubeSandbox MicroVM (`--driver cubesandbox`)**: Direct E2B-compatible CubeAPI + CubeProxy/`envd` remote KVM MicroVM management (see [`docs/cubesandbox-driver.zh.md`](docs/cubesandbox-driver.zh.md)).
- **Local Development (`--driver local`)**: Per-tenant isolated host Node.js child processes for fast DSH iteration on macOS or Linux without container builds.

> **Backward compatibility**: All `HARNESS_CLOUD_*` environment variables automatically fall back to legacy `DSH_CLOUD_*` values; upgraded hosts automatically reuse existing `~/.dsh-cloud-data`, `dsh-cloud.sqlite`, and active session cookies with zero downtime.

## Architecture

- **Per-tenant, per-agent isolation with shared workspaces**: Each tenant owns isolated engine homes (`home/` for DSH, `pi-home/` for Pi Agent, each mounted at `/home/harness`) plus a shared `workspaces/` volume mounted at `/workspace` (default cwd `/workspace/default`), with independent on-demand containers and unified tenant disk and LLM token quotas.
- **Single-domain multi-workspace gateway**: Serves DSH under `/u/<tenant>/` and Pi Web / Pi Roam at root `/` via `/w/pi-web` and `/w/pi-roam` (deterministic subpath routing, Pi Roam automatic owner SSO, PWA Service Worker neutralization, bidirectional WebSocket tunneling, singleflight cold-start coalescing, and a waking screen).
- **Unified authentication and private upstream secret**: Verifies HS256 gateway session cookies or RS256 OIDC JWTs (via JWKS), rejects cross-tenant access with `403`, strips spoofed `x-dsh-cloud-*` headers, and injects a per-boot 256-bit secret verified in constant time by [`@deepseek-ai/dsh-cloud-guest`](guest-plugin/README.md) (DSH) and [`pi-guest-shim`](pi-guest-shim/server.mjs) (Pi).
- **Host LLM egress proxy & Admin LLM Catalog**: Issues per-boot `dsh_vt_*` virtual tokens per `(tenant, agentType)`. Supports legacy single-upstream fallback (`DEEPSEEK_API_KEY` + `HARNESS_CLOUD_UPSTREAM_LLM_URL`) and centrally managed multi-provider catalogs in `/admin` (rendered into `cloud-llm.patch.yml` for DSH and `models.json` with `$DEEPSEEK_API_KEY` interpolation for Pi, while preserving user BYOK providers).
- **Scale-to-zero and schedule wake**: Reaps idle instances only when both gateway traffic is idle and `/_dsh_cloud/status` reports `activeTasks: false`, persists `nextScheduledAt` in SQLite, and wakes stopped instances ahead of due schedules.
- **Workspace portability**: Supports quiesced `.tar.gz` export/import for both `$DSH_HOME` (`/cloud-api/v1/me/dsh-home/export|import`) and Pi `.pi` (`/cloud-api/v1/me/pi-home/export|import`).

## Repository Layout

```text
.
├── cmd/harness-cloud/      # CLI entrypoint and HTTP server wiring
├── internal/
│   ├── admin/              # /admin web console (TypeScript frontend/src/ -> go:embed assets/) & instances*/config*/llm/* APIs
│   ├── auth/               # HS256 session cookies, RS256 OIDC JWKS, default workspace preference, dedicated admin auth
│   ├── config/             # CLI flags, HARNESS_CLOUD_* (legacy DSH_CLOUD_* fallback) env vars, runtime-config.json store
│   ├── gateway/            # /u/<tenant>/, /w/{workspace}, root Pi routing, WS tunnel, workspace shell, waking screen
│   ├── llmproxy/           # Host-side multi-agent virtual-token LLM egress proxy and shared tenant token accounting
│   ├── orchestrator/       # Multi-agent lifecycle manager, singleflight boot, idle reaper, schedule wake, DSH/Pi LLM renderers
│   ├── portal/             # /account workbench, /cloud-api/v1/me/* lifecycle and .dsh / .pi export/import
│   ├── runtime/            # RuntimeDriver / MultiAgentDriver interface: podman, firecracker, cubesandbox, local
│   └── store/              # SQLite WAL persistence (tenants, composite-PK instances, users, llm_providers)
├── guest-plugin/           # @deepseek-ai/dsh-cloud-guest Cordis plugin (auth + /_dsh_cloud/status)
├── pi-guest-shim/          # Pi Agent in-container shim (:3080 auth, lazy pi-web/pi-roam, Roam SSO, models.json merger)
├── images/                 # DSH Containerfile, Pi Containerfile.pi, control-plane Containerfile.cloud, entrypoints
├── deploy/                 # Compose deployment templates (podman-socket / docker-socket) & .env.example
├── third_party/
│   └── deepseek-harness/   # Git submodule: unmodified standard deepseek-harness runtime
└── docs/                   # Architecture design notes
```

## Quick Start

### Initialize the `deepseek-harness` Submodule

This repository manages unmodified `deepseek-harness` as a Git submodule at `third_party/deepseek-harness`. After cloning, initialize the submodule and build its artifacts:

```sh
git submodule update --init --recursive
cd third_party/deepseek-harness && pnpm install && pnpm run build
cd ../..
```

### Option A: Local Process Mode (Fastest for DSH Development)

Run `harness-cloud` directly against the `third_party/deepseek-harness` submodule without building a container image (the `local` driver auto-detects `third_party/deepseek-harness`, and can still be overridden with `--dev-repo-mount`):

```sh
go run ./cmd/harness-cloud \
  --driver local \
  --listen 127.0.0.1:8090 \
  --data-dir /tmp/harness-cloud-data
```

### Option B: Podman / Docker Mode (Recommended — Full DSH + Pi Agent Support)

```sh
# 1. Build the shared DSH guest OCI image (make sure `pnpm run build` has run in third_party/deepseek-harness)
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/harness-cloud-dsh:latest \
  third_party/deepseek-harness

# 2. Build the Pi Agent guest OCI image (preinstalls pi CLI, @agegr/pi-web, and official Pi Roam)
podman build \
  -f images/Containerfile.pi \
  -t localhost/harness-cloud-pi:latest \
  .

# 3. Launch harness-cloud with both DSH and Pi Agent enabled
go run ./cmd/harness-cloud \
  --driver podman \
  --listen 127.0.0.1:8090 \
  --data-dir ~/.harness-cloud-data \
  --image localhost/harness-cloud-dsh:latest \
  --pi-image localhost/harness-cloud-pi:latest \
  --enable-pi
```

> **macOS note**: `podman machine` only shares host paths under `/Users` by default (not `/tmp`), so keep `--data-dir` under `$HOME` (e.g. the default `~/.harness-cloud-data`).

### Option C: Containerized Control Plane (Host Socket / Sibling Containers, Unprivileged)

The `harness-cloud` control plane itself can run as a minimal (~50 MB) OCI image bundling `podman-remote` and `docker-cli`, mounting the host `podman.sock` or `docker.sock` without `--privileged` or nested container storage:

```sh
# 1. Build the control-plane OCI image
podman build -f images/Containerfile.cloud -t localhost/harness-cloud:latest .

# 2. Linux Rootless Podman (recommended: preserves pasta zero-shared-bridge isolation)
systemctl --user enable --now podman.socket
mkdir -p "$HOME/.harness-cloud-data"
podman run -d --name harness-cloud --network=host --userns=keep-id --security-opt label=disable \
  -v "/run/user/$(id -u)/podman/podman.sock:/run/podman/podman.sock" \
  -v "$HOME/.harness-cloud-data:/data" \
  -e HARNESS_CLOUD_HOST_DATA_DIR="$HOME/.harness-cloud-data" \
  -e HARNESS_CLOUD_IMAGE=localhost/harness-cloud-dsh:latest \
  -e HARNESS_CLOUD_PI_IMAGE=localhost/harness-cloud-pi:latest \
  localhost/harness-cloud:latest
```

See [`deploy/compose.yaml`](deploy/compose.yaml) and [`docs/container-deployment.zh.md`](docs/container-deployment.zh.md) for Docker Compose, macOS Docker Desktop / Podman Machine, and security boundary details.

### First Sign-In & Admin Console

- **Tenant workspaces**: Open `http://127.0.0.1:8090/auth/register` to register a user account and pick a default workspace (DeepSeek Harness / Pi Web / Pi Roam). Switch engines anytime via `/w/dsh`, `/w/pi-web`, `/w/pi-roam`, or the floating workspace drawer, and manage lifecycle, `.dsh` / `.pi` backups, and sessions at `/account`.
- **Admin console**: Open `http://127.0.0.1:8090/admin` and sign in with the configured `--admin-username` / `--admin-password` (or `HARNESS_CLOUD_ADMIN_TOKEN`) to access **Instance Management**, **User Management**, **Dynamic Config Center**, **Unified LLM Catalog**, and **Read-Only Node Overview** (with Dark / Light / System theme switching).

## Admin Console: Instance Management, Dynamic Config & Unified LLM

### Instance Management (`/admin#instances`)

Administrators can monitor and operate all tenant instances directly from `/admin` (default view) or `/cloud-api/v1/admin/instances*`:

- **Fleet overview & live telemetry**: Displays total/running/stopped/transitioning counts, active-task summary, cumulative LLM token usage, and a responsive filterable/searchable table with visibility-aware 5-second auto-polling (pausable). Running instances are probed with bounded concurrency (`/_dsh_cloud/status`) to surface granular `runningAgents`, `queuedAgents`, `activeJobs`, and `runningTerminals`.
- **Single-instance lifecycle**: Start, stop, or restart individual tenants. Stopping or restarting an instance with active tasks returns `409 Conflict` and prompts for explicit `force=1` confirmation.
- **Tenant provisioning & live quotas**: Pre-create tenants with optional custom LLM token/disk quotas and an optional "start immediately" flag; update per-tenant `llmTokenQuota` / `diskQuotaBytes` or reset `llmTokensUsed` (token quota edits and resets take immediate effect in `llmproxy`).
- **On-demand disk usage & logs**: Inspect tenant volume usage on demand (`GET .../disk-usage`) and view recent stdout/stderr logs (`GET .../logs?tail=200`) via `podman logs` (`--driver podman`) or the bounded in-memory ring buffer (`--driver local`; Firecracker Phase 1 reports unsupported gracefully).
- **Dual-mode tenant deletion**: Stops/quiesces the instance and deletes SQLite control-plane records plus `runtime-secrets/<tenant>`. Host tenant volumes are preserved by default; deleting the host volume requires explicit opt-in (`deleteVolume=true`) and exact `confirmTenantId` confirmation, strictly confined to `<data-dir>/tenants/<tenant>`.

### Dynamic Runtime Configuration (`runtime-config.json`)

Administrators can hot-reload control-plane settings at runtime via `/admin` (Dynamic Config Center) or `/cloud-api/v1/admin/config*` without restarting `harness-cloud`:

- **Override model & precedence**: Startup CLI flags and environment variables form the immutable baseline. UI edits are persisted atomically to `<data-dir>/runtime-config.json` (`0600`, storing only overridden fields and surviving restarts) with precedence: `runtime-config.json` > CLI flags > environment variables > built-in defaults.
- **33 hot-reloadable settings & effective timing**:
  - **Immediate**: `idleTimeout`, `idleCheckInterval` (resets reaper ticker), `scheduleWakeLead` (resets schedule-wake ticker), `scheduleMinAwake`, `wakeHoldTimeout`, `maxRunningInstances`, `maxImportArchiveBytes`, `piEnabled`, `piRoamSharingEnabled` (default `false`), `llmProxyAllowAllPaths` (default `false`), `allowSelfRegistration`, `workspaceShellEnabled` (controls workspace Shadow DOM shell injection), `allowUserLogs` (controls tenant self-service redacted logs), `sessionTtl`, `rememberSessionTtl`, `oidcIssuer`, `oidcJwksUrl` (invalidates cached JWKS), `oidcAudience`, `upstreamLlmBaseUrl`, and `masterDeepSeekApiKey` (stored host-only, always redacted in API responses, protected against cross-origin exfiltration).
  - **Next boot / stop**: `bootTimeout`, `stopGracePeriod`, `defaultCpuMilli`, `defaultMemoryBytes`, `nodeMaxOldSpacePercent`, `outboundHttpProxy`, `containerImage` (Podman), `piContainerImage` (Podman), and `llmProxyContainerHost`. When container-level settings change while instances are running, the console prompts to rolling-refresh running instances.
  - **New tenants**: `defaultDiskQuotaBytes`, `defaultLlmTokenQuota`, `defaultWorkspace`, and `cubeSandboxTemplateId` (applied to newly created tenants without mutating existing tenant quotas).
- **Host editing & reset**: Operators may edit `<data-dir>/runtime-config.json` directly on the host and trigger **Reload from disk** (`POST /cloud-api/v1/admin/config/reload`) to validate and apply live (invalid JSON is rejected without disturbing live state), or reset individual/all fields back to startup defaults (`POST /cloud-api/v1/admin/config/reset`).
- **Node & static overview**: Startup-only parameters (listen addresses, public URL, driver, data directory, Firecracker paths, and boolean secret-presence indicators) are shown read-only under **Node Overview**.

### Unified LLM Catalog

Administrators manage shared LLM providers via `/admin#llm` or the `/cloud-api/v1/admin/llm/*` REST API:

- **Supported protocols**: `openai-completions`, `openai-responses`, `anthropic-messages`, `google-generative-ai`.
- **Host-side key isolation & inference endpoint allowlist**: Real upstream API keys are stored only in SQLite on the host and redacted in API responses (`apiKeyPreview`). Tenant instances receive a generated Cordis overlay (`cloud-llm.patch.yml`) / Pi `models.json` pointing each enabled provider's `baseURL` to the host LLM proxy (`/internal/llm/p/<providerId>`) with the per-boot `dsh_vt_*` virtual token. By default, `llmproxy` restricts forwarding to standard inference endpoints (disable with `HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS=true` if custom upstream paths are required) and fails closed if tenant quota records are unavailable.
- **Model capabilities**: Each model entry supports `id`, `name`, `contextWindow`, `maxTokens`, `input` (`text`, `image`), and `reasoningEfforts` (`off`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`).
- **Live updates**: Saving or deleting a provider reloads the host LLM proxy immediately. Calling `POST /cloud-api/v1/admin/llm/refresh-instances` (or clicking **Apply to Running Instances** in `/admin`) restarts running tenant instances so they pick up updated model catalogs; pass `?force=1` to interrupt active tasks.

## Configuration

All settings can be configured via environment variables; common options also accept CLI flags (flags override environment variables). The 33 dynamic settings listed above can additionally be overridden and hot-reloaded at runtime via `/admin` or `<data-dir>/runtime-config.json`.

### Server, Driver & Storage

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| `--listen` | `HARNESS_CLOUD_LISTEN` | `127.0.0.1:8090` | Public gateway HTTP listen address (all `HARNESS_CLOUD_*` env vars also accept legacy `DSH_CLOUD_*` fallbacks) |
| `--llm-proxy-listen` | `HARNESS_CLOUD_LLM_PROXY_LISTEN` | `127.0.0.1:18091` | Internal host LLM egress proxy listen address |
| — | `HARNESS_CLOUD_LLM_PROXY_CONTAINER_HOST` | `host.containers.internal` | Hostname used by containers to reach the host LLM proxy |
| `--public-url` | `HARNESS_CLOUD_PUBLIC_URL` | `http://127.0.0.1:8090` | Public origin URL advertised to browsers, DSH `--trusted-host`, and Pi `PI_WEB_ALLOWED_HOSTS` / `--public-host` |
| `--trusted-proxies` | `HARNESS_CLOUD_TRUSTED_PROXIES` | `""` | Comma-separated CIDR/IP list of trusted reverse proxies (Nginx/Caddy/Traefik) for real client IP extraction & rate limiting |
| `--log-level` | `HARNESS_CLOUD_LOG_LEVEL` | `info` | Structured log verbosity (`debug`, `info`, `warn`, `error`) |
| `--data-dir` | `HARNESS_CLOUD_DATA_DIR` | `~/.harness-cloud-data` | Persistent directory for `harness-cloud.sqlite` and tenant volumes (auto-reuses `~/.dsh-cloud-data` if present) |
| `--host-data-dir` | `HARNESS_CLOUD_HOST_DATA_DIR` | `""` | Absolute host path mapped to `--data-dir` when running `harness-cloud` inside a container via host socket |
| `--container-network` | `HARNESS_CLOUD_CONTAINER_NETWORK` | `""` | Optional shared container network for sibling containers (skips loopback `-p`, dials `<containerName>:3080`) |
| — | `HARNESS_CLOUD_NODE_ID` | `node-local-1` | Logical node identifier recorded in SQLite and container labels |
| `--driver` | `HARNESS_CLOUD_DRIVER` | `podman` | Runtime driver: `podman`, `firecracker`, `cubesandbox`, or `local` |
| — | `HARNESS_CLOUD_PODMAN_BIN` | `podman` | Path or name of the Podman/Docker CLI binary |
| `--image` | `HARNESS_CLOUD_IMAGE` | `localhost/harness-cloud-dsh:latest` | OCI container image running standard `dsh --profile web` |
| `--enable-pi` | `HARNESS_CLOUD_PI_ENABLED` | `true` | Enable Pi Agent (`Pi Web` + `Pi Roam`) workspaces (hot-toggleable in `/admin`) |
| `--pi-roam-sharing` | `HARNESS_CLOUD_PI_ROAM_SHARING_ENABLED` | `false` | Opt-in single-domain Pi Roam invite collaboration via `/r/<tenant>/*` (defaults `false` globally and per-user; first visit requires explicit same-origin `POST` confirmation) |
| `--pi-image` | `HARNESS_CLOUD_PI_IMAGE` | `localhost/harness-cloud-pi:latest` | OCI container image running Pi Agent (`@earendil-works/pi-coding-agent`, `@agegr/pi-web`, Pi Roam with per-tenant Owner identity sync & readable `<tenant>-pi` hostname) |
| `--default-workspace` | `HARNESS_CLOUD_DEFAULT_WORKSPACE` | `dsh` | Default workspace for new users (`dsh`, `pi-web`, or `pi-roam`; Pi options require `--driver podman`) |
| `--cloud-root` | `HARNESS_CLOUD_ROOT` | current working dir | Standalone `harness-cloud` root containing `images/` and `guest-plugin/` |
| `--dev-repo-mount` | `HARNESS_CLOUD_DEV_REPO_MOUNT` | `""` | Optional host `deepseek-harness` repo path (`local` driver defaults to the `third_party/deepseek-harness` submodule; also mounts read-only in `podman`) |

### Authentication & Admin

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| — | `HARNESS_CLOUD_AUTH_SECRET` | ephemeral random (warned) | HS256 signing secret for session/admin cookies and Bearer JWTs (set a fixed 32+ byte secret in production) |
| `--allow-self-registration` | `HARNESS_CLOUD_ALLOW_SELF_REGISTRATION` | `true` | Allow public user self-registration at `/auth/register` (hot-toggleable in `/admin`) |
| `--workspace-shell` | `HARNESS_CLOUD_WORKSPACE_SHELL_ENABLED` | `true` | Inject unobtrusive Shadow DOM cloud workspace shell into workspace HTML (hot-toggleable in `/admin`) |
| `--allow-user-logs` | `HARNESS_CLOUD_ALLOW_USER_LOGS` | `true` | Allow end users to view their own redacted instance logs (hot-toggleable in `/admin`) |
| — | `HARNESS_CLOUD_SESSION_TTL` | `24h` | Standard stateful user session lifetime (sliding renewal at half-TTL) |
| — | `HARNESS_CLOUD_REMEMBER_SESSION_TTL` | `168h` | "Remember me" stateful user session lifetime (must be `>= sessionTtl`) |
| — | `HARNESS_CLOUD_OIDC_ISSUER` | `""` | Expected `iss` claim for RS256 OIDC JWT validation |
| — | `HARNESS_CLOUD_OIDC_JWKS_URL` | `""` | JWKS endpoint URL for verifying RS256 OIDC JWTs |
| `--oidc-audience` | `HARNESS_CLOUD_OIDC_AUDIENCE` | `""` | Optional expected `aud` claim for RS256 OIDC JWT validation |
| `--admin-username` | `HARNESS_CLOUD_ADMIN_USERNAME` | `admin` | Administrator username for `/admin/login` |
| `--admin-password` | `HARNESS_CLOUD_ADMIN_PASSWORD` | `""` | Administrator password for `/admin/login` (password login disabled if unset) |
| `--admin-token` | `HARNESS_CLOUD_ADMIN_TOKEN` | `""` | Optional static Bearer token for headless `/cloud-api/v1/admin/*` automation |

### LLM Proxy, Lifecycle & Quotas

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| — | `HARNESS_CLOUD_UPSTREAM_LLM_URL` | `https://api.deepseek.com` | Upstream URL for legacy single-provider LLM proxy fallback |
| — | `DEEPSEEK_API_KEY` | `""` | Master upstream API key for legacy single-provider fallback |
| `--llm-proxy-allow-all-paths` | `HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS` | `false` | Bypass strict inference-only LLM endpoint allowlist (hot-toggleable in `/admin`; keep `false` unless needed) |
| — | `HARNESS_CLOUD_OUTBOUND_HTTP_PROXY` | `""` | Optional HTTP/HTTPS outbound proxy injected into guest containers |
| `--idle-timeout` | `HARNESS_CLOUD_IDLE_TIMEOUT` | `10m` | Idle duration before scale-to-zero |
| — | `HARNESS_CLOUD_IDLE_CHECK_INTERVAL` | `15s` | Background reaper and schedule-wake polling interval |
| — | `HARNESS_CLOUD_SCHEDULE_WAKE_LEAD` | `15s` | Lead time to wake a stopped instance before `nextScheduledAt` |
| — | `HARNESS_CLOUD_SCHEDULE_MIN_AWAKE` | `2m` | Minimum awake window after a scheduled wake |
| — | `HARNESS_CLOUD_BOOT_TIMEOUT` | `45s` | Maximum wait time for a guest instance to report ready |
| — | `HARNESS_CLOUD_WAKE_HOLD_TIMEOUT` | `25s` | Maximum time non-HTML requests wait for a cold start before `503` |
| — | `HARNESS_CLOUD_STOP_GRACE` | `10s` | Graceful shutdown window (`SIGTERM` -> `SIGKILL`) |
| — | `HARNESS_CLOUD_CPU_MILLI` | `2000` | Default per-tenant CPU quota in millicores (2 vCPU) |
| — | `HARNESS_CLOUD_MEMORY_BYTES` | `2147483648` | Default per-tenant memory limit (2 GiB) |
| — | `HARNESS_CLOUD_NODE_MAX_OLD_SPACE_PERCENT` | `50` | Percentage of `HARNESS_CLOUD_MEMORY_BYTES` passed as `--max-old-space-size` to `dsh web` (`10`–`90`, min `256 MiB`, `0` = Node.js auto) |
| — | `HARNESS_CLOUD_DISK_QUOTA_BYTES` | `21474836480` | Default per-tenant disk quota (20 GiB; hard-enforced on archive import with `DISK_QUOTA_EXCEEDED`, monitored as a soft quota during container runtime) |
| — | `HARNESS_CLOUD_LLM_TOKEN_QUOTA` | `0` | Default per-tenant cumulative LLM token quota (`0` = unlimited) |
| — | `HARNESS_CLOUD_MAX_RUNNING_INSTANCES` | `0` | Global max concurrent running/starting instances (`0` = unlimited) |
| — | `HARNESS_CLOUD_MAX_IMPORT_BYTES` | `536870912` | Maximum `.tar.gz` size for `$DSH_HOME` / `.pi` import (512 MiB) |

### Firecracker (Phase 2)

| Environment Variable | Default | Description |
|---|---|---|
| `HARNESS_CLOUD_FC_KERNEL` | `""` | Path to Linux `vmlinux` kernel image |
| `HARNESS_CLOUD_FC_ROOTFS` | `""` | Path to read-only `ext4` rootfs built by `images/build-firecracker-rootfs.sh` |
| `HARNESS_CLOUD_FC_JAILER` | `""` | Path to Firecracker `jailer` binary |
| `HARNESS_CLOUD_FC_SNAPSHOT` | `false` | Enable Firecracker snapshot state support |

## HTTP Routes & API Reference

All `/cloud-api/v1/*` JSON endpoints return a unified error envelope on failure: `{"code": "<ERROR_CODE>", "error": "<message>"}`.

### Gateway & Authentication

| Method | Path | Description |
|---|---|---|
| `GET` | `/healthz` | Liveness probe returning `200 ok` |
| `GET` | `/` | Routes authenticated users to their active workspace (DSH / Pi Web / Pi Roam), others to `/auth/login` |
| `GET` / `POST` | `/auth/login` | Username + password login page and endpoint (Argon2id + SQLite stateful session cookie + per-IP/user rate limiting) |
| `GET` / `POST` | `/auth/register` | Public user self-registration page and endpoint (controlled by `allowSelfRegistration`) |
| `GET` / `POST` | `/auth/logout` | Confirmation page (`GET`) and CSRF-protected session revocation (`POST`) |
| `GET` | `/account` | Authenticated self-service account console (profile, password change, active device sessions, workspace status) |
| `GET` | `/w/{dsh\|pi-web\|pi-roam}` | Switch active workspace engine (and trigger Pi Roam owner SSO) |
| `GET` / `POST` | `/r/<tenant>/*` | Opt-in single-domain Pi Roam collaboration entry (`GET` displays explicit `POST` confirmation before switching `dsh_cloud_roam_target`) |
| `ANY` | `/u/<tenant>` | `302` redirect to `/u/<tenant>/` |
| `ANY` | `/u/<tenant>/*` | Authenticated HTTP & WebSocket reverse proxy to the tenant's DSH instance |

### Tenant Self-Service Portal API

Requires `dsh_cloud_session` cookie or `Authorization: Bearer <jwt>`.

| Method | Path | Description |
|---|---|---|
| `GET` | `/cloud-api/v1/me/status` | Returns tenant state, driver, uptime, idle timeout, live activity breakdown, token/disk quotas, and `allowUserLogs` (`?agent=dsh\|pi`) |
| `GET` | `/cloud-api/v1/me/disk-usage` | Computes on-demand disk consumption and file count for the tenant's volume (host paths redacted) |
| `GET` | `/cloud-api/v1/me/logs` | Reads recent server-redacted stdout/stderr logs (`?agent=dsh\|pi&tail=200`; governed by `allowUserLogs`) |
| `POST` | `/cloud-api/v1/me/start` | Wakes the tenant instance if stopped (`?agent=dsh\|pi`) |
| `POST` | `/cloud-api/v1/me/stop` | Gracefully stops the instance (`409` if active tasks exist; pass `?force=1` to override) |
| `POST` | `/cloud-api/v1/me/restart` | Stops and restarts the instance (`?force=1` supported) |
| `GET` | `/cloud-api/v1/me/dsh-home/export` | Quiesces, stops (`?force=1`), and streams a Desktop-compatible `.dsh` `.tar.gz` archive (also `/pi-home/export`) |
| `POST` | `/cloud-api/v1/me/dsh-home/import` | Quiesces, stops (`?force=1`), validates disk quota (`DISK_QUOTA_EXCEEDED`), and atomically swaps `.dsh` from a `.tar.gz` body (also `/pi-home/import`) |

### Admin Console, Instance & LLM Management API

Requires `dsh_cloud_admin_session` cookie (from `/admin/login`, backed by SQLite `admin_sessions`) or `Authorization: Bearer <HARNESS_CLOUD_ADMIN_TOKEN>`.

| Method | Path | Description |
|---|---|---|
| `GET` | `/admin` | Built-in web console (Instance Management, User Management, Dynamic Config Center, Unified LLM Catalog, and Node Overview with light/dark theme) |
| `GET` / `POST` | `/admin/login` | Admin login page (form or JSON `{username, password}`, rate-limited) |
| `GET` / `POST` | `/admin/logout` | Confirmation page (`GET`) and CSRF-protected admin session revocation (`POST`) |
| `GET` | `/cloud-api/v1/admin/instances` | Lists all tenants/instances with aggregate counters and live Guest activity probes |
| `POST` | `/cloud-api/v1/admin/instances` | Pre-creates a tenant (`{tenantId, agentType?, llmTokenQuota?, diskQuotaBytes?, startNow?}`) |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>` | Returns single-tenant live detail, metadata, quotas, and Guest activity (`?agent=dsh\|pi`) |
| `DELETE` | `/cloud-api/v1/admin/instances/<tenant>` | Stops/quiesces and deletes tenant records (`force`, `deleteVolume`, and `confirmTenantId` when deleting volume) |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/start` | Starts an existing tenant instance (`?agent=dsh\|pi`) |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/stop` | Gracefully stops an instance (`409` on active tasks; `?force=1` overrides) |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/restart` | Restarts an existing tenant instance (`?force=1` supported) |
| `PATCH` | `/cloud-api/v1/admin/instances/<tenant>/quotas` | Updates `llmTokenQuota` / `diskQuotaBytes` and/or resets `llmTokensUsed` (`?agent=dsh\|pi`) |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/disk-usage` | Computes on-demand disk consumption and file count for the tenant's volume |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/logs` | Reads recent stdout/stderr logs (`?agent=dsh\|pi&tail=200`, max `2000`; supported on `podman` and `local`) |
| `GET` | `/cloud-api/v1/admin/config` | Returns read-only node info, effective dynamic config, startup defaults, and override flags (secrets redacted) |
| `PUT` | `/cloud-api/v1/admin/config` | Persists dynamic overrides atomically to `<data-dir>/runtime-config.json` (`0600`) and hot-reloads live subsystems |
| `POST` | `/cloud-api/v1/admin/config/reload` | Reloads and validates `<data-dir>/runtime-config.json` from disk without restarting |
| `POST` | `/cloud-api/v1/admin/config/reset` | Resets selected fields or all dynamic overrides back to startup CLI/env defaults |
| `GET` | `/cloud-api/v1/admin/llm/providers` | Lists all configured LLM providers (API keys redacted) |
| `PUT` | `/cloud-api/v1/admin/llm/providers/<id>` | Creates or updates a provider and reloads the LLM proxy |
| `DELETE` | `/cloud-api/v1/admin/llm/providers/<id>` | Deletes a provider and reloads the LLM proxy |
| `POST` | `/cloud-api/v1/admin/llm/providers/<id>/test` | Probes `<baseUrl>/models` to verify connectivity and credentials |
| `POST` | `/cloud-api/v1/admin/llm/discover-models` | Queries an upstream `/models` endpoint to auto-populate model specs |
| `POST` | `/cloud-api/v1/admin/llm/refresh-instances` | Restarts running tenant instances to apply catalog changes (`?force=1` supported) |

## Data Directory Layout

```text
<data-dir>/
├── harness-cloud.sqlite             # Control-plane DB (WAL mode; auto-reuses legacy dsh-cloud.sqlite if present)
├── runtime-config.json              # Dynamic runtime override file (0600, host-editable & hot-reloadable)
├── tenants/<tenant>/
│   ├── home/                        # DSH persistent home mounted as /home/harness
│   │   └── .dsh/                    # Standard $DSH_HOME (compatible with Desktop ~/.dsh)
│   ├── pi-home/                     # Pi persistent home mounted as /home/harness
│   │   ├── .pi/agent/               # Pi Agent config, sessions, and merged models.json
│   │   └── .config/pi/server/default/
│   └── workspaces/                  # Shared project workspace mounted as /workspace in both DSH and Pi
│       └── default/                 # Default working directory (/workspace/default)
└── runtime-secrets/<tenant>/        # Ephemeral per-boot files (0700/0600, wiped on every boot)
    ├── secret/gateway-secret        # Mounted :rw at /run/dsh-cloud; unlinked immediately by @deepseek-ai/dsh-cloud-guest
    ├── llm/cloud-llm.patch.yml      # Mounted :ro at /run/dsh-cloud-llm (Podman)
    └── cloud-llm.patch.yml          # Generated managed LLM Cordis overlay
```

## Production Deployment Checklist

- Configure a strong `HARNESS_CLOUD_AUTH_SECRET` (at least 32 random bytes) and explicit `HARNESS_CLOUD_ADMIN_PASSWORD` / `HARNESS_CLOUD_ADMIN_TOKEN`.
- Behind a reverse proxy (Nginx/Caddy/Traefik), set `HARNESS_CLOUD_TRUSTED_PROXIES` (e.g. `127.0.0.1/32,10.0.0.0/8`) so login rate limiting and session audit logs use the real client IP while rejecting spoofed `X-Forwarded-For` headers.
- Disable public self-registration (`--allow-self-registration=false` or via `/admin#config`) if only admin-provisioned accounts should be allowed.
- Keep `HARNESS_CLOUD_PI_ROAM_SHARING_ENABLED=false` unless single-domain cross-tenant Pi Roam collaboration is needed; when enabled, users must still explicitly opt in on `/account` and guests confirm via same-origin `POST`.
- Configure `HARNESS_CLOUD_OIDC_ISSUER`, `HARNESS_CLOUD_OIDC_JWKS_URL`, and optionally `HARNESS_CLOUD_OIDC_AUDIENCE` for RS256 OIDC JWT authentication.
- Set `HARNESS_CLOUD_PUBLIC_URL` to your `https://...` origin so session cookies automatically set `Secure` and DSH validates `--trusted-host`.
- Keep `--llm-proxy-listen` bound to a loopback or host-internal interface unreachable from external networks, and leave `HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS=false` by default.
- Note on single-domain routing: `/u/<tenant>/` shares browser origin `localStorage` across tenants if one user switches accounts in the same browser profile; use separate browser profiles when testing multiple tenants.

## Testing

Run all Go, JS/TS, formatting, and shell checks (matching CI):

```sh
make check
```

Or run the Go control-plane test suite with the race detector directly:

```sh
go test -v -race -count=1 ./...
```

The guest plugin unit tests live in [`guest-plugin/tests/cloud-guest.spec.ts`](guest-plugin/tests/cloud-guest.spec.ts) and run within the `deepseek-harness` workspace test harness.

## Phase 2 (Firecracker MicroVM)

[`internal/runtime/firecracker.go`](internal/runtime/firecracker.go) defines the `FirecrackerDriver` contract, per-tenant sparse `ext4` volume layout, `virtio-vsock` `CONNECT 3080` dialer, and `nftables` TAP egress isolation ruleset (blocking East-West, RFC1918, and cloud metadata `169.254.169.254`), paired with [`images/build-firecracker-rootfs.sh`](images/build-firecracker-rootfs.sh) for Linux KVM hosts:

```sh
./images/build-firecracker-rootfs.sh localhost/harness-cloud-dsh:latest /var/lib/harness-cloud/rootfs.ext4 2048
```

## Further Reading

- [`guest-plugin/README.md`](guest-plugin/README.md) — `@deepseek-ai/dsh-cloud-guest` authentication and `/_dsh_cloud/status` probe reference.
- [`docs/2026-12-21-dsh-cloud-multi-user-orchestration.md`](docs/2026-12-21-dsh-cloud-multi-user-orchestration.md) — Architecture design note, alternatives considered, and risk analysis.
