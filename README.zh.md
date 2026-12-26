# dsh-cloud — 轻量多用户编排器

[English](README.md) | 中文

## 概述

`dsh-cloud` 是单二进制 Go 控制面、反向代理网关与宿主侧 LLM 出口代理，用于在每租户隔离的运行时内按需运行未分叉的标准 `dsh --profile web`：

- **Phase 1 — Podman（`--driver podman`）**：非特权每租户容器，具备 cgroup 资源配额与容器内 `dsh-sandbox-local`（`Landlock`）二次沙箱。
- **Phase 2 — Firecracker MicroVM（`--driver firecracker`）**：面向 Linux KVM 宿主机的轻量虚拟机，使用只读 `ext4` rootfs、每租户稀疏 `ext4` `/home/dsh`、`virtio-vsock` 入口通道与 `nftables` TAP 出口隔离（`bwrap` + `Landlock`）。
- **CubeSandbox MicroVM（`--driver cubesandbox`）**：通过纯 Go 直连 E2B 兼容 CubeAPI 与 CubeProxy/`envd` 托管远程 KVM MicroVM，支持同机与跨机部署、`cubecow` 停 `dsh` + `Pause/Resume` 持久化、TTL 自动续期、远程 `$DSH_HOME` 导出/导入与在线日志/磁盘用量统计（详见 [`docs/cubesandbox-driver.zh.md`](docs/cubesandbox-driver.zh.md)）。
- **本地开发模式（`--driver local`）**：以每租户独立宿主机 Node.js 子进程运行标准 `dsh --profile web`，方便在 macOS 或 Linux 上免构建镜像快速迭代。

每个租户独占一份持久化 `/home/dsh` 卷，统一存放 `/home/dsh/.dsh`（即 `$DSH_HOME`）、已安装插件与 `/home/dsh/workspaces/*`，与标准 DeepSeek Harness 桌面端保持数据格式与体验的 100% 兼容。

## 架构要点

- **每用户单实例隔离**：1 个租户对应 1 份持久化 `/home/dsh` 卷与 1 个按需启停实例；实例内标准 `dsh-sandbox-local` 持续将 Agent 命令限制在工作区边界内，防止篡改 `/home/dsh/.dsh`。
- **单域名路径前缀网关**：所有租户统一挂载在 `/u/<tenant>/` 下，由网关完成裸路径 `/u/<tenant>` 到 `/u/<tenant>/` 的 `302` 重定向、前缀剥离、`Host` 透传、`Set-Cookie` 的 `Path=/u/<tenant>/` 改写、双向 WebSocket 隧道、单飞（singleflight）冷启动合并以及冷启动唤醒等待页。
- **统一鉴权与上游私有凭证直通**：网关校验 HS256 网关会话 Cookie 或 RS256 OIDC JWT（经 JWKS 验签），跨租户访问直接返回 `403`，清洗外部伪造的 `x-dsh-cloud-*` 头后注入每次启动随机生成的 256-bit 私有密钥，由实例内 [`@deepseek-ai/dsh-cloud-guest`](guest-plugin/README.zh.md) 做常量时间校验并放行 `owner` Peer。
- **宿主侧 LLM 出口代理与统一模型管理**：向每个实例注入每启动周期的 `dsh_vt_*` 虚拟 Token。同时支持传统单上游回退（`DEEPSEEK_API_KEY` + `DSH_CLOUD_UPSTREAM_LLM_URL`）以及通过 `/admin` 统一配置的多厂商模型目录（`openai-completions`、`openai-responses`、`anthropic-messages`、`google-generative-ai`）。真实上游 API Key 仅保存在宿主机 SQLite 中，宿主机侧执行租户 Token 配额统计，同时保留标准 `Settings -> Models` 的个人 BYOK 配置能力。
- **空闲 Scale-to-Zero 与定时唤醒**：仅在网关无流量且 `/_dsh_cloud/status` 确认 `activeTasks: false`（无运行/排队 Agent、活跃 Job 或运行中终端）时优雅停机，将 `nextScheduledAt` 持久化至 SQLite，并在 `dsh-schedule` 任务到期前自动拉起休眠实例。
- **桌面端 `$DSH_HOME` 双向迁移**：`/cloud-api/v1/me/dsh-home/export` 与 `/cloud-api/v1/me/dsh-home/import` 通过租户排他静默锁先优雅停机，再流式导出或安全校验并原子替换与桌面端 `~/.dsh` 兼容的 `.tar.gz` 归档（自动排除可重建的 `cache/` 与 `node_modules/`）。

