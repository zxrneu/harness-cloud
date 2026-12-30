# 配置参考、数据目录与生产检查清单

本文档汇总 `harness-cloud` 的全部 CLI 参数、环境变量、动态热更新配置、数据目录结构、生产部署检查清单，以及从旧版 `dsh-cloud` 平滑升级的兼容说明。

## 配置优先级

所有配置项均支持通过环境变量设置，常用项同时支持 CLI 参数；支持热更新的 43 项动态配置还可在运行期通过 `/admin` 管理台或宿主机上的 `<data-dir>/runtime-config.json` 覆盖。

优先级从高到低为：

```text
<data-dir>/runtime-config.json  >  CLI 参数  >  环境变量  >  内置默认值
```

## 服务、运行时与存储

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
| `--enable-superagent` | `HARNESS_CLOUD_SUPERAGENT_ENABLED` | `false` | 是否启用 DeepSeek Super-agent 工作区（`/s/<tenant>/` 与 Webhook 唤醒，默认关闭，支持 `podman` / `local` 驱动与 `/admin` 热开关） |
| `--superagent-image` | `HARNESS_CLOUD_SUPERAGENT_IMAGE` | `localhost/harness-cloud-superagent:latest` | 运行 `dsh --profile superagent` 的衍生 OCI 镜像（基于 `harness-cloud-dsh` 叠加 `gh` CLI 与 `dsh-superagent` 插件） |
| `--superagent-repo` | `HARNESS_CLOUD_SUPERAGENT_REPO` | `""` | `--driver local` 模式下指向本地已构建 `dsh-superagent-prototype` 插件目录的路径 |
| `--superagent-cpu-milli` | `HARNESS_CLOUD_SUPERAGENT_CPU_MILLI` | `0` | Super-agent 容器专用 CPU 覆盖配额（毫核，`0` 表示继承默认 CPU 配额，支持 `/admin` 热更新） |
| `--superagent-memory-bytes` | `HARNESS_CLOUD_SUPERAGENT_MEMORY_BYTES` | `0` | Super-agent 容器专用内存上限覆盖（字节，`0` 表示继承默认内存上限，非零最低 `64 MiB`，支持 `/admin` 热更新） |
| `--superagent-max-keep-alive` | `HARNESS_CLOUD_SUPERAGENT_MAX_KEEP_ALIVE` | `0` | 全节点允许开启 Keep-Alive 免休眠的 Super-agent 实例总数上限（`0` 表示不限制，支持 `/admin` 热更新） |
| `--superagent-webhook-min-awake` | `HARNESS_CLOUD_SUPERAGENT_WEBHOOK_MIN_AWAKE` | `5m` | Webhook 唤醒 Super-agent 后的最短保活窗口（最低 `10s`，支持 `/admin` 热更新） |
| `--default-workspace` | `HARNESS_CLOUD_DEFAULT_WORKSPACE` | `dsh` | 新用户默认工作区（`dsh`、`pi-web`、`pi-roam` 或 `superagent`；Pi 选项需 `--driver podman`，`superagent` 需 `podman` 或 `local` 且已启用） |
| `--cloud-root` | `HARNESS_CLOUD_ROOT` | 当前工作目录 | 包含 `images/` 与 `guest-plugin/` 的 `harness-cloud` 根目录 |
| `--dev-repo-mount` | `HARNESS_CLOUD_DEV_REPO_MOUNT` | `""` | 可选的宿主机 `deepseek-harness` 仓库路径（`local` 驱动默认优先使用 `third_party/deepseek-harness` 子模块，也可用于 `podman` 只读挂载） |

