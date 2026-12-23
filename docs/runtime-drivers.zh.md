# `dsh-cloud` 运行时驱动（`--driver`）实现原理与术语手册

本文档系统阐述 `dsh-cloud` 现有运行时驱动——**`local`**、**`podman`**、**`firecracker`** 与 **`cubesandbox`**（详见 [cubesandbox-driver.zh.md](cubesandbox-driver.zh.md)）的**底层实现原理**、**安全隔离机制**、**配置与选型**，并在文末附带完整的**基础技术词条速查**，方便开发、运维与新成员快速理解整体设计。

---

## 1. 公共控制面与统一抽象原理

无论 `--driver` 选择哪种后端，`dsh-cloud` 的上层控制面采用完全相同的编排与转发链路：

```text
浏览器 / 客户端
   │  HTTPS / WebSocket (/u/<tenant>/...)
   ▼
┌──────────────────────────────────────────────────────────┐
│  dsh-cloud 控制面（单二进制 Go）                             │
│  1. Gateway：校验 Cookie/OIDC JWT，跨租户 403，剥离前缀      │
│  2. Orchestrator：单飞冷启动（singleflight）+ 空闲 Scale-to-Zero │
│  3. LLM Proxy：验签 dsh_vt_* 虚拟 Token，代填真实 API Key   │
└───────────────────────────┬──────────────────────────────┘
                            │ RuntimeDriver 抽象接口
                            ▼
        ┌───────────────────┼───────────────────┐
        ▼                   ▼                   ▼
  --driver local     --driver podman    --driver firecracker
  宿主机 Node 进程     Rootless 容器      Linux KVM MicroVM
```

### 1.1 `RuntimeDriver` 核心契约

三种驱动均实现 [internal/runtime/driver.go](../internal/runtime/driver.go) 中定义的统一接口：

```go
type RuntimeDriver interface {
    Name() string
    EnsureVolume(ctx context.Context, tenantID string, quotaBytes int64) (string, error)
    Start(ctx context.Context, spec StartSpec) (*InstanceHandle, error)
    Stop(ctx context.Context, tenantID string, runtimeID string, grace time.Duration) error
    ListManaged(ctx context.Context) ([]ManagedInstance, error)
}

// 可选扩展接口：支持在 /admin 实例管理页在线查看运行日志的驱动可额外实现
type LogReader interface {
    ReadLogs(ctx context.Context, tenantID string, runtimeID string, tail int) (string, error)
}
```

### 1.2 一次冷启动的通用内部流程

1. **卷准备（`EnsureVolume`）**：确保租户独占的持久化存储已就绪（目录或 `ext4` 稀疏镜像）。
2. **一次性凭证签发**：
   - 生成每启动随机的 256-bit `GatewaySecret`，用于网关向实例证明身份。
   - 向宿主机 `llmproxy` 签发每启动周期的 `dsh_vt_*` 虚拟 Token，并根据管理员配置生成 `cloud-llm.patch.yml`。
3. **拉起实例（`Start`）**：驱动返回 `InstanceHandle`，内含：
   - `Endpoint`：上游逻辑地址（如 `http://127.0.0.1:41234`）；
   - `Transport`：自定义 `http.RoundTripper`，屏蔽底层是 TCP 还是 `virtio-vsock`；
   - `DialRaw`：建立原始全双工连接，供网关做 WebSocket 隧道透传。
4. **就绪探活**：编排器循环携带 `x-dsh-cloud-gateway-secret` 请求实例内 `@deepseek-ai/dsh-cloud-guest` 暴露的 `/_dsh_cloud/status`，返回 `ready: true` 后放行流量。
5. **一次性密钥自毁**：`@deepseek-ai/dsh-cloud-guest` 启动读入密钥文件到内存后**立即删除该文件**，防止后续租户终端读取密钥伪造网关请求。
6. **空闲回收与定时唤醒**：网关无流量且 `/_dsh_cloud/status` 确认 `activeTasks: false` 时，保存 `nextScheduledAt` 至 SQLite，吊销虚拟 Token 并调用 `Stop`；到期前再自动拉起。

---

## 2. 三种驱动全景对比