## 仓库目录结构

```text
.
├── cmd/dsh-cloud/          # CLI 入口与 HTTP 服务装配
├── internal/
│   ├── admin/              # /admin 管理控制台（TypeScript 源码 frontend/src/ -> go:embed assets/）与 instances*/config*/llm/* 接口
│   ├── auth/               # HS256 会话 Cookie、RS256 OIDC JWKS 与独立管理员鉴权
│   ├── config/             # CLI 参数、DSH_CLOUD_* 环境变量与 runtime-config.json 动态覆盖存储
│   ├── gateway/            # /u/<tenant>/ 反向代理、WebSocket 隧道与唤醒等待页
│   ├── llmproxy/           # 宿主侧虚拟 Token LLM 出口代理与 Token 计量
│   ├── orchestrator/       # 实例生命周期、单飞冷启动、空闲回收、定时唤醒、LLM 补丁渲染
│   ├── portal/             # /cloud-api/v1/me/* 租户自助控制与 $DSH_HOME 导出/导入
│   ├── runtime/            # RuntimeDriver 抽象：podman、firecracker、local
│   └── store/              # SQLite WAL 持久化（tenants、instances、llm_providers）
├── guest-plugin/           # @deepseek-ai/dsh-cloud-guest Cordis 插件（鉴权 + /_dsh_cloud/status）
├── images/                 # Guest Containerfile、控制面 Containerfile.cloud、entrypoint 与 Firecracker 导出脚本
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

### 方式 A：本地进程模式（开发调试最快）

直接基于子模块 `third_party/deepseek-harness` 启动 `dsh-cloud`，无需构建容器镜像（`local` 驱动会自动探测 `third_party/deepseek-harness`，也支持通过 `--dev-repo-mount` 覆盖）：

```sh
go run ./cmd/dsh-cloud \
  --driver local \
  --listen 127.0.0.1:8090 \
  --data-dir /tmp/dsh-cloud-data
```

### 方式 B：Podman 模式（Phase 1 — 容器隔离）

以 `third_party/deepseek-harness` 作为主构建上下文、本仓库作为 `dsh_cloud` 构建上下文制作共享 OCI 镜像后启动 `dsh-cloud`：

```sh
# 1. 构建共享 guest OCI 镜像（请确保已先在 third_party/deepseek-harness 执行 pnpm run build）
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/dsh-cloud-guest:latest \
  third_party/deepseek-harness

# 2. 启动 dsh-cloud
go run ./cmd/dsh-cloud \
  --driver podman \
  --listen 127.0.0.1:8090 \
  --data-dir ~/.dsh-cloud-data \
  --image localhost/dsh-cloud-guest:latest
```

> **macOS 提示**：`podman machine` 默认仅共享 `/Users` 下的宿主机路径（不挂载 `/tmp`），因此请将 `--data-dir` 设在 `$HOME` 下（如默认的 `~/.dsh-cloud-data`）。

### 方式 C：容器化运行控制面（宿主机 Socket 兄弟容器，免特权）

`dsh-cloud` 控制面本身也可打包为极简镜像（~50MB，内置 `podman-remote` 与 `docker-cli`），挂载宿主机 `podman.sock` 或 `docker.sock` 编排租户容器，无需 `--privileged` 也无需嵌套存储：

```sh
# 1. 构建控制面镜像
podman build -f images/Containerfile.cloud -t localhost/dsh-cloud:latest .

# 2. Linux Rootless Podman（推荐：保留 pasta 零共享网桥隔离）
systemctl --user enable --now podman.socket
mkdir -p "$HOME/.dsh-cloud-data"
podman run -d --name dsh-cloud --network=host --userns=keep-id --security-opt label=disable \
  -v "/run/user/$(id -u)/podman/podman.sock:/run/podman/podman.sock" \
  -v "$HOME/.dsh-cloud-data:/data" \
  -e DSH_CLOUD_HOST_DATA_DIR="$HOME/.dsh-cloud-data" \
  -e DSH_CLOUD_IMAGE=localhost/dsh-cloud-guest:latest \
  localhost/dsh-cloud:latest
