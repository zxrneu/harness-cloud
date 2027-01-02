# 管理控制台使用指南（`/admin`）

`harness-cloud` 内置开箱即用的 Web 管理控制台，无需部署额外管理服务。在浏览器访问 `http://<your-host>:8090/admin`，使用 `--admin-username` / `--admin-password`（或自动化场景使用 `HARNESS_CLOUD_ADMIN_TOKEN`）登录后，即可管理以下五大模块（支持深色 / 浅色 / 跟随系统主题切换）：

- **实例管理**（`/admin#instances`）
- **用户管理**
- **动态配置中心**（`/admin#config`）
- **统一 LLM 目录**（`/admin#llm`）
- **节点概览**（只读静态运行环境）

对应的编程接口详见 [`api.zh.md`](api.zh.md)。

## 1. 实例管理（`/admin#instances`）

管理员可通过 `/admin`（默认落地页）或 `/cloud-api/v1/admin/instances*` REST 接口监控与运维全部租户实例：

- **全景监控与实时探针**：汇总总租户数、运行中/已停止/过渡态实例数、活跃任务数与累计 Token 消耗，提供状态筛选、搜索与页面可见感知的 5 秒智能自动轮询（支持暂停）。对运行中实例并发限流探测 `/_dsh_cloud/status`，实时展示 `runningAgents`、`queuedAgents`、`activeJobs` 与 `runningTerminals` 细分指标。
- **单实例生命周期控制**：支持单个租户启动、停止与重启；遇到活跃任务时默认返回 `409 Conflict` 并引导二次确认强制执行（`?force=1`）。
- **租户预创建与实时配额管理**：支持预创建租户（可自定义初始 LLM Token / 磁盘配额及勾选“创建后立即启动”）；在详情抽屉内可随时修改单租户 `llmTokenQuota`、`diskQuotaBytes` 或一键重置已用 Token（Token 配额调整与归零立即在 `llmproxy` 生效）。
- **按需磁盘占用与运行日志**：支持按需扫描数据卷大小与文件数（`GET .../disk-usage`），并支持查看最近实例输出日志（`GET .../logs?tail=200`：`podman` 驱动调用 `podman logs`，`local` 驱动读取有界内存环形缓冲，`firecracker` Phase 1 友好提示暂不支持）。
- **多引擎与 SuperAgent 实例管理**：支持在新建租户对话框和实例详情抽屉中统一管理 `dsh`、`pi` 与 `superagent` 实例；对 Super-agent 实例直接展示「常驻（Keep-Alive）」「Webhook」「协作者人数」标签，并提供独立的管理员配置与白名单 API。
- **双模式安全删除**：先停止/静默实例并清理数据库控制面记录与 `runtime-secrets/<tenant>`。默认保留宿主机租户数据卷；勾选“同时彻底删除宿主机数据卷”时前后端均强制校验 `confirmTenantId == tenantId`，且删除路径严格限定在 `<data-dir>/tenants/<tenant>` 目录内。

## 2. 动态配置中心（`runtime-config.json`）

管理员可通过 `/admin` 的「动态配置中心」或 `/cloud-api/v1/admin/config*` REST 接口在运行期热更新控制面配置，无需重启 `harness-cloud`：

