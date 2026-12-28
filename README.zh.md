# Harness Cloud (`harness-cloud`) — 轻量多 Agent 云端编排器

[English](README.md) | 中文

## 概述

`harness-cloud`（原名 `dsh-cloud`）是单二进制 Go 控制面、反向代理网关与宿主侧 LLM 出口代理，用于在每租户隔离的运行时内按需编排多款 Coding Agent Harness：

- **DeepSeek Harness (`dsh`)**：运行未分叉的标准 `dsh --profile web`（挂在 `/u/<tenant>/`），每租户独占持久化 `/home/harness` 卷（含 `.dsh/`）与共享 `/workspace` 工作区目录。
- **Pi Agent (`pi`)**：内置 `@earendil-works/pi-coding-agent`（`pi` CLI）、`@agegr/pi-web`（`/w/pi-web`）与官方 **Pi Roam**（`/w/pi-roam`，含自动 Owner SSO 登录），每租户独占独立持久化 `pi-home` 卷（挂在 `/home/harness`，含 `.pi/agent` 与 `.config/pi`），同时与 DSH 共享租户 `/workspace` 项目目录、磁盘/Token 配额和宿主侧 LLM 代理，可同租户并发运行与一键切换。

支持四种隔离运行后端：
- **Phase 1 — Podman / Docker（`--driver podman`）**：非特权每租户容器，支持 DSH 与 Pi Agent 双引擎，具备 cgroup 资源配额、pasta 隔离网络与容器内二次沙箱。
- **Phase 2 — Firecracker MicroVM（`--driver firecracker`）**：面向 Linux KVM 宿主机的轻量虚拟机，使用只读 `ext4` rootfs、每租户稀疏 `ext4` `/home/harness` 与可选 `/workspace`、`virtio-vsock` 入口通道与 `nftables` TAP 出口隔离（`bwrap` + `Landlock`）。
- **CubeSandbox MicroVM（`--driver cubesandbox`）**：通过纯 Go 直连 E2B 兼容 CubeAPI 与 CubeProxy/`envd` 托管远程 KVM MicroVM，支持同机与跨机部署、`cubecow` 停 `dsh` + `Pause/Resume` 持久化、TTL 自动续期、远程 `$DSH_HOME` 导出/导入与在线日志/磁盘用量统计（详见 [`docs/cubesandbox-driver.zh.md`](docs/cubesandbox-driver.zh.md)）。
- **本地开发模式（`--driver local`）**：以每租户独立宿主机 Node.js 子进程运行标准 `dsh --profile web`，方便在 macOS 或 Linux 上免构建镜像快速迭代。

> **向后兼容**：所有 `HARNESS_CLOUD_*` 环境变量均自动回退兼容旧版 `DSH_CLOUD_*`；升级已有节点时自动复用 `~/.dsh-cloud-data` 与 `dsh-cloud.sqlite` 及现有会话 Cookie，零中断平滑升级。

## 架构要点

- **每租户配置隔离 + 工作区共享**：1 个租户拥有各自独立的引擎家目录（DSH 为 `home/`，Pi Agent 为 `pi-home/`，容器内均挂在 `/home/harness`），同时共享一份 `workspaces/` 项目代码卷（容器内均挂在 `/workspace`，默认工作目录 `/workspace/default`），实例可独立按需启停并共享租户磁盘/Token 配额。
- **单域名多工作区网关**：DSH 挂载在 `/u/<tenant>/`；Pi Web 与 Pi Roam 通过 `/w/pi-web`、`/w/pi-roam` 切换并复用根路径 `/`（含确定性子路径路由、Pi Roam 自动 Owner SSO、PWA Service Worker 隔离、双向 WebSocket 隧道、单飞冷启动合并与唤醒等待页）。
- **统一鉴权与上游私有凭证直通**：网关校验 HS256 网关会话 Cookie 或 RS256 OIDC JWT（经 JWKS 验签），跨租户访问直接返回 `403`，清洗外部伪造的 `x-dsh-cloud-*` 头后注入每次启动随机生成的 256-bit 私有密钥，分别由 DSH [`@deepseek-ai/dsh-cloud-guest`](guest-plugin/README.zh.md) 与 Pi [`pi-guest-shim`](pi-guest-shim/server.mjs) 做常量时间校验。
- **宿主侧 LLM 出口代理与统一模型管理**：按 `(tenant, agentType)` 签发每启动周期的 `dsh_vt_*` 虚拟 Token。支持单上游回退（`DEEPSEEK_API_KEY` + `HARNESS_CLOUD_UPSTREAM_LLM_URL`）及 `/admin` 统一配置的多厂商模型目录（自动分别渲染 DSH `cloud-llm.patch.yml` 与 Pi `models.json`，使用 `$DEEPSEEK_API_KEY` 环境变量插值且保留用户 BYOK 配置）。
- **空闲 Scale-to-Zero 与定时唤醒**：仅在网关无流量且 `/_dsh_cloud/status` 确认 `activeTasks: false` 时优雅停机，持久化 `nextScheduledAt` 至 SQLite，并在任务到期前自动拉起休眠实例。
- **数据备份与迁移**：支持 `$DSH_HOME`（`/cloud-api/v1/me/dsh-home/export|import`）与 Pi `.pi` 目录（`/cloud-api/v1/me/pi-home/export|import`）静默导出/安全导入。