```

Docker Compose、macOS Docker Desktop / Podman Machine 与生产配置详情请参见 [`docs/container-deployment.zh.md`](docs/container-deployment.zh.md) 与 [`deploy/compose.yaml`](deploy/compose.yaml)。

### 首次登录与管理控制台

- **租户工作区**：在浏览器打开 `http://127.0.0.1:8090/auth/register` 注册账号（或访问 `http://127.0.0.1:8090/auth/login` 使用管理员创建的账号密码登录），即可按需拉起隔离 DSH 工作区（`/u/<username>/`），并可在 `/account` 修改密码与管理活跃设备会话。
- **管理员控制台**：打开 `http://127.0.0.1:8090/admin` 并使用配置的 `--admin-username` / `--admin-password` 登录，访问「实例管理」「用户管理」「动态配置」「统一 LLM」「节点概览」五大模块，支持深色 / 浅色 / 跟随系统主题切换。

## 管理控制台：实例管理、动态配置与统一 LLM

### 实例管理（`/admin#instances`）

管理员可通过 `/admin`（默认落地页）或 `/cloud-api/v1/admin/instances*` REST 接口管理全部租户实例：

- **全景监控与实时探针**：汇总总租户数、运行中/已停止/过渡态实例数、活跃任务数与累计 Token 消耗，提供状态筛选、搜索与页面可见感知的 5 秒智能自动轮询（支持暂停）。对运行中实例并发限流探测 `/_dsh_cloud/status`，实时展示 `runningAgents`、`queuedAgents`、`activeJobs` 与 `runningTerminals` 细分指标。
- **单实例生命周期控制**：支持单个租户启动、停止与重启；遇到活跃任务时默认返回 `409 Conflict` 并引导二次确认强制执行（`?force=1`）。
- **租户预创建与实时配额管理**：支持预创建租户（可自定义初始 LLM Token / 磁盘配额及勾选“创建后立即启动”）；在详情抽屉内可随时修改单租户 `llmTokenQuota`、`diskQuotaBytes` 或一键重置已用 Token（Token 配额调整与归零立即在 `llmproxy` 生效）。
- **按需磁盘占用与运行日志**：支持按需扫描数据卷大小与文件数（`GET .../disk-usage`），并支持查看最近实例输出日志（`GET .../logs?tail=200`：`podman` 驱动调用 `podman logs`，`local` 驱动读取有界内存环形缓冲，`firecracker` Phase 1 友好提示暂不支持）。
- **双模式安全删除**：先停止/静默实例并清理数据库控制面记录与 `runtime-secrets/<tenant>`。默认保留宿主机 `/home/dsh` 数据卷；勾选“同时彻底删除宿主机数据卷”时前后端均强制校验 `confirmTenantId == tenantId`，且删除路径严格限定在 `<data-dir>/tenants/<tenant>` 目录内。

### 动态配置中心（`runtime-config.json`）

管理员可通过 `/admin` 的「动态配置中心」或 `/cloud-api/v1/admin/config*` REST 接口在运行期热更新控制面配置，无需重启 `dsh-cloud`：

