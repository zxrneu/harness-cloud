# dsh-cloud — Lightweight Multi-User Orchestrator

English | [中文](README.zh.md)

## Summary

`dsh-cloud` is a single-binary Go control plane, reverse proxy gateway, and host-side LLM egress proxy that runs unmodified standard `dsh --profile web` on demand inside per-tenant isolated runtimes:

- **Phase 1 — Podman (`--driver podman`)**: rootless per-tenant containers with cgroup limits and inner `dsh-sandbox-local` (`Landlock`).
- **Phase 2 — Firecracker MicroVM (`--driver firecracker`)**: Linux KVM MicroVMs with read-only `ext4` rootfs, per-tenant sparse `ext4` `/home/dsh`, `virtio-vsock` ingress, and `nftables` TAP egress isolation (`bwrap` + `Landlock`).
- **Local Development (`--driver local`)**: per-tenant isolated host Node.js child processes for fast iteration on macOS or Linux without container builds.

Each tenant owns one persistent `/home/dsh` volume holding `/home/dsh/.dsh` (`$DSH_HOME`), installed plugins, and `/home/dsh/workspaces/*`, keeping full compatibility with standard DeepSeek Harness Desktop data layouts and workflows.

## Architecture

- **Per-user isolation unit**: 1 tenant = 1 persistent `/home/dsh` volume + 1 on-demand instance; inner `dsh-sandbox-local` continues confining agent commands to workspace roots so agent processes cannot mutate `/home/dsh/.dsh`.
- **Single-domain path-prefix gateway**: Serves all tenants under `/u/<tenant>/` with bare-path `302` redirect (`/u/<tenant>` -> `/u/<tenant>/`), prefix stripping, `Host` preservation, `Set-Cookie` `Path=/u/<tenant>/` rewriting, bidirectional WebSocket tunneling, singleflight cold-start coalescing, and a cold-start waking screen.
- **Unified authentication and private upstream secret**: Verifies HS256 gateway session cookies or RS256 OIDC JWTs (via JWKS), rejects cross-tenant paths with `403`, strips spoofed `x-dsh-cloud-*` headers, and injects a per-boot 256-bit secret verified in constant time by [`@deepseek-ai/dsh-cloud-guest`](guest-plugin/README.md).
- **Host LLM egress proxy & Admin LLM Catalog**: Issues a per-boot `dsh_vt_*` virtual token to each instance. Supports both legacy single-upstream fallback (`DEEPSEEK_API_KEY` + `DSH_CLOUD_UPSTREAM_LLM_URL`) and centrally managed multi-provider catalogs configured in `/admin` (`openai-completions`, `openai-responses`, `anthropic-messages`, `google-generative-ai`). Real upstream API keys remain host-only in SQLite while tenant token quotas are enforced on the host and user BYOK remains available in `Settings -> Models`.
- **Scale-to-zero and schedule wake**: Reaps idle instances only when both gateway traffic is idle and `/_dsh_cloud/status` reports `activeTasks: false` (no running/queued agents, active jobs, or running terminals), persists `nextScheduledAt` in SQLite, and wakes stopped instances ahead of due `dsh-schedule` tasks.
- **Desktop `$DSH_HOME` portability**: `/cloud-api/v1/me/dsh-home/export` and `/cloud-api/v1/me/dsh-home/import` acquire an exclusive quiesce lock, stop the instance cleanly, and stream or validate and atomically swap Desktop-compatible `.dsh` `.tar.gz` archives (excluding rebuildable `cache/` and `node_modules/`).

## Repository Layout