## 仓库目录结构

```text
.
├── cmd/harness-cloud/      # CLI 入口与 HTTP 服务装配
├── internal/
│   ├── admin/              # /admin 管理控制台（TypeScript 源码 frontend/src/ -> go:embed assets/）与 instances*/config*/llm/* 接口
│   ├── auth/               # HS256 会话 Cookie、RS256 OIDC JWKS、默认工作区偏好与独立管理员鉴权
│   ├── config/             # CLI 参数、HARNESS_CLOUD_*（兼容 DSH_CLOUD_*）环境变量与 runtime-config.json 动态覆盖
│   ├── gateway/            # /u/<tenant>/、/w/{workspace}、根路径 Pi 路由、WebSocket 隧道、悬浮壳层与唤醒页
│   ├── llmproxy/           # 宿主侧多引擎虚拟 Token LLM 出口代理与租户共享 Token 计量
│   ├── orchestrator/       # 多引擎实例生命周期、单飞冷启动、空闲回收、定时唤醒、DSH/Pi LLM 配置渲染
│   ├── portal/             # /account 个人工作台、/cloud-api/v1/me/* 生命周期与 .dsh / .pi 备份恢复
│   ├── runtime/            # RuntimeDriver / MultiAgentDriver 抽象：podman、firecracker、cubesandbox、local
│   └── store/              # SQLite WAL 持久化（tenants、复合主键 instances、users、llm_providers）
├── guest-plugin/           # @deepseek-ai/dsh-cloud-guest Cordis 插件（鉴权 + /_dsh_cloud/status）
├── pi-guest-shim/          # Pi Agent 容器内轻量网关层（:3080 鉴权、懒启动 pi-web/pi-roam、Roam SSO、models.json 合并）
├── images/                 # DSH Containerfile、Pi Containerfile.pi、控制面 Containerfile.cloud 与入口脚本
├── deploy/                 # Compose 部署模板（podman-socket / docker-socket）与环境变量样例
├── third_party/
│   └── deepseek-harness/   # Git Submodule：未分叉的标准 deepseek-harness 运行时
└── docs/                   # 架构设计文档
```

## 快速开始

### 准备子模块（`deepseek-harness`）

本仓库通过 Git Submodule 管理未分叉的 `deepseek-harness`（位于 `third_party/deepseek-harness`），首次克隆后请先初始化子模块并构建产物：

```sh
git submodule update --init --recursive
cd third_party/deepseek-harness && pnpm install && pnpm run build
cd ../..
```

### 方式 A：本地进程模式（DSH 开发调试最快）

直接基于子模块 `third_party/deepseek-harness` 启动 `harness-cloud`，无需构建容器镜像（`local` 驱动会自动探测 `third_party/deepseek-harness`，也支持通过 `--dev-repo-mount` 覆盖）：

```sh
go run ./cmd/harness-cloud \
  --driver local \
  --listen 127.0.0.1:8090 \
  --data-dir /tmp/harness-cloud-data
```

### 方式 B：Podman / Docker 模式（推荐：完整支持 DSH + Pi Agent）

```sh
# 1. 构建 DSH Guest OCI 镜像（请确保已先在 third_party/deepseek-harness 执行 pnpm run build）
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/harness-cloud-dsh:latest \
  third_party/deepseek-harness

# 2. 构建 Pi Agent Guest OCI 镜像（预装 pi CLI、@agegr/pi-web 与官方 Pi Roam）
podman build \
  -f images/Containerfile.pi \
  -t localhost/harness-cloud-pi:latest \
  .

# 3. 启动 harness-cloud（同时启用 DSH 与 Pi Agent）
go run ./cmd/harness-cloud \
  --driver podman \
  --listen 127.0.0.1:8090 \
  --data-dir ~/.harness-cloud-data \
  --image localhost/harness-cloud-dsh:latest \
  --pi-image localhost/harness-cloud-pi:latest \
  --enable-pi
```

> **macOS 提示**：`podman machine` 默认仅共享 `/Users` 下的宿主机路径（不挂载 `/tmp`），因此请将 `--data-dir` 设在 `$HOME` 下（如默认的 `~/.harness-cloud-data`）。

### 方式 C：容器化运行控制面（宿主机 Socket 兄弟容器，免特权）

`harness-cloud` 控制面本身也可打包为极简镜像（~50MB，内置 `podman-remote` 与 `docker-cli`），挂载宿主机 `podman.sock` 或 `docker.sock` 编排租户容器，无需 `--privileged` 也无需嵌套存储：