- **覆盖模型与优先级**：启动期 CLI 参数与环境变量作为不可变基线，界面修改的覆盖项以 `0600` 权限原子写入 `<data-dir>/runtime-config.json`（仅记录被覆盖字段，重启自动保持），优先级为：`runtime-config.json` > CLI 参数 > 环境变量 > 内置默认值。
- **支持动态调整的 27 项配置与生效时机**：
  - **立即生效**：`idleTimeout`、`idleCheckInterval`（自动重置后台巡检定时器）、`scheduleWakeLead`（自动重置定时唤醒定时器）、`scheduleMinAwake`、`wakeHoldTimeout`、`maxImportArchiveBytes`、`allowSelfRegistration`、`workspaceShellEnabled`（控制 `/u/<tenant>/` 悬浮云控外壳注入）、`allowUserLogs`（控制用户自助查看脱敏实例日志）、`sessionTtl`、`rememberSessionTtl`、`oidcIssuer`、`oidcJwksUrl`（变更时自动清空 JWKS 缓存）、`upstreamLlmBaseUrl`、`masterDeepSeekApiKey`（宿主机隔离存储，API 永不回传明文，并防跨 Origin 外泄）。
  - **下次启动 / 停机生效**：`bootTimeout`、`stopGracePeriod`、`defaultCpuMilli`、`defaultMemoryBytes`、`nodeMaxOldSpacePercent`、`outboundHttpProxy`、`containerImage`（Podman）、`llmProxyContainerHost`。修改容器启动参数且存在运行中实例时，控制台会提示一键滚动刷新运行中实例。
  - **新租户生效**：`defaultDiskQuotaBytes`、`defaultLlmTokenQuota`（仅作为新租户初始配额，不强改老租户记录）。
- **宿主机手工编辑与一键恢复**：可直接在宿主机编辑 `<data-dir>/runtime-config.json`，随后点击控制台「从磁盘重载」或调用 `POST /cloud-api/v1/admin/config/reload` 校验并热加载（坏 JSON 会被拒绝且不影响当前运行态）；也可通过界面或 `POST /cloud-api/v1/admin/config/reset` 单项或全部恢复为启动默认值。
- **只读节点概览**：监听地址、公网地址、驱动类型、数据目录、Firecracker 路径与管理员凭据状态（仅展示是否已配置）在「节点与静态环境」模块中以只读方式展示。

### 统一 LLM 目录

管理员可通过 `/admin#llm` 或 `/cloud-api/v1/admin/llm/*` REST 接口集中管理平台模型目录：

- **支持协议**：`openai-completions`、`openai-responses`、`anthropic-messages`、`google-generative-ai`。
- **宿主机侧密钥隔离**：真实上游 API Key 仅存储在宿主机 SQLite 中，接口返回时自动脱敏（`apiKeyPreview`）。租户实例启动时会自动注入生成的 Cordis 补丁文件（`cloud-llm.patch.yml`），将各已启用提供商的 `baseURL` 指向宿主机 LLM 代理（`/internal/llm/p/<providerId>`），并使用单次启动虚拟 Token `dsh_vt_*` 鉴权。
- **模型能力元数据**：每个模型支持配置 `id`、`name`、`contextWindow`、`maxTokens`、`input`（`text`、`image`）与 `reasoningEfforts`（`off`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`）。
- **即时生效与实例刷新**：新增、修改或删除提供商后会立即热重载宿主机 LLM 代理缓存。调用 `POST /cloud-api/v1/admin/llm/refresh-instances`（或在 `/admin` 点击「应用到运行中实例」）可重启运行中的租户实例以同步最新模型目录；传入 `?force=1` 可强制中断活跃任务。

## 配置说明

所有配置项均支持通过环境变量设置，常用项同时支持 CLI 参数（CLI 参数优先于环境变量）；上述 27 项动态配置还可在运行期通过 `/admin` 或 `<data-dir>/runtime-config.json` 覆盖并热生效。

### 服务、运行时与存储

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `--listen` | `DSH_CLOUD_LISTEN` | `127.0.0.1:8090` | 对外网关 HTTP 监听地址 |
| `--llm-proxy-listen` | `DSH_CLOUD_LLM_PROXY_LISTEN` | `127.0.0.1:18091` | 宿主侧内部 LLM 出口代理监听地址 |
| — | `DSH_CLOUD_LLM_PROXY_CONTAINER_HOST` | `host.containers.internal` | 容器内访问宿主机 LLM 代理使用的主机名 |
| `--public-url` | `DSH_CLOUD_PUBLIC_URL` | `http://127.0.0.1:8090` | 对外公开访问地址（同步传给 DSH `--trusted-host`） |
| `--data-dir` | `DSH_CLOUD_DATA_DIR` | `~/.dsh-cloud-data` | 持久化目录，存放 `dsh-cloud.sqlite` 与租户 `/home/dsh` 卷 |
| `--host-data-dir` | `DSH_CLOUD_HOST_DATA_DIR` | `""` | 容器化运行控制面时对应的宿主机数据目录绝对路径（用于翻译 `-v` 挂载源路径） |
| `--container-network` | `DSH_CLOUD_CONTAINER_NETWORK` | `""` | 可选的兄弟容器共享网络名（启用后跳过回环 `-p`，直接按容器名 `:3080` 连通） |
| — | `DSH_CLOUD_NODE_ID` | `node-local-1` | 记录在 SQLite 中的逻辑节点标识 |
| `--driver` | `DSH_CLOUD_DRIVER` | `podman` | 运行时驱动：`podman`、`firecracker` 或 `local` |
| — | `DSH_CLOUD_PODMAN_BIN` | `podman` | Podman CLI 可执行文件路径或名称 |
| `--image` | `DSH_CLOUD_IMAGE` | `localhost/dsh-cloud-guest:latest` | 运行标准 `dsh --profile web` 的共享 OCI 镜像 |
| `--cloud-root` | `DSH_CLOUD_ROOT` | 当前工作目录 | 包含 `images/` 与 `guest-plugin/` 的 `dsh-cloud` 根目录 |
| `--dev-repo-mount` | `DSH_CLOUD_DEV_REPO_MOUNT` | `""` | 可选的宿主机 `deepseek-harness` 仓库路径（`local` 驱动默认优先使用 `third_party/deepseek-harness` 子模块，也可用于 `podman` 只读挂载） |