```text
.
├── cmd/dsh-cloud/          # CLI entrypoint and HTTP server wiring
├── internal/
│   ├── admin/              # /admin web console (TypeScript frontend/src/ -> go:embed assets/) & instances*/config*/llm/* APIs
│   ├── auth/               # HS256 session cookies, RS256 OIDC JWKS, dedicated admin auth
│   ├── config/             # CLI flags, DSH_CLOUD_* env vars, and runtime-config.json override store
│   ├── gateway/            # /u/<tenant>/ reverse proxy, WS tunnel, waking screen
│   ├── llmproxy/           # Host-side virtual-token LLM egress proxy and token accounting
│   ├── orchestrator/       # Lifecycle manager, singleflight boot, idle reaper, schedule wake, LLM patch renderer
│   ├── portal/             # /cloud-api/v1/me/* lifecycle and $DSH_HOME export/import
│   ├── runtime/            # RuntimeDriver interface: podman, firecracker, local
│   └── store/              # SQLite WAL persistence (tenants, instances, llm_providers)
├── guest-plugin/           # @deepseek-ai/dsh-cloud-guest Cordis plugin (auth + /_dsh_cloud/status)
├── images/                 # Containerfile, entrypoint.sh, cloud-guest.patch.yml, build-firecracker-rootfs.sh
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

### Option A: Local Process Mode (Fastest for Development)

Run `dsh-cloud` directly against the `third_party/deepseek-harness` submodule without building a container image (the `local` driver auto-detects `third_party/deepseek-harness`, and can still be overridden with `--dev-repo-mount`):

```sh
go run ./cmd/dsh-cloud \
  --driver local \
  --listen 127.0.0.1:8090 \
  --data-dir /tmp/dsh-cloud-data
```

### Option B: Podman Mode (Phase 1 — Container Isolation)

Build the shared OCI image using `third_party/deepseek-harness` as the primary build context and this repository as the `dsh_cloud` build context, then launch `dsh-cloud`:

```sh
# 1. Build the shared guest OCI image (make sure `pnpm run build` has run in third_party/deepseek-harness)
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/dsh-cloud-guest:latest \
  third_party/deepseek-harness

# 2. Launch dsh-cloud
go run ./cmd/dsh-cloud \
  --driver podman \
  --listen 127.0.0.1:8090 \
  --data-dir ~/.dsh-cloud-data \
  --image localhost/dsh-cloud-guest:latest
```

> **macOS note**: `podman machine` only shares host paths under `/Users` by default (not `/tmp`), so keep `--data-dir` under `$HOME` (e.g. the default `~/.dsh-cloud-data`).

### Option C: Containerized Control Plane (Host Socket / Sibling Containers, Unprivileged)

The `dsh-cloud` control plane itself can run as a minimal (~50 MB) OCI image bundling `podman-remote` and `docker-cli`, mounting the host `podman.sock` or `docker.sock` without `--privileged` or nested container storage:

```sh
# 1. Build the control-plane OCI image
podman build -f images/Containerfile.cloud -t localhost/dsh-cloud:latest .

# 2. Linux Rootless Podman (recommended: preserves pasta zero-shared-bridge isolation)
systemctl --user enable --now podman.socket
mkdir -p "$HOME/.dsh-cloud-data"
podman run -d --name dsh-cloud --network=host --userns=keep-id --security-opt label=disable \
  -v "/run/user/$(id -u)/podman/podman.sock:/run/podman/podman.sock" \
  -v "$HOME/.dsh-cloud-data:/data" \
  -e DSH_CLOUD_HOST_DATA_DIR="$HOME/.dsh-cloud-data" \
  -e DSH_CLOUD_IMAGE=localhost/dsh-cloud-guest:latest \
  localhost/dsh-cloud:latest
```

See [`deploy/compose.yaml`](deploy/compose.yaml) and [`docs/container-deployment.zh.md`](docs/container-deployment.zh.md) for Docker Compose, macOS Docker Desktop / Podman Machine, and security boundary details.

### First Sign-In & Admin Console

- **Tenant workspace**: Open `http://127.0.0.1:8090/auth/register` to register a user account (or sign in at `http://127.0.0.1:8090/auth/login` using an admin-provisioned account) and wake your isolated DSH workspace at `/u/<username>/`. Manage passwords and active devices at `/account`.
- **Admin console**: Open `http://127.0.0.1:8090/admin` and sign in with the configured `--admin-username` / `--admin-password` (or `DSH_CLOUD_ADMIN_TOKEN`) to access **Instance Management**, **User Management**, **Dynamic Config Center**, **Unified LLM Catalog**, and **Read-Only Node Overview** (with Dark / Light / System theme switching).

