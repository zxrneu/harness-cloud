# `dsh-cloud` 完整部署指南（Go 版 / TypeScript 版 · Podman / Docker / 裸机）

本文档提供 `dsh-cloud` 控制面（**Go 版** 与 **TypeScript / Node.js 24+ 版**）在 **Linux Rootless Podman**、**Linux Docker / Compose**、**macOS** 及 **宿主机裸机** 环境下的完整部署、切换、生产加固与排错手册。

---

## 1. Go 版 vs TypeScript 版控制面选型与兼容性

`dsh-cloud` 提供两套功能与协议完全对等的控制面实现，二者 **100% 共用数据与部署契约**，可随时原地互换且无需迁移任何数据：

| 对比维度 | Go 控制面（`cmd/dsh-cloud`） | TypeScript 控制面（`ts/`） |
| :--- | :--- | :--- |
| **Containerfile** | [`images/Containerfile.cloud`](../images/Containerfile.cloud) | [`images/Containerfile.cloud.ts`](../images/Containerfile.cloud.ts) |
| **镜像名（约定）** | `localhost/dsh-cloud:latest` | `localhost/dsh-cloud-ts:latest` |
| **基础运行时** | `alpine:3.21` + 静态无 CGO 二进制 | `node:24-alpine`（**必须 Node.js 24+**，使用内置 `node:sqlite`） |
| **内嵌工具** | `podman-remote` + `docker-cli` | `podman-remote` + `docker-cli` |
| **入口脚本** | [`images/cloud-entrypoint.sh`](../images/cloud-entrypoint.sh) | 复用同一份 [`images/cloud-entrypoint.sh`](../images/cloud-entrypoint.sh) |
| **镜像体积（约）** | ~110–120 MB | ~230–260 MB（含 Node 24 运行时） |
| **数据与配置互通** | 共用 `dsh-cloud.sqlite`、`runtime-config.json`、`tenants/`、`DSH_CLOUD_*` 与 CLI 参数 | 完全互通（通过 `ts/tests/go-interop.test.ts` 验证） |
| **适用偏好** | 极致轻量、静态单二进制、最低内存占用 | Node/TS 技术栈统一维护、二次开发定制网关/管理台 |

---

## 2. 为什么采用宿主机 Socket 兄弟容器，而非 Podman-in-Podman 真嵌套？

| 维度 | 宿主机 Socket 兄弟容器（当前方案） | Podman-in-Podman 真嵌套（未采用） |
| :--- | :--- | :--- |
| **外层容器权限** | **免特权**（不需要 `--privileged`） | 需 `--privileged` 或复杂的 `/dev/fuse` + seccomp + cgroup 委托 |
| **镜像与存储栈** | **直接复用宿主机镜像库与原生内核 overlayfs** | 需独立挂载 `/var/lib/containers` 卷规避 Overlay-on-Overlay，且需离线导入/重复拉取 1.5GB+ guest 镜像 |
| **资源配额（cgroups）** | 宿主机引擎原生强制执行 `--cpus`/`--memory`/`--pids-limit` | 非特权 Rootless 嵌套受限于宿主机 cgroup v2 委托 |
| **网络隔离** | Linux Rootless `podman.sock` + `--network=host` **完整保留 `pasta` 零共享网桥** | Rootful 嵌套退化为共享网桥 |

> **Kubernetes 演进说明**：不建议在 K8s 单特权 Pod 内套 Podman-in-Podman（受限于 SQLite 单副本锁、整 Pod OOM 牵连全部租户与特权逃逸面）。未来如需 K8s 编排，推荐实现原生 `kubernetes` `RuntimeDriver`，直接调用 K8s API 为每个租户创建独立 Pod 与 PVC。

---

## 3. 第一步：构建镜像（Guest + 控制面）

### 3.1 构建租户 Guest 镜像（必需，宿主机本地或镜像仓库提供）

所有租户共享同一只读 OCI 镜像（默认 `localhost/dsh-cloud-guest:latest`）：

```sh
git submodule update --init --recursive
(cd third_party/deepseek-harness && pnpm install && pnpm run build)

# 使用 Podman（或将 podman 替换为 docker）
podman build \
  -f images/Containerfile \
  --build-context dsh_cloud=. \
  -t localhost/dsh-cloud-guest:latest \
  third_party/deepseek-harness
```