### 鉴权与管理员

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| — | `DSH_CLOUD_AUTH_SECRET` | 进程级随机生成（启动告警） | 管理员会话 Cookie 与 Bearer JWT 的 HS256 签名密钥（生产环境建议显式配置 32+ 字节随机值） |
| `--allow-self-registration` | `DSH_CLOUD_ALLOW_SELF_REGISTRATION` | `true` | 是否允许用户在 `/auth/register` 开放自助注册（支持 `/admin` 动态热开关） |
| `--workspace-shell` | `DSH_CLOUD_WORKSPACE_SHELL_ENABLED` | `true` | 是否在 `/u/<tenant>/` 顶层 HTML 注入 Shadow DOM 悬浮云控外壳（支持 `/admin` 动态热开关） |
| `--allow-user-logs` | `DSH_CLOUD_ALLOW_USER_LOGS` | `true` | 是否允许普通用户自助查看本人脱敏后的实例运行日志（支持 `/admin` 动态热开关） |
| — | `DSH_CLOUD_SESSION_TTL` | `24h` | 普通登录有状态会话有效期（过半自动滑动续期） |
| — | `DSH_CLOUD_REMEMBER_SESSION_TTL` | `168h` | 勾选「记住我」后的有状态会话有效期（需 `>= sessionTtl`） |
| — | `DSH_CLOUD_OIDC_ISSUER` | `""` | RS256 OIDC JWT 校验期望的 `iss` 声明 |
| — | `DSH_CLOUD_OIDC_JWKS_URL` | `""` | 用于验签 RS256 OIDC JWT 的 JWKS 地址 |
| `--admin-username` | `DSH_CLOUD_ADMIN_USERNAME` | `admin` | `/admin/login` 管理员用户名 |
| `--admin-password` | `DSH_CLOUD_ADMIN_PASSWORD` | `""` | `/admin/login` 管理员密码（未配置时禁用密码登录管理台） |
| `--admin-token` | `DSH_CLOUD_ADMIN_TOKEN` | `""` | 可选的静态 Bearer Token，用于无头自动化调用 `/cloud-api/v1/admin/*` |