```sh
# 1. 构建控制面镜像
podman build -f images/Containerfile.cloud -t localhost/harness-cloud:latest .

# 2. Linux Rootless Podman（推荐：保留 pasta 零共享网桥隔离）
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

Docker Compose、macOS Docker Desktop / Podman Machine 与生产配置详情请参见 [`docs/container-deployment.zh.md`](docs/container-deployment.zh.md) 与 [`deploy/compose.yaml`](deploy/compose.yaml)。

### 首次登录与管理控制台

- **租户工作区**：在浏览器打开 `http://127.0.0.1:8090/auth/register` 注册账号并选择默认工作区（DeepSeek Harness / Pi Web / Pi Roam），登录后可随时通过 `/w/dsh`、`/w/pi-web`、`/w/pi-roam` 或工作区右上角悬浮胶囊一键切换，并可在 `/account` 管理实例启停、`.dsh` / `.pi` 备份恢复与账户安全。
- **管理员控制台**：打开 `http://127.0.0.1:8090/admin` 并使用配置的 `--admin-username` / `--admin-password`（或 `HARNESS_CLOUD_ADMIN_TOKEN`）登录，访问「实例管理」「用户管理」「动态配置」「统一 LLM」「节点概览」五大模块，支持深色 / 浅色 / 跟随系统主题切换。

## 管理控制台：实例管理、动态配置与统一 LLM

### 实例管理（`/admin#instances`）

管理员可通过 `/admin`（默认落地页）或 `/cloud-api/v1/admin/instances*` REST 接口管理全部租户实例：

- **全景监控与实时探针**：汇总总租户数、运行中/已停止/过渡态实例数、活跃任务数与累计 Token 消耗，提供状态筛选、搜索与页面可见感知的 5 秒智能自动轮询（支持暂停）。对运行中实例并发限流探测 `/_dsh_cloud/status`，实时展示 `runningAgents`、`queuedAgents`、`activeJobs` 与 `runningTerminals` 细分指标。
- **单实例生命周期控制**：支持单个租户启动、停止与重启；遇到活跃任务时默认返回 `409 Conflict` 并引导二次确认强制执行（`?force=1`）。
- **租户预创建与实时配额管理**：支持预创建租户（可自定义初始 LLM Token / 磁盘配额及勾选“创建后立即启动”）；在详情抽屉内可随时修改单租户 `llmTokenQuota`、`diskQuotaBytes` 或一键重置已用 Token（Token 配额调整与归零立即在 `llmproxy` 生效）。
- **按需磁盘占用与运行日志**：支持按需扫描数据卷大小与文件数（`GET .../disk-usage`），并支持查看最近实例输出日志（`GET .../logs?tail=200`：`podman` 驱动调用 `podman logs`，`local` 驱动读取有界内存环形缓冲，`firecracker` Phase 1 友好提示暂不支持）。
- **双模式安全删除**：先停止/静默实例并清理数据库控制面记录与 `runtime-secrets/<tenant>`。默认保留宿主机租户数据卷；勾选“同时彻底删除宿主机数据卷”时前后端均强制校验 `confirmTenantId == tenantId`，且删除路径严格限定在 `<data-dir>/tenants/<tenant>` 目录内。

### 动态配置中心（`runtime-config.json`）

管理员可通过 `/admin` 的「动态配置中心」或 `/cloud-api/v1/admin/config*` REST 接口在运行期热更新控制面配置，无需重启 `harness-cloud`：

- **覆盖模型与优先级**：启动期 CLI 参数与环境变量作为不可变基线，界面修改的覆盖项以 `0600` 权限原子写入 `<data-dir>/runtime-config.json`（仅记录被覆盖字段，重启自动保持），优先级为：`runtime-config.json` > CLI 参数 > 环境变量 > 内置默认值。
- **支持动态调整的 33 项配置与生效时机**：
  - **立即生效**：`idleTimeout`、`idleCheckInterval`（自动重置后台巡检定时器）、`scheduleWakeLead`（自动重置定时唤醒定时器）、`scheduleMinAwake`、`wakeHoldTimeout`、`maxRunningInstances`、`maxImportArchiveBytes`、`piEnabled`、`piRoamSharingEnabled`（默认关闭）、`llmProxyAllowAllPaths`（默认关闭）、`allowSelfRegistration`、`workspaceShellEnabled`（控制工作区悬浮云控外壳注入）、`allowUserLogs`（控制用户自助查看脱敏实例日志）、`sessionTtl`、`rememberSessionTtl`、`oidcIssuer`、`oidcJwksUrl`（变更时自动清空 JWKS 缓存）、`oidcAudience`、`upstreamLlmBaseUrl`、`masterDeepSeekApiKey`（宿主机隔离存储，API 永不回传明文，并防跨 Origin 外泄）。
  - **下次启动 / 停机生效**：`bootTimeout`、`stopGracePeriod`、`defaultCpuMilli`、`defaultMemoryBytes`、`nodeMaxOldSpacePercent`、`outboundHttpProxy`、`containerImage`（Podman）、`piContainerImage`（Podman）、`llmProxyContainerHost`。修改容器启动参数且存在运行中实例时，控制台会提示一键滚动刷新运行中实例。
  - **新租户生效**：`defaultDiskQuotaBytes`、`defaultLlmTokenQuota`、`defaultWorkspace`、`cubeSandboxTemplateId`（仅作为新租户初始配置，不强改老租户记录）。
- **宿主机手工编辑与一键恢复**：可直接在宿主机编辑 `<data-dir>/runtime-config.json`，随后点击控制台「从磁盘重载」或调用 `POST /cloud-api/v1/admin/config/reload` 校验并热加载（坏 JSON 会被拒绝且不影响当前运行态）；也可通过界面或 `POST /cloud-api/v1/admin/config/reset` 单项或全部恢复为启动默认值。
- **只读节点概览**：监听地址、公网地址、驱动类型、数据目录、Firecracker 路径与管理员凭据状态（仅展示是否已配置）在「节点与静态环境」模块中以只读方式展示。

