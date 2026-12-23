# `--driver cubesandbox` 实现原理、部署运维与演进路线

本文档阐述 `dsh-cloud` 第四种运行时驱动 **`--driver cubesandbox`** 的架构原理、针对 `192.168.110.20`（CubeSandbox `v0.8.0` 单机节点）的模板制作与网络隔离实操、模板升级迁移指引，以及后续**方案 B（独立 POSIX Volume）**与**方案 C（冻结进程热恢复）**的演进路线。

---

## 1. 架构概览与设计选择（方案 A）

`--driver cubesandbox` 使用纯 Go 客户端（零外部依赖，保持单二进制）直连 CubeSandbox 的 **CubeAPI**（E2B 兼容 REST 接口）与 **CubeProxy**（转发到 MicroVM 内置 `envd :49983` 和 `dsh :3080`），在每个租户独占的 KVM MicroVM 内运行未分叉的标准 `dsh --profile web`。

```text
浏览器 (https://cloud.example.com/u/alice/)
   │
   ▼
dsh-cloud 控制面（同机 192.168.110.20 或局域网跨机部署）
   ├─ Gateway：校验登录态 + 外层 Origin 同源校验 → 改写 Host/Origin 为 3080-<sandboxId>.cube.app
   ├─ Orchestrator：singleflight / Scale-to-Zero / maxRunningInstances 并发护栏
   ├─ CubeSandboxDriver：
   │     ├─ CubeAPI (:13000)：Create / Get / List(v2) / Pause / Resume / Timeout(续期) / Delete
   │     └─ CubeProxy (:18080 HTTP 或 :443 HTTPS) ──► envd (:49983)：文件上传/下载 + Connect-RPC 进程启停
   └─ Host LLM Proxy（同机 192.168.110.20:18091 / 跨机 LAN_IP:18091）
         ▲
         │ dsh_vt_* 虚拟 Token
┌────────┴───────────────────────────────────────────────┐
│  CubeSandbox MicroVM (KVM 独立内核 + XFS cubecow)       │
│  ├─ envd (:49983)：CubeSandbox 内置控制面代理            │
│  ├─ dsh --profile web (:3080, uid 1000)                │
│  │    ├─ --trusted-host <PublicAuthority>              │
│  │    ├─ --trusted-host 3080-<sandboxId>.cube.app      │
│  │    └─ 内层沙箱：完整 bwrap + Landlock                │
│  └─ /home/dsh（持久化在 cubecow 可写层，含 .dsh 与工作区） │
└────────────────────────────────────────────────────────┘
```

### 1.1 生命周期与持久化（方案 A：停 `dsh` + `Pause / Resume`）

当前默认实现采用**方案 A**，将 MicroVM 生命周期与 `dsh` 进程生命周期解耦，兼顾零额外存储组件（直接复用 `cubecow` 本地 XFS）、小快照体积与完整安全语义：

1. **`EnsureVolume`**：仅准备本地映射目录 `<DataDir>/cubesandbox/tenants/` 并返回逻辑 URI `cubesandbox://<tenant>`，**不提前创建 MicroVM**（注册、查 `/status` 或预创建租户零计算开销）。
2. **首次 `Start`**：调用 `POST /sandboxes`（`autoPause: true`、`timeout: 30m`、`metadata: {dsh.cloud.managed, dsh.cloud.tenant, dsh.cloud.node}`），将 `sandboxID` 原子落盘至 `<DataDir>/cubesandbox/tenants/<tenant>.json`（`0600`）。
3. **每次 `Start`（新建或 `Resume` 后）**：
   - 轮询 `envd` `GET /health`（返回 `204`/`200`）确认就绪；
   - 通过 `envd` 重建 `/run/dsh-cloud` 与 `/run/dsh-cloud-llm`（防符号链接植入），上传全新的 `gateway-secret`（`0600`）与 `cloud-llm.patch.yml`（`0600`）；
   - 通过 `envd` Connect-RPC `/process.Process/Start` 以 `dsh`（`uid 1000`）后台拉起 `/usr/local/bin/dsh-cloud-entrypoint`（传入双 `--trusted-host`，日志落盘 `/tmp/dsh-cloud-guest.log`，PID 写入 `/run/dsh-cloud/dsh.pid`）；
   - 启动后台 **TTL 续期保活协程**（每 `CubeSandboxTimeout / 3` 自动调用 `POST /sandboxes/{id}/timeout`），防止 CubeMaster 因 TTL 到期误清理活跃沙箱。