### LLM 代理、生命周期与配额

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| — | `DSH_CLOUD_UPSTREAM_LLM_URL` | `https://api.deepseek.com` | 传统单上游 LLM 代理回退地址 |
| — | `DEEPSEEK_API_KEY` | `""` | 传统单上游回退使用的平台主 API Key |
| — | `DSH_CLOUD_OUTBOUND_HTTP_PROXY` | `""` | 可选的注入到容器内的 HTTP/HTTPS 出口代理 |
| `--idle-timeout` | `DSH_CLOUD_IDLE_TIMEOUT` | `10m` | 触发 Scale-to-Zero 的空闲时长 |
| — | `DSH_CLOUD_IDLE_CHECK_INTERVAL` | `15s` | 后台空闲回收与定时唤醒轮询间隔 |
| — | `DSH_CLOUD_SCHEDULE_WAKE_LEAD` | `15s` | 在 `nextScheduledAt` 之前提前拉起休眠实例的时间 |
| — | `DSH_CLOUD_SCHEDULE_MIN_AWAKE` | `2m` | 定时唤醒后的最短保活窗口 |
| — | `DSH_CLOUD_BOOT_TIMEOUT` | `45s` | 等待租户实例就绪的超时时间 |
| — | `DSH_CLOUD_WAKE_HOLD_TIMEOUT` | `25s` | 非 HTML 请求等待冷启动完成的最长时间（超时返回 `503`） |
| — | `DSH_CLOUD_STOP_GRACE` | `10s` | 优雅停机宽限期（`SIGTERM` -> `SIGKILL`） |
| — | `DSH_CLOUD_CPU_MILLI` | `2000` | 默认每租户 CPU 配额（毫核，2 vCPU） |
| — | `DSH_CLOUD_MEMORY_BYTES` | `2147483648` | 默认每租户内存上限（2 GiB） |
| — | `DSH_CLOUD_NODE_MAX_OLD_SPACE_PERCENT` | `50` | 按默认内存上限计算传给 `dsh web` 的 Node `--max-old-space-size` 占比（`10`–`90`，下限 `256 MiB`，`0` 表示交由 Node 自动） |
| — | `DSH_CLOUD_DISK_QUOTA_BYTES` | `21474836480` | 默认每租户磁盘配额（20 GiB） |
| — | `DSH_CLOUD_LLM_TOKEN_QUOTA` | `0` | 默认每租户累计 LLM Token 配额（`0` 表示不限制） |
| `--max-running-instances` | `DSH_CLOUD_MAX_RUNNING_INSTANCES` | `0` | 全局最大并发运行/启动中租户数上限（`0` 表示不限制，支持 `/admin` 动态热更新） |
| — | `DSH_CLOUD_MAX_IMPORT_BYTES` | `536870912` | `$DSH_HOME` 导入 `.tar.gz` 最大体积（512 MiB） |

### CubeSandbox（`--driver cubesandbox`）

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `--cube-api-url` | `DSH_CLOUD_CUBE_API_URL` | `""` | CubeAPI 地址（如 `http://192.168.110.20:13000`） |
| `--cube-proxy-url` | `DSH_CLOUD_CUBE_PROXY_URL` | `""` | CubeProxy 地址（如 `http://192.168.110.20:18080` 或 `https://192.168.110.20:443`） |
| — | `DSH_CLOUD_CUBE_API_KEY` | `e2b_000000` | CubeAPI Key（节点未开鉴权用默认非空值即可） |
| `--cube-template-id` | `DSH_CLOUD_CUBE_TEMPLATE_ID` | `""` | DSH CubeSandbox 模板 ID（支持 `/admin` 动态热更新） |
| — | `DSH_CLOUD_CUBE_DOMAIN` | `cube.app` | CubeProxy 域名后缀 |
| — | `DSH_CLOUD_CUBE_CA_CERT` | `""` | 可选自签 CA 证书路径（HTTPS CubeProxy 使用） |
| — | `DSH_CLOUD_CUBE_TIMEOUT` | `30m` | 单次创建/续期的沙箱 TTL（运行期按 1/3 周期自动续期） |

### Firecracker（Phase 2）

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `DSH_CLOUD_FC_KERNEL` | `""` | Linux `vmlinux` 内核镜像路径 |
| `DSH_CLOUD_FC_ROOTFS` | `""` | 由 `images/build-firecracker-rootfs.sh` 生成的只读 `ext4` rootfs 路径 |
| `DSH_CLOUD_FC_JAILER` | `""` | Firecracker `jailer` 可执行文件路径 |
| `DSH_CLOUD_FC_SNAPSHOT` | `false` | 是否启用 Firecracker 快照状态支持 |

