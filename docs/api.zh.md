# HTTP 路由与 API 参考

所有 `/cloud-api/v1/*` JSON 接口在出错时统一返回标准错误体：

```json
{"code": "<ERROR_CODE>", "error": "<message>"}
```

## 网关与登录

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/healthz` | 存活探针，返回 `200 ok` |
| `GET` | `/` | 按当前工作区偏好路由至 DSH / Pi Web / Pi Roam，未登录重定向至 `/auth/login` |
| `GET` / `POST` | `/auth/login` | 用户名 + 密码登录页及接口（Argon2id 校验 + SQLite 有状态会话 Cookie + 按 IP/账号限流） |
| `GET` / `POST` | `/auth/register` | 开放自助注册页及接口（受 `allowSelfRegistration` 动态配置控制） |
| `GET` / `POST` | `/auth/logout` | 退出确认页（`GET`）与带 CSRF 防护的会话吊销接口（`POST`） |
| `GET` | `/account` | 个人账户自服务页面（个人资料、修改密码、活跃登录设备管理、工作区状态） |
| `GET` | `/w/{dsh\|pi-web\|pi-roam}` | 一键切换工作区引擎（`/w/pi-roam` 自动触发 Owner SSO） |
| `GET` / `POST` | `/r/<tenant>/*` | 按需开启的 Pi Roam 邀请协作入口（首次 `GET` 展示显式 `POST` 确认页，确认后再切换 `dsh_cloud_roam_target`） |
| `ANY` | `/u/<tenant>` | `302` 重定向至 `/u/<tenant>/` |
| `ANY` | `/u/<tenant>/*` | 经鉴权的租户 HTTP 与 WebSocket 反向代理 |

## 租户自助 Portal API

需携带 `dsh_cloud_session` Cookie 或 `Authorization: Bearer <jwt>`。

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/cloud-api/v1/me/status` | 查询租户实例状态、驱动、运行时长、空闲休眠倒计时、活跃任务细分、Token/磁盘配额与 `allowUserLogs` 状态（`?agent=dsh\|pi`） |
| `GET` | `/cloud-api/v1/me/disk-usage` | 按需统计当前租户持久化数据卷磁盘占用与文件数（不暴露宿主机路径） |
| `GET` | `/cloud-api/v1/me/logs` | 读取经服务端脱敏后的本人实例最近运行日志（`?agent=dsh\|pi&tail=200`，受 `allowUserLogs` 热开关控制） |
| `POST` | `/cloud-api/v1/me/start` | 拉起当前租户实例（`?agent=dsh\|pi`） |
| `POST` | `/cloud-api/v1/me/stop` | 优雅停止实例（存在活跃任务时返回 `409`，传 `?force=1` 可强制停止） |
| `POST` | `/cloud-api/v1/me/restart` | 重启实例（支持 `?force=1`） |
| `GET` | `/cloud-api/v1/me/dsh-home/export` | 静默停机（支持 `?force=1`）并流式导出与桌面端兼容的 `.dsh` `.tar.gz` 归档（同时支持 `/pi-home/export`） |
| `POST` | `/cloud-api/v1/me/dsh-home/import` | 静默停机（支持 `?force=1`）、校验磁盘配额（超限返回 `DISK_QUOTA_EXCEEDED`）并原子替换 `.dsh`（同时支持 `/pi-home/import`） |

## 管理控制台、实例与 LLM 管理 API

需携带 `dsh_cloud_admin_session` Cookie（通过 `/admin/login` 获取，由 SQLite `admin_sessions` 持久化管理）或 `Authorization: Bearer <HARNESS_CLOUD_ADMIN_TOKEN>`。

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/admin` | 内置管理控制台（实例管理 / 用户管理 / 动态配置 / 统一 LLM / 节点概览，支持深色/浅色切换） |
| `GET` / `POST` | `/admin/login` | 管理员登录页（支持表单或 JSON `{username, password}`，带限流保护） |
| `GET` / `POST` | `/admin/logout` | 退出确认页（`GET`）与带 CSRF 防护的管理员会话吊销接口（`POST`） |
| `GET` | `/cloud-api/v1/admin/instances` | 列出所有租户/实例、聚合统计指标与运行中实例实时 Guest 活跃度 |
| `POST` | `/cloud-api/v1/admin/instances` | 预创建租户（`{tenantId, agentType?, llmTokenQuota?, diskQuotaBytes?, startNow?}`） |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>` | 获取单个租户实时运行状态、元数据、配额与 Guest 活跃细分（`?agent=dsh\|pi`） |
| `DELETE` | `/cloud-api/v1/admin/instances/<tenant>` | 停止/静默并删除租户控制面记录（支持 `force`、`deleteVolume` 与删卷二次确认 `confirmTenantId`） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/start` | 启动已存在的租户实例（`?agent=dsh\|pi`） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/stop` | 优雅停止实例（存在活跃任务返回 `409`，传 `?force=1` 强制停止） |
| `POST` | `/cloud-api/v1/admin/instances/<tenant>/restart` | 重启租户实例（支持 `?force=1`） |
| `PATCH` | `/cloud-api/v1/admin/instances/<tenant>/quotas` | 更新单租户 `llmTokenQuota` / `diskQuotaBytes` 或重置 `llmTokensUsed`（`?agent=dsh\|pi`） |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/disk-usage` | 按需统计租户持久化数据卷磁盘占用与文件数量 |
| `GET` | `/cloud-api/v1/admin/instances/<tenant>/logs` | 读取实例最近日志（`?agent=dsh\|pi&tail=200`，最大 `2000`；`podman` / `local` 驱动支持） |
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