### 统一 LLM 目录

管理员可通过 `/admin#llm` 或 `/cloud-api/v1/admin/llm/*` REST 接口集中管理平台模型目录：

- **支持协议**：`openai-completions`、`openai-responses`、`anthropic-messages`、`google-generative-ai`。
- **宿主机侧密钥隔离与推理端点白名单**：真实上游 API Key 仅存储在宿主机 SQLite 中，接口返回时自动脱敏（`apiKeyPreview`）。租户实例启动时会自动注入生成的 Cordis 补丁文件（`cloud-llm.patch.yml`）/ Pi `models.json`，将各已启用提供商的 `baseURL` 指向宿主机 LLM 代理（`/internal/llm/p/<providerId>`），并使用单次启动虚拟 Token `dsh_vt_*` 鉴权。代理默认仅放行标准推理端点（如需非推理上游路径，可显式开启 `HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS=true`），并在租户配额记录缺失或不可读时 fail-closed。
- **模型能力元数据**：每个模型支持配置 `id`、`name`、`contextWindow`、`maxTokens`、`input`（`text`、`image`）与 `reasoningEfforts`（`off`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`）。
- **即时生效与实例刷新**：新增、修改或删除提供商后会立即热重载宿主机 LLM 代理缓存。调用 `POST /cloud-api/v1/admin/llm/refresh-instances`（或在 `/admin` 点击「应用到运行中实例」）可重启运行中的租户实例以同步最新模型目录；传入 `?force=1` 可强制中断活跃任务。

## 配置说明

所有配置项均支持通过环境变量设置，常用项同时支持 CLI 参数（CLI 参数优先于环境变量）；上述 33 项动态配置还可在运行期通过 `/admin` 或 `<data-dir>/runtime-config.json` 覆盖并热生效。

### 服务、运行时与存储

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `--listen` | `HARNESS_CLOUD_LISTEN` | `127.0.0.1:8090` | 对外网关 HTTP 监听地址（所有 `HARNESS_CLOUD_*` 均向后兼容 `DSH_CLOUD_*`） |
| `--llm-proxy-listen` | `HARNESS_CLOUD_LLM_PROXY_LISTEN` | `127.0.0.1:18091` | 宿主侧内部 LLM 出口代理监听地址 |
| — | `HARNESS_CLOUD_LLM_PROXY_CONTAINER_HOST` | `host.containers.internal` | 容器内访问宿主机 LLM 代理使用的主机名 |
| `--public-url` | `HARNESS_CLOUD_PUBLIC_URL` | `http://127.0.0.1:8090` | 对外公开访问地址（同步传给 DSH `--trusted-host` 与 Pi `PI_WEB_ALLOWED_HOSTS` / `--public-host`） |
| `--trusted-proxies` | `HARNESS_CLOUD_TRUSTED_PROXIES` | `""` | 逗号分隔的受信任反代 CIDR/IP（Nginx/Caddy/Traefik），用于真实客户端 IP 提取与登录限流 |
| `--log-level` | `HARNESS_CLOUD_LOG_LEVEL` | `info` | 结构化日志级别（`debug`、`info`、`warn`、`error`） |
| `--data-dir` | `HARNESS_CLOUD_DATA_DIR` | `~/.harness-cloud-data` | 持久化目录，存放 `harness-cloud.sqlite` 与租户卷（若已有 `~/.dsh-cloud-data` 自动复用） |
| `--host-data-dir` | `HARNESS_CLOUD_HOST_DATA_DIR` | `""` | 容器化运行控制面时对应的宿主机数据目录绝对路径（用于翻译 `-v` 挂载源路径） |
| `--container-network` | `HARNESS_CLOUD_CONTAINER_NETWORK` | `""` | 可选的兄弟容器共享网络名（启用后跳过回环 `-p`，直接按容器名 `:3080` 连通） |
| — | `HARNESS_CLOUD_NODE_ID` | `node-local-1` | 记录在 SQLite 与容器标签中的逻辑节点标识 |
| `--driver` | `HARNESS_CLOUD_DRIVER` | `podman` | 运行时驱动：`podman`、`firecracker`、`cubesandbox` 或 `local` |
| — | `HARNESS_CLOUD_PODMAN_BIN` | `podman` | Podman / Docker CLI 可执行文件路径或名称 |
| `--image` | `HARNESS_CLOUD_IMAGE` | `localhost/harness-cloud-dsh:latest` | 运行标准 `dsh --profile web` 的共享 OCI 镜像 |
| `--enable-pi` | `HARNESS_CLOUD_PI_ENABLED` | `true` | 是否启用 Pi Agent（`Pi Web` + `Pi Roam`）工作区（支持 `/admin` 热开关） |
| `--pi-roam-sharing` | `HARNESS_CLOUD_PI_ROAM_SHARING_ENABLED` | `false` | 按需开启单域名 Pi Roam 邀请协作（全局与新用户均默认关闭；开启后首次访问 `/r/<tenant>/*` 需同源 `POST` 显式确认） |
| `--pi-image` | `HARNESS_CLOUD_PI_IMAGE` | `localhost/harness-cloud-pi:latest` | 运行 Pi Agent（`pi` CLI、`@agegr/pi-web`、官方 Pi Roam，含租户 Owner 名称智能同步与 `<tenant>-pi` 容器主机名）的共享 OCI 镜像 |
| `--default-workspace` | `HARNESS_CLOUD_DEFAULT_WORKSPACE` | `dsh` | 新用户默认工作区（`dsh`、`pi-web` 或 `pi-roam`；Pi 选项需 `--driver podman`） |
| `--cloud-root` | `HARNESS_CLOUD_ROOT` | 当前工作目录 | 包含 `images/` 与 `guest-plugin/` 的 `harness-cloud` 根目录 |
| `--dev-repo-mount` | `HARNESS_CLOUD_DEV_REPO_MOUNT` | `""` | 可选的宿主机 `deepseek-harness` 仓库路径（`local` 驱动默认优先使用 `third_party/deepseek-harness` 子模块，也可用于 `podman` 只读挂载） |