## Admin Console: Instance Management, Dynamic Config & Unified LLM

### Instance Management (`/admin#instances`)

Administrators can monitor and operate all tenant instances directly from `/admin` (default view) or `/cloud-api/v1/admin/instances*`:

- **Fleet overview & live telemetry**: Displays total/running/stopped/transitioning counts, active-task summary, cumulative LLM token usage, and a responsive filterable/searchable table with visibility-aware 5-second auto-polling (pausable). Running instances are probed with bounded concurrency (`/_dsh_cloud/status`) to surface granular `runningAgents`, `queuedAgents`, `activeJobs`, and `runningTerminals`.
- **Single-instance lifecycle**: Start, stop, or restart individual tenants. Stopping or restarting an instance with active tasks returns `409 Conflict` and prompts for explicit `force=1` confirmation.
- **Tenant provisioning & live quotas**: Pre-create tenants with optional custom LLM token/disk quotas and an optional "start immediately" flag; update per-tenant `llmTokenQuota` / `diskQuotaBytes` or reset `llmTokensUsed` (token quota edits and resets take immediate effect in `llmproxy`).
- **On-demand disk usage & logs**: Inspect tenant volume usage on demand (`GET .../disk-usage`) and view recent stdout/stderr logs (`GET .../logs?tail=200`) via `podman logs` (`--driver podman`) or the bounded in-memory ring buffer (`--driver local`; Firecracker Phase 1 reports unsupported gracefully).
- **Dual-mode tenant deletion**: Stops/quiesces the instance and deletes SQLite control-plane records plus `runtime-secrets/<tenant>`. Host `/home/dsh` volumes are preserved by default; deleting the host volume requires explicit opt-in (`deleteVolume=true`) and exact `confirmTenantId` confirmation, strictly confined to `<data-dir>/tenants/<tenant>`.

### Dynamic Runtime Configuration (`runtime-config.json`)

Administrators can hot-reload control-plane settings at runtime via `/admin` (Dynamic Config Center) or `/cloud-api/v1/admin/config*` without restarting `dsh-cloud`:

- **Override model & precedence**: Startup CLI flags and environment variables form the immutable baseline. UI edits are persisted atomically to `<data-dir>/runtime-config.json` (`0600`, storing only overridden fields and surviving restarts) with precedence: `runtime-config.json` > CLI flags > environment variables > built-in defaults.
- **27 hot-reloadable settings & effective timing**:
  - **Immediate**: `idleTimeout`, `idleCheckInterval` (resets reaper ticker), `scheduleWakeLead` (resets schedule-wake ticker), `scheduleMinAwake`, `wakeHoldTimeout`, `maxImportArchiveBytes`, `allowSelfRegistration`, `workspaceShellEnabled` (controls `/u/<tenant>/` Shadow DOM workspace shell injection), `allowUserLogs` (controls tenant self-service redacted logs), `sessionTtl`, `rememberSessionTtl`, `oidcIssuer`, `oidcJwksUrl` (invalidates cached JWKS), `upstreamLlmBaseUrl`, and `masterDeepSeekApiKey` (stored host-only, always redacted in API responses, protected against cross-origin exfiltration).
  - **Next boot / stop**: `bootTimeout`, `stopGracePeriod`, `defaultCpuMilli`, `defaultMemoryBytes`, `nodeMaxOldSpacePercent`, `outboundHttpProxy`, `containerImage` (Podman), and `llmProxyContainerHost`. When container-level settings change while instances are running, the console prompts to rolling-refresh running instances.
  - **New tenants**: `defaultDiskQuotaBytes` and `defaultLlmTokenQuota` (applied to newly created tenants without mutating existing tenant quotas).
- **Host editing & reset**: Operators may edit `<data-dir>/runtime-config.json` directly on the host and trigger **Reload from disk** (`POST /cloud-api/v1/admin/config/reload`) to validate and apply live (invalid JSON is rejected without disturbing live state), or reset individual/all fields back to startup defaults (`POST /cloud-api/v1/admin/config/reset`).
- **Node & static overview**: Startup-only parameters (listen addresses, public URL, driver, data directory, Firecracker paths, and boolean secret-presence indicators) are shown read-only under **Node Overview**.