| 对比维度 | `--driver local` | `--driver podman`（Phase 1） | `--driver firecracker`（Phase 2） |
| :--- | :--- | :--- | :--- |
| **定位** | 本地开发与快速调试 | 团队/内网容器化部署（默认驱动） | 公有云/不可信多租户硬件级隔离 |
| **当前状态** | 已完整实现 | 已完整实现（兼支持 Docker） | Phase 1 已就绪骨架与协议层；Phase 2 完整 VMM 实装中 |
| **宿主机要求** | macOS / Linux | Linux（推荐 Rootless Podman）/ macOS | 仅限支持 `/dev/kvm` 的 Linux 宿主机 |
| **隔离级别** | 进程与目录级（弱隔离） | OS 容器级（Namespace + cgroups + cap-drop） | **硬件虚拟化级**（KVM MicroVM + 独立内核 + 可选 Jailer） |
| **内核是否共享** | 共享宿主机内核 | 共享宿主机内核 | **每租户独立 Linux 内核** |
| **实例内二次沙箱** | 依赖宿主机环境 | `dsh-sandbox-local` 自动降级为 `Landlock` | 完整 **`bwrap` + `Landlock`** |
| **CPU / 内存配额** | 不强制限制 | cgroup 严格限制（`--cpus`、`--memory`、`--pids-limit=512`） | MicroVM 硬件规格限制（`vcpu_count`、`mem_size_mib`） |
| **持久化卷形态** | 目录 `tenants/<id>/home/` | 目录 `tenants/<id>/home/` 挂载至 `/home/dsh` | 稀疏块镜像 `tenants/<id>/home.ext4` 挂至 `/dev/vdb -> /home/dsh` |
| **磁盘硬配额** | 无文件系统级硬限制 | 依赖宿主机文件系统配额 | 稀疏 `ext4` 镜像大小天然形成硬配额上限 |
| **入向流量通道** | `127.0.0.1:<随机端口>` | `127.0.0.1:<随机端口>` → 容器 `3080` | `virtio-vsock`（宿主机 UDS 握手直连 Guest `3080`） |
| **出向网络隔离** | 共享宿主机网络（无隔离） | Linux Rootless Podman 独立 `pasta` 网络（无共享网桥） | 每租户独立 `/30` TAP + `nftables`（阻断横向、RFC1918、IMDS） |
| **崩溃恢复 (`ListManaged`)** | 不支持跨进程重启发现 | 支持（按 `dsh.cloud.managed=true` 标签回收） | 支持（按状态目录/PID 回收孤儿 VM、TAP 与规则） |
| **在线日志 (`LogReader`)** | 支持（每租户有界内存环形缓冲，同时透传 stderr） | 支持（运行中调用 `podman/docker logs --tail`） | Phase 1 暂不支持（控制台友好提示） |

---

## 3. `--driver local` 实现原理（本地宿主机进程模式）

源码位置：[internal/runtime/local.go](../internal/runtime/local.go)

### 3.1 核心原理

`local` 驱动不引入任何虚拟化或容器层，直接利用操作系统的子进程模型为每个租户启动一个标准的 `node` 进程：

```text
dsh-cloud (Host)
  ├─ EnsureVolume  ──► 创建 <dataDir>/tenants/<tenant>/home/{.dsh, workspaces/default}
  ├─ 写临时密钥     ──► <dataDir>/runtime-secrets/<tenant>/secret/gateway-secret (0600，每次启动清理重建且拒绝跟随符号链接)
  ├─ 软链云插件     ──► .dsh/profiles/web/node_modules/@deepseek-ai/dsh-cloud-guest -> <cloudRoot>/guest-plugin
  ├─ 分配端口       ──► net.Listen("tcp", "127.0.0.1:0") 抢占一个空闲回环端口
  └─ exec.Command  ──► node <repo>/apps/cli/lib/bin.js --profile web --no-open --host 127.0.0.1 --port <P>
```

- **数据隔离机制**：通过覆盖子进程的 `HOME` 和 `DSH_HOME` 环境变量，并把工作目录（`cmd.Dir`）设为 `workspaces/default`，让每个租户的 Node.js 实例读写各自独立的目录。
- **插件无侵入挂载**：通过符号链接把 `guest-plugin` 挂进租户的 `web` profile `node_modules`，无需改动 `deepseek-harness` 主仓库的 `package.json`。
- **进程追踪与停机**：在内存中用 `procs map[string]*exec.Cmd` 记录 `runtimeID -> *exec.Cmd`。`Stop` 先发 `SIGTERM` 并以 50ms 轮询等待优雅退出，超过 `grace` 则 `SIGKILL`。
- **局限性**：由于没有外部容器引擎或持久化 PID 管理，`dsh-cloud` 崩溃重启时 `ListManaged` 返回空；且子进程与宿主机共享文件系统视角、网络和内核，**仅限本地开发调试**。

