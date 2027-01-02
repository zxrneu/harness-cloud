# Harness Cloud

[![CI](https://github.com/zxrneu/harness-cloud/actions/workflows/ci.yml/badge.svg)](https://github.com/zxrneu/harness-cloud/actions/workflows/ci.yml)
![Go 1.27+](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)

[English](README.md) | 中文

**团队自托管的多租户云端 Coding Agent 平台。** 单二进制部署，为每位成员提供按需隔离的云端编程工作区（**DeepSeek Harness** 与 **Pi Agent**），内置统一模型代理、资源配额与 Web 管理台。

## 核心特性

- **多款编程 Agent，共享同一代码工作区**：在一个域名下随时切换 **DeepSeek Harness**、**Pi Web** 与 **Pi Roam**。各引擎配置互不干扰，同时共享租户的 `/workspace` 项目目录。
- **租户强隔离 + 空闲自动休眠**：每位成员独占隔离的容器或 MicroVM，支持 CPU、内存与磁盘配额限制；空闲时自动休眠释放资源，有访问或定时任务到期前自动唤醒。
- **统一模型网关与密钥隔离**：在 `/admin` 集中配置 DeepSeek、OpenAI、Anthropic、Google 等上游模型。真实 API Key 仅保存在宿主机，永不进入租户容器，支持按人计量 Token 配额，同时保留用户自带密钥（BYOK）。
- **单二进制开箱即用**：内置 SQLite 持久化、账户与 OIDC 登录、个人自助台（`/account`）和完整 Web 管理台（`/admin`），支持在线热更新配置，无需额外部署数据库或组件。
- **本地浏览器安全桥接**：内置 [**DSH Browser Bridge**](https://github.com/zxrneu/dsh-browser-bridge/blob/main/README.zh.md)，通过 Chrome 扩展把本机已授权标签页安全桥接到云端 Agent，直接复用本机登录态和内网环境，敏感操作全程可控。
- **应用端口预览与临时分享**：复用容器现有 `:3080` 通道自动探测并反代 DSH / Pi 实例内监听的 HTTP 与 WebSocket 开发服务（无需额外分配 IP、划网段或开放宿主机端口段）。纯 IP / 单域名部署默认开箱使用路径前缀（`/u/<tenant>/p/<port>/`），本地 `localhost` 自动启用 `*.localhost` 子域，生产配置 `--preview-base-domain` 后自动升级为单级通配子域隔离，同时支持管理员可控的 `1h / 24h / 7d` 可撤销临时分享链接。
- **休眠免唤醒工作区文件管理（`/files`）**：在悬浮抽屉「文件」Tab 或独立宽屏页 `/files` 直接浏览 `/workspace`、拖拽上传多文件与嵌套文件夹（支持覆盖/重命名/跳过冲突策略）、单文件下载、多选流式 `.zip` 打包与 `.zip`/`.tar.gz` 安全在线解压，基于 Go `os.OpenRoot` 强沙箱隔离，Podman/Local 下实例休眠态亦可直接读写。
- **数据便携迁移**：支持一键导出 / 导入 `.dsh` 与 `.pi` 配置和会话备份，与本地桌面端完全兼容。

## 工作原理

```mermaid
flowchart LR
  User["团队成员与管理员（浏览器）"] --> GW["Harness Cloud 单二进制控制面<br/>网关 · 认证 · /admin · 统一 LLM 代理"]
  GW --> LLM["上游 LLM 厂商<br/>（API Key 仅托管于宿主机）"]
  GW --> T1["租户 A 隔离实例<br/>DSH / Pi + 共享 /workspace"]
  GW --> T2["租户 B 隔离实例<br/>DSH / Pi + 共享 /workspace"]
```

## 支持的引擎与运行后端

| 工作区引擎 | 切换入口 | 特点 |
|---|---|---|
| **DeepSeek Harness (`dsh`)** | `/w/dsh` | 运行标准未分叉 `dsh --profile web`，兼容桌面端 `.dsh` 数据，支持 Browser Bridge |
| **DeepSeek Super-agent (`superagent`)** | `/w/superagent` (`/s/<tenant>/`) | 运行独立 `dsh --profile superagent`，内置 `gh` CLI、Keep-Alive 常驻 + GitHub/飞书 Webhook 唤醒，支持基于 DSH `remoteAccess` 的 `view`/`write` 协作者强隔离 |
| **Pi Web** | `/w/pi-web` | `@earendil-works/pi-coding-agent` Web 界面，与 DSH 共享 `/workspace` 及平台模型目录 |
| **Pi Roam** | `/w/pi-roam` | 官方 Pi Roam 工作区，支持自动 Owner 登录与按需开启的邀请协作 |

| 运行时后端 | 启动参数 | 适用场景 |
|---|---|---|
| **Podman / Docker** | `--driver podman` | 团队自托管默认推荐（完整支持 DSH + Pi Agent + Super-agent 引擎） |
| **Firecracker MicroVM** | `--driver firecracker` | 需要 Linux KVM 虚拟机级内核隔离的场景 |
| **CubeSandbox MicroVM** | `--driver cubesandbox` | 将租户 MicroVM 托管到远程 E2B 兼容 CubeSandbox 集群 |
| **本地进程模式** | `--driver local` | macOS / Linux 上免构建容器镜像，快速本地调试 DSH 与 Super-agent |

## 快速开始（Podman / Docker）

以下流程可快速体验完整的 **DeepSeek Harness + Pi Agent** 双引擎云端工作台。

### 1. 初始化子模块并构建 `deepseek-harness`

```sh
git submodule update --init --recursive
cd third_party/deepseek-harness && pnpm install && pnpm run build
cd ../..
```

### 2. 构建工作区镜像

```sh
# 构建 DeepSeek Harness 工作区镜像
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/harness-cloud-dsh:latest \
  third_party/deepseek-harness

# 构建 Pi Agent 工作区镜像（预装 Pi CLI、Pi Web 与 Pi Roam）
podman build \
  -f images/Containerfile.pi \
  -t localhost/harness-cloud-pi:latest \
  .

# 可选：构建 DeepSeek Super-agent 衍生镜像（基于 harness-cloud-dsh 叠加 gh CLI 与 dsh-superagent 插件）
podman build \
  -f images/Containerfile.superagent \
  --build-arg BASE_IMAGE=localhost/harness-cloud-dsh:latest \
  --build-context superagent=/path/to/dsh-superagent-prototype \
  -t localhost/harness-cloud-superagent:latest \
  .
```

### 3. 启动服务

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

> **macOS 提示**：`podman machine` 默认仅共享 `/Users` 下的宿主机路径，请保持 `--data-dir` 位于 `$HOME` 下（如默认的 `~/.harness-cloud-data`）。

### 4. 首次登录与配置模型

- **成员工作区**：打开 `http://127.0.0.1:8090/auth/register` 注册账号并选择默认引擎，随时在 `/account` 管理实例启停与数据备份。
- **管理员控制台**：打开 `http://127.0.0.1:8090/admin`（账号 `admin`，密码 `change-me`），配置上游 LLM 模型目录、管理成员配额或在线热更新系统参数。

> 如需使用 Docker / Podman Compose 容器化部署控制面，或免容器本地开发调试，请分别查阅 [控制面容器化部署指南](docs/container-deployment.zh.md)（[`deploy/compose.yaml`](deploy/compose.yaml)）和 [架构与本地开发指南](docs/development.zh.md)。

## 详细文档

| 分类 | 文档 | 内容简介 |
|---|---|---|
| **部署运维** | [控制面容器化部署指南](docs/container-deployment.zh.md) | Linux Rootless Podman / Docker Compose / macOS 部署方式与安全边界 |
| **部署运维** | [运行时驱动原理与选型](docs/runtime-drivers.zh.md) | `local`、`podman`、`firecracker` 驱动实现原理、对比与选型建议 |
| **部署运维** | [CubeSandbox 驱动指南](docs/cubesandbox-driver.zh.md) | 远程 MicroVM 模板制作、防火墙护栏与运维流程 |
| **管理使用** | [管理控制台与模型管理指南](docs/admin-guide.zh.md) | `/admin` 实例运维、动态配置中心、统一 LLM 目录与 `/account` 自助台 |
| **配置清单** | [配置参考与生产检查清单](docs/configuration.zh.md) | 全量 CLI/环境变量、43 项热更新字段、数据目录、生产清单与 `dsh-cloud` 平滑升级 |
| **接口参考** | [HTTP 路由与 API 参考](docs/api.zh.md) | 网关路由、租户自助 Portal API（`/cloud-api/v1/me/*`）与管理员 REST API |
| **架构开发** | [架构细节与本地开发指南](docs/development.zh.md) | 架构要点、仓库目录结构、`--driver local`、`make check` 与 Firecracker rootfs 构建 |
| **扩展组件** | [DSH Browser Bridge](https://github.com/zxrneu/dsh-browser-bridge/blob/main/README.zh.md) | 本地 Chrome 浏览器安全桥接扩展与插件使用说明 |
| **扩展组件** | [Guest 插件说明](guest-plugin/README.zh.md) | `@deepseek-ai/dsh-cloud-guest` 网关鉴权与状态探针说明 |
| **设计笔记** | [多用户编排架构设计笔记](docs/2026-12-21-dsh-cloud-multi-user-orchestration.zh.md) | 早期架构设计背景、备选方案权衡与风险分析 |