4. **空闲回收 / `Stop`**：
   - 取消 TTL 续期协程；
   - 通过 `envd` 向 `dsh` 发送 `SIGTERM` 优雅停机（落盘 SQLite WAL、释放 Node 内存），清空 `/run/dsh-cloud/*`；
   - 采集并缓存 `/home/dsh` 磁盘用量到 `tenantState.LastDiskUsage`；
   - 调用 `POST /sandboxes/{id}/pause` 暂停 MicroVM（释放全部 vCPU 与 RAM，仅保留几十 MB 空载内核快照，`/home/dsh` 完整保留在 `cubecow` 中）。
5. **控制面重启恢复（`ReconcileOnStartup`）**：按 `dsh.cloud.managed=true` 且 `dsh.cloud.node=<NodeID>` 查运行中沙箱，执行 `Stop`（优雅停 `dsh` + `pause`），**绝不误删用户数据**。
6. **彻底删除租户（`DeleteTenant(deleteVolume=true)`）**：通过 `VolumeDeleter` 扩展接口调用 `DELETE /sandboxes/{id}` 彻底释放 CubeCoW 空间并清理本地映射文件。

### 1.2 免通配 DNS 与 `Host` / `Origin` 穿透

- 控制面无需配置 `*.cube.app` 通配 DNS：驱动直接向 `CubeProxyURL` 的 `IP:Port` 建连，仅在 HTTP `Host` 头（及 HTTPS TLS SNI `ServerName`）中设置 `3080-<sandboxId>.cube.app` 或 `49983-<sandboxId>.cube.app`。
- `deepseek-harness` 的 `api-request-trust.ts` 要求请求头 `Origin` 与 `Host` 必须完全同源。当 `InstanceHandle.UpstreamHost` 非空时，`dsh-cloud` 网关会先在外层执行 `auth.IsCrossSiteRequest(r)` 同源/跨站拦截，随后将发往 CubeProxy 的 `Host` 改写为 `3080-<sandboxId>.cube.app` 并同步改写已存在的 `Origin`，从而零改动 `deepseek-harness` 源码兼容 HTTP 与 WebSocket。

---

## 2. 制作 CubeSandbox 模板（基于 `192.168.110.20`）

### 2.1 构建并推送镜像

```sh
# 1. 确保子模块已构建
cd third_party/deepseek-harness && pnpm install && pnpm run build && cd ../..

# 2. 构建标准 dsh-cloud-guest 镜像
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/dsh-cloud-guest:latest \
  third_party/deepseek-harness

# 3. 包装为 CubeSandbox 模板镜像（清空默认 ENTRYPOINT，由 envd 托管）
podman build \
  -f images/Containerfile.cubesandbox \
  --build-arg BASE_IMAGE=localhost/dsh-cloud-guest:latest \
  -t <your-registry>/dsh-cloud-guest-cubesandbox:latest \
  .

# 4. 推送至 192.168.110.20 可直连的 OCI Registry（如同机 Gitea Registry 或内网仓库）
podman push <your-registry>/dsh-cloud-guest-cubesandbox:latest
```

> `192.168.110.20` 的 `CubeTemplateCenter` 使用内置纯 Go 镜像拉取器，不受宿主机 Docker 代理配置影响。

### 2.2 在 `192.168.110.20` 注册模板

```bash
sudo cubemastercli tpl create-from-image \
  --image <your-registry>/dsh-cloud-guest-cubesandbox:latest \
  --writable-layer-size 10G \
  --expose-port 3080 \
  --expose-port 49983 \
  --probe 49983

# 跟踪构建直至状态为 READY，记下输出的 templateID（如 tpl-xxxx）
sudo cubemastercli tpl list
```

---

## 3. 配置与启动示例（同机与跨机）

### 3.1 新增配置项一览

| CLI 参数 | 环境变量 | 默认值 | 动态热更新 | 说明 |
|---|---|---|---|---|
| `--driver` | `DSH_CLOUD_DRIVER` | `podman` | 静态 | 设为 `cubesandbox` |
| `--cube-api-url` | `DSH_CLOUD_CUBE_API_URL` | `""` | 静态 | CubeAPI 地址（必填） |
| `--cube-proxy-url` | `DSH_CLOUD_CUBE_PROXY_URL` | `""` | 静态 | CubeProxy 地址（必填，推荐 HTTP `18080`） |
| — | `DSH_CLOUD_CUBE_API_KEY` | `e2b_000000` | 静态 | CubeAPI Key（节点未开鉴权用默认占位值即可） |
| — | `DSH_CLOUD_CUBE_DOMAIN` | `cube.app` | 静态 | CubeProxy 域名后缀 |
| — | `DSH_CLOUD_CUBE_CA_CERT` | `""` | 静态 | 可选自签根证书路径（走 HTTPS `443` 时填 `rootCA.pem`） |
| — | `DSH_CLOUD_CUBE_TIMEOUT` | `30m` | 静态 | 单次创建/续期 TTL（后台每 1/3 周期自动续期） |
| `--cube-template-id` | `DSH_CLOUD_CUBE_TEMPLATE_ID` | `""` | **动态** | 默认 CubeSandbox 模板 ID（新租户生效） |
| `--max-running-instances` | `DSH_CLOUD_MAX_RUNNING_INSTANCES` | `0` | **动态** | 最大并发运行/启动中租户数上限（`0` 不限） |

