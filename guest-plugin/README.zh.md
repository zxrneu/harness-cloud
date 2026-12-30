---
description: "用于在 dsh-cloud 容器与 MicroVM 中运行标准 dsh --profile web 的网关私有凭证鉴权与编排器活跃状态探针。"
kind: "package-reference"
---

# @deepseek-ai/dsh-cloud-guest

[English](README.md) | 中文

## 概述

使用每次实例启动生成的私有密钥校验来自 `dsh-cloud` 网关的代理请求，并向云端编排器提供受密钥保护的就绪状态、活跃任务与定时唤醒时间快照。在未分叉的标准 `dsh --profile web --no-open` 实例上通过 [`images/cloud-guest.patch.yml`](../images/cloud-guest.patch.yml) 叠加挂载，使每个租户在隔离的 Podman 容器、Firecracker MicroVM 或本地进程内运行完整标准 DeepSeek Harness。

## 目录

- [使用本包](#use-this-package)
- [理解实现](#understand-the-implementation)
- [模型体验](#model-experience)
- [已知限制与延后工作](#known-limitations-and-deferred-work)

-----

<a id="use-this-package"></a>
## 使用本包

在 `dsh-cloud` 容器、MicroVM 或本地进程启动标准 Web 服务时，通过 `dsh --profile web --no-open --patch <path>` 加载 [`images/cloud-guest.patch.yml`](../images/cloud-guest.patch.yml)。该补丁挂载 `@deepseek-ai/dsh-cloud-guest`，禁用仅本地桌面有效的 `open-in-app`、`ui-open-in-app`、`authentication-token` 与 `remote-connection`，禁用官方 DeepSeek 账号登录与首次凭证引导（`deepseek-account`、`llm-deepseek-account`、`ui-settings-account`、`ui-account-notifications`、`deepseek-chat-import` 以及 `ui-settings-models.credentialOnboarding: false`）以便由 `/admin` 统一管理模型目录，关闭 `web-runtime` 的启动 URL 打印与自动拉起浏览器，并保留 `directory-picker-auto` 以在无显示器的 Linux 容器内自动启用页内目录选择器。

补丁默认从环境变量 `DSH_CLOUD_SECRET_FILE`（默认 `/run/dsh-cloud/gateway-secret`）读取 `secretFile`，调试时可通过 `DSH_CLOUD_KEEP_SECRET_FILE=1` 关闭读取后自动删除。

| 字段 | 默认值 | 含义 |
|---|---|---|
| `secretFile` | 必填 | 存放单次启动 base64url 网关密钥（至少 32 字符）的临时文件绝对路径 |
| `unlinkSecretFile` | `true` | 将密钥读入插件闭包内存后立即删除 `secretFile` |
| `secretHeader` | `x-dsh-cloud-gateway-secret` | 代理请求与状态探针做常量时间校验的小写 HTTP 请求头名 |
| `statusPath` | `/_dsh_cloud/status` | 向编排器返回就绪状态、活跃任务与最近定时任务的精确路径 |

-----

<a id="understand-the-implementation"></a>
## 理解实现

插件激活时，`apply()` 读取 `secretFile` 并在 `unlinkSecretFile` 为 `true` 时立即 `unlink`，校验密钥不少于 32 个 base64url 字符，创建 `owner` 身份的 `PeerScope`（`principal: { kind: 'owner' }`），并向 `ctx.connection.authentication` 注册常量时间请求头校验器。重复拼接的请求头会被拒绝；插件卸载时自动撤回校验器并销毁该 Peer。

插件同时向 `ctx.webServer` 注册 `auth: 'anonymous'` 的 `statusPath` 路由，以便宿主机编排器在无浏览器 Cookie 时探测回环或容器端口，同时在处理器内部强制校验相同的网关私有密钥（不匹配返回 `401`，非 `GET`/`HEAD` 返回 `405`）。`inspectCloudGuestStatus()` 检查 `ctx.agents`、`ctx.jobs`、`ctx.terminalController`（覆盖活跃 Agent 与已加载 Session）以及 `ctx.schedule` 中最早的活跃定时任务，返回 `{ ready: true, activeTasks, activity, nextScheduledAt }`。

针对**应用端口预览**，插件还会通过前置 `webserver/authorize` 监听器在同一 `:3080` 通道挂载 3 个受网关密钥保护的内部路由：`GET /_dsh_cloud/ports`（Linux 下直读 `/proc/net/tcp{,6}`、非 Linux 降级 `lsof`，自动过滤 `<1024` 与平台保留端口 `3080/30141/8799/49983`）、`ANY /_dsh_cloud/port/<port>/*`（流式回环 HTTP 代理，自动重写 `Host`/`Origin` 以兼容 Vite 6+，未监听时返回 `X-Harness-Preview-Error: upstream_refused`）以及 `UPGRADE /_dsh_cloud/port-ws`（基于 `x-dsh-cloud-preview-port` 与 `x-dsh-cloud-preview-path` 头的双向 WebSocket 隧道）。

-----

<a id="model-experience"></a>
## 模型体验

无；本插件仅负责校验网关 HTTP 请求与响应编排器健康探针，不向模型注入提示词、工具或会话事件。

#### KV Cache 影响

无；本插件不会修改系统提示词，也不会改变模型请求前缀。

## 已知限制与延后工作

<a id="known-limitations-and-deferred-work"></a>

- **多 Principal 协作者隔离（基于 `@deepseek-ai/dsh-api-remote-access`）**——网关验证完用户权限后，剥离客户端伪造的 `x-dsh-cloud-*` 请求头并权威注入 `x-dsh-cloud-actor` 与 `x-dsh-cloud-role`（`owner` | `collaborator-view` | `collaborator-write`）。Owner 继续使用 `owner` Peer；协作者获得独立非 owner `PeerScope`，由默认拒绝策略严格屏蔽 `terminal/*`、`workspaceFiles/*`、`pluginManager/*`、`settings/*`、`credentials/*`、`account/*` 与 `job/kill`，并按档位开放只读或 Super-agent 协作方法。移除或降级协作者时，编排器调用 `POST /_dsh_cloud/peers/revoke` 立即销毁其活跃 Peer 并触发 `remoteAccess.invalidate()`。
- **一次性密钥文件删除后无法原地无感重载**——当 `unlinkSecretFile` 为 `true` 时，若在同一进程内重载本插件，需由编排器先重新写入新的密钥文件。