### Unified LLM Catalog

Administrators manage shared LLM providers via `/admin#llm` or the `/cloud-api/v1/admin/llm/*` REST API:

- **Supported protocols**: `openai-completions`, `openai-responses`, `anthropic-messages`, `google-generative-ai`.
- **Host-side key isolation**: Real upstream API keys are stored only in SQLite on the host and redacted in API responses (`apiKeyPreview`). Tenant instances receive a generated Cordis overlay (`cloud-llm.patch.yml`) pointing each enabled provider's `baseURL` to the host LLM proxy (`/internal/llm/p/<providerId>`) with the per-boot `dsh_vt_*` virtual token.
- **Model capabilities**: Each model entry supports `id`, `name`, `contextWindow`, `maxTokens`, `input` (`text`, `image`), and `reasoningEfforts` (`off`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`).
- **Live updates**: Saving or deleting a provider reloads the host LLM proxy immediately. Calling `POST /cloud-api/v1/admin/llm/refresh-instances` (or clicking **Apply to Running Instances** in `/admin`) restarts running tenant instances so they pick up updated model catalogs; pass `?force=1` to interrupt active tasks.

## Configuration

All settings can be configured via environment variables; common options also accept CLI flags (flags override environment variables). The 27 dynamic settings listed above can additionally be overridden and hot-reloaded at runtime via `/admin` or `<data-dir>/runtime-config.json`.

### Server, Driver & Storage

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| `--listen` | `DSH_CLOUD_LISTEN` | `127.0.0.1:8090` | Public gateway HTTP listen address |
| `--llm-proxy-listen` | `DSH_CLOUD_LLM_PROXY_LISTEN` | `127.0.0.1:18091` | Internal host LLM egress proxy listen address |
| — | `DSH_CLOUD_LLM_PROXY_CONTAINER_HOST` | `host.containers.internal` | Hostname used by containers to reach the host LLM proxy |
| `--public-url` | `DSH_CLOUD_PUBLIC_URL` | `http://127.0.0.1:8090` | Public origin URL advertised to browsers and DSH `--trusted-host` |
| `--data-dir` | `DSH_CLOUD_DATA_DIR` | `~/.dsh-cloud-data` | Persistent directory for `dsh-cloud.sqlite` and tenant `/home/dsh` volumes |
| `--host-data-dir` | `DSH_CLOUD_HOST_DATA_DIR` | `""` | Absolute host path mapped to `--data-dir` when running `dsh-cloud` inside a container via host socket |
| `--container-network` | `DSH_CLOUD_CONTAINER_NETWORK` | `""` | Optional shared container network for sibling containers (skips loopback `-p`, dials `<containerName>:3080`) |
| — | `DSH_CLOUD_NODE_ID` | `node-local-1` | Logical node identifier recorded in SQLite |
| `--driver` | `DSH_CLOUD_DRIVER` | `podman` | Runtime driver: `podman`, `firecracker`, or `local` |
| — | `DSH_CLOUD_PODMAN_BIN` | `podman` | Path or name of the Podman CLI binary |
| `--image` | `DSH_CLOUD_IMAGE` | `localhost/dsh-cloud-guest:latest` | OCI container image running standard `dsh --profile web` |
| `--cloud-root` | `DSH_CLOUD_ROOT` | current working dir | Standalone `dsh-cloud` root containing `images/` and `guest-plugin/` |
| `--dev-repo-mount` | `DSH_CLOUD_DEV_REPO_MOUNT` | `""` | Optional host `deepseek-harness` repo path (`local` driver defaults to the `third_party/deepseek-harness` submodule; also mounts read-only in `podman`) |

### Authentication & Admin

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| — | `DSH_CLOUD_AUTH_SECRET` | ephemeral random (warned) | HS256 signing secret for admin session cookies and Bearer JWTs (set a fixed 32+ byte secret in production) |
| `--allow-self-registration` | `DSH_CLOUD_ALLOW_SELF_REGISTRATION` | `true` | Allow public user self-registration at `/auth/register` (hot-toggleable in `/admin`) |
| `--workspace-shell` | `DSH_CLOUD_WORKSPACE_SHELL_ENABLED` | `true` | Inject unobtrusive Shadow DOM cloud workspace shell into `/u/<tenant>/` HTML (hot-toggleable in `/admin`) |
| `--allow-user-logs` | `DSH_CLOUD_ALLOW_USER_LOGS` | `true` | Allow end users to view their own redacted instance logs (hot-toggleable in `/admin`) |
| — | `DSH_CLOUD_SESSION_TTL` | `24h` | Standard stateful user session lifetime (sliding renewal at half-TTL) |
| — | `DSH_CLOUD_REMEMBER_SESSION_TTL` | `168h` | "Remember me" stateful user session lifetime (must be `>= sessionTtl`) |
| — | `DSH_CLOUD_OIDC_ISSUER` | `""` | Expected `iss` claim for RS256 OIDC JWT validation |
| — | `DSH_CLOUD_OIDC_JWKS_URL` | `""` | JWKS endpoint URL for verifying RS256 OIDC JWTs |
| `--admin-username` | `DSH_CLOUD_ADMIN_USERNAME` | `admin` | Administrator username for `/admin/login` |
| `--admin-password` | `DSH_CLOUD_ADMIN_PASSWORD` | `""` | Administrator password for `/admin/login` (password login disabled if unset) |
| `--admin-token` | `DSH_CLOUD_ADMIN_TOKEN` | `""` | Optional static Bearer token for headless `/cloud-api/v1/admin/*` automation |

### LLM Proxy, Lifecycle & Quotas

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| — | `DSH_CLOUD_UPSTREAM_LLM_URL` | `https://api.deepseek.com` | Upstream URL for legacy single-provider LLM proxy fallback |
| — | `DEEPSEEK_API_KEY` | `""` | Master upstream API key for legacy single-provider fallback |
| — | `DSH_CLOUD_OUTBOUND_HTTP_PROXY` | `""` | Optional HTTP/HTTPS outbound proxy injected into guest containers |
| `--idle-timeout` | `DSH_CLOUD_IDLE_TIMEOUT` | `10m` | Idle duration before scale-to-zero |
| — | `DSH_CLOUD_IDLE_CHECK_INTERVAL` | `15s` | Background reaper and schedule-wake polling interval |
| — | `DSH_CLOUD_SCHEDULE_WAKE_LEAD` | `15s` | Lead time to wake a stopped instance before `nextScheduledAt` |
| — | `DSH_CLOUD_SCHEDULE_MIN_AWAKE` | `2m` | Minimum awake window after a scheduled wake |
| — | `DSH_CLOUD_BOOT_TIMEOUT` | `45s` | Maximum wait time for a guest instance to report ready |
| — | `DSH_CLOUD_WAKE_HOLD_TIMEOUT` | `25s` | Maximum time non-HTML requests wait for a cold start before `503` |
| — | `DSH_CLOUD_STOP_GRACE` | `10s` | Graceful shutdown window (`SIGTERM` -> `SIGKILL`) |
| — | `DSH_CLOUD_CPU_MILLI` | `2000` | Default per-tenant CPU quota in millicores (2 vCPU) |
| — | `DSH_CLOUD_MEMORY_BYTES` | `2147483648` | Default per-tenant memory limit (2 GiB) |
| — | `DSH_CLOUD_NODE_MAX_OLD_SPACE_PERCENT` | `50` | Percentage of `DSH_CLOUD_MEMORY_BYTES` passed as `--max-old-space-size` to `dsh web` (`10`–`90`, min `256 MiB`, `0` = Node.js auto) |
| — | `DSH_CLOUD_DISK_QUOTA_BYTES` | `21474836480` | Default per-tenant disk quota (20 GiB) |
| — | `DSH_CLOUD_LLM_TOKEN_QUOTA` | `0` | Default per-tenant cumulative LLM token quota (`0` = unlimited) |
| — | `DSH_CLOUD_MAX_IMPORT_BYTES` | `536870912` | Maximum `.tar.gz` size for `$DSH_HOME` import (512 MiB) |

### Firecracker (Phase 2)

| Environment Variable | Default | Description |
|---|---|---|
| `DSH_CLOUD_FC_KERNEL` | `""` | Path to Linux `vmlinux` kernel image |
| `DSH_CLOUD_FC_ROOTFS` | `""` | Path to read-only `ext4` rootfs built by `images/build-firecracker-rootfs.sh` |
| `DSH_CLOUD_FC_JAILER` | `""` | Path to Firecracker `jailer` binary |
| `DSH_CLOUD_FC_SNAPSHOT` | `false` | Enable Firecracker snapshot state support |

## HTTP Routes & API Reference

### Gateway & Authentication

| Method | Path | Description |
|---|---|---|
| `GET` | `/healthz` | Liveness probe returning `200 ok` |
| `GET` | `/` | Redirects authenticated users to `/u/<tenant>/`, others to `/auth/login` |
| `GET` / `POST` | `/auth/login` | Username + password login page and endpoint (Argon2id + SQLite stateful session cookie) |
| `GET` / `POST` | `/auth/register` | Public user self-registration page and endpoint (controlled by `allowSelfRegistration`) |
| `GET` / `POST` | `/auth/logout` | Confirmation page (`GET`) and CSRF-protected session revocation (`POST`) |
| `GET` | `/account` | Authenticated self-service account console (profile, password change, active device sessions, workspace status) |
| `ANY` | `/u/<tenant>` | `302` redirect to `/u/<tenant>/` |
| `ANY` | `/u/<tenant>/*` | Authenticated HTTP & WebSocket reverse proxy to the tenant's DSH instance |

### Tenant Self-Service Portal API

Requires `dsh_cloud_session` cookie or `Authorization: Bearer <jwt>`.

| Method | Path | Description |
|---|---|---|
| `GET` | `/cloud-api/v1/me/status` | Returns tenant state, driver, uptime, idle timeout, live activity breakdown, token/disk quotas, and `allowUserLogs` |
| `GET` | `/cloud-api/v1/me/disk-usage` | Computes on-demand disk consumption and file count for the tenant's volume (host paths redacted) |
| `GET` | `/cloud-api/v1/me/logs` | Reads recent server-redacted stdout/stderr logs (`?tail=200`; governed by `allowUserLogs`) |
| `POST` | `/cloud-api/v1/me/start` | Wakes the tenant instance if stopped |
| `POST` | `/cloud-api/v1/me/stop` | Gracefully stops the instance (`409` if active tasks exist; pass `?force=1` to override) |
| `POST` | `/cloud-api/v1/me/restart` | Stops and restarts the instance (`?force=1` supported) |
| `GET` | `/cloud-api/v1/me/dsh-home/export` | Quiesces, stops (`?force=1`), and streams a Desktop-compatible `.dsh` `.tar.gz` archive |
| `POST` | `/cloud-api/v1/me/dsh-home/import` | Quiesces, stops (`?force=1`), validates, and atomically swaps `.dsh` from a `.tar.gz` request body |

### Admin Console, Instance & LLM Management API

Requires `dsh_cloud_admin_session` cookie (from `/admin/login`) or `Authorization: Bearer <DSH_CLOUD_ADMIN_TOKEN>`.

| Method | Path | Description |
|---|---|---|
| `GET` | `/admin` | Built-in web console (Instance Management, Dynamic Config Center, Unified LLM Catalog, and Node Overview with light/dark theme) |
| `GET` / `POST` | `/admin/login` | Admin login page (form or JSON `{username, password}`) |
| `GET` | `/admin/logout` | Clears `dsh_cloud_admin_session` cookie |
| `GET` | `/cloud-api/v1/admin/instances` | Lists all tenants/instances with aggregate counters and live Guest activity probes |
| `POST` | `/cloud-api/v1/admin/instances` | Pre-creates a tenant (`{tenantId, llmTokenQuota?, diskQuotaBytes?, startNow?}`) |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>` | Returns single-tenant live detail, metadata, quotas, and Guest activity |
| `DELETE` | `/cloud-api/v1/admin/instances/<tenant>` | Stops/quiesces and deletes tenant records (`force`, `deleteVolume`, and `confirmTenantId` when deleting volume) |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/start` | Starts an existing tenant instance |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/stop` | Gracefully stops an instance (`409` on active tasks; `?force=1` overrides) |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/restart` | Restarts an existing tenant instance (`?force=1` supported) |
| `PATCH` | `/cloud-api/v1/admin/instances/<tenant>/quotas` | Updates `llmTokenQuota` / `diskQuotaBytes` and/or resets `llmTokensUsed` |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/disk-usage` | Computes on-demand disk consumption and file count for the tenant's volume |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/logs` | Reads recent stdout/stderr logs (`?tail=200`, max `2000`; supported on `podman` and `local`) |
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
├── dsh-cloud.sqlite                 # Control-plane DB (WAL mode): tenants, instances, llm_providers
├── runtime-config.json              # Dynamic runtime override file (0600, host-editable & hot-reloadable)
├── tenants/<tenant>/home/           # Persistent volume mounted as /home/dsh
│   ├── .dsh/                        # Standard $DSH_HOME (compatible with Desktop ~/.dsh)
│   └── workspaces/default/          # Default agent workspace directory
└── runtime-secrets/<tenant>/        # Ephemeral per-boot files (0700/0600, wiped on every boot)
    ├── secret/gateway-secret        # Mounted :rw at /run/dsh-cloud; unlinked immediately by @deepseek-ai/dsh-cloud-guest
    ├── llm/cloud-llm.patch.yml      # Mounted :ro at /run/dsh-cloud-llm (Podman)
    └── cloud-llm.patch.yml          # Generated managed LLM Cordis overlay
```

## Production Deployment Checklist

- Configure a strong `DSH_CLOUD_AUTH_SECRET` (at least 32 random bytes) and explicit `DSH_CLOUD_ADMIN_PASSWORD` / `DSH_CLOUD_ADMIN_TOKEN`.
- Disable public self-registration (`--allow-self-registration=false` or via `/admin#config`) if only admin-provisioned accounts should be allowed.
- Configure `DSH_CLOUD_OIDC_ISSUER` and `DSH_CLOUD_OIDC_JWKS_URL` for RS256 OIDC JWT authentication.
- Set `DSH_CLOUD_PUBLIC_URL` to your `https://...` origin so session cookies automatically set `Secure` and DSH validates `--trusted-host`.
- Keep `--llm-proxy-listen` bound to a loopback or host-internal interface unreachable from external networks.
- Note on single-domain routing: `/u/<tenant>/` shares browser origin `localStorage` across tenants if one user switches accounts in the same browser profile; use separate browser profiles when testing multiple tenants.

## Testing

Run the Go control-plane test suite with the race detector:

```sh
go test -v -race ./...
```

The guest plugin unit tests live in [`guest-plugin/tests/cloud-guest.spec.ts`](guest-plugin/tests/cloud-guest.spec.ts) and run within the `deepseek-harness` workspace test harness.

## Phase 2 (Firecracker MicroVM)

[`internal/runtime/firecracker.go`](internal/runtime/firecracker.go) defines the `FirecrackerDriver` contract, per-tenant sparse `ext4` volume layout, `virtio-vsock` `CONNECT 3080` dialer, and `nftables` TAP egress isolation ruleset (blocking East-West, RFC1918, and cloud metadata `169.254.169.254`), paired with [`images/build-firecracker-rootfs.sh`](images/build-firecracker-rootfs.sh) for Linux KVM hosts:

```sh
./images/build-firecracker-rootfs.sh localhost/dsh-cloud-guest:latest /var/lib/dsh-cloud/rootfs.ext4 2048
```

## Further Reading

- [`guest-plugin/README.md`](guest-plugin/README.md) — `@deepseek-ai/dsh-cloud-guest` authentication and `/_dsh_cloud/status` probe reference.
- [`docs/2026-12-21-dsh-cloud-multi-user-orchestration.md`](docs/2026-12-21-dsh-cloud-multi-user-orchestration.md) — Architecture design note, alternatives considered, and risk analysis.