## 鉴权与管理员

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| — | `HARNESS_CLOUD_AUTH_SECRET` | 进程级随机生成（启动告警） | 管理员会话 Cookie 与 Bearer JWT 的 HS256 签名密钥（生产环境建议显式配置 32+ 字节随机值） |
| `--allow-self-registration` | `HARNESS_CLOUD_ALLOW_SELF_REGISTRATION` | `true` | 是否允许用户在 `/auth/register` 开放自助注册（支持 `/admin` 动态热开关） |
| `--workspace-shell` | `HARNESS_CLOUD_WORKSPACE_SHELL_ENABLED` | `true` | 是否在工作区顶层 HTML 注入 Shadow DOM 悬浮云控外壳（支持 `/admin` 动态热开关） |
| `--allow-user-logs` | `HARNESS_CLOUD_ALLOW_USER_LOGS` | `true` | 是否允许普通用户自助查看本人脱敏后的实例运行日志（支持 `/admin` 动态热开关） |
| `--preview-base-domain` | `HARNESS_CLOUD_PREVIEW_BASE_DOMAIN` | `""` | 独立应用端口预览泛域名根后缀（如 `preview.example.com`，匹配单级通配子域 `p<port>-<agent>-<slug>.preview.example.com`；本地 `localhost` 自动支持 `*.localhost`，支持 `/admin` 动态热更新） |
| `--preview-path-fallback` | `HARNESS_CLOUD_PREVIEW_PATH_FALLBACK_ENABLED` | `true` | 未配泛域名时自动启用同域路径回退 `/u/<tenant>/p/[pi/]<port>/` 开箱即用（默认开启，配泛域名或本地 `localhost` 时优先走子域；如需严格跨源隔离可在 `/admin` 热关闭） |
| `--preview-sharing` | `HARNESS_CLOUD_PREVIEW_SHARING_ENABLED` | `false` | 是否允许成员为预览端口生成 `1h`/`24h`/`7d` 可撤销临时分享链接（默认关闭，支持 `/admin` 动态热开关；访客访问休眠实例不触发唤醒） |
| — | `HARNESS_CLOUD_SESSION_TTL` | `24h` | 普通登录有状态会话有效期（过半自动滑动续期） |
| — | `HARNESS_CLOUD_REMEMBER_SESSION_TTL` | `168h` | 勾选「记住我」后的有状态会话有效期（需 `>= sessionTtl`） |
| — | `HARNESS_CLOUD_OIDC_ISSUER` | `""` | RS256 OIDC JWT 校验期望的 `iss` 声明 |
| — | `HARNESS_CLOUD_OIDC_JWKS_URL` | `""` | 用于验签 RS256 OIDC JWT 的 JWKS 地址 |
| `--oidc-audience` | `HARNESS_CLOUD_OIDC_AUDIENCE` | `""` | 可选校验 RS256 OIDC JWT 的 `aud` 声明 |
| `--admin-username` | `HARNESS_CLOUD_ADMIN_USERNAME` | `admin` | `/admin/login` 管理员用户名 |
| `--admin-password` | `HARNESS_CLOUD_ADMIN_PASSWORD` | `""` | `/admin/login` 管理员密码（未配置时禁用密码登录管理台） |
| `--admin-token` | `HARNESS_CLOUD_ADMIN_TOKEN` | `""` | 可选的静态 Bearer Token，用于无头自动化调用 `/cloud-api/v1/admin/*` |

## LLM 代理、生命周期与配额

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
| — | `HARNESS_CLOUD_DISK_QUOTA_BYTES` | `21474836480` | 默认每租户磁盘配额（20 GiB；归档导入与工作区在线上传/解压均严格硬拦截返回 `DISK_QUOTA_EXCEEDED`，容器运行期间作为软配额监控提示） |
| — | `HARNESS_CLOUD_LLM_TOKEN_QUOTA` | `0` | 默认每租户累计 LLM Token 配额（`0` 表示不限制） |
| `--max-running-instances` | `HARNESS_CLOUD_MAX_RUNNING_INSTANCES` | `0` | 全局最大并发运行/启动中租户数上限（`0` 表示不限制，支持 `/admin` 动态热更新） |
| — | `HARNESS_CLOUD_MAX_IMPORT_BYTES` | `536870912` | `$DSH_HOME` / `.pi` 导入 `.tar.gz` 最大体积（512 MiB） |
| — | `HARNESS_CLOUD_MAX_WORKSPACE_UPLOAD_BYTES` | `268435456` | 工作区在线文件管理器单文件上传上限（默认 256 MiB，范围 1 MiB–2 GiB，支持 `/admin` 动态热更新） |

## CubeSandbox（`--driver cubesandbox`）

详细部署与演进路线请参见 [`cubesandbox-driver.zh.md`](cubesandbox-driver.zh.md)。

| CLI 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `--cube-api-url` | `HARNESS_CLOUD_CUBE_API_URL` | `""` | CubeAPI 地址（如 `http://192.168.110.20:13000`） |
| `--cube-proxy-url` | `HARNESS_CLOUD_CUBE_PROXY_URL` | `""` | CubeProxy 地址（如 `http://192.168.110.20:18080` 或 `https://192.168.110.20:443`） |
| — | `HARNESS_CLOUD_CUBE_API_KEY` | `e2b_000000` | CubeAPI Key（节点未开鉴权用默认非空值即可） |
| `--cube-template-id` | `HARNESS_CLOUD_CUBE_TEMPLATE_ID` | `""` | DSH CubeSandbox 模板 ID（支持 `/admin` 动态热更新） |
| — | `HARNESS_CLOUD_CUBE_DOMAIN` | `cube.app` | CubeProxy 域名后缀 |
| — | `HARNESS_CLOUD_CUBE_CA_CERT` | `""` | 可选自签 CA 证书路径（HTTPS CubeProxy 使用） |
| — | `HARNESS_CLOUD_CUBE_TIMEOUT` | `30m` | 单次创建/续期的沙箱 TTL（运行期按 1/3 周期自动续期） |

