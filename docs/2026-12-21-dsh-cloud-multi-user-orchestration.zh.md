# Agent Note：dsh-cloud 多用户隔离与轻量编排架构

Status: proposed

[English](2026-12-21-dsh-cloud-multi-user-orchestration.md) | 中文

## 问题

标准 DeepSeek Harness（`dsh --profile web` 与桌面端）采用绑定单一 `$DSH_HOME` 的单所有者 Host 进程模型。在云端多用户场景下，需要提供严格的文件系统、进程、网络与凭证隔离，同时不能分叉核心 DSH 运行时、不能破坏与桌面端 `$DSH_HOME` 的数据兼容，也不能引入 Kubernetes 与分布式存储的沉重运维依赖。

## 提案

为每个租户按需运行一个未分叉的标准 `dsh --profile web --no-open` 隔离实例（1 个用户对应 1 份持久化 `/home/dsh` 卷与 1 个 Podman 容器或 Firecracker MicroVM），由顶层 `cloud/` 目录下的轻量单二进制 Go 控制面统一编排，并在容器内通过 `packages/experimental/cloud-guest`（`@deepseek-ai/dsh-cloud-guest`）挂载薄叠加补丁。

- **隔离与双层沙箱**：`RuntimeDriver` 统一抽象 `PodmanDriver`（Phase 1，独立用户态网络命名空间 + cgroups + 内层自动降级 `Landlock`）与 `FirecrackerDriver`（Phase 2 Linux KVM，同源 OCI 导出的只读 rootfs + 每租户稀疏 `ext4` `/dev/vdb` + `virtio-vsock` 入向 + `nftables` TAP 阻断横向流量、RFC1918 私网与 `169.254.169.254`，放行公网与宿主 LLM 代理）。两种模式下容器内 `dsh-sandbox-local` 保持启用，防止 Agent 命令篡改 `/home/dsh/.dsh`。
- **单域名 `/u/<tenant>/` 网关与私有凭证直通**：网关执行 OIDC/JWT 统一鉴权与严格租户归属校验（跨租户返回 `403`），将裸路径 `/u/<tenant>` 重定向至 `/u/<tenant>/`，剥离路径前缀并改写 `Set-Cookie` 为 `Path=/u/<tenant>/`，清洗客户端伪造的 `x-dsh-cloud-*` 头后注入每启动 256-bit 私有密钥，由 `@deepseek-ai/dsh-cloud-guest` 校验放行（启动读取后立即删除密钥文件）。
- **宿主侧 LLM 出口代理**：容器仅持有每启动周期的 `dsh_vt_*` 虚拟 Token 与内部 `DEEPSEEK_BASE_URL`，由宿主机代理校验配额并代填平台主 `DEEPSEEK_API_KEY`，杜绝租户终端窃取平台密钥，同时保留 `Settings -> Models` 个人 BYOK 配置能力。
- **空闲 Scale-to-Zero 与定时唤醒**：编排器仅在网关流量空闲且 `/_dsh_cloud/status` 确认 `activeTasks` 为 `false`（检查 `ctx.agents`、`ctx.jobs`、`ctx.terminalController`）后优雅停机，将 `ctx.schedule` 的 `nextScheduledAt` 写入 SQLite，并在到期前自动拉起休眠实例。
- **桌面端兼容**：共享 OCI 镜像预置与桌面端等价的 Python/Office 依赖库与 LibreOffice；`/cloud-api/v1/me/dsh-home/{export,import}` 在静默停机后流式导出或原子替换与桌面端 `~/.dsh` 兼容的归档。

## 考虑过的替代方案

**单 Node.js DSH Host 进程内做多租户。** 共享同一 Cordis/Node 进程会破坏 `$DSH_HOME` 归属、插件安装隔离、子进程 UID 隔离以及 PTY/MCP 安全边界。

**按工作区拆分为多个独立容器。** 同一用户分散在多个并发容器中会割裂 `$DSH_HOME`、破坏跨工作区会话检索与共享插件配置，并在 `storages/` 与 `profiles/` 上产生锁冲突。

**Kubernetes 加 NFS/Ceph 控制面。** 引入高昂集群依赖并破坏 `$DSH_HOME` 依赖的本地 POSIX 与 SQLite WAL 语义；SQLite 加节点亲和本地卷配合停机冷备更契合轻量编排目标。

## 验收标准

- `@deepseek-ai/dsh-cloud-guest` 通过一次性密钥文件销毁、常量时间鉴权与活跃 Agent/Job/Terminal/Schedule 状态上报单元测试。
- `cloud/` Go 测试在 `-race` 下全部通过，覆盖跨租户 `403` 隔离、`/u/<tenant>/` 前缀剥离、Cookie 改写、WebSocket 隧道、单飞冷启动、活跃任务停机保护、定时任务唤醒、LLM 虚拟 Token 吊销与配额限制，以及 `$DSH_HOME` 导入路径穿越拦截。
- 仓库 `typecheck`、`lint`、`build`、`hygiene` 与 `test:docs` 在 `cloud/` 位于 `apps/` 与 `packages/` 之外的前提下全部通过。

## 风险

单域名 `/u/<tenant>/` 路由下，若同一用户在同一浏览器 Profile 内切换登录不同租户账号，前端非敏感 UI 偏好会共享同源 `localStorage`；测试多租户建议使用独立浏览器 Profile。Phase 2 Firecracker VMM 需在 Linux `/dev/kvm` 宿主机完成实装与压测后再用于公有云不可信多租户生产部署。