### 3.2 快速启动示例

```sh
cd third_party/deepseek-harness && pnpm install && pnpm run build && cd ../..

go run ./cmd/dsh-cloud \
  --driver local \
  --listen 127.0.0.1:8090 \
  --data-dir /tmp/dsh-cloud-data
```

---

## 4. `--driver podman` 实现原理（Phase 1 容器隔离模式）

源码位置：[internal/runtime/podman.go](../internal/runtime/podman.go)、[images/Containerfile](../images/Containerfile)、[images/entrypoint.sh](../images/entrypoint.sh)

### 4.1 镜像与入口原理

所有租户共享同一个由 [images/Containerfile](../images/Containerfile) 构建的只读层 OCI 镜像（基于 `node:24-bookworm-slim`），镜像内预置：
- 未分叉的 `deepseek-harness` 构建产物（`/opt/dsh`）与 `@deepseek-ai/dsh-cloud-guest`（`/opt/dsh-cloud`）；
- 与桌面端等价的 Python 虚拟环境（`/opt/dsh-python`：`numpy`、`pandas`、`python-docx`、`python-pptx`、`openpyxl`、`Pillow` 等）与 LibreOffice；
- 非特权用户 `dsh`（`uid=1000, gid=1000`）。

容器启动后执行 `/usr/local/bin/dsh-cloud-entrypoint`（[entrypoint.sh](../images/entrypoint.sh)）：初始化 `/home/dsh/.dsh`、软链云端插件、清洗启动期辅助环境变量（`unset DSH_CLOUD_*` 防止污染子 Shell），最后 `exec node` 替换当前进程为标准 `dsh --profile web --no-open`。

### 4.2 隔离与网络实现原理

```text
Gateway (Host 127.0.0.1)
   │  TCP 127.0.0.1:<随机端口>
   ▼  (Podman 端口映射，仅监听回环)
┌───────────────────────────────────────────────────┐
│  Podman Container (dsh-cloud-<tenant>)            │
│  - Linux Namespaces (pid/mnt/net/uts/ipc/user)    │
│  - --cap-drop=ALL + no-new-privileges             │
│  - cgroups: --cpus / --memory / --pids-limit=512  │
│  - 内层沙箱: dsh-sandbox-local (Landlock)          │
│                                                   │
│  dsh --profile web (:3080)                        │
│     ├─ /home/dsh          ◄─ bind mount (:rw 租户持久化卷)       │
│     ├─ /run/dsh-cloud     ◄─ bind mount (:rw 一次性启动密钥)     │
│     ├─ /run/dsh-cloud-llm ◄─ bind mount (:ro 统一 LLM 补丁)      │
│     └─ LLM 请求 ──► host.containers.internal:18091               │
└──────────────────────────┬────────────────────────┘
                           │ pasta:--map-host-loopback,169.254.1.2 (独立用户态网络，无共享网桥)
                           ▼
                    Host LLM Proxy (127.0.0.1:18091)
```

关键实现细节：
1. **Linux Rootless 权限映射（`--userns=keep-id:uid=1000,gid=1000`）**：
   把宿主机当前非特权用户直接映射成容器内的 `uid=1000, gid=1000`，这样宿主机上 `0700` 权限的租户目录挂进容器 `/home/dsh` 后天然可读写，无需 `chown` 或 root 权限。
2. **无共享网桥网络（`--network=pasta:--map-host-loopback,169.254.1.2`）**：
   传统容器常用一个共享 bridge（如 `docker0`），同一宿主机上的容器彼此可能通过内网 IP 探测。Rootless Podman 配合 `pasta` 为每个容器建立**完全独立的用户态网络命名空间**，租户间无二层/三层互通；`--map-host-loopback,169.254.1.2` 将 Podman 写入 `/etc/hosts` 的 `host.containers.internal`（`169.254.1.2`）直接映射回宿主机 loopback，使 `llmproxy` 可以继续仅监听 `127.0.0.1` 且不劫持默认网关。
