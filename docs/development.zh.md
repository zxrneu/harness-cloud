# 架构细节、仓库结构与本地开发指南

本文档面向项目贡献者与需要深入了解实现机制的工程师，涵盖核心架构要点、仓库目录结构、本地进程开发模式、测试检查及 Firecracker 镜像构建说明。

## 架构要点

- **每租户配置隔离 + 工作区共享**：1 个租户拥有各自独立的引擎家目录（DSH 为 `home/`，Pi Agent 为 `pi-home/`，Super-agent 为 `superagent-home/`，容器内均挂在 `/home/harness`），同时共享一份 `workspaces/` 项目代码卷（容器内均挂在 `/workspace`，默认工作目录 `/workspace/default`），实例可独立按需启停并共享租户磁盘/Token 配额。
- **单域名多工作区网关**：DSH 挂载在 `/u/<tenant>/`；Pi Web 与 Pi Roam 通过 `/w/pi-web`、`/w/pi-roam` 切换并复用根路径 `/`（含确定性子路径路由、Pi Roam 自动 Owner SSO、PWA Service Worker 隔离、双向 WebSocket 隧道、单飞冷启动合并与唤醒等待页）。
- **统一鉴权与上游私有凭证直通**：网关校验 HS256 网关会话 Cookie 或 RS256 OIDC JWT（经 JWKS 验签），跨租户访问直接返回 `403`，清洗外部伪造的 `x-dsh-cloud-*` 头后注入每次启动随机生成的 256-bit 私有密钥，分别由 DSH [`@deepseek-ai/dsh-cloud-guest`](../guest-plugin/README.zh.md) 与 Pi [`pi-guest-shim`](../pi-guest-shim/server.mjs) 做常量时间校验。
- **宿主侧 LLM 出口代理与统一模型管理**：按 `(tenant, agentType)` 签发每启动周期的 `dsh_vt_*` 虚拟 Token。支持单上游回退（`DEEPSEEK_API_KEY` + `HARNESS_CLOUD_UPSTREAM_LLM_URL`）及 `/admin` 统一配置的多厂商模型目录（自动分别渲染 DSH `cloud-llm.patch.yml` 与 Pi `models.json`，使用 `$DEEPSEEK_API_KEY` 环境变量插值且保留用户 BYOK 配置）。
- **空闲 Scale-to-Zero 与定时唤醒**：仅在网关无流量且 `/_dsh_cloud/status` 确认 `activeTasks: false` 时优雅停机，持久化 `nextScheduledAt` 至 SQLite，并在任务到期前自动拉起休眠实例。
- **应用端口预览与安全路由**：DSH `guest-plugin` 与 Pi `pi-guest-shim` 在 `:3080` 通道内置受 `x-dsh-cloud-gateway-secret` 保护的 `/_dsh_cloud/ports`、HTTP `/_dsh_cloud/port/<port>/*` 与 WebSocket `/_dsh_cloud/port-ws` 代理。网关顶层按 `Host` 拦截单级子域 `p<port>-<agent>-<preview_slug>.<base>`（本地 `localhost` 自动启用 `*.localhost`），通过 `/preview/open` 30s 一次性票据签发 Host-only `dsh_preview_session` Cookie 并强制剥离上游 `Set-Cookie` 的 `Domain` 属性防跨租户 Cookie Tossing；访客分享链接（`preview_shares` 表）永不唤醒休眠实例。
- **休眠免唤醒工作区文件层（`WorkspaceFS`）**：`internal/runtime/workspace_fs.go` 基于 Go `os.OpenRoot` 实现内核级路径与符号链接沙箱隔离，Podman 与 Local 通过 `WorkspaceRootResolver` 直接读写宿主机 `workspaces/` 目录（无需唤醒容器），提供流式上传、冲突处理、实时磁盘配额扣减、流式 `.zip` 打包与安全解压。
- **数据备份与迁移**：支持 `$DSH_HOME`（`/cloud-api/v1/me/dsh-home/export|import`）、Pi `.pi` 目录（`/cloud-api/v1/me/pi-home/export|import`）与 Super-agent 状态卷（`/cloud-api/v1/me/superagent-home/export|import`）静默导出/安全导入。

## 仓库目录结构