## HTTP 路由与 API 参考

### 网关与登录

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/healthz` | 存活探针，返回 `200 ok` |
| `GET` | `/` | 已登录用户重定向至 `/u/<tenant>/`，未登录重定向至 `/auth/login` |
| `GET` / `POST` | `/auth/login` | 用户名 + 密码登录页及接口（Argon2id 校验 + SQLite 有状态会话 Cookie） |
| `GET` / `POST` | `/auth/register` | 开放自助注册页及接口（受 `allowSelfRegistration` 动态配置控制） |
| `GET` / `POST` | `/auth/logout` | 退出确认页（`GET`）与带 CSRF 防护的会话吊销接口（`POST`） |
| `GET` | `/account` | 个人账户自服务页面（个人资料、修改密码、活跃登录设备管理、工作区状态） |
| `ANY` | `/u/<tenant>` | `302` 重定向至 `/u/<tenant>/` |
| `ANY` | `/u/<tenant>/*` | 经鉴权的租户 HTTP 与 WebSocket 反向代理 |

### 租户自助 Portal API

需携带 `dsh_cloud_session` Cookie 或 `Authorization: Bearer <jwt>`。

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/cloud-api/v1/me/status` | 查询租户实例状态、驱动、运行时长、空闲休眠倒计时、活跃任务细分、Token/磁盘配额与 `allowUserLogs` 状态 |
| `GET` | `/cloud-api/v1/me/disk-usage` | 按需统计当前租户持久化数据卷磁盘占用与文件数（不暴露宿主机路径） |
| `GET` | `/cloud-api/v1/me/logs` | 读取经服务端脱敏后的本人实例最近运行日志（`?tail=200`，受 `allowUserLogs` 热开关控制） |
| `POST` | `/cloud-api/v1/me/start` | 拉起当前租户实例 |
| `POST` | `/cloud-api/v1/me/stop` | 优雅停止实例（存在活跃任务时返回 `409`，传 `?force=1` 可强制停止） |
| `POST` | `/cloud-api/v1/me/restart` | 重启实例（支持 `?force=1`） |
| `GET` | `/cloud-api/v1/me/dsh-home/export` | 静默停机（支持 `?force=1`）并流式导出与桌面端兼容的 `.dsh` `.tar.gz` 归档 |
| `POST` | `/cloud-api/v1/me/dsh-home/import` | 静默停机（支持 `?force=1`）、安全校验并原子替换请求体中的 `.dsh` `.tar.gz` 归档 |

### 管理控制台、实例与 LLM 管理 API

需携带 `dsh_cloud_admin_session` Cookie（通过 `/admin/login` 获取）或 `Authorization: Bearer <DSH_CLOUD_ADMIN_TOKEN>`。

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/admin` | 内置管理控制台（实例管理 / 动态配置 / 统一 LLM / 节点概览，支持深色/浅色切换） |
| `GET` / `POST` | `/admin/login` | 管理员登录页（支持表单或 JSON `{username, password}`） |
| `GET` | `/admin/logout` | 清除 `dsh_cloud_admin_session` Cookie |
| `GET` | `/cloud-api/v1/admin/instances` | 列出所有租户/实例、聚合统计指标与运行中实例实时 Guest 活跃度 |
| `POST` | `/cloud-api/v1/admin/instances` | 预创建租户（`{tenantId, llmTokenQuota?, diskQuotaBytes?, startNow?}`） |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>` | 获取单个租户实时运行状态、元数据、配额与 Guest 活跃细分 |
| `DELETE` | `/cloud-api/v1/admin/instances/<tenant>` | 停止/静默并删除租户控制面记录（支持 `force`、`deleteVolume` 与删卷二次确认 `confirmTenantId`） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/start` | 启动已存在的租户实例 |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/stop` | 优雅停止实例（存在活跃任务返回 `409`，传 `?force=1` 强制停止） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/restart` | 重启租户实例（支持 `?force=1`） |
| `PATCH` | `/cloud-api/v1/admin/instances/<tenant>/quotas` | 更新单租户 `llmTokenQuota` / `diskQuotaBytes` 或重置 `llmTokensUsed` |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/disk-usage` | 按需统计租户持久化数据卷磁盘占用与文件数量 |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/logs` | 读取实例最近日志（`?tail=200`，最大 `2000`；`podman` / `local` 驱动支持） |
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
├── dsh-cloud.sqlite                 # 控制面数据库（WAL 模式）：tenants、instances、llm_providers
├── runtime-config.json              # 动态配置覆盖文件（0600，支持宿主机编辑与 /admin 热重载）
├── tenants/<tenant>/home/           # 挂载为容器 /home/dsh 的持久化目录
│   ├── .dsh/                        # 标准 $DSH_HOME（与桌面端 ~/.dsh 完全兼容）
│   └── workspaces/default/          # 默认 Agent 工作区目录
└── runtime-secrets/<tenant>/        # 单次启动临时文件目录（0700/0600，每次启动前清理重建）
    ├── secret/gateway-secret        # 以 :rw 挂载至 /run/dsh-cloud，由 @deepseek-ai/dsh-cloud-guest 读取后立即 unlink
    ├── llm/cloud-llm.patch.yml      # 以只读 :ro 挂载至 /run/dsh-cloud-llm（Podman 模式）
    └── cloud-llm.patch.yml          # 动态生成的统一 LLM Cordis 补丁文件
```

## 生产部署检查清单

- 显式配置高强度 `DSH_CLOUD_AUTH_SECRET`（至少 32 字节随机值）以及 `DSH_CLOUD_ADMIN_PASSWORD` / `DSH_CLOUD_ADMIN_TOKEN`。
- 若仅允许内部管理员开户，请关闭开放自助注册（`--allow-self-registration=false` 或在 `/admin#config` 动态关闭）。
- 配置 `DSH_CLOUD_OIDC_ISSUER` 与 `DSH_CLOUD_OIDC_JWKS_URL` 以启用 RS256 OIDC JWT 鉴权。
- 将 `DSH_CLOUD_PUBLIC_URL` 设为 `https://...` 外部域名，自动开启 Cookie `Secure` 属性并配置 DSH `--trusted-host`。
- 确保 `--llm-proxy-listen` 仅绑定回环或宿主机内部网络接口，避免暴露到公网。
- 单域名提示：`/u/<tenant>/` 路径前缀路由在同一浏览器配置文件下切换不同租户时会共享源级 `localStorage`，多租户测试请使用独立浏览器配置文件。

## 测试

使用竞态检测器运行 Go 控制面测试套件：

```sh
go test -v -race ./...
```

Guest 插件单元测试位于 [`guest-plugin/tests/cloud-guest.spec.ts`](guest-plugin/tests/cloud-guest.spec.ts)，在 `deepseek-harness` 工作区测试框架下运行。

## Phase 2（Firecracker MicroVM）

[`internal/runtime/firecracker.go`](internal/runtime/firecracker.go) 已定义 `FirecrackerDriver` 契约、每租户稀疏 `ext4` 卷路径布局、`virtio-vsock` `CONNECT 3080` 拨号器与 `nftables` TAP 出口隔离规则生成器（阻断东西向、RFC1918 与云元数据地址 `169.254.169.254`），配合 [`images/build-firecracker-rootfs.sh`](images/build-firecracker-rootfs.sh) 面向 Linux KVM 宿主机完成 Phase 2 扩展：

```sh
./images/build-firecracker-rootfs.sh localhost/dsh-cloud-guest:latest /var/lib/dsh-cloud/rootfs.ext4 2048
```

## 延伸阅读

- [`guest-plugin/README.zh.md`](guest-plugin/README.zh.md) — `@deepseek-ai/dsh-cloud-guest` 网关鉴权与 `/_dsh_cloud/status` 探针文档。
- [`docs/container-deployment.zh.md`](docs/container-deployment.zh.md) — `dsh-cloud` 控制面容器化部署指南（Linux Podman / Docker / macOS 与安全边界）。
- [`docs/2026-12-21-dsh-cloud-multi-user-orchestration.zh.md`](docs/2026-12-21-dsh-cloud-multi-user-orchestration.zh.md) — 架构设计笔记、备选方案对比与风险分析。