### 3.2 场景 A：同机部署在 `192.168.110.20`（推荐）

同机部署时将 `--llm-proxy-listen` 绑定在宿主机 `br0` 地址 `192.168.110.20:18091`（注意：实测 `10.100.0.1` 从 MicroVM 内部不可直连，而 `192.168.110.20` 配合 `CubeSandboxDriver` 自动下发的 `network.allowOut: ["192.168.110.20/32"]` + `denyOut: [RFC1918, 169.254.0.0/16]` 可直连且同时阻断其他内网主机；再叠加第 4.2 节的宿主机防火墙即可把 `192.168.110.20` 放行面收敛到 `18091` 单端口）：

```bash
./dsh-cloud \
  --driver cubesandbox \
  --listen 0.0.0.0:8090 \
  --public-url http://192.168.110.20:8090 \
  --llm-proxy-listen 192.168.110.20:18091 \
  --cube-api-url http://127.0.0.1:13000 \
  --cube-proxy-url http://127.0.0.1:18080 \
  --cube-template-id tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
  --max-running-instances 8 \
  --data-dir /var/lib/dsh-cloud \
  --admin-password '<strong-password>'
```

### 3.3 场景 B：跨机部署（控制面在局域网另一台机器，如 `192.168.110.50`）

```bash
./dsh-cloud \
  --driver cubesandbox \
  --listen 0.0.0.0:8090 \
  --public-url http://192.168.110.50:8090 \
  --llm-proxy-listen 192.168.110.50:18091 \
  --cube-api-url http://192.168.110.20:13000 \
  --cube-proxy-url http://192.168.110.20:18080 \
  --cube-template-id tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
  --max-running-instances 8 \
  --data-dir /var/lib/dsh-cloud \
  --admin-password '<strong-password>'
```

---

## 4. `192.168.110.20` 资源预算与安全护栏

### 4.1 并发与内存防 OOM 建议（含 Cubelet 休眠配额释放调优）

`192.168.110.20` 可用内存约 `28~32 GiB` 且**无 Swap**，同机运行约 70 个业务容器（`gitea`、`mysql`、`milvus`、`frappe` 等）。建议：
- 模板规格 `2 vCPU / 2 GiB RAM` 时，将 `--max-running-instances` 设为 **`8`~`10`**（预留至少 `8~12 GiB` 缓冲给宿主机与同机容器）；
- 可在 `/admin#config` 随时热调整 `maxRunningInstances` 与 `idleTimeout`（建议 `10m`~`15m`）；
- **重要（Scale-to-Zero 必调项）**：`192.168.110.20` 上 `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml` 当前默认 `host.quota.paused_resource_release_ratio: 0.0`（暂停沙箱仍占满调度器 CPU/内存配额，租户超过 ~15 个后会因调度配额不足无法新建）。采用方案 A 时，建议将其改为 **`1.0`** 并重启 `cube-sandbox-cubelet.service`，由 `dsh-cloud` 的 `--max-running-instances` 精确控制实际并发物理内存，释放休眠租户配额以支持上百个休眠租户。

### 4.2 宿主机防火墙隔离护栏（`cube-egress` 停用期间必配）

`CubeSandboxDriver` 创建沙箱时已自动下发 `network.allowOut: ["<llmProxyIP>/32"]` + `denyOut: [RFC1918, 169.254.0.0/16]`，可由 Cubelet 原生阻断局域网其他主机。但同机部署时 `<llmProxyIP>` 为 `192.168.110.20`，由于 `cube-egress` 暂未启动且 `CubeAPI:13000` / `WebUI:12088` 未开启鉴权，**生产使用前务必应用** [deploy/cubesandbox-host-firewall.sh](../deploy/cubesandbox-host-firewall.sh) 将 `192.168.110.20` 放行面精确收敛到 `18091` 单端口：