### 3.2 构建控制面镜像（Go 版或 TypeScript 版二选一）

在仓库根目录执行（[`.dockerignore`](../.dockerignore) 已排除 `.git`、`third_party/`、`ts/node_modules/`、`ts/dist/` 等，构建上下文不到 1 MB）：

#### Go 控制面镜像

```sh
# Podman 构建
podman build \
  -f images/Containerfile.cloud \
  --build-arg GOPROXY=https://goproxy.cn,direct \
  -t localhost/dsh-cloud:latest \
  .

# Docker 构建
docker build \
  -f images/Containerfile.cloud \
  --build-arg GOPROXY=https://goproxy.cn,direct \
  -t localhost/dsh-cloud:latest \
  .
```

#### TypeScript（Node.js 24+）控制面镜像

```sh
# Podman 构建
podman build \
  -f images/Containerfile.cloud.ts \
  --build-arg NPM_REGISTRY=https://registry.npmmirror.com \
  -t localhost/dsh-cloud-ts:latest \
  .

# Docker 构建
docker build \
  -f images/Containerfile.cloud.ts \
  --build-arg NPM_REGISTRY=https://registry.npmmirror.com \
  -t localhost/dsh-cloud-ts:latest \
  .
```

#### 常用构建参数（`--build-arg`）

| 参数 | 适用文件 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `GO_IMAGE` | `Containerfile.cloud` | `golang:1.24-alpine` | Go 编译基础镜像（需 `>= 1.23.4`） |
| `ALPINE_IMAGE` | `Containerfile.cloud` | `alpine:3.21` | Go 版运行基础镜像 |
| `GOPROXY` | `Containerfile.cloud` | `""` | Go 模块代理，国内推荐 `https://goproxy.cn,direct` |
| `NODE_IMAGE` | `Containerfile.cloud.ts` | `node:24-alpine` | TS 版编译与运行基础镜像（**必须 Node 24+**，不可降级） |
| `NPM_REGISTRY` | `Containerfile.cloud.ts` | `""` | npm / pnpm 源，国内推荐 `https://registry.npmmirror.com` |
| `ALPINE_MIRROR` | 两者通用 | `mirrors.aliyun.com` | Alpine apk 源（设为 `""` 恢复官方源） |

> **多架构构建**：两份 `Containerfile` 的 `builder` 阶段均使用 `--platform=$BUILDPLATFORM`，可用 `docker buildx build --platform linux/amd64,linux/arm64 ...` 快速产出双架构镜像。

---

## 4. 场景一：Linux Rootless Podman 容器化部署（生产推荐）

此方案**安全隔离最完整**：控制面免特权，Socket 权限上限被锁在宿主机单个普通用户，且租户容器完整保留 **`pasta` 零共享网桥** 与 **`--userns=keep-id`**。

### 4.1 启用宿主机按需 `podman.socket` 与用户常驻（Linger）

#### 情况 A：通过系统包管理器安装的 Podman（Ubuntu / Debian / Fedora / RHEL）

```sh
# 1. 启用当前普通用户的按需 podman.socket（平时零常驻进程，有请求才激活）
systemctl --user enable --now podman.socket

# 2. 开启 linger，保证退出 SSH 或机器重启后 socket 与容器继续运行（生产必选）
sudo loginctl enable-linger "$USER"

# 3. 启用开机自启 --restart unless-stopped 容器的服务
systemctl --user enable podman-restart.service

# 4. 验证 socket 就绪
ls -l "/run/user/$(id -u)/podman/podman.sock"
```

#### 情况 B：手工/自定义路径安装的 Podman（如 `~/.local/podman`）

若系统没有自带 `podman.socket` 单元，在 `~/.config/systemd/user/` 下创建以下 3 个文件（按实际路径替换 `/home/<user>/.local/...`）：

```ini
# ~/.config/systemd/user/podman.socket
[Unit]
Description=Podman API Socket

[Socket]
ListenStream=%t/podman/podman.sock
SocketMode=0660

[Install]
WantedBy=sockets.target
```