### 鉴权与管理员

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| — | `HARNESS_CLOUD_AUTH_SECRET` | 进程级随机生成（启动告警） | 管理员会话 Cookie 与 Bearer JWT 的 HS256 签名密钥（生产环境建议显式配置 32+ 字节随机值） |
| `--allow-self-registration` | `HARNESS_CLOUD_ALLOW_SELF_REGISTRATION` | `true` | 是否允许用户在 `/auth/register` 开放自助注册（支持 `/admin` 动态热开关） |
| `--workspace-shell` | `HARNESS_CLOUD_WORKSPACE_SHELL_ENABLED` | `true` | 是否在工作区顶层 HTML 注入 Shadow DOM 悬浮云控外壳（支持 `/admin` 动态热开关） |
| `--allow-user-logs` | `HARNESS_CLOUD_ALLOW_USER_LOGS` | `true` | 是否允许普通用户自助查看本人脱敏后的实例运行日志（支持 `/admin` 动态热开关） |
| — | `HARNESS_CLOUD_SESSION_TTL` | `24h` | 普通登录有状态会话有效期（过半自动滑动续期） |
| — | `HARNESS_CLOUD_REMEMBER_SESSION_TTL` | `168h` | 勾选「记住我」后的有状态会话有效期（需 `>= sessionTtl`） |
| — | `HARNESS_CLOUD_OIDC_ISSUER` | `""` | RS256 OIDC JWT 校验期望的 `iss` 声明 |
| — | `HARNESS_CLOUD_OIDC_JWKS_URL` | `""` | 用于验签 RS256 OIDC JWT 的 JWKS 地址 |
| `--oidc-audience` | `HARNESS_CLOUD_OIDC_AUDIENCE` | `""` | 可选校验 RS256 OIDC JWT 的 `aud` 声明 |
| `--admin-username` | `HARNESS_CLOUD_ADMIN_USERNAME` | `admin` | `/admin/login` 管理员用户名 |
| `--admin-password` | `HARNESS_CLOUD_ADMIN_PASSWORD` | `""` | `/admin/login` 管理员密码（未配置时禁用密码登录管理台） |
| `--admin-token` | `HARNESS_CLOUD_ADMIN_TOKEN` | `""` | 可选的静态 Bearer Token，用于无头自动化调用 `/cloud-api/v1/admin/*` |

### LLM 代理、生命周期与配额

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| — | `HARNESS_CLOUD_UPSTREAM_LLM_URL` | `https://api.deepseek.com` | 传统单上游 LLM 代理回退地址 |
| — | `DEEPSEEK_API_KEY` | `""` | 传统单上游回退使用的平台主 API Key |
| `--llm-proxy-allow-all-paths` | `HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS` | `false` | 是否放开 LLM 代理的推理端点白名单（支持 `/admin` 热更新；默认仅放行标准推理接口） |
| — | `HARNESS_CLOUD_OUTBOUND_HTTP_PROXY` | `""` | 可选的注入到容器内的 HTTP/HTTPS 出口代理 |
| `--idle-timeout` | `HARNESS_CLOUD_IDLE_TIMEOUT` | `10m` | 触发 Scale-to-Zero 的空闲时长 |
| — | `HARNESS_CLOUD_IDLE_CHECK_INTERVAL` | `15s` | 后台空闲回收与定时唤醒轮询间隔 |
| — | `HARNESS_CLOUD_SCHEDULE_WAKE_LEAD` | `15s` | 在 `nextScheduledAt` 之前提前拉起休眠实例的时间 |
| — | `HARNESS_CLOUD_SCHEDULE_MIN_AWAKE` | `2m` | 定时唤醒后的最短保活窗口 |
| — | `HARNESS_CLOUD_BOOT_TIMEOUT` | `45s` | 等待租户实例就绪的超时时间 |
| — | `HARNESS_CLOUD_WAKE_HOLD_TIMEOUT` | `25s` | 非 HTML 请求等待冷启动完成的最长时间（超时返回 `503`） |
| — | `HARNESS_CLOUD_STOP_GRACE` | `10s` | 优雅停机宽限期（`SIGTERM` -> `SIGKILL`） |
| — | `HARNESS_CLOUD_CPU_MILLI` | `2000` | 默认每租户 CPU 配额（毫核，2 vCPU） |
| — | `HARNESS_CLOUD_MEMORY_BYTES` | `2147483648` | 默认每租户内存上限（2 GiB） |
| — | `HARNESS_CLOUD_NODE_MAX_OLD_SPACE_PERCENT` | `50` | 按默认内存上限计算传给 `dsh web` 的 Node `--max-old-space-size` 占比（`10`–`90`，下限 `256 MiB`，`0` 表示交由 Node 自动） |
| — | `HARNESS_CLOUD_DISK_QUOTA_BYTES` | `21474836480` | 默认每租户磁盘配额（20 GiB；归档导入时严格硬拦截返回 `DISK_QUOTA_EXCEEDED`，容器运行期间作为软配额监控提示） |
| — | `HARNESS_CLOUD_LLM_TOKEN_QUOTA` | `0` | 默认每租户累计 LLM Token 配额（`0` 表示不限制） |
| `--max-running-instances` | `HARNESS_CLOUD_MAX_RUNNING_INSTANCES` | `0` | 全局最大并发运行/启动中租户数上限（`0` 表示不限制，支持 `/admin` 动态热更新） |
| — | `HARNESS_CLOUD_MAX_IMPORT_BYTES` | `536870912` | `$DSH_HOME` / `.pi` 导入 `.tar.gz` 最大体积（512 MiB） |