```bash
# 同机部署（llmproxy 在 192.168.110.20:18091）
sudo ./deploy/cubesandbox-host-firewall.sh --apply

# 跨机部署（llmproxy 在 192.168.110.50:18091）
sudo LLM_PROXY_IP=192.168.110.50 LLM_PROXY_PORT=18091 ./deploy/cubesandbox-host-firewall.sh --apply

# 查看规则状态 / 回滚移除
sudo ./deploy/cubesandbox-host-firewall.sh --status
sudo ./deploy/cubesandbox-host-firewall.sh --remove
```

验证方法：在任意沙箱终端中执行 `curl -m 3 http://192.168.110.20:13000/sandboxes` 应超时被丢弃，而通过 `dsh` 调用 LLM 代理及访问公网正常。

---

## 5. 方案 A 下的模板升级迁移流程

在方案 A 中，老租户的 `/home/dsh` 位于旧模板创建出的沙箱可写层内。当发布新版 `dsh-cloud-guest-cubesandbox` 模板后：
1. 在 `/admin#config` 更新 `cubeSandboxTemplateId` 为新模板 ID（新注册或首次启动的租户自动生效）。
2. 对需要升级模板的老租户，利用已内置的远程导出/导入能力迁移数据：
   - 导出租户 `$DSH_HOME`（`GET /cloud-api/v1/me/dsh-home/export`）；
   - 在 `/admin#instances` 删除该租户实例并勾选删除数据卷（触发 `DELETE /sandboxes/{oldId}`），或单独清理旧沙箱；
   - 重新创建/启动租户（按新模板拉起新沙箱）并导入 `$DSH_HOME`（`POST /cloud-api/v1/me/dsh-home/import`）。

---

## 6. 后续演进方向（方案 B 与方案 C）

当前驱动在设计上预留了演进空间，未来节点资源扩容或 CubeSandbox 集群升级后，可按需演进至以下两种模式：

### 方案 B：独立持久化 POSIX Volume + 无状态 `Kill / Create`
- **架构**：每个租户绑定一个独立持久化 Volume（挂载至 `/home/dsh`），`Stop` 时直接 `DELETE /sandboxes/{id}` 彻底销毁 MicroVM，`Start` 时用最新模板 `POST /sandboxes` + 挂载原租户 Volume。
- **优势**：
  - 与 `podman` / `firecracker` 的无状态计算模型 100% 同构；
  - **模板升级零迁移**（改模板 ID 后下次唤醒自动生效）；
  - 休眠租户**零内存快照磁盘占用**。
- **前提条件与待办**：
  - 需在 CubeSandbox 节点启用具备完整 POSIX 语义（支持符号链接与 SQLite WAL 文件锁）的 Volume 插件（如本机/集群 NFS、JuiceFS 或块存储卷插件；`192.168.110.20` 当前为省 16 GiB 内存禁用了 `jfs` 与 `s3lvol`）；
  - 升级或验证 CubeSandbox Volume API（`POST /volumes` / 创建时挂载或 `v0.9.0+` 热挂载 `POST /sandboxes/{id}/volumes`）；
  - 在 `cubesandbox.Config` 中增加 `StorageMode: "cubecow-pause" | "volume-ephemeral"` 开关即可平滑切换。

### 方案 C：纯 `Pause / Resume` 冻结完整 `dsh` 进程（极致毫秒唤醒）
- **架构**：空闲 `Stop` 时不再提前停止 `dsh` 进程，直接 `POST /sandboxes/{id}/pause` 冻结整个 Node 进程与终端会话；唤醒时 `POST /sandboxes/{id}/resume` 几十毫秒直接恢复服务。
- **优势**：跳过 Node/Cordis 冷启动（2~4s → <1s），完整保留打开的终端目录与内存态。
- **前提条件与待办**：
  - **凭证与配置模型改造**：冻结中的 `dsh` 进程持有旧的 `GatewaySecret`、`dsh_vt_*` 与旧 `cloud-llm.patch.yml`。需在控制面持久化或重新绑定虚拟 Token，并在管理员刷新统一 LLM 目录时显式降级为“通过 `envd` 重启 `dsh`”分支；
  - **磁盘容量评估**：每个休眠租户的内存快照将包含完整 Node 堆（数百 MiB ~ 2 GiB），需对 `/data/cubelet`（当前 300 GiB）建立快照水位监控与超期降级清理策略（如暂停超过 N 小时自动执行方案 A 停 `dsh` 重做瘦快照）。