```ini
# ~/.config/systemd/user/podman.service
[Unit]
Description=Podman API Service
Requires=podman.socket
After=podman.socket
StartLimitIntervalSec=0

[Service]
Type=exec
KillMode=process
Environment="PATH=/home/<user>/.local/bin:/home/<user>/.local/podman/usr/local/bin:/usr/local/bin:/usr/bin:/bin"
Environment="LOGGING=--log-level=info"
ExecStart=/home/<user>/.local/bin/podman $LOGGING system service

[Install]
WantedBy=default.target
```

```ini
# ~/.config/systemd/user/podman-restart.service
[Unit]
Description=Podman Start All Containers With Restart Policy
StartLimitIntervalSec=0
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
RemainAfterExit=true
Environment="PATH=/home/<user>/.local/bin:/home/<user>/.local/podman/usr/local/bin:/usr/local/bin:/usr/bin:/bin"
ExecStart=/home/<user>/.local/bin/podman start --all --filter restart-policy=always --filter restart-policy=unless-stopped
ExecStop=/bin/sh -c "/home/<user>/.local/bin/podman stop $(/home/<user>/.local/bin/podman ps --filter restart-policy=always --filter restart-policy=unless-stopped -q)"

[Install]
WantedBy=default.target
```

然后加载并启用：

```sh
systemctl --user daemon-reload
systemctl --user enable --now podman.socket
systemctl --user enable podman-restart.service
loginctl enable-linger "$USER"
```

### 4.2 启动 `dsh-cloud`（`--network=host` + `--userns=keep-id`）

把最后一行镜像按需选为 `localhost/dsh-cloud:latest`（Go 版）或 `localhost/dsh-cloud-ts:latest`（TS 版）：

```sh
mkdir -p "$HOME/.dsh-cloud-data"

podman run -d --name dsh-cloud --restart unless-stopped \
  --network=host \
  --userns=keep-id \
  --security-opt label=disable \
  -v "/run/user/$(id -u)/podman/podman.sock:/run/podman/podman.sock" \
  -v "$HOME/.dsh-cloud-data:/data" \
  -e DSH_CLOUD_HOST_DATA_DIR="$HOME/.dsh-cloud-data" \
  -e DSH_CLOUD_LISTEN="0.0.0.0:8090" \
  -e DSH_CLOUD_LLM_PROXY_LISTEN="127.0.0.1:18091" \
  -e DSH_CLOUD_PUBLIC_URL="http://<你的服务器IP或域名>:8090" \
  -e DSH_CLOUD_IMAGE="localhost/dsh-cloud-guest:latest" \
  localhost/dsh-cloud-ts:latest   # 或 localhost/dsh-cloud:latest（Go 版）
```

> 关键参数说明：
> - `--network=host`：复用宿主机回环，`127.0.0.1:<随机端口>` 直连租户，完整保留 `pasta` 零共享网桥隔离，内部 LLM Proxy 仅监听 `127.0.0.1:18091`。
> - `--userns=keep-id`：让容器内 `dsh-cloud` 写出的 `/data`（`0700`/`0600`）属主与宿主机当前用户一致；即使宿主机 UID（如 `1024`）不在容器 `/etc/passwd` 中，入口脚本也会自动将不可写的 `HOME=/` 回退到 `/tmp/dsh-cloud-home`。
> - `--security-opt label=disable`：Fedora / RHEL 等 SELinux 宿主机挂载 `podman.sock` 必需，Ubuntu/Debian 上无副作用。

### 4.3 使用 `podman compose` 启动

```sh
cp deploy/.env.example deploy/.env
```

编辑 `deploy/.env`：

```dotenv
DSH_CLOUD_HOST_DATA_DIR=/home/<user>/.dsh-cloud-data
HOST_PODMAN_SOCK=/run/user/1000/podman/podman.sock   # 按 id -u 填写
DSH_CLOUD_PUBLIC_URL=http://<你的服务器IP或域名>:8090

# 选择 Go 版（默认）：
DSH_CLOUD_CONTROL_IMAGE=localhost/dsh-cloud:latest
DSH_CLOUD_DOCKERFILE=images/Containerfile.cloud

# 或选择 TypeScript 版：
# DSH_CLOUD_CONTROL_IMAGE=localhost/dsh-cloud-ts:latest
# DSH_CLOUD_DOCKERFILE=images/Containerfile.cloud.ts
```