### CubeSandbox（`--driver cubesandbox`）

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `--cube-api-url` | `HARNESS_CLOUD_CUBE_API_URL` | `""` | CubeAPI 地址（如 `http://192.168.110.20:13000`） |
| `--cube-proxy-url` | `HARNESS_CLOUD_CUBE_PROXY_URL` | `""` | CubeProxy 地址（如 `http://192.168.110.20:18080` 或 `https://192.168.110.20:443`） |
| — | `HARNESS_CLOUD_CUBE_API_KEY` | `e2b_000000` | CubeAPI Key（节点未开鉴权用默认非空值即可） |
| `--cube-template-id` | `HARNESS_CLOUD_CUBE_TEMPLATE_ID` | `""` | DSH CubeSandbox 模板 ID（支持 `/admin` 动态热更新） |
| — | `HARNESS_CLOUD_CUBE_DOMAIN` | `cube.app` | CubeProxy 域名后缀 |
| — | `HARNESS_CLOUD_CUBE_CA_CERT` | `""` | 可选自签 CA 证书路径（HTTPS CubeProxy 使用） |
| — | `HARNESS_CLOUD_CUBE_TIMEOUT` | `30m` | 单次创建/续期的沙箱 TTL（运行期按 1/3 周期自动续期） |

### Firecracker（Phase 2）

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `HARNESS_CLOUD_FC_KERNEL` | `""` | Linux `vmlinux` 内核镜像路径 |
| `HARNESS_CLOUD_FC_ROOTFS` | `""` | 由 `images/build-firecracker-rootfs.sh` 生成的只读 `ext4` rootfs 路径 |
| `HARNESS_CLOUD_FC_JAILER` | `""` | Firecracker `jailer` 可执行文件路径 |
| `HARNESS_CLOUD_FC_SNAPSHOT` | `false` | 是否启用 Firecracker 快照状态支持 |

## HTTP 路由与 API 参考

所有 `/cloud-api/v1/*` JSON 接口在出错时统一返回标准错误体：`{"code": "<ERROR_CODE>", "error": "<message>"}`。