3. **Docker 兼容分支**：
   当 `DSH_CLOUD_PODMAN_BIN=docker` 时，驱动自动识别并切换为 `--user <hostUID>:<hostGID>` 与 `--add-host=host.containers.internal:host-gateway`，同时兼容 Docker 的按行 JSON `ps` 输出格式。
4. **内层二次沙箱（`Landlock`）**：
   由于容器内通常禁用嵌套 User Namespace（`bwrap` 受限），`dsh-sandbox-local` 会自动降级启用内核级 `Landlock`，把 AI Agent 执行的命令继续锁在工作区边界内，防止修改 `/home/dsh/.dsh`。
5. **崩溃恢复（`ListManaged`）**：
   启动时打标 `dsh.cloud.managed=true`、`dsh.cloud.tenant=<id>`、`dsh.cloud.port=<port>`。控制面重启时调用 `podman ps --filter label=dsh.cloud.managed=true --format json` 发现并停止所有孤儿容器。

### 4.3 构建与启动示例

```sh
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/dsh-cloud-guest:latest \
  third_party/deepseek-harness

go run ./cmd/dsh-cloud \
  --driver podman \
  --listen 127.0.0.1:8090 \
  --data-dir ~/.dsh-cloud-data \
  --image localhost/dsh-cloud-guest:latest
```

---

## 5. `--driver firecracker` 实现原理（Phase 2 Linux KVM MicroVM 模式）

源码位置：[internal/runtime/firecracker.go](../internal/runtime/firecracker.go)、[images/build-firecracker-rootfs.sh](../images/build-firecracker-rootfs.sh)

> **当前阶段说明**：Phase 1 已实现 `FirecrackerDriver` 骨架、`EnsureVolume` 镜像路径规划、`DialFirecrackerVsock` 混合握手拨号、`BuildTapIsolationRules` 防火墙规则生成及 `build-firecracker-rootfs.sh` 导出脚本；完整的 KVM VMM 进程编排、Guest PID 1 控制代理与可选 Snapshot 恢复属于 Phase 2 实现目标。

### 5.1 总体架构与数据流

```text
                          dsh-cloud 控制面 (Host)
            ┌───────────────────────┼───────────────────────┐
            │ 1. REST API (api.sock)│ 2. 入向业务/控制       │ 3. 出向隔离
            │    配置 vCPU/内存/盘   │    virtio-vsock       │    nftables + NAT
            ▼                       ▼                       ▼
┌──────────────────────────────────────────────────────────────────────┐
│  Firecracker VMM 进程（可选由 Jailer 包裹：chroot + cgroup + seccomp）  │
│  ┌────────────────────────────────────────────────────────────────┐  │
│  │  MicroVM Guest（独立 Linux 内核，KVM 硬件虚拟化边界）              │  │
│  │                                                                │  │
│  │  PID 1: /sbin/dsh-init (静态代理)                               │  │
│  │    ├─ 挂载 /dev/vda -> /          (只读共享 rootfs.ext4)        │  │
│  │    ├─ 挂载 /dev/vdb -> /home/dsh  (每租户独占稀疏 home.ext4)     │  │
│  │    ├─ 挂载 tmpfs   -> /run, /tmp  (一次性密钥仅存内存)           │  │
│  │    ├─ vsock:3081   <- 接收启动密钥/Token/补丁 & 优雅停机指令      │  │
│  │    ├─ vsock:3080  <-> 双向代理到 127.0.0.1:3080                 │  │
│  │    └─ 降权 uid=1000 启动 dsh --profile web                      │  │
│  │          └─ 内层沙箱：完整 bwrap + Landlock（保护 .dsh）         │  │
│  │                                                                │  │
│  │  eth0 (100.64.x.2/30) ◄══════► Host tap-<id> (100.64.x.1/30)   │  │
│  └────────────────────────────────────────────────────────────────┘  │
└──────────────────────────────────────────────────────────────────────┘
```

### 5.2 五大核心机制原理