启动（加 `--build` 可按 `DSH_CLOUD_DOCKERFILE` 现构现起）：

```sh
podman compose -f deploy/compose.yaml --profile podman-socket up -d --build
```

---

## 5. 场景二：Linux Docker / macOS Docker Desktop（共享容器网络）

在 Docker 环境下，推荐使用 `DSH_CLOUD_CONTAINER_NETWORK` 让控制面与租户容器加入同一个自定义桥接网络：
- 控制面直接按容器名拨号 `http://dsh-cloud-<tenant>:3080`（跳过宿主机随机端口映射）；
- 租户通过 `DSH_CLOUD_LLM_PROXY_CONTAINER_HOST=<控制面容器名>` 访问 `0.0.0.0:18091`（**不**向宿主机 `-p` 发布 `18091`）。

### 5.1 使用 Docker Compose（推荐）

```sh
cp deploy/.env.example deploy/.env
# 1. 设置 DSH_CLOUD_HOST_DATA_DIR（macOS 必须位于 /Users/<你的用户名>/... 下）
# 2. 按需把 DSH_CLOUD_CONTROL_IMAGE / DSH_CLOUD_DOCKERFILE 切为 Go 版或 TS 版
docker compose -f deploy/compose.yaml --profile docker-socket up -d --build
```

### 5.2 手动 `docker run`（推荐 Linux 宿主机加上 `--user` + `--group-add`）

```sh
mkdir -p "$HOME/.dsh-cloud-data"
docker network create dsh-cloud-net 2>/dev/null || true

docker run -d --name dsh-cloud --restart unless-stopped \
  --user "$(id -u):$(id -g)" \
  --group-add "$(stat -c '%g' /var/run/docker.sock)" \
  --network dsh-cloud-net \
  -p 8090:8090 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v "$HOME/.dsh-cloud-data:/data" \
  -e DSH_CLOUD_HOST_DATA_DIR="$HOME/.dsh-cloud-data" \
  -e DSH_CLOUD_CONTAINER_NETWORK=dsh-cloud-net \
  -e DSH_CLOUD_LLM_PROXY_LISTEN=0.0.0.0:18091 \
  -e DSH_CLOUD_LLM_PROXY_CONTAINER_HOST=dsh-cloud \
  -e DSH_CLOUD_PUBLIC_URL="http://127.0.0.1:8090" \
  -e DSH_CLOUD_IMAGE="localhost/dsh-cloud-guest:latest" \
  localhost/dsh-cloud-ts:latest   # 或 localhost/dsh-cloud:latest
```

> **为什么 Linux 上推荐 `--user "$(id -u):$(id -g)" --group-add "$(stat -c '%g' /var/run/docker.sock)"`？**
> - 控制面以宿主机当前普通用户身份运行，同时拥有访问 `/var/run/docker.sock` 的 `docker` 组权限；
> - `PodmanDriver` 检测到非 root 运行，会以同样 UID/GID 启动租户容器，**无需 `sudo chown` 就能直接复用宿主机已有的 `~/.dsh-cloud-data`**（特别是从 Rootless Podman 迁到 Docker 时）；
> - 若不传 `--user`（默认 root），驱动会自动降权以 `--user 1000:1000` 启动租户并对新建目录 `chown 1000:1000`（绝不以 `0:0` 跑租户），但已有非 1000 属主的老租户目录需要提前 `chown -R 1000:1000`。
> - **macOS Docker Desktop**：去掉 `--user` 和 `--group-add` 两行即可（macOS 无 `stat -c`，Docker Desktop VM 内部由 root 访问 `/var/run/docker.sock`）。

---

## 6. 场景三：macOS Podman Machine

macOS 上 `podman machine` 在 Fedora CoreOS 虚拟机内维护 `podman.sock`（默认开启 SELinux，且仅共享 `/Users` 目录）：