```text
.
├── cmd/harness-cloud/      # CLI 入口、顶层预览子域分发与 HTTP 服务装配
├── internal/
│   ├── admin/              # /admin 管理控制台（TypeScript 源码 frontend/src/ -> go:embed assets/）与 instances*/config*/llm/* 接口
│   ├── auth/               # HS256 会话 Cookie、RS256 OIDC JWKS、域分离作用域签名、默认工作区偏好与独立管理员鉴权
│   ├── config/             # CLI 参数、HARNESS_CLOUD_*（兼容 DSH_CLOUD_*）环境变量与 43 项 runtime-config.json 动态覆盖
│   ├── gateway/            # /u/<tenant>/、/w/{workspace}、预览子域/路径回退路由、WebSocket 隧道、4-Tab 悬浮壳层与唤醒页
│   ├── llmproxy/           # 宿主侧多引擎虚拟 Token LLM 出口代理与租户共享 Token 计量
│   ├── orchestrator/       # 多引擎实例生命周期、单飞冷启动、空闲回收、定时唤醒、端口探测/分享、WorkspaceFS 桥接
│   ├── portal/             # /account、独立宽屏 /files、/cloud-api/v1/me/{ports,preview-shares,files,dsh-home,pi-home}*
│   ├── runtime/            # RuntimeDriver / MultiAgentDriver / WorkspaceRootResolver / LocalWorkspaceFS（podman、firecracker、cubesandbox、local）
│   ├── store/              # SQLite WAL 持久化（Schema v7：tenants.preview_slug、instances、users、preview_shares、llm_providers、superagent_settings/collaborators）
│   └── webassets/          # 共享零依赖 UMD 前端组件（cloud-common.js、workspace-files-ui.js）
├── guest-plugin/           # @deepseek-ai/dsh-cloud-guest Cordis 插件（鉴权 + 多 Principal 协作者隔离 + /_dsh_cloud/status + 端口代理）
├── superagent-bundle/      # 自包含多源 Super-agent Cordis 插件套件（GitHub / GitLab gitlab-watch / 飞书平级可选）
├── pi-guest-shim/          # Pi Agent 容器内轻量网关层（:3080 鉴权、懒启动 pi-web/pi-roam、Roam SSO、端口探测/代理、models.json 合并）
├── dsh-browser-bridge/     # Git Submodule：Chrome 扩展 + DSH Cordis 插件（本地浏览器安全桥接）
├── images/                 # DSH Containerfile、Pi Containerfile.pi、控制面 Containerfile.cloud 与入口脚本
├── deploy/                 # Compose 部署模板（podman-socket / docker-socket）与环境变量样例
├── third_party/
│   └── deepseek-harness/   # Git Submodule：未分叉的标准 deepseek-harness 运行时
└── docs/                   # 架构设计、部署运维与参考文档
```

## 本地进程开发模式（`--driver local`）

在 macOS 或 Linux 上开发调试 DSH 时，可直接以每租户独立宿主机 Node.js 子进程运行标准 `dsh --profile web`，免去构建容器镜像的等待：

```sh
# 1. 初始化子模块并构建 deepseek-harness（首次运行）
git submodule update --init --recursive
cd third_party/deepseek-harness && pnpm install && pnpm run build
cd ../..

# 2. 启动 harness-cloud（local 驱动会自动探测 third_party/deepseek-harness，也可通过 --dev-repo-mount 覆盖）
go run ./cmd/harness-cloud \
  --driver local \
  --listen 127.0.0.1:8090 \
  --data-dir /tmp/harness-cloud-data
```

> **本地端口预览与文件传输调试提示**：使用 `http://localhost:8090` 访问时，浏览器会自动将 `*.localhost` 解析至 `127.0.0.1`，无需修改 `/etc/hosts` 即可在悬浮抽屉「端口」Tab 直接打开 `http://p<port>-dsh-<slug>.localhost:8090/` 联调；工作区文件管理器 `/files` 在实例停止状态下也可直接测试读写。

## 测试与质量检查

一键运行全部 Go 格式检查、`go vet`、竞态测试、JS/TS 测试（含 `pi-guest-shim` 端口代理、`dsh-browser-bridge` 与 `/admin` 前端单测）与 Shell 语法检查（与 CI 保持一致）：

```sh
make check
```

或单独运行 Go 控制面竞态测试套件：

```sh
go test -v -race -count=1 ./...
```

Guest 插件单元测试位于 [`guest-plugin/tests/cloud-guest.spec.ts`](../guest-plugin/tests/cloud-guest.spec.ts)（在 `deepseek-harness` 工作区测试框架下运行）；Pi Guest Shim 端口代理测试位于 [`pi-guest-shim/tests/port-proxy.test.mjs`](../pi-guest-shim/tests/port-proxy.test.mjs)（已纳入 `make test-js`）。

## Phase 2（Firecracker MicroVM）

[`internal/runtime/firecracker.go`](../internal/runtime/firecracker.go) 已定义 `FirecrackerDriver` 契约、每租户稀疏 `ext4` 卷路径布局、`virtio-vsock` `CONNECT 3080` 拨号器与 `nftables` TAP 出口隔离规则生成器（阻断东西向、RFC1918 与云元数据地址 `169.254.169.254`），配合 [`images/build-firecracker-rootfs.sh`](../images/build-firecracker-rootfs.sh) 面向 Linux KVM 宿主机完成 rootfs 导出：

```sh
./images/build-firecracker-rootfs.sh localhost/harness-cloud-dsh:latest /var/lib/harness-cloud/rootfs.ext4 2048
```

更多运行时驱动对比与原理细节见 [`runtime-drivers.zh.md`](runtime-drivers.zh.md)；早期架构权衡与风险分析见 [`2026-12-21-dsh-cloud-multi-user-orchestration.zh.md`](2026-12-21-dsh-cloud-multi-user-orchestration.zh.md)。
