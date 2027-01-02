# Harness Cloud

[![CI](https://github.com/zxrneu/harness-cloud/actions/workflows/ci.yml/badge.svg)](https://github.com/zxrneu/harness-cloud/actions/workflows/ci.yml)
![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)

English | [中文](README.zh.md)

**Self-hosted multi-tenant cloud platform for Coding Agents.** Deploy a single binary to give every team member an isolated, on-demand cloud coding workspace (**DeepSeek Harness** & **Pi Agent**), complete with a unified LLM gateway, usage quotas, and a built-in web admin console.

## Key Features

- **Multiple Coding Agents, One Shared Workspace**: Switch seamlessly between **DeepSeek Harness**, **Pi Web**, and **Pi Roam** from one URL. Each engine keeps its own config while sharing the user's `/workspace` project directory.
- **Per-Tenant Isolation & Scale-to-Zero**: Every member runs in an isolated container or MicroVM with CPU, memory, and disk limits. Idle instances automatically sleep to save resources and wake on demand or ahead of scheduled tasks.
- **Centralized LLM Gateway & Key Isolation**: Configure OpenAI, Anthropic, Google, or DeepSeek providers once in `/admin`. Real API keys stay on the host and never enter user containers, with per-tenant token quotas and optional user BYOK.
- **Single Binary, Zero External Dependencies**: Ships with SQLite persistence, user authentication (built-in accounts or OIDC), a self-service `/account` portal, and a full `/admin` console supporting live configuration hot-reload.
- **Local Browser Bridge**: Connect authorized tabs in your local Chrome browser to cloud agents via [**DSH Browser Bridge**](https://github.com/zxrneu/dsh-browser-bridge) so agents can work with your logged-in sessions and internal web apps under explicit permission controls.
- **App Port Preview & Temporary Sharing**: Auto-discover and preview listening HTTP/WebSocket apps inside running DSH or Pi instances over the existing `:3080` guest channel (zero extra container ports or extra IPs required). Works out of the box via path prefix (`/u/<tenant>/p/<port>/`) on pure-IP/single-domain hosts, automatically uses `*.localhost` locally, upgrades to isolated wildcard subdomains when `--preview-base-domain` is configured, and supports admin-controlled `1h / 24h / 7d` revocable share links.
- **Sleep-Safe Workspace File Manager (`/files`)**: Browse `/workspace`, drag-and-drop upload files and nested folders with conflict handling, download single files or streamed `.zip` archives, and safely extract `.zip` / `.tar.gz` archives directly from the 4-tab floating drawer or widescreen `/files` page — even while instances are sleeping.
- **Portable Backups**: Export and import `.dsh` or `.pi` workspace state in one click, compatible with local desktop setups.

## How It Works

```mermaid
flowchart LR
  User["Team Members & Admins (Browser)"] --> GW["Harness Cloud Single Binary<br/>Gateway · Auth · /admin · LLM Proxy"]
  GW --> LLM["Upstream LLM Providers<br/>(API Keys Hosted Safely)"]
  GW --> T1["Tenant A Isolated Runtime<br/>DSH / Pi + Shared /workspace"]
  GW --> T2["Tenant B Isolated Runtime<br/>DSH / Pi + Shared /workspace"]
```

## Supported Agents & Backends

| Workspace Engine | Route | Highlights |
|---|---|---|
| **DeepSeek Harness (`dsh`)** | `/w/dsh` | Unmodified standard `dsh --profile web`, desktop-compatible `.dsh` data, Browser Bridge support |
| **DeepSeek Super-agent (`superagent`)** | `/w/superagent` (`/s/<tenant>/`) | Isolated `dsh --profile superagent` with `gh` CLI, Keep-Alive + GitHub/Feishu webhook wake, and DSH `remoteAccess` `view`/`write` collaborator isolation |
| **Pi Web** | `/w/pi-web` | Web UI for `@earendil-works/pi-coding-agent`, shares `/workspace` & LLM catalog with DSH |
| **Pi Roam** | `/w/pi-roam` | Official Pi Roam workspace with automatic owner sign-in and optional invite sharing |

| Execution Backend | Flag | Best For |
|---|---|---|
| **Podman / Docker** | `--driver podman` | Recommended default for self-hosted teams (full DSH + Pi Agent + Super-agent support) |
| **Firecracker MicroVM** | `--driver firecracker` | Linux KVM hosts requiring VM-level kernel isolation |
| **CubeSandbox MicroVM** | `--driver cubesandbox` | Delegating tenant MicroVMs to a remote E2B-compatible CubeSandbox cluster |
| **Local Process** | `--driver local` | Fast local DSH & Super-agent development on macOS/Linux without building container images |

## Quick Start (Podman / Docker)

The fastest way to experience the full platform (**DeepSeek Harness + Pi Agent**) is with Podman or Docker.

### 1. Initialize submodules and build `deepseek-harness`

```sh
git submodule update --init --recursive
cd third_party/deepseek-harness && pnpm install && pnpm run build
cd ../..
```

### 2. Build the guest images

```sh
# DeepSeek Harness workspace image
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/harness-cloud-dsh:latest \
  third_party/deepseek-harness

# Pi Agent workspace image (Pi CLI + Pi Web + Pi Roam)
podman build \
  -f images/Containerfile.pi \
  -t localhost/harness-cloud-pi:latest \
  .

# Optional: DeepSeek Super-agent derivative image (adds gh CLI + dsh-superagent plugin)
podman build \
  -f images/Containerfile.superagent \
  --build-arg BASE_IMAGE=localhost/harness-cloud-dsh:latest \
  --build-context superagent=/path/to/dsh-superagent-prototype \
  -t localhost/harness-cloud-superagent:latest \
  .
```

### 3. Start Harness Cloud

```sh
go run ./cmd/harness-cloud \
  --driver podman \
  --listen 127.0.0.1:8090 \
  --data-dir ~/.harness-cloud-data \
  --image localhost/harness-cloud-dsh:latest \
  --pi-image localhost/harness-cloud-pi:latest \
  --admin-password change-me \
  --enable-pi
```

> **macOS note**: Keep `--data-dir` under `$HOME` (such as `~/.harness-cloud-data`), because `podman machine` only shares host paths under `/Users` by default.

### 4. Sign in and configure models

- **User Workspace**: Open `http://127.0.0.1:8090/auth/register` to create an account, pick a default engine, and manage your instance or backups at `/account`.
- **Admin Console**: Open `http://127.0.0.1:8090/admin` (username `admin`, password `change-me`) to add LLM providers, manage users and quotas, or hot-reload platform settings.

> Need containerized Compose deployment or fast local development? See the [Container Deployment Guide](docs/container-deployment.zh.md) (`deploy/compose.yaml`) or [Local Development Guide](docs/development.zh.md).

## Documentation

Most detailed operator and engineering guides are currently maintained in Chinese (`*.zh.md`):

| Category | Document | Description |
|---|---|---|
| **Deployment** | [Containerized Control Plane](docs/container-deployment.zh.md) | Docker / Rootless Podman Compose deployment (`deploy/compose.yaml`) & security boundaries |
| **Deployment** | [Runtime Drivers Deep Dive](docs/runtime-drivers.zh.md) | Comparison and internals of `local`, `podman`, and `firecracker` drivers |
| **Deployment** | [CubeSandbox MicroVM Driver](docs/cubesandbox-driver.zh.md) | Building templates, firewall guardrails, and operating remote MicroVMs |
| **Operations** | [Admin Console & LLM Guide](docs/admin-guide.zh.md) | Managing instances, dynamic config hot-reload, unified LLM catalog, and `/account` |
| **Configuration** | [Configuration & Production Checklist](docs/configuration.zh.md) | All CLI flags, env vars, 43 hot-reloadable fields, data layout, checklist & `dsh-cloud` upgrade notes |
| **Reference** | [HTTP Routes & API Reference](docs/api.zh.md) | Gateway routes, tenant portal API (`/cloud-api/v1/me/*`), and admin REST API |
| **Development** | [Architecture & Local Development](docs/development.zh.md) | System internals, repository layout, `--driver local`, `make check`, and Firecracker rootfs build |
| **Extensions** | [DSH Browser Bridge](https://github.com/zxrneu/dsh-browser-bridge) | Chrome extension & plugin for safe local browser automation from cloud workspaces |
| **Extensions** | [Guest Plugin Reference](guest-plugin/README.md) | `@deepseek-ai/dsh-cloud-guest` authentication and status probe plugin |
| **Design Note** | [Multi-User Orchestration Note](docs/2026-12-21-dsh-cloud-multi-user-orchestration.md) | Original architecture design note, trade-offs, and risk analysis |