```sh
mkdir -p "$HOME/.dsh-cloud-data"
podman network create dsh-cloud-net 2>/dev/null || true

VM_SOCK=$(podman machine ssh 'if [ -S "/run/user/$(id -u)/podman/podman.sock" ]; then echo "/run/user/$(id -u)/podman/podman.sock"; else echo "/run/podman/podman.sock"; fi' | tr -d '\r')

podman run -d --name dsh-cloud \
  --security-opt label=disable \
  --network dsh-cloud-net \
  -p 8090:8090 \
  -v "${VM_SOCK}:/run/podman/podman.sock" \
  -v "$HOME/.dsh-cloud-data:/data" \
  -e DSH_CLOUD_HOST_DATA_DIR="$HOME/.dsh-cloud-data" \
  -e DSH_CLOUD_CONTAINER_NETWORK=dsh-cloud-net \
  -e DSH_CLOUD_LLM_PROXY_LISTEN=0.0.0.0:18091 \
  -e DSH_CLOUD_LLM_PROXY_CONTAINER_HOST=dsh-cloud \
  -e DSH_CLOUD_PUBLIC_URL="http://127.0.0.1:8090" \
  -e DSH_CLOUD_IMAGE="localhost/dsh-cloud-guest:latest" \
  localhost/dsh-cloud-ts:latest   # 或 localhost/dsh-cloud:latest
```

---

## 7. 场景四：宿主机直接裸跑（不容器化控制面）

适合极简单机部署或本地开发调试（不需要配置 `podman.socket` 与 `DSH_CLOUD_HOST_DATA_DIR`）：

### 7.1 Go 版裸跑

```sh
go build -o bin/dsh-cloud ./cmd/dsh-cloud

./bin/dsh-cloud \
  --driver podman \
  --listen 0.0.0.0:8090 \
  --public-url http://<你的服务器IP>:8090 \
  --data-dir "$HOME/.dsh-cloud-data" \
  --image localhost/dsh-cloud-guest:latest
```

### 7.2 TypeScript 版裸跑（宿主机需 Node.js >= 24）

```sh
node -v   # 确认 >= v24.0.0
(cd ts && pnpm install --frozen-lockfile && pnpm run build)

# 若 podman 安装在自定义目录，可通过 PATH 或 DSH_CLOUD_PODMAN_BIN 指定
DSH_CLOUD_PODMAN_BIN="${DSH_CLOUD_PODMAN_BIN:-podman}" \
node ts/dist/cli.js \
  --driver podman \
  --listen 0.0.0.0:8090 \
  --public-url http://<你的服务器IP>:8090 \
  --data-dir "$HOME/.dsh-cloud-data" \
  --image localhost/dsh-cloud-guest:latest
```

> `pnpm run build` 会自动执行 `ts/scripts/copy-assets.mjs` 将 `internal/admin/assets` 拷贝到 `ts/dist/assets`；若单独部署构建产物，也可以通过环境变量 `DSH_CLOUD_ADMIN_ASSETS_DIR` 指定静态资源目录。

---

## 8. 原地切换与引擎迁移

### 8.1 Go 版 ↔ TypeScript 版原地切换（零数据迁移）

只需停止旧容器、用新镜像启动，挂载同一个 `/data` 目录即可：

```sh
# 示例：Podman 下从 Go 版切到 TS 版
podman stop dsh-cloud && podman rm dsh-cloud
# 然后使用第 4.2 节命令，把镜像改为 localhost/dsh-cloud-ts:latest（回退同理改回 localhost/dsh-cloud:latest）
```

> 切换时正在运行的租户容器会在新控制面启动的 `ReconcileOnStartup` 阶段被优雅停机，用户下次访问会自动按需拉起，`/home/dsh` 数据卷与 SQLite 记录完整保留。

### 8.2 Podman ↔ Docker 引擎迁移

1. **搬运镜像**（Podman 与 Docker 镜像存储独立）：
   ```sh
   # Podman -> Docker
   podman save localhost/dsh-cloud-ts:latest | docker load
   podman save localhost/dsh-cloud-guest:latest | docker load

   # Docker -> Podman
   docker save localhost/dsh-cloud-ts:latest | podman load
   docker save localhost/dsh-cloud-guest:latest | podman load
   ```
2. **停旧起新**：先停掉旧引擎里的 `dsh-cloud` 容器（释放 `8090` 端口与 SQLite WAL 锁），再按第 4 节或第 5 节命令在新引擎启动；
3. **检查数据目录属主**：从 Rootless Podman 迁到 Docker 时，按第 5.2 节使用 `--user "$(id -u):$(id -g)" --group-add <docker_gid>` 即可避免老租户目录权限冲突。