### 网关与登录

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/healthz` | 存活探针，返回 `200 ok` |
| `GET` | `/` | 按当前工作区偏好路由至 DSH / Pi Web / Pi Roam，未登录重定向至 `/auth/login` |
| `GET` / `POST` | `/auth/login` | 用户名 + 密码登录页及接口（Argon2id 校验 + SQLite 有状态会话 Cookie + 按 IP/账号限流） |
| `GET` / `POST` | `/auth/register` | 开放自助注册页及接口（受 `allowSelfRegistration` 动态配置控制） |
| `GET` / `POST` | `/auth/logout` | 退出确认页（`GET`）与带 CSRF 防护的会话吊销接口（`POST`） |
| `GET` | `/account` | 个人账户自服务页面（个人资料、修改密码、活跃登录设备管理、工作区状态） |
| `GET` | `/w/{dsh\|pi-web\|pi-roam}` | 一键切换工作区引擎（`/w/pi-roam` 自动触发 Owner SSO） |
| `GET` / `POST` | `/r/<tenant>/*` | 按需开启的 Pi Roam 邀请协作入口（首次 `GET` 展示显式 `POST` 确认页，确认后再切换 `dsh_cloud_roam_target`） |
| `ANY` | `/u/<tenant>` | `302` 重定向至 `/u/<tenant>/` |
| `ANY` | `/u/<tenant>/*` | 经鉴权的租户 HTTP 与 WebSocket 反向代理 |

### 租户自助 Portal API

需携带 `dsh_cloud_session` Cookie 或 `Authorization: Bearer <jwt>`。

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/cloud-api/v1/me/status` | 查询租户实例状态、驱动、运行时长、空闲休眠倒计时、活跃任务细分、Token/磁盘配额与 `allowUserLogs` 状态（`?agent=dsh\|pi`） |
| `GET` | `/cloud-api/v1/me/disk-usage` | 按需统计当前租户持久化数据卷磁盘占用与文件数（不暴露宿主机路径） |
| `GET` | `/cloud-api/v1/me/logs` | 读取经服务端脱敏后的本人实例最近运行日志（`?agent=dsh\|pi&tail=200`，受 `allowUserLogs` 热开关控制） |
| `POST` | `/cloud-api/v1/me/start` | 拉起当前租户实例（`?agent=dsh\|pi`） |
| `POST` | `/cloud-api/v1/me/stop` | 优雅停止实例（存在活跃任务时返回 `409`，传 `?force=1` 可强制停止） |
| `POST` | `/cloud-api/v1/me/restart` | 重启实例（支持 `?force=1`） |
| `GET` | `/cloud-api/v1/me/dsh-home/export` | 静默停机（支持 `?force=1`）并流式导出与桌面端兼容的 `.dsh` `.tar.gz` 归档（同时支持 `/pi-home/export`） |
| `POST` | `/cloud-api/v1/me/dsh-home/import` | 静默停机（支持 `?force=1`）、校验磁盘配额（超限返回 `DISK_QUOTA_EXCEEDED`）并原子替换 `.dsh`（同时支持 `/pi-home/import`） |

### 管理控制台、实例与 LLM 管理 API

需携带 `dsh_cloud_admin_session` Cookie（通过 `/admin/login` 获取，由 SQLite `admin_sessions` 持久化管理）或 `Authorization: Bearer <HARNESS_CLOUD_ADMIN_TOKEN>`。

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/admin` | 内置管理控制台（实例管理 / 用户管理 / 动态配置 / 统一 LLM / 节点概览，支持深色/浅色切换） |
| `GET` / `POST` | `/admin/login` | 管理员登录页（支持表单或 JSON `{username, password}`，带限流保护） |
| `GET` / `POST` | `/admin/logout` | 退出确认页（`GET`）与带 CSRF 防护的管理员会话吊销接口（`POST`） |
| `GET` | `/cloud-api/v1/admin/instances` | 列出所有租户/实例、聚合统计指标与运行中实例实时 Guest 活跃度 |
| `POST` | `/cloud-api/v1/admin/instances` | 预创建租户（`{tenantId, agentType?, llmTokenQuota?, diskQuotaBytes?, startNow?}`） |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>` | 获取单个租户实时运行状态、元数据、配额与 Guest 活跃细分（`?agent=dsh\|pi`） |
| `DELETE` | `/cloud-api/v1/admin/instances/<tenant>` | 停止/静默并删除租户控制面记录（支持 `force`、`deleteVolume` 与删卷二次确认 `confirmTenantId`） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/start` | 启动已存在的租户实例（`?agent=dsh\|pi`） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/stop` | 优雅停止实例（存在活跃任务返回 `409`，传 `?force=1` 强制停止） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/restart` | 重启租户实例（支持 `?force=1`） |
| `PATCH` | `/cloud-api/v1/admin/instances/<tenant>/quotas` | 更新单租户 `llmTokenQuota` / `diskQuotaBytes` 或重置 `llmTokensUsed`（`?agent=dsh\|pi`） |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/disk-usage` | 按需统计租户持久化数据卷磁盘占用与文件数量 |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/logs` | 读取实例最近日志（`?agent=dsh\|pi&tail=200`，最大 `2000`；`podman` / `local` 驱动支持） |
| `GET` | `/cloud-api/v1/admin/config` | 获取只读节点信息、当前生效动态配置、启动默认值与覆盖状态（密钥脱敏） |
| `PUT` | `/cloud-api/v1/admin/config` | 更新动态配置覆盖项并原子写入 `<data-dir>/runtime-config.json`（`0600`）实时热生效 |
| `POST` | `/cloud-api/v1/admin/config/reload` | 重新读取并校验宿主机 `<data-dir>/runtime-config.json` 并热加载 |
| `POST` | `/cloud-api/v1/admin/config/reset` | 将指定字段或全部动态配置恢复为启动默认值 |
| `GET` | `/cloud-api/v1/admin/llm/providers` | 列出所有已配置的 LLM 提供商（API Key 已脱敏） |
| `PUT` | `/cloud-api/v1/admin/llm/providers/<id>` | 创建或更新提供商并立即重载 LLM 代理 |
| `DELETE` | `/cloud-api/v1/admin/llm/providers/<id>` | 删除提供商并立即重载 LLM 代理 |
| `POST` | `/cloud-api/v1/admin/llm/providers/<id>/test` | 探测 `<baseUrl>/models` 验证连通性与凭证 |
| `POST` | `/cloud-api/v1/admin/llm/discover-models` | 请求上游 `/models` 接口自动发现可用模型列表 |
| `POST` | `/cloud-api/v1/admin/llm/refresh-instances` | 重启运行中的租户实例以同步最新模型目录（支持 `?force=1`） |

## 数据目录结构

```text
<data-dir>/
├── harness-cloud.sqlite             # 控制面数据库（WAL 模式；已有旧版 dsh-cloud.sqlite 时自动兼容复用）
├── runtime-config.json              # 动态配置覆盖文件（0600，支持宿主机编辑与 /admin 热重载）
├── tenants/<tenant>/
│   ├── home/                        # DSH 持久化家目录（挂载为容器 /home/harness）
│   │   └── .dsh/                    # 标准 $DSH_HOME（与桌面端 ~/.dsh 完全兼容）
│   ├── pi-home/                     # Pi 持久化家目录（挂载为容器 /home/harness）
│   │   ├── .pi/agent/               # Pi Agent 配置、会话与合并后的 models.json
│   │   └── .config/pi/server/default/
│   └── workspaces/                  # DSH 与 Pi 共享的项目工作区（容器内均挂载为 /workspace）
│       └── default/                 # 默认工作目录（/workspace/default）
└── runtime-secrets/<tenant>/        # 单次启动临时文件目录（0700/0600，每次启动前清理重建）
    ├── secret/gateway-secret        # 以 :rw 挂载至 /run/dsh-cloud，由 @deepseek-ai/dsh-cloud-guest 读取后立即 unlink
    ├── llm/cloud-llm.patch.yml      # 以只读 :ro 挂载至 /run/dsh-cloud-llm（Podman 模式）
    └── cloud-llm.patch.yml          # 动态生成的统一 LLM Cordis 补丁文件
```

## 生产部署检查清单

- 显式配置高强度 `HARNESS_CLOUD_AUTH_SECRET`（至少 32 字节随机值）以及 `HARNESS_CLOUD_ADMIN_PASSWORD` / `HARNESS_CLOUD_ADMIN_TOKEN`。
- 在前置反向代理（Nginx/Caddy/Traefik）后部署时，配置 `HARNESS_CLOUD_TRUSTED_PROXIES`（如 `127.0.0.1/32,10.0.0.0/8`），确保登录限流与会话日志提取真实客户端 IP 并阻断伪造 `X-Forwarded-For`。
- 若仅允许内部管理员开户，请关闭开放自助注册（`--allow-self-registration=false` 或在 `/admin#config` 动态关闭）。
- 除非需要单域名跨租户 Pi Roam 邀请协作，建议保持 `HARNESS_CLOUD_PI_ROAM_SHARING_ENABLED=false`（开启后也需用户在 `/account` 单独勾选，且访客首次进入需同源 `POST` 确认）。
- 配置 `HARNESS_CLOUD_OIDC_ISSUER`、`HARNESS_CLOUD_OIDC_JWKS_URL` 与可选的 `HARNESS_CLOUD_OIDC_AUDIENCE` 以启用 RS256 OIDC JWT 鉴权。
- 将 `HARNESS_CLOUD_PUBLIC_URL` 设为 `https://...` 外部域名，自动开启 Cookie `Secure` 属性并配置 DSH `--trusted-host`。
- 确保 `--llm-proxy-listen` 仅绑定回环或宿主机内部网络接口，避免暴露到公网，并默认保持 `HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS=false`。
- 单域名提示：`/u/<tenant>/` 路径前缀路由在同一浏览器配置文件下切换不同租户时会共享源级 `localStorage`，多租户测试请使用独立浏览器配置文件。

## 测试

一键运行全部 Go 格式检查、`go vet`、竞态测试、JS/TS 测试与 Shell 语法检查（与 CI 保持一致）：

```sh
make check
```

或单独运行 Go 控制面竞态测试套件：

```sh
go test -v -race -count=1 ./...
```

Guest 插件单元测试位于 [`guest-plugin/tests/cloud-guest.spec.ts`](guest-plugin/tests/cloud-guest.spec.ts)，在 `deepseek-harness` 工作区测试框架下运行。

## Phase 2（Firecracker MicroVM）

[`internal/runtime/firecracker.go`](internal/runtime/firecracker.go) 已定义 `FirecrackerDriver` 契约、每租户稀疏 `ext4` 卷路径布局、`virtio-vsock` `CONNECT 3080` 拨号器与 `nftables` TAP 出口隔离规则生成器（阻断东西向、RFC1918 与云元数据地址 `169.254.169.254`），配合 [`images/build-firecracker-rootfs.sh`](images/build-firecracker-rootfs.sh) 面向 Linux KVM 宿主机完成 Phase 2 扩展：

```sh
./images/build-firecracker-rootfs.sh localhost/harness-cloud-dsh:latest /var/lib/harness-cloud/rootfs.ext4 2048
```

## 延伸阅读

- [`guest-plugin/README.zh.md`](guest-plugin/README.zh.md) — `@deepseek-ai/dsh-cloud-guest` 网关鉴权与 `/_dsh_cloud/status` 探针文档。
- [`docs/container-deployment.zh.md`](docs/container-deployment.zh.md) — `harness-cloud` 控制面容器化部署指南（Linux Podman / Docker / macOS 与安全边界）。
- [`docs/2026-12-21-dsh-cloud-multi-user-orchestration.md`](docs/2026-12-21-dsh-cloud-multi-user-orchestration.md) — 架构设计笔记、备选方案对比与风险分析。