#### ① VMM 启动与 REST API 编排
Firecracker 不使用冗长的命令行参数，而是先以 `--api-sock <api.sock>` 启动极简 VMM 进程，再由 `FirecrackerDriver` 通过本地 Unix Socket 发送 REST HTTP 请求完成组装：
- `PUT /machine-config`：设置 `vcpu_count` 与 `mem_size_mib`；
- `PUT /boot-source`：指定未压缩 Linux 内核 `vmlinux` 与 `boot_args`（如 `ro root=/dev/vda init=/sbin/dsh-init`）；
- `PUT /drives/rootfs`：挂载共享只读 `rootfs.ext4`；
- `PUT /drives/home`：挂载租户独占的读写稀疏镜像 `home.ext4`；
- `PUT /vsock`：绑定唯一 `guest_cid` 与宿主机 `vsock.sock`；
- `PUT /network-interfaces/eth0`：绑定该租户专属 TAP 网卡；
- `PUT /actions`（`InstanceStart`）：正式开机，内核启动耗时通常在百毫秒级。

生产环境启用 `jailer` 时，会先由 `jailer` 将 `firecracker` 进程隔离进独立 `chroot` 目录、降权至无特权 UID/GID 并施加 cgroup 与 seccomp 约束，实现宿主机侧纵深防御。

#### ② 只读 Rootfs + 每租户稀疏 `ext4` 数据盘
- **系统盘（`/dev/vda`）**：由 `build-firecracker-rootfs.sh` 将与 Podman 完全一致的 OCI 镜像导出为 `rootfs.ext4`。设为只读后，宿主机上所有租户共享同一份文件且可共享宿主 Page Cache，既省内存又防止系统被篡改。
- **数据盘（`/dev/vdb`）**：每租户拥有 `<dataDir>/tenants/<tenant>/home.ext4`，通过 `truncate -s <quota>` + `mkfs.ext4` 创建为**稀疏文件**——宿主机按实际写入按需分配块，同时 `ext4` 文件系统大小天然充当租户硬配额上限。