- **覆盖模型与优先级**：启动期 CLI 参数与环境变量作为不可变基线，界面修改的覆盖项以 `0600` 权限原子写入 `<data-dir>/runtime-config.json`（仅记录被覆盖字段，重启自动保持），优先级为：`runtime-config.json` > CLI 参数 > 环境变量 > 内置默认值。
- **43 项热更新配置与生效时机**：完整字段清单与生效分类（立即生效 / 下次启动或停机生效 / 新租户生效）见 [`configuration.zh.md`](configuration.zh.md#动态热更新配置43-项)。包含 SuperAgent 开关、容器镜像、CPU/内存覆盖配额、常驻上限与 Webhook 保活窗口，以及应用预览泛域名（`previewBaseDomain`）、同域路径回退（`previewPathFallbackEnabled`）、临时预览分享（`previewSharingEnabled`）及工作区单文件上传上限（`maxWorkspaceUploadBytes`）。修改容器启动参数且存在运行中实例时，控制台会提示一键滚动刷新运行中实例。
- **宿主机手工编辑与一键恢复**：可直接在宿主机编辑 `<data-dir>/runtime-config.json`，随后点击控制台「从磁盘重载」或调用 `POST /cloud-api/v1/admin/config/reload` 校验并热加载（坏 JSON 会被拒绝且不影响当前运行态）；也可通过界面或 `POST /cloud-api/v1/admin/config/reset` 单项或全部恢复为启动默认值。
- **只读节点概览**：监听地址、公网地址、驱动类型、数据目录、Firecracker 路径与管理员凭据状态（仅展示是否已配置）在「节点与静态环境」模块中以只读方式展示。

## 3. 统一 LLM 目录（`/admin#llm`）

管理员可通过 `/admin#llm` 或 `/cloud-api/v1/admin/llm/*` REST 接口集中管理平台模型目录：

- **支持协议**：`openai-completions`、`openai-responses`、`anthropic-messages`、`google-generative-ai`。
- **宿主机侧密钥隔离与推理端点白名单**：真实上游 API Key 仅存储在宿主机 SQLite 中，接口返回时自动脱敏（`apiKeyPreview`）。租户实例启动时会自动注入生成的 Cordis 补丁文件（`cloud-llm.patch.yml`）/ Pi `models.json`，将各已启用提供商的 `baseURL` 指向宿主机 LLM 代理（`/internal/llm/p/<providerId>`），并使用单次启动虚拟 Token `dsh_vt_*` 鉴权。代理默认仅放行标准推理端点（如需非推理上游路径，可显式开启 `HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS=true`），并在租户配额记录缺失或不可读时 fail-closed。
- **模型能力元数据**：每个模型支持配置 `id`、`name`、`contextWindow`、`maxTokens`、`input`（`text`、`image`）与 `reasoningEfforts`（`off`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`）。
- **连通性测试与自动发现**：支持在界面测试单个提供商的 `<baseUrl>/models` 连通性与凭证，并支持一键拉取上游模型列表自动填充规格。
- **即时生效与实例刷新**：新增、修改或删除提供商后会立即热重载宿主机 LLM 代理缓存。调用 `POST /cloud-api/v1/admin/llm/refresh-instances`（或在 `/admin` 点击「应用到运行中实例」）可重启运行中的租户实例以同步最新模型目录；传入 `?force=1` 可强制中断活跃任务。

## 4. 租户自助工作台（`/account`、`/files` 与悬浮云控抽屉）

终端用户登录工作区后，可通过 `/w/dsh`、`/w/pi-web`、`/w/pi-roam` 或工作区右上角悬浮胶囊（4 Tab：**概览 / 端口 / 文件 / 日志**）一键管理：

- **应用端口预览（悬浮抽屉「端口」Tab）**：自动扫描容器内监听的用户应用端口或手动输入端口号，一键打开独立子域预览（支持 HTTP/SSE/WebSocket/HMR）；管理员开启 `previewSharingEnabled` 后可生成 `1h`/`24h`/`7d` 可撤销临时分享链接。
- **工作区文件传输（悬浮抽屉「文件」Tab & 独立宽屏页 `/files`）**：浏览 `/workspace` 目录、拖拽上传多文件/文件夹、打包下载 `.zip`、安全解压 `.zip`/`.tar.gz`、新建/重命名/删除；Podman/Local 下即使实例休眠也可免唤醒直接读写。
- **个人自助台（`/account`）**：查看当前实例运行状态、Token/磁盘配额、脱敏运行日志（受 `allowUserLogs` 热开关控制）、手动启停/重启实例、一键导出/导入 `.dsh`、`.pi` 与 `superagent` 归档备份，管理 SuperAgent 常驻模式、GitHub/飞书 Webhook 唤醒密钥与 `view`/`write` 协作者白名单（及直达「共享给我的 SuperAgent」），以及管理个人资料、密码、活跃登录设备会话与 Pi Roam 邀请协作。
