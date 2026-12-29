# `harness-cloud` 控制面容器化部署指南（宿主机 Socket 兄弟容器模式）

本文档介绍如何通过 [`images/Containerfile.cloud`](../images/Containerfile.cloud) 将 `harness-cloud` 控制面本身打包为极简 OCI 镜像（约 50MB，基于 `alpine:3.21`，默认以非 root `1000:1000` 运行并内置 `/healthz` `HEALTHCHECK`，打包静态 `harness-cloud` + `podman-remote` + `docker-cli`），并以**免特权宿主机 Socket（兄弟容器）模式**部署在 Linux Podman、Linux Docker 与 macOS 环境中。

---

## 1. 为什么采用宿主机 Socket 兄弟容器，而非 Podman-in-Podman 真嵌套？

| 维度 | 宿主机 Socket 兄弟容器（当前方案） | Podman-in-Podman 真嵌套（未采用） |
| :--- | :--- | :--- |
| **外层容器权限** | **免特权**（不需要 `--privileged`） | 需 `--privileged` 或复杂的 `/dev/fuse` + seccomp + cgroup 委托 |
| **镜像体积** | **~50MB**（Alpine + 静态 Go + 轻量 CLI） | ~350MB+（需打包完整 Podman/crun/pasta/fuse-overlayfs） |
| **镜像与存储栈** | **直接复用宿主机镜像库与原生内核 overlayfs** | 需独立挂载 `/var/lib/containers` 卷规避 Overlay-on-Overlay，且需离线导入/重复拉取 1.5GB+ guest 镜像 |
| **资源配额（cgroups）** | 宿主机引擎原生强制执行 `--cpus`/`--memory`/`--pids-limit` | 非特权 Rootless 嵌套受限于宿主机 cgroup v2 委托 |
| **网络隔离** | Linux Rootless `podman.sock` + `--network=host` **完整保留 `pasta` 零共享网桥** | Rootful 嵌套退化为共享网桥 |

> **Kubernetes 演进说明**：不在 K8s 里用特权单 Pod 硬套 Podman-in-Podman（存在单副本 SQLite 锁、整 Pod OOM 牵连全部租户、特权逃逸等问题）。未来如需 K8s 编排，推荐以原生 `kubernetes` `RuntimeDriver` 直接调 K8s API 为每租户创建独立 Pod 与 PVC。

---

## 2. 构建控制面镜像

在仓库根目录执行（已通过 `.dockerignore` 排除 `third_party/` 与 `.git`，构建上下文极小）：

```sh
# 使用 Podman 构建
podman build \
  -f images/Containerfile.cloud \
  -t localhost/harness-cloud:latest \
  .

# 或使用 Docker 构建
docker build \
  -f images/Containerfile.cloud \
  -t localhost/harness-cloud:latest \
  .
```

支持可选构建参数：
- `--build-arg GOPROXY=https://goproxy.cn,direct`（加速 Go 依赖拉取）
- `--build-arg ALPINE_MIRROR=mirrors.aliyun.com`（默认使用官方 Alpine 源，可按需覆盖为国内镜像）
- 多架构构建（`docker buildx build --platform linux/amd64,linux/arm64 ...`）

> 请确保宿主机已构建或拉取了租户镜像（DSH 默认 `localhost/harness-cloud-dsh:latest`，Pi 默认 `localhost/harness-cloud-pi:latest`）：
> ```sh
> podman build -f images/Containerfile --build-context dsh_cloud=. -t localhost/harness-cloud-dsh:latest third_party/deepseek-harness
> podman build -f images/Containerfile.pi -t localhost/harness-cloud-pi:latest .
> ```

---

## 3. 场景一：Linux Rootless Podman（推荐，最强隔离）

### 3.1 开启宿主机按需 `podman.socket`

Podman 本地直接跑容器无需常驻守护进程，但容器内通过 `podman-remote` 编排兄弟容器需要启用 systemd **按需激活**的 `podman.socket`（平时零后台进程，有请求才临时拉起 `podman system service`，空闲自动退出）：

```sh
# 开启当前普通用户的 Rootless Podman socket
systemctl --user enable --now podman.socket

# 允许当前用户退出 SSH / 重启后仍保持 socket 有效（生产必选）
sudo loginctl enable-linger "$USER"

# 验证 socket 已就绪
ls -l "/run/user/$(id -u)/podman/podman.sock"
```

### 3.2 直接运行（`--network=host` + `--userns=keep-id`）

- `--network=host`：复用宿主机回环，`127.0.0.1:<随机端口>` 直连租户，**完整保留 `pasta` 租户零共享网桥隔离**，且内部 LLM Proxy 仅监听 `127.0.0.1:18091`。
- `--userns=keep-id`：让容器内 `harness-cloud`（`USER 1000:1000`）写出的 `/data`（`0700`/`0600`）文件属主与宿主机当前用户一致，与租户容器的 `--userns=keep-id:uid=1000,gid=1000` 权限无缝衔接。