## Firecracker（Phase 2）

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `HARNESS_CLOUD_FC_KERNEL` | `""` | Linux `vmlinux` 内核镜像路径 |
| `HARNESS_CLOUD_FC_ROOTFS` | `""` | 由 `images/build-firecracker-rootfs.sh` 生成的只读 `ext4` rootfs 路径 |
| `HARNESS_CLOUD_FC_JAILER` | `""` | Firecracker `jailer` 可执行文件路径 |
| `HARNESS_CLOUD_FC_SNAPSHOT` | `false` | 是否启用 Firecracker 快照状态支持 |

## 动态热更新配置（43 项）

通过 `/admin` 的「动态配置中心」或 `<data-dir>/runtime-config.json`（`0600` 权限，仅保存被覆盖的字段，重启自动保持）可免重启调整以下 43 项配置，按生效时机分为三类：

- **立即生效（27 项）**：
  `idleTimeout`、`idleCheckInterval`（自动重置后台巡检定时器）、`scheduleWakeLead`（自动重置定时唤醒定时器）、`scheduleMinAwake`、`wakeHoldTimeout`、`superAgentWebhookMinAwake`、`maxRunningInstances`、`superAgentMaxKeepAlive`、`maxImportArchiveBytes`、`maxWorkspaceUploadBytes`、`piEnabled`、`piRoamSharingEnabled`（默认关闭）、`superAgentEnabled`（默认关闭）、`llmProxyAllowAllPaths`（默认关闭）、`allowSelfRegistration`、`workspaceShellEnabled`（控制工作区悬浮云控外壳注入）、`allowUserLogs`（控制用户自助查看脱敏实例日志）、`previewBaseDomain`（独立预览子域根域名）、`previewPathFallbackEnabled`（同域路径预览回退，默认开启）、`previewSharingEnabled`（临时对外预览分享，默认关闭）、`sessionTtl`、`rememberSessionTtl`、`oidcIssuer`、`oidcJwksUrl`（变更时自动清空 JWKS 缓存）、`oidcAudience`、`upstreamLlmBaseUrl`、`masterDeepSeekApiKey`（宿主机隔离存储，API 永不回传明文，并防跨 Origin 外泄）。
- **下次启动 / 停机生效（12 项）**：
  `bootTimeout`、`stopGracePeriod`、`defaultCpuMilli`、`defaultMemoryBytes`、`superAgentCpuMilli`、`superAgentMemoryBytes`、`nodeMaxOldSpacePercent`、`outboundHttpProxy`、`containerImage`（Podman）、`piContainerImage`（Podman）、`superAgentContainerImage`（Podman）、`llmProxyContainerHost`。修改容器启动参数且存在运行中实例时，管理台会提示一键滚动刷新运行中实例。
- **新租户生效（4 项）**：
  `defaultDiskQuotaBytes`、`defaultLlmTokenQuota`、`defaultWorkspace`、`cubeSandboxTemplateId`（仅作为新租户初始配置，不强改老租户记录）。

关于在管理台操作、宿主机手工编辑与重置配置的操作流程，详见 [`admin-guide.zh.md`](admin-guide.zh.md)。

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
│   ├── superagent-home/             # Super-agent 持久化家目录（挂载为容器 /home/harness）
│   │   └── .dsh/superagent-state/   # Tickets、游标、规则与原生 Source 状态
│   └── workspaces/                  # DSH、Pi 与 Super-agent 共享的项目工作区（容器内均挂载为 /workspace）
│       └── default/                 # 默认工作目录（/workspace/default）
└── runtime-secrets/<tenant>/        # 单次启动临时文件目录（0700/0600，每次启动前清理重建）
    ├── secret/gateway-secret        # 以 :rw 挂载至 /run/dsh-cloud，由 @deepseek-ai/dsh-cloud-guest 读取后立即 unlink
    ├── llm/cloud-llm.patch.yml      # 以只读 :ro 挂载至 /run/dsh-cloud-llm（Podman 模式）
    ├── pi/                          # Pi 实例独立的 secret 与 models.json 目录
    ├── superagent/                  # Super-agent 实例独立的 secret 与 cloud-llm.patch.yml 目录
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

## 向后兼容与平滑升级（旧名 `dsh-cloud`）

`harness-cloud` 原名 `dsh-cloud`，对旧节点提供零中断平滑升级：

- **环境变量**：所有 `HARNESS_CLOUD_*` 环境变量均自动回退读取旧版 `DSH_CLOUD_*` 值。
- **数据目录与数据库**：升级已有节点时自动复用 `~/.dsh-cloud-data` 目录及 `dsh-cloud.sqlite` 数据库文件。
- **用户会话**：既有登录会话 Cookie 保持兼容，无需全员重新登录。