---

## 9. 入口探测逻辑、生产安全基线与排错

### 9.1 智能入口探测顺序（[`images/cloud-entrypoint.sh`](../images/cloud-entrypoint.sh)）

未手动设置 `DSH_CLOUD_PODMAN_BIN` 与 `CONTAINER_HOST` 时，入口按以下顺序自动探测：
1. `/run/user/$(id -u)/podman/podman.sock` → `podman-remote`
2. `/run/user/1000/podman/podman.sock` → `podman-remote`
3. `/run/podman/podman.sock` → `podman-remote`
4. `/var/run/docker.sock` → `docker`

### 9.2 生产安全基线

- **鉴权**：关闭开发登录（`DSH_CLOUD_ALLOW_DEV_LOGIN=false`），配置 32+ 字节随机 `DSH_CLOUD_AUTH_SECRET`、强 `DSH_CLOUD_ADMIN_PASSWORD` / `DSH_CLOUD_ADMIN_TOKEN` 与 OIDC（`DSH_CLOUD_OIDC_ISSUER` / `DSH_CLOUD_OIDC_JWKS_URL`）。
- **TLS 反代**：前置 Nginx / Caddy / Traefik 终止 HTTPS，并将 `DSH_CLOUD_PUBLIC_URL` 设为 `https://...`（自动启用 Cookie `Secure` 与 WebSocket Upgrade 透传）。
- **LLM Proxy 隔离**：镜像默认 `DSH_CLOUD_LLM_PROXY_LISTEN=127.0.0.1:18091`；使用共享网桥模式设为 `0.0.0.0:18091` 时，**严禁**将 `18091` 映射到宿主机公网端口。
- **权限与横向隔离认知**：
  - Rootless `podman.sock` + `--network=host` 权限仅限宿主机单个普通用户，且保留 `pasta` 租户零共享网桥隔离；
  - `docker.sock` 背后是宿主机 root 的 `dockerd`，且自定义网桥上的租户默认彼此二层/三层可见，仅建议用于可信内网或个人/小团队环境。

### 9.3 常见问题排错

| 现象 | 原因 | 解决方法 |
| :--- | :--- | :--- |
| 启动报 `no host container engine socket detected`，但确实 `-v` 挂了 `podman.sock` | SELinux（Fedora/RHEL/macOS Podman Machine）拦截了容器访问 socket | 给 `podman run` 加上 `--security-opt label=disable`（Compose 加 `security_opt: ["label=disable"]`） |
| `--userns=keep-id` 启动后日志出现 `stat /.config: no such file or directory` | 宿主机 UID 不在容器 `/etc/passwd` 中导致 `HOME=/` 不可写 | 更新到最新 [`images/cloud-entrypoint.sh`](../images/cloud-entrypoint.sh) 重新构建控制面镜像（已内置 `/tmp/dsh-cloud-home` 自动回退） |
| Docker 模式下老租户冷启动失败或无法读写 `/home/dsh` | 老租户目录属主是宿主机非 1000 UID，而默认 root 控制面降权为 `1000:1000` 启动租户 | 用 `--user "$(id -u):$(id -g)" --group-add "$(stat -c '%g' /var/run/docker.sock)"` 运行控制面，或对已有 `tenants/` 执行 `chown -R 1000:1000` |
| 裸跑 TS 版报 `Cannot find module 'node:sqlite'` | 宿主机 Node.js 版本低于 24 | 升级至 Node.js 24+，或改用容器镜像 `images/Containerfile.cloud.ts` |
| 构建 TS 镜像报网络超时或上传上下文很大 | 未配 npm 镜像源或旧 `.dockerignore` 未排除 `ts/node_modules/` | 传 `--build-arg NPM_REGISTRY=https://registry.npmmirror.com`，并确认 `.dockerignore` 包含 `ts/node_modules/` |
| 快速检查健康状态与日志 | — | `curl -sf http://127.0.0.1:8090/healthz`；`podman logs -f dsh-cloud` 或 `docker logs -f dsh-cloud` |