```sh
mkdir -p "$HOME/.harness-cloud-data"

podman run -d --name harness-cloud --restart unless-stopped \
  --network=host \
  --userns=keep-id \
  --security-opt label=disable \
  --security-opt no-new-privileges:true \
  -v "/run/user/$(id -u)/podman/podman.sock:/run/podman/podman.sock" \
  -v "$HOME/.harness-cloud-data:/data" \
  -e HARNESS_CLOUD_HOST_DATA_DIR="$HOME/.harness-cloud-data" \
  -e HARNESS_CLOUD_PUBLIC_URL="http://127.0.0.1:8090" \
  -e HARNESS_CLOUD_IMAGE="localhost/harness-cloud-dsh:latest" \
  -e HARNESS_CLOUD_PI_IMAGE="localhost/harness-cloud-pi:latest" \
  localhost/harness-cloud:latest
```

也可使用 Compose：

```sh
cp deploy/.env.example deploy/.env
# 编辑 deploy/.env 中的 HARNESS_CLOUD_HOST_DATA_DIR、HOST_PODMAN_SOCK 与 HARNESS_CLOUD_TRUSTED_PROXIES
podman compose -f deploy/compose.yaml --profile podman-socket up -d
```

---

## 4. 场景二：Linux Docker / macOS Docker Desktop（共享容器网络）

在 Docker Compose 或 macOS Docker Desktop 下，`--network=host` 不易暴露宿主机端口，推荐通过 `HARNESS_CLOUD_CONTAINER_NETWORK` 让控制面与租户兄弟容器加入同一个自定义桥接网络：

- 控制面直接按容器名拨号 `http://dsh-cloud-<tenant>:3080`（跳过宿主机随机端口映射）；
- 租户通过 `HARNESS_CLOUD_LLM_PROXY_CONTAINER_HOST=<控制面容器名>` 访问控制面 `0.0.0.0:18091`（`18091` 仅在自定义网桥内可达，**不**向宿主机 `ports:` 发布）。

### 4.1 使用 Docker Compose（推荐）

```sh
cp deploy/.env.example deploy/.env
# 设置 HARNESS_CLOUD_HOST_DATA_DIR（macOS 必须位于 /Users/<你的用户名>/... 下）
docker compose -f deploy/compose.yaml --profile docker-socket up -d
```

### 4.2 手动 `docker run`

```sh
mkdir -p "$HOME/.harness-cloud-data"
docker network create harness-cloud-net 2>/dev/null || true

docker run -d --name harness-cloud --restart unless-stopped \
  --user 0:0 \
  --security-opt no-new-privileges:true \
  --network harness-cloud-net \
  -p 8090:8090 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v "$HOME/.harness-cloud-data:/data" \
  -e HARNESS_CLOUD_HOST_DATA_DIR="$HOME/.harness-cloud-data" \
  -e HARNESS_CLOUD_CONTAINER_NETWORK=harness-cloud-net \
  -e HARNESS_CLOUD_LLM_PROXY_LISTEN=0.0.0.0:18091 \
  -e HARNESS_CLOUD_LLM_PROXY_CONTAINER_HOST=harness-cloud \
  -e HARNESS_CLOUD_PUBLIC_URL="http://127.0.0.1:8090" \
  -e HARNESS_CLOUD_IMAGE="localhost/harness-cloud-dsh:latest" \
  -e HARNESS_CLOUD_PI_IMAGE="localhost/harness-cloud-pi:latest" \
  localhost/harness-cloud:latest
```

---

## 5. 场景三：macOS Podman Machine

在 macOS 上，`podman machine` 在 Linux 虚拟机内自动维护 `podman.sock`。容器内部挂载**虚拟机内的 socket 路径**即可（`podman machine ssh` 内一般为 `/run/user/501/podman/podman.sock` 或 `/run/podman/podman.sock`）：

```sh
mkdir -p "$HOME/.harness-cloud-data"
podman network create harness-cloud-net 2>/dev/null || true

# 查看 Podman Machine 虚拟机内 socket 路径（通常 rootless 为 /run/user/<uid>/podman/podman.sock，rootful 为 /run/podman/podman.sock）
VM_SOCK=$(podman machine ssh 'if [ -S "/run/user/$(id -u)/podman/podman.sock" ]; then echo "/run/user/$(id -u)/podman/podman.sock"; else echo "/run/podman/podman.sock"; fi')

podman run -d --name harness-cloud \
  --security-opt label=disable \
  --security-opt no-new-privileges:true \
  --network harness-cloud-net \
  -p 8090:8090 \
  -v "${VM_SOCK}:/run/podman/podman.sock" \
  -v "$HOME/.harness-cloud-data:/data" \
  -e HARNESS_CLOUD_HOST_DATA_DIR="$HOME/.harness-cloud-data" \
  -e HARNESS_CLOUD_CONTAINER_NETWORK=harness-cloud-net \
  -e HARNESS_CLOUD_LLM_PROXY_LISTEN=0.0.0.0:18091 \
  -e HARNESS_CLOUD_LLM_PROXY_CONTAINER_HOST=harness-cloud \
  -e HARNESS_CLOUD_PUBLIC_URL="http://127.0.0.1:8090" \
  -e HARNESS_CLOUD_IMAGE="localhost/harness-cloud-dsh:latest" \
  -e HARNESS_CLOUD_PI_IMAGE="localhost/harness-cloud-pi:latest" \
  localhost/harness-cloud:latest
```

