---
description: "Cloud guest authentication provider and orchestrator status probe for dsh-cloud containers and MicroVMs running standard dsh --profile web."
kind: "package-reference"
---

# @deepseek-ai/dsh-cloud-guest

English | [中文](README.zh.md)

## Summary

Authenticate proxied `dsh-cloud` gateway requests with a per-boot private secret and expose a secret-authenticated readiness, active-task, and schedule snapshot to the cloud orchestrator. Mount this package through [`images/cloud-guest.patch.yml`](../images/cloud-guest.patch.yml) over an unmodified `dsh --profile web --no-open` instance so every tenant runs standard DeepSeek Harness inside an isolated Podman container, Firecracker MicroVM, or local process.

## Table of Contents

- [Use this package](#use-this-package)
- [Understand the implementation](#understand-the-implementation)
- [Model Experience](#model-experience)
- [Known Limitations and Deferred Work](#known-limitations-and-deferred-work)

-----

<a id="use-this-package"></a>
## Use this package

Pass [`images/cloud-guest.patch.yml`](../images/cloud-guest.patch.yml) to `dsh --profile web --no-open --patch <path>` inside a `dsh-cloud` container, MicroVM, or local process. The overlay mounts `@deepseek-ai/dsh-cloud-guest`, disables host-local `open-in-app`, `ui-open-in-app`, `authentication-token`, and `remote-connection`, disables official DeepSeek Account login and first-run credential onboarding (`deepseek-account`, `llm-deepseek-account`, `ui-settings-account`, `ui-account-notifications`, `deepseek-chat-import`, and `ui-settings-models.credentialOnboarding: false`) so LLM providers are managed centrally by `/admin`, silences startup URL printing and browser opening on `web-runtime`, and keeps `directory-picker-auto` so headless Linux containers automatically serve the in-page directory browser.

The patch reads `DSH_CLOUD_SECRET_FILE` (default `/run/dsh-cloud/gateway-secret`) for `secretFile` and `DSH_CLOUD_KEEP_SECRET_FILE=1` to disable unlinking during debugging.

| Field | Default | Meaning |
|---|---|---|
| `secretFile` | required | Absolute path of the ephemeral file carrying the per-boot base64url gateway secret (at least 32 characters) |
| `unlinkSecretFile` | `true` | Delete `secretFile` immediately after reading it into plugin closure memory |
| `secretHeader` | `x-dsh-cloud-gateway-secret` | Lowercase HTTP header verified in constant time for proxied requests and status probes |
| `statusPath` | `/_dsh_cloud/status` | Exact HTTP pathname returning the orchestrator readiness, activity, and next schedule snapshot |

-----

<a id="understand-the-implementation"></a>
## Understand the implementation

At activation, `apply()` reads `secretFile`, unlinks it when `unlinkSecretFile` is true, validates that the secret is at least 32 base64url characters, creates an owner `PeerScope` (`principal: { kind: 'owner' }`), and registers a constant-time header verifier on `ctx.connection.authentication`. Duplicate comma-joined header values are rejected. Disposing the plugin withdraws the verifier and disposes the owner Peer.

The plugin also registers `statusPath` on `ctx.webServer` with `auth: 'anonymous'` so the host orchestrator can poll loopback or container endpoints without browser cookies, while enforcing the same constant-time gateway secret check inside the handler (returning `401` on mismatch and `405` for methods other than `GET`/`HEAD`). `inspectCloudGuestStatus()` inspects `ctx.agents`, `ctx.jobs`, `ctx.terminalController` (across live agents and loaded sessions), and the earliest active task in `ctx.schedule` to report `{ ready: true, activeTasks, activity, nextScheduledAt }`.

For **App Port Preview**, the plugin prepends a `webserver/authorize` listener and mounts three additional secret-authenticated routes on the same `:3080` channel: `GET /_dsh_cloud/ports` (reads `/proc/net/tcp{,6}` on Linux or `lsof` fallback, filtering `<1024` and reserved platform ports `3080, 30141, 8799, 49983`), `ANY /_dsh_cloud/port/<port>/*` (streaming loopback HTTP proxy with `Host`/`Origin` rewriting for Vite 6+ compatibility and `X-Harness-Preview-Error: upstream_refused` on `ECONNREFUSED`), and `UPGRADE /_dsh_cloud/port-ws` (bidirectional WebSocket tunnel using `x-dsh-cloud-preview-port` and `x-dsh-cloud-preview-path`).

-----

<a id="model-experience"></a>
## Model Experience

None, as this plugin authenticates gateway HTTP requests and answers orchestrator health probes without adding model prompts, tools, or session events.

#### KV Cache effect

None; this plugin neither modifies system prompts nor alters model request prefixes.

## Known Limitations and Deferred Work

<a id="known-limitations-and-deferred-work"></a>

- **Multi-Principal collaborator isolation (via `@deepseek-ai/dsh-api-remote-access`)** — After verifying the user's session and role, the gateway strips spoofed `x-dsh-cloud-*` headers and injects authoritative `x-dsh-cloud-actor` and `x-dsh-cloud-role` (`owner` | `collaborator-view` | `collaborator-write`). Owners use the `owner` Peer, whereas collaborators receive dedicated non-owner `PeerScope`s governed by a default-deny `remoteAccess` policy that blocks `terminal/*`, `workspaceFiles/*`, `pluginManager/*`, `settings/*`, `credentials/*`, `account/*`, and `job/kill` while exposing tier-appropriate read or Super-agent actions. Removing or downgrading a collaborator triggers a secret-authenticated `POST /_dsh_cloud/peers/revoke` call that immediately disposes the active Peer and invalidates `remoteAccess`.
- **One-time secret file prevents in-place plugin reload without a fresh secret** — When `unlinkSecretFile` is true, reloading the plugin in the same process requires the orchestrator to supply a new secret file first.
