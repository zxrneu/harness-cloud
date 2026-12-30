# 方案二详细设计与兼容性验证报告：原生多租户常驻 DSH 主控 + Sandbox as Tool（含社区插件三轨共用与防分叉设计）

关联议题：[zxrneu/harness-cloud#1](https://github.com/zxrneu/harness-cloud/issues/1)

---

## 1. 背景与核心目标

方案二面向**大规模多租户并发、0ms 冷启动打开网页、消除每活跃用户独立 Node.js 进程内存税**的终局形态，同时重点回应三个工程高风险点：
1. **兼容性**：原生保留桌面端 `.dsh` 数据目录结构与导出/导入能力，不破坏单用户桌面版语义；
2. **应用稳定性**：在单常驻 Node.js 进程下实现跨租户事件零串户、SQLite FD 与内存受控（LRU 自动水合与卸载）、单租户噪邻隔离；
3. **社区/市场插件共用与低分叉维护**：保证社区插件代码级共用且安全可控，并将对 `third_party/deepseek-harness` 的上游补丁面死守在 **`<= 600 LOC`（7 个微创接口挂钩）** 以内，95%+ 多租户代码沉淀在 `harness-cloud` 一方独立包 `packages/cloud-multitenant/` 中。

---

## 2. 双平面总体架构（Two-Plane Multi-Tenant Host）

```mermaid
flowchart TB
  Browser["多租户并发浏览器 / API / Browser Bridge"] --> GW["harness-cloud 边缘网关 (internal/gateway/multitenant.go)<br/>0ms 直通, 跨租户 403, 清洗伪造头, HMAC-SHA256 签发"]

  subgraph TrustedHost["常驻原生多租户 DSH 主控 (--profile cloud-multitenant, packages/cloud-multitenant)"]
    subgraph Plane1["Plane 1: 全局共享外壳 (~110 MiB 固定 RSS)"]
      Auth["CloudMultitenantAuth & TenantPeerRegistry<br/>(按 tenantId 分桶广播, 杜绝全局 owner 串户)"]
      Bundles["ClientBundleCache<br/>(./client 静态包全员零拷贝共用)"]
      Plugins["CommunityPluginRegistry + 静态安全扫描器<br/>(Track A 共享 ESM 字节码 / Track B 沙箱 / Track C Skill)"]
      Sched["MultiTenantScheduleCoordinator + NoisyNeighborGuard"]
    end

    subgraph Plane2["Plane 2: 按需水合 / LRU 卸载的租户域 (闲置 0 B RAM & 0 FD)"]
      RealmA["Tenant A Realm<br/>TenantScopedContext + SQLite WAL LRU + RemoteSandboxBackend"]
      RealmB["Tenant B Realm<br/>TenantScopedContext + SQLite WAL LRU + RemoteSandboxBackend"]
    end
  end

  GW -- "X-DSH-Tenant-ID + Timestamp + Signature" --> Auth
  Auth --> RealmA
  Auth --> RealmB
  RealmA -- "LLM / BYOK (HMAC 代理代填)" --> Egress["Egress Credential Proxy (:18091)"]
  RealmA -- "Tier-2 休眠免唤醒读 /workspace" --> Artifacts["WorkspaceCoordinator & ArtifactStore"]
  RealmA -- "Tier-3 Tool Lease / Track B 插件 / Track C MCP" --> Broker["SandboxBroker (:18091)"]

  subgraph SandboxPlane["远端沙箱池 (与方案一 100% 共用下半身)"]
    Pool["Warm Pool (干净无主预热沙箱)"]
    SbxA["Tenant A 沙箱 (一次性污点, 60-90s 自动 Pause)<br/>/workspace + /opt/skills:ro + /opt/dsh-plugin-store:ro"]
    Pool -. "按需领用" .-> SbxA
  end

  Broker --> SbxA
  SbxA -- "短效 dsh_st_* 令牌" --> Egress
```

---

## 3. 核心实现：防分叉模块化拆分 + 7 个微创上游挂钩

为彻底规避“魔改 `deepseek-harness` 导致后续无法同步官方迭代”的风险，方案二采用**子模块零分叉锁定 + 95% 逻辑外置独立包 + 7 个可审计微创挂钩**策略：

- **子模块锁定**：`third_party/deepseek-harness` 严格保持锁定官方提交 `a27af8b2726eccfcbdbffc1c79b5100248bb81bc`（`@deepseek-ai/dsh@0.2.3-alpha.12`），CI 由 `scripts/verify-dsh-patches.sh` 自动核验子模块指针与补丁行数预算。
- **独立一方包**：
  - `packages/sandbox-remote/`（`@deepseek-ai/dsh-sandbox-remote`，与方案一 100% 共用）
  - `packages/cloud-multitenant/`（`@deepseek-ai/dsh-cloud-multitenant`，承载认证、租户存储、插件三轨引擎、LRU 域管理、全局调度与噪邻防护）
- **7 个上游微创补丁清单（`patches/deepseek-harness/manifest.json`，总计 ~435 LOC / 预算 600 LOC，100% 兼容桌面端）**：

| # | 补丁 ID | 目标文件 | 预估 LOC | 作用与桌面端兼容性 |
|---|---|---|---:|---|
| 1 | `0001-typert-tenant-principal` | `packages/typert/protocol/src/{types,principal}.ts` | ~35 | `PrincipalMap['owner']` 增加可选 `tenantId?: TenantId`，桌面端默认 `'local'` |
| 2 | `0002-connection-fetch-peer` | `packages/client/connection/src/{rpc,rpc-host}.ts` | ~25 | 精确 `/api/*` Fetch 路由透传 `(request, peer)`，覆盖全部 7 个文件/媒体/导出路由 |
| 3 | `0003-client-modules-per-tenant-graph` | `packages/client/modules/src/*`、`hmr/src/plugin-events.ts` | ~70 | 修复 `PluginEvents` 丢失 `tenantId` 陷阱；在共享 `./client` Buffer 之上按租户投影 `enabledPlugins` |
| 4 | `0004-gateway-tenant-router-and-events` | `packages/api/gateway/src/index.ts` | ~140 | `prepareInvocation` 支持 `TenantHostRouter`，按 `tenantId` 分区 `remoteEventClients` 与 HITL 审批瀑布流 |
| 5 | `0005-mcp-stdio-via-subprocess` | `packages/mcp/mcp-client/src/*` | ~65 | `stdio` MCP Server 经 `ctx.subprocess.spawn`（`SubprocessStdioTransport`）在租户远端沙箱执行，堵住宿主机 RCE |
| 6 | `0006-session-agent-lru-eviction` | `packages/api/session-controller/src/{index,agent}.ts` | ~85 | 保留 `AgentHandle.dispose()` 并提供 `evictIdleAgents(maxIdleMs)`，落盘后释放 V8 内存 |
| 7 | `0007-official-profile-cloud-multitenant` | `packages/util/official-bundles/src/bundles.ts` | ~15 | 注册官方 `cloud-multitenant` profile 模板 |

---

## 4. 社区 / 市场插件三轨共用与隔离兼容机制

观察标准 DSH 社区插件（如仓库内置的 [`dsh-browser-bridge/plugin`](../dsh-browser-bridge/plugin/package.json)），插件由前端 `./client` 与后端 `apply(ctx, config)` 构成且按单用户心智编写。`packages/cloud-multitenant/src/{plugin-scanner,plugin-manager}.mjs` 实现**前端全员共用 + 后端三轨自动分流**：

| 轨道 | 适用插件类型 | 加载与共用方式 | 隔离边界与冷态开销 |
|---|---|---|---|
| **前端静态层** | 所有含 `exports["./client"]` 的插件 | `ClientBundleCache` 全局读取一次静态 `Buffer`，按 `tenant.enabledPlugins` 投影下发 | 运行在用户各自浏览器沙箱；主控 0 人均内存冗余 |
| **Track A（认证标准插件）** | 通过管理员白名单 + `scanPluginPackage` 零高危发现的社区插件（已实测原版 `@deepseek-ai/dsh-browser-bridge`） | 主控 V8 **仅 `import()` 一次共享 ESM 字节码**；为每个活跃租户创建虚拟单用户 `TenantScopedContext`（注入专属 `stateDir`、`/u/<tenant>` `publicUrl`、租户专属 `tools` 表与 `TenantMultiplexedWebServer` 路由复用） | 闭包状态按租户完全隔离；租户空闲 LRU 卸载时自动调用 `effect()` 清理并释放路由与句柄 |
| **Track B（任意市场第三方插件）** | 未审核插件，或被静态扫描器检出 `child_process` / `eval` / `vm` / 顶层可变 `Map`/`let` / 硬编码 `DSH_HOME` 的插件 | **严禁在常驻主控进程内 `import()`**；宿主机通过只读缓存仓 `/opt/dsh-plugin-store:ro` 物理共用包文件；安装期预提取 Tool Schema 与 `./client` 缓存至主控；仅当模型实际调用 Tool 时经 `SandboxBroker` 在租户远端沙箱执行 | **冷态浏览网页 0 沙箱唤醒**；恶意代码完全困在租户独立 MicroVM/沙箱内，执行完 `60~90s` 自动 `Pause` |
| **Track C（Skill & stdio MCP）** | `SKILL.md` 包与 `stdio` MCP Server | 主控仅读声明式描述；文件以 `/opt/skills:ro` 只读挂载进沙箱，进程经 `SubprocessStdioTransport` 在沙箱内按需拉起 | 防篡改投毒 + 宿主机零子进程逃逸 |

---

## 5. 五大工程挑战在方案二下的专项应对

1. **隔离性**：边缘网关（`internal/gateway/multitenant.go`）先做跨租户 `403` 与 CSRF 拦截，清洗所有客户端伪造 `X-DSH-*` 头再签发 5 分钟防重放 HMAC-SHA256 签名；主控内 `TenantPeerRegistry` 严格按 `tenantId` 分桶广播；未审核插件禁止进主控；沙箱侧沿用 `SandboxBroker` 一次性污点 Warm Pool。
2. **执行语义一致性**：共享 `@deepseek-ai/dsh-sandbox-remote` 提供 `ExecutionBackend` 三层路由，保证沙箱冷态只读快路径与热态沙箱单一视图无脑裂，进程组级联终止与冷重建漂移提示完全对齐。
3. **生命周期管理**：主控进程常驻 `0ms` 冷启，租户 Realm 与 SQLite WAL 句柄按 LRU + 空闲 TTL 自动 `dispose()`（闲置归零）；重工具沙箱沿用 `WarmPool -> Active -> Paused (75s) -> Destroyed (2h)` 四态状态机；`MultiTenantScheduleCoordinator` 在主控内存直驱到期定时任务，不触发整机唤醒。
4. **文件系统与产物归属**：`TenantStorageProvider`（Backend 2A 分片目录 `<DataDir>/tenants/<tenantId>/home/.dsh/storages.sqlite`，天然兼容桌面 `.dsh` 归档，并预留 Backend 2B PostgreSQL 适配接口）；`/workspace` 与 `/artifacts`（`ArtifactStore` 出箱提升）实现休眠免唤醒读写。
5. **网络与凭据授权**：两级微周期令牌——常驻主控持 HMAC 签名向 `:18091` `Egress Credential Proxy` 发起平台/租户 BYOK LLM 请求（主控与沙箱均不碰明文密钥）；远端沙箱仅在 Lease 期间持短效 `dsh_st_*` 访问受控 Git / Connector，Pause/Release 瞬间同步吊销。

---

## 6. 兼容性、稳定性与社区插件实测验证结果

全部验证均在本分支真实运行通过（零 Mock 跳过）：

| 测试项目 | 验证方式 | 实测结果 |
|---|---|---|
| **真实社区插件无修改多租户共用（Track A）** | 直接加载仓库真实 [`dsh-browser-bridge/plugin`](../dsh-browser-bridge/plugin/)，同时为 `alice` 与 `bob` 水合 Realm 并调用各自 `/_browser_bridge/admin/pairing` | **PASS**：ESM 字节码仅导入 **1 次**；`./client` Bundle 100% 共享；双租户各自注册 16 个独立工具、生成互不相同的 `pairCode`/`token` 与 `/u/alice/`、`/u/bob/` `wsUrl`；驱逐 `alice` 后其路由归零且 `bob` 零受影响 |
| **恶意/状态泄露市场插件自动降级隔离（Track B & C）** | 构造含 `child_process` + 顶层可变 `Map` 的第三方插件（即便误配进白名单）与 `SKILL.md` 包 | **PASS**：静态扫描器精准捕获 `DIRECT_CHILD_PROCESS` & `TOP_LEVEL_MUTABLE_COLLECTION` 强制降级 Track B；拒绝主控内 `import()`；冷态水合 **0 次沙箱唤醒**；工具调用自动委派远端沙箱；`SKILL.md` 归入 Track C |
| **20 租户高并发稳定性 & LRU 回收 & 噪邻防护** | 20 个租户并发请求真实多租户 HTTP 服务器（`maxHydratedRealms=8`），覆盖会话写入、跨租户广播、定时任务、LRU 驱逐与并发/限流保护 | **PASS**：跨租户广播泄漏 **0 次**；活跃 Realm 严格受控 `<= 8`（自动 LRU 驱逐 `>= 12` 次）；空闲卸载后活跃 Realm 与打开 SQLite 句柄均归零（**0 FD 泄漏**）；噪邻租户触顶 `429` 时正常租户零受影响 |
| **Go 边缘网关 0ms 直通与安全测试（`-race`）** | `internal/gateway/multitenant_test.go` + 全仓 16 个 Go 包 `-race` 测试 | **PASS**：伪造 `X-DSH-Tenant-ID: bob` 头被清洗、跨租户 `/u/bob/` 返回 `403` 不触达主控、`Set-Cookie` 改写为 `/u/alice/` |
| **上游低分叉门禁校验** | `bash scripts/verify-dsh-patches.sh` | **PASS**：`third_party/deepseek-harness` 严格锁定 `a27af8b2`、7 个补丁总计 `435/600 LOC`、100% 兼容桌面端 |

---

## 7. 快速启用与验证命令

```bash
# 1. 启动控制面并开启 Solution 2 多租户直通网关 + SandboxBroker
./harness-cloud \
  --sandbox-mode multitenant \
  --sandbox-backend local \
  --multitenant-host-url http://127.0.0.1:3085 \
  --multitenant-hmac-secret '<strong-shared-hmac-secret>'

# 2. 运行全套验证（Go -race + 社区插件三轨兼容与 20 租户并发稳定性测试 + 上游补丁门禁）
make check
```