> **macOS / SELinux 提示**：
> - `podman machine`（Fedora CoreOS）以及 Fedora/RHEL 宿主机默认开启 SELinux，挂载 `podman.sock` 时必须添加 `--security-opt label=disable`（否则容器内访问 socket 会报 `Permission denied`）。
> - `podman machine` 默认仅共享 `/Users` 下的宿主机路径，因此 `HARNESS_CLOUD_HOST_DATA_DIR` 请放在 `$HOME` 下（不要放在 `/tmp`）。

---

## 6. 智能入口探测逻辑与安全边界

### Entrypoint 自动探测顺序（[`images/cloud-entrypoint.sh`](../images/cloud-entrypoint.sh)）

未手动设置 `HARNESS_CLOUD_PODMAN_BIN` 与 `CONTAINER_HOST` 时，入口按以下顺序探测挂载的 socket：
1. `/run/user/$(id -u)/podman/podman.sock` → `podman-remote`
2. `/run/user/1000/podman/podman.sock` → `podman-remote`
3. `/run/podman/podman.sock` → `podman-remote`
4. `/var/run/docker.sock` → `docker`

### 安全边界须知

1. **Socket 权限半径**：挂载 `docker.sock` 相当于把宿主机 root 级容器编排能力交给控制面容器；挂载 **Linux Rootless `podman.sock`** 则将权限上限收窄至宿主机单个普通用户，生产环境强烈推荐优先选择 Rootless Podman。
2. **共享网桥 vs `pasta`**：启用 `HARNESS_CLOUD_CONTAINER_NETWORK` 后，同网桥内的租户容器默认处于同一虚拟二层网段（存在横向可见性）；Linux 生产环境优先使用 `--network=host` + Rootless `podman.sock` 以保留每租户独立 `pasta` 网络。
3. **LLM Proxy 监听安全**：镜像默认 `HARNESS_CLOUD_LLM_PROXY_LISTEN=127.0.0.1:18091` 且默认仅放行推理端点白名单（`HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS=false`）；在 `--network=host` 下绝不暴露至外部网卡；在共享网桥模式下需显式设为 `0.0.0.0:18091`，并切勿将该端口映射到宿主机。
4. **反向代理与限流**：前置 Nginx/Caddy/Traefik 时务必配置 `HARNESS_CLOUD_TRUSTED_PROXIES`（例如 `127.0.0.1/32`）以准确识别客户端 IP；未配置时自动忽略外部伪造的 `X-Forwarded-For`。
5. **租户降权保护**：当控制面容器以 `uid 0`（如 Docker socket 模式）运行时，`PodmanDriver` 会自动以 `--user 1000:1000` 启动租户容器并对新建租户/密钥目录执行 `chown 1000:1000`，绝不会以 `0:0` 运行租户进程。

---

## 7. 生产环境配置应用端口预览（独立通配子域 vs 纯 IP 路径回退）

应用端口预览完全复用控制面已有的单 IP 与容器 `:3080` 通道，**不需要**为容器分配额外 IP、划分新网段或开放额外 `-p` 端口段：

- **有域名环境（推荐：独立通配子域隔离）**：
  1. 在 DNS 服务商添加 **1 条静态泛解析** 指向现有控制面服务器的同一个 IP：`*.preview.example.com -> <服务器 IP>`；
  2. 在前置反代（Caddy / Nginx / Traefik）挂载单级通配 TLS 证书（`*.preview.example.com`），并将 `Host` 原样反代至 `harness-cloud`（`proxy_set_header Host $host;`），同时放行 WebSocket 升级头（`Upgrade` / `Connection`）；
  3. 通过环境变量 `HARNESS_CLOUD_PREVIEW_BASE_DOMAIN=preview.example.com` 或直接在 `/admin#config` 热配置 `previewBaseDomain`。
- **无域名 / 纯 IP / 内网环境（默认开箱即用：同域路径回退）**：
  - `HARNESS_CLOUD_PREVIEW_PATH_FALLBACK_ENABLED` 默认即为 `true`：未配置泛域名时无需任何额外 DNS 或证书，直接通过 `/u/<tenant>/p/<port>/`（DSH）或 `/u/<tenant>/p/pi/<port>/`（Pi）开箱访问应用端口；若生产已启用泛域名并希望强制仅允许独立子域，可在 `/admin#config` 热关闭此项。
- **镜像更新提示**：升级到包含应用端口预览的版本后，请重建 DSH（`images/Containerfile`）与 Pi（`images/Containerfile.pi`）租户镜像，以启用容器内 `:3080` 端口探测与 HTTP/WS 代理能力。