#### ③ `virtio-vsock` 入向通道与防超读握手
入向 HTTP 与 WebSocket 流量完全不经过 IP 网络栈，而是走 Firecracker 的混合 vsock 协议（已实现于 [firecracker.go](../internal/runtime/firecracker.go#L81-L115)）：
1. 宿主机 `DialFirecrackerVsock` 连接 `vsock.sock`；
2. 写入 `CONNECT 3080\n`；
3. **逐字节读取**响应行直到 `\n`（之所以不用 `bufio.Reader`，是为了防止预读吞掉紧随握手后的 Guest 业务字节）；
4. 校验响应以 `OK ` 开头后，将这条原始 `net.Conn` 直接交给 Go 的 `http.Transport`（用于 HTTP/SSE）或 `proxyWebSocket`（用于双向 WebSocket 隧道）。

同时，敏感启动参数（`GatewaySecret`、`LLMVirtualToken`、`cloud-llm.patch.yml`）规划通过独立的 vsock 控制端口写入 Guest 的内存 `tmpfs`（`/run/dsh-cloud/`），不落磁盘、不暴露在 `/proc/cmdline`。

#### ④ 每租户 `/30` TAP + `nftables` 出向隔离
- 每个活跃租户分配一个独立的点对点 `/30` 子网（例如宿主 TAP = `100.64.x.1/30`，Guest `eth0` = `100.64.x.2/30`），**不挂共享网桥**，物理上阻断二层广播与租户间直连。
- 宿主机 `nftables` 针对每个 `tap-<id>` 应用规则（见 `BuildTapIsolationRules`）：
  1. 放行已建立回包：`ct state established,related accept`
  2. 放行宿主机 LLM 代理定向端口（或经 vsock 反向隧道访问宿主机 `127.0.0.1:18091`）
  3. 丢弃云元数据服务：`ip daddr 169.254.169.254 drop`
  4. 丢弃内网与横向段：`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`127.0.0.0/8`（及租户池网段）
  5. 允许公网出向（宿主机 NAT masquerade）

#### ⑤ 独立内核与完整内层沙箱（`bwrap` + `Landlock`）
与容器共享内核不同，MicroVM 拥有完整的独立 Linux 内核（开启 `CONFIG_USER_NS=y` 与 `CONFIG_SECURITY_LANDLOCK=y`），因此 Guest 内部可以毫无障碍地运行完整的 **`bwrap` + `Landlock`** 双重内层沙箱：
- **外层（Firecracker）**：保护宿主机和其他租户。
- **内层（bwrap + Landlock）**：保护当前租户自己的 `/home/dsh/.dsh` 不被 AI Agent 执行的终端命令误删或篡改。

---

## 6. 核心技术词条速查（Glossary）

以下按技术层次整理文档中出现的所有关键概念，便于快速查阅：

### 虚拟化与进程基础
- **Firecracker MicroVM**：AWS 用 Rust 编写并开源（Apache 2.0）的轻量级虚拟机监控器。它砍掉了传统虚拟机（如 QEMU/VMware）中云端用不到的设备模拟（显卡、声卡、USB、BIOS 等），只保留极简 VirtIO 设备，兼顾**硬件级安全隔离**与**百毫秒级启动 / 几 MB 内存开销**。
- **KVM（Kernel-based Virtual Machine，`/dev/kvm`）**：Linux 内核自带的硬件虚拟化模块，直接利用 CPU 的硬件虚拟化指令（Intel VT-x / AMD-V）运行隔离内核。它是 Firecracker 的运行前提，因此 Firecracker 仅支持具备 `/dev/kvm` 的 Linux 宿主机。
- **VMM（Virtual Machine Monitor）**：虚拟机监控器，即宿主机上负责创建、配置、运行和销毁某台虚拟机的管理进程。每个运行中的 MicroVM 对应一个 `firecracker` VMM 进程。
- **Jailer**：Firecracker 官方配套的宿主机隔离启动器。在拉起 `firecracker` 前先将其关进独立的 `chroot` 目录、降权为普通用户并叠加 cgroup 与 seccomp 限制，用于防止极端逃逸场景波及宿主机。
- **PID 1（`init` 进程）**：Linux 内核启动后拉起的第一个用户态进程，负责挂载文件系统、初始化网络、拉起核心服务、回收僵尸进程（`SIGCHLD`）以及处理关机信号。MicroVM 中用极简的 `dsh-init` 替代臃肿的 `systemd` 以换取极速启动。

### 存储与文件系统
- **OCI 镜像（Open Container Initiative Image）**：标准的容器镜像格式（由 `podman build` / `docker build` 构建）。`dsh-cloud` 的容器模式与 Firecracker 模式共用同一套构建源，保证两侧软件栈 100% 一致。
- **rootfs（Root File System）**：操作系统根目录 `/` 的完整文件树（包含基础库、Node.js、Python、LibreOffice、DSH 代码等）。在 Firecracker 中导出为只读 `ext4` 镜像，多租户共享、不可篡改。
- **ext4**：Linux 最成熟通用的日志型文件系统格式。
- **稀疏文件（Sparse File）**：一种“逻辑容量大、物理占用小”的文件格式（通过 `truncate -s 20G` 创建）。未写入数据的区域仅记录元数据而不实际占用宿主机磁盘块，既实现按需分配空间，又能对租户施加硬性容量上限。
- **tmpfs**：基于内存的临时文件系统。将 `/run/dsh-cloud` 放在 `tmpfs` 中可保证每启动密钥绝不落盘，关机即彻底消失。

### 通信与网络隔离
- **virtio**：虚拟化场景下的高性能半虚拟化设备标准（包括块设备 `virtio-blk`、网卡 `virtio-net`、套接字 `virtio-vsock` 等），大幅减少宿主机与虚拟机间的数据拷贝开销。
- **virtio-vsock & CID**：跨越宿主机与虚拟机边界的直连套接字通道，**完全不走 IP/TCP 协议栈**，无需为虚拟机分配入向 IP 或做端口映射。每个 VM 有唯一整数编号 **CID（Context ID，宿主机固定为 2，Guest 从 3 起，本项目默认从 1000 起）**，通过 `(CID, Port)` 通信；Firecracker 在宿主机侧将其封装为本地 Unix Socket 文件（`vsock.sock`）配合 `CONNECT <port>\n` 文本握手。
- **TAP 设备**：Linux 内核创建的二层虚拟以太网卡，相当于连接宿主机与虚拟机 `eth0` 的一根“虚拟网线”。
- **点对点 `/30` 子网**：掩码为 `255.255.255.252` 的最小可用点对点 IPv4 网段，恰好包含 2 个可用主机地址（一端给宿主机 TAP，一端给虚拟机 `eth0`），不挂共享交换机（Bridge），从网络拓扑上杜绝租户横向互通。
- **pasta（Pack A Subtle Tap Abstraction）**：Rootless Podman 使用的现代用户态网络后端，无需 root 权限即可为每个容器创建完全独立的网络命名空间，避免传统共享网桥带来的横向访问风险。
- **nftables**：Linux 内核现代包过滤与 NAT 防火墙框架（`iptables` 的官方继任者），语法统一且支持原子规则替换。
- **横向流量（East-West Traffic）**：同一宿主机或同一集群内，租户 A 的实例向租户 B 的实例发起的网络流量。多租户安全模型必须严格阻断。
- **RFC1918 私网段**：标准规定的局域网私有 IP 地址段（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`），封禁后可防止租户扫描宿主机所在的公司内网。
- **IMDS（Instance Metadata Service，`169.254.169.254`）**：公有云厂商向云主机暴露的链路本地元数据服务地址，往往包含宿主机的临时 IAM 凭证，多租户沙箱必须封死。

### 内核安全与沙箱
- **Linux Namespace（命名空间）**：Linux 内核提供的资源视图隔离机制（包括 `pid`、`mnt`、`net`、`uts`、`ipc`、`user` 等），是容器技术的基础。
- **User Namespace（`userns`）**：将容器内的 UID/GID 映射到宿主机上的普通非特权 UID/GID，使得容器内即使看起来是 `uid 1000` 或 `root`，在宿主机侧依然毫无特权。
- **cgroups（Control Groups）**：Linux 内核资源配额与统计机制，用于强制限制进程组的 CPU、内存、IO 与最大进程数（PIDs）。
- **Capability（`--cap-drop=ALL`）与 `no-new-privileges`**：Linux 将传统 `root` 特权拆分为几十项细粒度能力（Capabilities）；`--cap-drop=ALL` 剥离全部特权，`no-new-privileges` 禁止进程通过 `setuid` 等机制提权。
- **seccomp（Secure Computing Mode）**：Linux 内核的系统调用白名单过滤器，限制进程只能调用被允许的极少数内核 syscall，缩小内核攻击面。
- **Bubblewrap（`bwrap`）**：利用非特权 User Namespace 为子进程构造受限文件系统挂载视图的轻量沙箱工具（例如将工作区以外的目录设为只读或不可见）。
- **Landlock**：Linux 5.13+ 引入的非特权内核级访问控制机制，允许普通进程自我施加路径读写权限规则并自动继承给所有子进程，不需要 root 权限也不依赖嵌套 Namespace。

### 编排与弹性策略
- **Singleflight（单飞合并）**：并发控制模式。当休眠中的租户同时收到浏览器发来的十几个资源请求时，编排器将它们合并为**唯一一次**冷启动过程，全部等待同一实例就绪后再放行，避免重复拉起多个容器/VM。
- **Scale-to-Zero（缩容到零）**：租户在 `IdleTimeout` 内无流量且无活跃任务时自动优雅停机，释放全部计算与内存资源，仅保留持久化卷；下次访问或定时任务到期时按需拉起。
- **VM Snapshot（虚拟机快照）**：将已就绪 MicroVM 的内存页与 vCPU 寄存器状态持久化为快照文件，后续新租户或唤醒时直接从快照恢复，进一步压缩冷启动时间。

---

## 7. 选型建议与演进路线

```text
本地写代码 / 调网关 / 跑单测
  └─► --driver local（零镜像依赖，macOS/Linux 即开即用）

内网团队部署 / 单机小规模生产 / 暂无 KVM 权限
  └─► --driver podman（Rootless Podman + pasta 网络 + cgroups + Landlock）

公有云生产 / 不可信多租户 / 强隔离与硬磁盘配额
  ├─► --driver cubesandbox（已部署 CubeSandbox 集群/节点：KVM MicroVM + CubeCoW Pause/Resume + bwrap/Landlock，详见 docs/cubesandbox-driver.zh.md）
  └─► --driver firecracker（自管 Linux KVM 宿主机 + 只读 rootfs + 稀疏 ext4 + vsock + nftables + bwrap/Landlock）
```

三种驱动在租户卷内遵循完全相同的 `/home/dsh/.dsh`（`$DSH_HOME`）与 `/home/dsh/workspaces/*` 布局，并通过 `/cloud-api/v1/me/dsh-home/{export,import}` 与桌面端双向兼容，后续从 `local` → `podman` → `firecracker` 平滑升级无需迁移业务数据格式。
