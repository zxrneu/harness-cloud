# 方案一详细设计与压测报告：Slim DSH Host + Sandbox as Tool（零分叉原版 DSH）

关联议题：[zxrneu/harness-cloud#1](https://github.com/zxrneu/harness-cloud/issues/1)

---

## 1. 背景与痛点诊断

在现有 `harness-cloud` 整机/整容器模型中，每个租户独占一个运行完整 `dsh --profile web` + 重工具链（LibreOffice、`/opt/dsh-python`、`ffmpeg`、编译器）的 `2 vCPU / 2 GiB RAM` 容器或 MicroVM，存在三类叠加痛点：

1. **冷启动慢**：CubeSandbox 方案 A 在 `Stop` 前先杀掉 `dsh` 再 `Pause`，每次唤醒都需重走 Node.js + Cordis 全插件树冷启动（`2~5s`）。
2. **闲置回收慢与终端锁死**：
   - 因冷启代价高，默认 `IdleTimeout = 10m`；
   - `guest-plugin/src/activity.ts` 此前只要检测到 `terminal.state === 'running'`（即便用户留着空 `bash$` 提示符无任何任务），就会一直上报 `activeTasks: true`，导致实例永久无法自动休眠。
3. **轻会话绑架重算力**：用户仅仅查阅历史会话、调整 `preset` 或进行纯文字问答时，依然占住 `2 GiB` 重型工具环境。

同时必须尊重 **DSH 单用户 `$DSH_HOME` 硬边界**：DSH 内置的 `preset` 与 `profile` 均共用单一 `$DSH_HOME`（SQLite WAL、BYOK 密钥、插件、定时任务）和单一 `owner` Peer。**方案一的核心原则是：零分叉保留 `third_party/deepseek-harness` 单用户主控隔离边界，通过 Phase 0 热冻结/空闲终端止痛 + Phase 1 外层 `--patch` 轻重拆分，把重算力工具调用彻底剥离为按需秒开秒停的 Sandbox as Tool。**

---

## 2. 总体架构

```mermaid
flowchart TB
  Browser["浏览器 / DSH Browser Bridge"] --> GW["harness-cloud 控制面 (Go 单二进制)"]

  subgraph ControlPlane["可信平台层 (Host / Trusted Plane)"]
    GW --> Auth["Gateway & 统一鉴权"]
    GW --> Broker["SandboxBroker (:18091 /internal/sandbox/v1/*)<br/>WarmPool + Single-Tenant Taint + 4-State Lease"]
    GW --> Egress["Egress Credential Proxy (:18091 /internal/llm/* & /internal/egress/*)<br/>dsh_vt_* 冻结/解冻 + dsh_st_* 短效作用域代填"]
    GW --> Artifacts["ArtifactStore & WorkspaceCoordinator<br/>(/cloud-api/v1/me/artifacts* 免唤醒访问)"]

    subgraph SlimHosts["租户轻主控层 (未分叉 DSH, 独占 $DSH_HOME, ~200MiB)"]
      SlimA["Tenant A Slim DSH Host<br/>(--patch cloud-slim-host.patch.yml)"]
      SlimB["Tenant B Slim DSH Host<br/>(--patch cloud-slim-host.patch.yml)"]
    end
  end

  Auth --> SlimA
  Auth --> SlimB
  SlimA -- "LLM 请求 (dsh_vt_*)" --> Egress
  SlimA -- "Tier-2 休眠免唤醒读 /workspace" --> Artifacts
  SlimA -- "Tier-3 Tool Lease (dsh_bt_*)" --> Broker

  subgraph SandboxPlane["远端重工具沙箱层 (Containerfile.sandbox / CubeSandbox / Local)"]
    Pool["Warm Pool (干净无主预热沙箱)"]
    SbxA["Tenant A Session 沙箱<br/>(Python/Office/ffmpeg/gcc, 无 $DSH_HOME)"]
    Pool -. "首次工具调用 <10ms 领用并打不可逆污点" .-> SbxA
  end

  Broker -- "Exec / FS / PTY / PortProxy / PromoteArtifact" --> SbxA
  SbxA -- "受控出站 (短效 dsh_st_*)" --> Egress
  SbxA -- "读写工作区 & 只读 Skill" --> VolA["/workspace + /opt/skills:ro"]
  SbxA -- "工具结束自动 Promote /artifacts/*" --> Artifacts
```

---

## 3. 五大工程挑战的落地实现

### 3.1 隔离性（Isolation）
- **数据面与执行面物理隔离**：Slim Host（`images/Containerfile.slim`）仅保留 Node 24 与未分叉 DSH，独占租户 `$DSH_HOME`；Tool Sandbox（`images/Containerfile.sandbox`）仅保留重工具链，**完全不挂载 `$DSH_HOME` 与上游主密钥**。
- **预热池一次性污点（Single-Tenant Taint）**：`internal/sandboxbroker/broker.go` + `internal/store/sandboxes.go`（SQLite Schema v6 触发器强约束）确保 `StateWarmPool` 沙箱零租户数据；一旦分配给某 `tenantId`，`tainted_tenant_id` 写入即不可修改、永不跨租户回池。
- **主控零信任回传与路径沙箱**：`internal/sandboxbroker` 对 `/exec` 流式输出实施硬上限截断（默认 `256 KiB` 防 V8 OOM）；`internal/artifactstore` 与 `WorkspaceCoordinator` 全部基于 `os.OpenRoot` + `O_NOFOLLOW` + 多层前缀软链校验阻断符号链接与 `%2e%2e` 目录穿越。

### 3.2 执行语义一致性（Execution Semantic Consistency）
- **零分叉 `--patch` 替换**：`images/cloud-slim-host.patch.yml` 禁用本地 `fs-sandbox`、`subprocess`、`sandbox`、`spill-local`、`office-kit`，挂载共享包 `@deepseek-ai/dsh-sandbox-remote`（`packages/sandbox-remote/`）。
- **三层智能路由**：
  - Tier 1（纯主控）：会话、记忆、Preset、Plan、Browser Bridge 等留主控，0 沙箱开销；
  - Tier 2（冷态免唤醒读）：沙箱处于 `Paused/Destroyed` 时，`WorkspaceCoordinator` 直接经宿主机只读快路径读取 `/workspace`；一旦沙箱进入 `Active`，全部读写收敛至沙箱防双端撕裂；
  - Tier 3（远端执行）：写文件、`bash`、`rg`、`PTY`、`spillStore`（写入沙箱 `/tmp/dsh-spill/` 保证后续 `read`/`grep` 路径一致）走 `SandboxBroker` Tool Lease。
- **会话状态与进程树语义**：`internal/sandboxbroker/shell_context.go` 在每次 shell 执行尾声捕获 `pwd`、`umask` 与导出环境变量；`proc_linux.go` 通过独立 `setsid` 进程组 + `DSH_EXEC_ID` 追踪级联清理双 fork 孙进程；冷重建时自动注入 `COLD_RECREATE_DRIFT_NOTICE` 防止模型幻觉。

### 3.3 生命周期管理（Lifecycle Management）
- **Phase 0（立刻生效）**：
  - **修复空闲终端永久锁死休眠**：`guest-plugin/src/activity.ts` 调用上游 `terminalController.inspectActivity(agent, terminal.id)`，仅当终端非 `'idle'` 时才计入 `runningTerminals`（新增 `idleTerminals` 可观测字段）；
  - **CubeSandbox Plan C+ 热冻结恢复**：`internal/runtime/cubesandbox/plan_c.go` 新增 `--cube-freeze-mode=plan-c`，空闲 `Stop` 时冻结 `llmproxy` 虚拟 Token（`FreezeInstance`）并直接 `PauseSandbox` 保留 DSH 进程内存态，唤醒时校对 `CachedLLMPatchHash` 与 PID 存活直接解冻秒开；若管理员更新模型目录则自动退回 Plan A 干净重启；后台支持 `DemoteStaleFrozenSnapshots` 对超过 `--cube-stale-pause-age`（默认 `2h`）的快照瘦身降级。
- **Phase 1（四态 Lease 状态机）**：
  - `WarmPool` → `Active`（持 Tool Lease）→ `Paused`（Lease 归零满 `--sandbox-hot-window=75s` 自动暂停释放 100% CPU/RAM）→ `Destroyed`（超过 `--sandbox-destroy-ttl=2h` 清理快照）。
  - 保留 Singleflight 单飞合并、全局 `--sandbox-max-running` 与单租户 `--sandbox-max-per-tenant` 预算护栏、硬 TTL 心跳与重启 `Reconcile`。

### 3.4 文件系统与产物归属（Filesystem & Artifact Ownership）
- `$DSH_HOME` 归属 Slim Host 持久化卷（100% 兼容桌面 `.dsh` 导出/导入）；
- `/workspace` 归属租户持久化卷，休眠免唤醒可读；
- `/opt/skills:ro` 与 `/opt/dsh-plugin-store:ro` 只读挂载进沙箱防篡改投毒；
- `/artifacts/*` 在 `/exec` 结束时自动校验（大小、MIME、租户磁盘配额锁）并幂等提升（Promote）至宿主机 `ArtifactStore`（`<DataDir>/artifacts/<tenantId>/<artifactId>`），通过 `GET /cloud-api/v1/me/artifacts` 与 `GET /cloud-api/v1/me/artifacts/{artifactId}`（附带 `Content-Security-Policy: sandbox` 与跨租户 `403` 隔离）实现**零沙箱唤醒永久访问**。

### 3.5 网络与凭据授权（Network & Credential Authorization）
- `internal/llmproxy/egress.go` 实现 `sandboxbroker.EgressTokenManager`，将 `:18091` 升级为统一 **Egress Credential Proxy**：
  - 沙箱仅在 Lease 有效期内持有短效作用域令牌 `dsh_st_*`（如 `git:github`、`connector:jira`），默认不授予 `llm` 权限；
  - 租户真实 Git PAT、Connector 密钥与 BYOK Key 以 AES-256-GCM（主密钥 + 主键 AAD 绑定，见 `internal/store/crypto.go` & `tenant_secrets.go`）加密存储于宿主机，出站瞬间由代理代填，永不进入沙箱；
  - 沙箱 `ReleaseLease` / `Pause` / `Destroy` 时同步 `0ms` 吊销 `dsh_st_*` 令牌；Plan C+ 暂停时 `FreezeInstance` 立即拦截 `dsh_vt_*`。

---

## 4. 实测性能提升与资源下降量化报告

以下数据由本分支内置基准工具 `go run ./cmd/sandbox-bench -iterations 15` 在同一台 Linux 环境实测产出（可一键复现）：

### 4.1 关键路径延迟实测（N = 15）

| 操作 | Min (ms) | P50 (ms) | P95 (ms) | Avg (ms) | 说明 |
|---|---:|---:|---:|---:|---|
| 冷创建沙箱（`WarmPool=0`） | 115.98 | 120.48 | 132.32 | 121.98 | 无预热池时的本地命名空间冷建耗时 |
| **Warm Pool 领用（`WarmPool -> Active`）** | **3.87** | **4.46** | **6.14** | **6.62** | 较冷建提速 **~27×**；较整机 `2~5s` 冷启提速 **>400×** |
| **暂停恢复（`Paused -> Active`）** | **2.17** | **3.31** | **4.32** | **3.28** | 同 Session 二次工具调用毫秒级恢复 |
| **Tier-2 休眠免唤醒读（`WorkspaceFS`）** | **0.02** | **0.02** | **0.04** | **0.03** | 0 沙箱唤醒，直接读取宿主机隔离工作区 |
| 远端 `Exec` + `/artifacts` 自动提升 | 7.16 | 8.66 | 12.33 | 9.37 | 含进程组执行、状态捕获与产物出箱入库 |
| 显式幂等 `PromoteArtifact` | 0.34 | 0.50 | 0.61 | 0.50 | SHA-256 幂等去重直返 `artifactId` |

### 4.2 20 租户 / 60 分钟混合负载资源对比

测试模型（1 秒粒度仿真）：8 名纯聊天/看历史用户 + 6 名间歇编码用户（每 12 分钟突发 30s 工具调用）+ 4 名早期运行 30s 命令后留着空闲终端标签页的用户 + 2 名持续高频构建用户。

| 架构配置 | 平均活跃重沙箱数 | 峰值重沙箱数 | 集群平均内存 (MiB) | 峰值内存 (MiB) | 平均内存降幅 | 重算力时长降幅 |
|---|---:|---:|---:|---:|---:|---:|
| **Baseline（整机 2GiB + 10m Idle + 空闲终端锁死）** | 19.52 | 20 | 39,983 | 40,960 | 0.0% | 0.0% |
| **方案一 Phase 0（Plan C+ 热冻结 + 修复空闲终端 + 90s Pause）** | 14.14 | 20 | 28,958 | 40,960 | **-27.6%** | **-27.6%** |
| **方案一完整态（Slim Host 200MiB + SandboxBroker 75s 热窗 + WarmPool 2）** | **2.71** | **12** | **8,548** | **28,936** | **-78.6%** | **-86.1%** |

---

## 5. 快速启用与验证命令

```bash
# 1. Phase 0：在 CubeSandbox 上启用 Plan C+ 热冻结 + 短闲置窗口
./harness-cloud \
  --driver cubesandbox \
  --cube-freeze-mode plan-c \
  --cube-stale-pause-age 2h \
  --idle-timeout 90s

# 2. Phase 1：启用 Slim Host + Sandbox as Tool 模式
./harness-cloud \
  --driver podman \
  --image localhost/harness-cloud-dsh-slim:latest \
  --sandbox-mode slim-host \
  --sandbox-backend local \
  --sandbox-warm-pool 2 \
  --sandbox-hot-window 75s \
  --sandbox-destroy-ttl 2h

# 3. 复现性能与资源基准测试
go run ./cmd/sandbox-bench -iterations 15

# 4. 运行全套自动化验证（Go -race + Node 单元与桥接测试 + Shell 语法）
make check
```
