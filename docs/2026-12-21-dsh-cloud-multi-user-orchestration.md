# Agent Note: dsh-cloud multi-user isolation and lightweight orchestration

Status: proposed

English | [中文](2026-12-21-dsh-cloud-multi-user-orchestration.zh.md)

## Problem

Standard DeepSeek Harness (`dsh --profile web` and Desktop) is architected as a single-owner Host process bound to one `$DSH_HOME`. Hosting multiple users on shared cloud infrastructure requires strict filesystem, process, network, and credential isolation without forking core DSH runtime behavior, breaking Desktop `$DSH_HOME` compatibility, or introducing Kubernetes and distributed-storage operational overhead.

## Proposal

Run unmodified `dsh --profile web --no-open` on demand inside one isolated runtime instance per tenant (`1 user : 1 persistent /home/dsh volume : 1 Podman container or Firecracker MicroVM`), orchestrated by a lightweight single-binary Go control plane under top-level `cloud/` and a thin Cordis overlay plugin `@deepseek-ai/dsh-cloud-guest` under `packages/experimental/cloud-guest`.

- **Isolation and dual-layer sandboxing**: `RuntimeDriver` unifies `PodmanDriver` (Phase 1, rootless isolated network namespace + cgroups + automatic inner `Landlock`) and `FirecrackerDriver` (Phase 2 Linux KVM, read-only rootfs exported from the same OCI image + per-tenant sparse `ext4` `/dev/vdb` + `virtio-vsock` ingress + `nftables` TAP blocking East-West, RFC1918, and `169.254.169.254` while allowing public egress and the host LLM proxy). Inner `dsh-sandbox-local` remains active in both modes so agent commands cannot mutate `/home/dsh/.dsh`.
- **Single-domain `/u/<tenant>/` gateway and secret passthrough**: The gateway enforces OIDC/JWT authentication and strict tenant matching (`403` on cross-tenant access), redirects `/u/<tenant>` to `/u/<tenant>/`, strips the prefix, rewrites `Set-Cookie` to `Path=/u/<tenant>/`, scrubs client `x-dsh-cloud-*` headers, and injects a per-boot 256-bit secret verified by `@deepseek-ai/dsh-cloud-guest` (whose secret file is unlinked immediately on startup).
- **Host LLM egress proxy**: Containers receive a per-boot `dsh_vt_*` virtual token and internal `DEEPSEEK_BASE_URL`; the host proxy enforces tenant quotas and swaps in the platform `DEEPSEEK_API_KEY` so tenant shells can never exfiltrate platform keys, while standard `Settings -> Models` remains available for user BYOK keys.
- **Scale-to-zero and schedule wake**: The orchestrator stops idle instances only after gateway inactivity and a guest `/_dsh_cloud/status` confirmation that `activeTasks` is false (`ctx.agents`, `ctx.jobs`, `ctx.terminalController`), persists `nextScheduledAt` from `ctx.schedule` in SQLite, and wakes stopped instances ahead of due schedules.
- **Desktop compatibility**: The shared OCI image ships Desktop-equivalent Python/Office libraries and LibreOffice; `/cloud-api/v1/me/dsh-home/{export,import}` quiesces and stops the tenant instance before streaming or atomically swapping Desktop-compatible `.dsh` archives.

## Alternatives considered

**Multi-tenant single Node.js DSH Host process.** Sharing one Cordis/Node process across tenants breaks `$DSH_HOME` ownership, plugin installation isolation, subprocess UID confinement, and PTY/MCP isolation.

**Per-workspace container instances.** Splitting one user across multiple concurrent containers fragments `$DSH_HOME`, breaks cross-workspace session search and shared profile plugins, and causes lock contention on `storages/` and `profiles/`.

**Kubernetes plus NFS/Ceph control plane.** Adds heavy cluster dependencies and breaks POSIX/SQLite WAL semantics needed by `$DSH_HOME`, whereas SQLite with node-pinned local volumes and optional cold archive backup fits lightweight self-hosted and cloud nodes.

## Acceptance criteria

- `@deepseek-ai/dsh-cloud-guest` passes unit tests for one-time secret unlinking, constant-time authentication, and live agent/job/terminal/schedule status reporting.
- `cloud/` Go tests pass with `-race` covering cross-tenant `403` isolation, `/u/<tenant>/` prefix stripping, cookie rewriting, WebSocket tunneling, singleflight cold-start, active-task stop protection, schedule wakeups, LLM virtual-token revocation/quota, and path-traversal rejection during `$DSH_HOME` import.
- Repository `typecheck`, `lint`, `build`, `hygiene`, and `test:docs` pass cleanly with `cloud/` outside `apps/` and `packages/`.

## Risks

Single-domain `/u/<tenant>/` routing shares browser `localStorage` across accounts if one person switches tenants inside the same browser profile; operators testing multiple tenants should use separate browser profiles. Phase 2 Firecracker VMM execution requires Linux `/dev/kvm` verification before production untrusted multi-tenant rollout.
