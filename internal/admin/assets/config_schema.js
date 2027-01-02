import { GIB, MIB, formatBytesHuman, parseGoDurationToSeconds } from './format.js';
export const CONFIG_GROUPS = ['lifecycle', 'quotas', 'network', 'auth'];
// Dynamic configuration field catalog (all 33 hot-reloadable fields)
export const CONFIG_FIELDS = [
    // Group 1: Lifecycle
    {
        key: 'idleTimeout',
        group: 'lifecycle',
        essential: true,
        type: 'duration',
        label: '空闲回收时长',
        env: 'HARNESS_CLOUD_IDLE_TIMEOUT',
        effect: 'immediate',
        desc: '无流量且无活跃任务达到该时长后自动休眠',
        minSeconds: 1,
    },
    {
        key: 'idleCheckInterval',
        group: 'lifecycle',
        type: 'duration',
        label: '空闲检测间隔',
        env: 'HARNESS_CLOUD_IDLE_CHECK_INTERVAL',
        effect: 'immediate',
        desc: '后台巡检空闲实例的轮询周期',
        minSeconds: 1,
    },
    {
        key: 'scheduleWakeLead',
        group: 'lifecycle',
        type: 'duration',
        label: '定时提前唤醒',
        env: 'HARNESS_CLOUD_SCHEDULE_WAKE_LEAD',
        effect: 'immediate',
        desc: '定时任务到期前提前拉起休眠实例的时间',
        minSeconds: 1,
    },
    {
        key: 'scheduleMinAwake',
        group: 'lifecycle',
        type: 'duration',
        label: '定时最短保活',
        env: 'HARNESS_CLOUD_SCHEDULE_MIN_AWAKE',
        effect: 'immediate',
        desc: '定时唤醒后至少保持运行的时长',
        minSeconds: 1,
    },
    {
        key: 'bootTimeout',
        group: 'lifecycle',
        type: 'duration',
        label: '冷启动超时',
        env: 'HARNESS_CLOUD_BOOT_TIMEOUT',
        effect: 'nextboot',
        desc: '等待实例启动并就绪的最长时长',
        minSeconds: 1,
    },
    {
        key: 'wakeHoldTimeout',
        group: 'lifecycle',
        type: 'duration',
        label: '请求等待冷启动超时',
        env: 'HARNESS_CLOUD_WAKE_HOLD_TIMEOUT',
        effect: 'immediate',
        desc: 'API 请求等待休眠实例唤醒的最长时长',
        minSeconds: 1,
    },
    {
        key: 'stopGracePeriod',
        group: 'lifecycle',
        type: 'duration',
        label: '优雅停机宽限期',
        env: 'HARNESS_CLOUD_STOP_GRACE',
        effect: 'nextboot',
        desc: 'SIGTERM 后等待优雅退出的宽限时间',
        minSeconds: 1,
    },
    {
        key: 'superAgentWebhookMinAwake',
        group: 'lifecycle',
        type: 'duration',
        label: 'SuperAgent Webhook 保活时长',
        env: 'HARNESS_CLOUD_SUPERAGENT_WEBHOOK_MIN_AWAKE',
        effect: 'immediate',
        desc: 'Webhook 唤醒 SuperAgent 实例后的最短保活窗口（默认 5m）',
        minSeconds: 10,
    },
    // Group 2: Quotas
    {
        key: 'defaultCpuMilli',
        group: 'quotas',
        essential: true,
        type: 'cpu',
        label: '默认 CPU 配额',
        env: 'HARNESS_CLOUD_CPU_MILLI',
        effect: 'nextboot',
        desc: '每个租户容器分配的 vCPU 核数',
    },
    {
        key: 'defaultMemoryBytes',
        group: 'quotas',
        essential: true,
        type: 'bytes',
        label: '默认内存上限',
        env: 'HARNESS_CLOUD_MEMORY_BYTES',
        effect: 'nextboot',
        desc: '每个租户容器的内存硬限制（最低 64 MiB）',
        minBytes: 64 * MIB,
        defaultUnit: 'GiB',
    },
    {
        key: 'nodeMaxOldSpacePercent',
        group: 'quotas',
        type: 'percent',
        label: 'Node 堆内存占比',
        env: 'HARNESS_CLOUD_NODE_MAX_OLD_SPACE_PERCENT',
        effect: 'nextboot',
        desc: '按默认内存上限计算的 dsh web --max-old-space-size 占比（10–90%，默认 50%，0 为交由 Node 自动）',
    },
    {
        key: 'defaultDiskQuotaBytes',
        group: 'quotas',
        essential: true,
        type: 'bytes',
        label: '默认磁盘配额',
        env: 'HARNESS_CLOUD_DISK_QUOTA_BYTES',
        effect: 'newtenant',
        desc: '新租户初始磁盘配额（归档导入硬拦截，容器运行期软监控提示；0 表示不限制）',
        minBytes: 0,
        defaultUnit: 'GiB',
    },
    {
        key: 'defaultLlmTokenQuota',
        group: 'quotas',
        essential: true,
        type: 'tokens',
        label: '默认 LLM Token 配额',
        env: 'HARNESS_CLOUD_LLM_TOKEN_QUOTA',
        effect: 'newtenant',
        desc: '新租户的累计 Token 上限（0 表示不限制）',
    },
    {
        key: 'maxRunningInstances',
        group: 'quotas',
        essential: true,
        type: 'count',
        label: '最大活跃并发实例数',
        env: 'HARNESS_CLOUD_MAX_RUNNING_INSTANCES',
        effect: 'immediate',
        desc: '全局同时运行/启动中租户实例上限（0 表示不限制；内存受限节点建议设上限防 OOM）',
    },
    {
        key: 'maxImportArchiveBytes',
        group: 'quotas',
        type: 'bytes',
        label: '归档导入上限',
        env: 'HARNESS_CLOUD_MAX_IMPORT_BYTES',
        effect: 'immediate',
        desc: '单次上传 $DSH_HOME 归档的最大体积',
        minBytes: 1 * MIB,
        defaultUnit: 'MiB',
    },
    {
        key: 'maxWorkspaceUploadBytes',
        group: 'quotas',
        type: 'bytes',
        label: '工作区单文件上传上限',
        env: 'HARNESS_CLOUD_MAX_WORKSPACE_UPLOAD_BYTES',
        effect: 'immediate',
        desc: '在线文件管理器单文件上传体积上限（1 MiB–2 GiB，同时受租户磁盘配额约束）',
        minBytes: 1 * MIB,
        defaultUnit: 'MiB',
    },
    {
        key: 'superAgentCpuMilli',
        group: 'quotas',
        type: 'cpu',
        label: 'SuperAgent CPU 覆盖配额',
        env: 'HARNESS_CLOUD_SUPERAGENT_CPU_MILLI',
        effect: 'nextboot',
        desc: 'SuperAgent 容器专用 CPU 核数（0 表示继承默认 CPU 配额；适合并发 worktree 编译）',
    },
    {
        key: 'superAgentMemoryBytes',
        group: 'quotas',
        type: 'bytes',
        label: 'SuperAgent 内存上限覆盖',
        env: 'HARNESS_CLOUD_SUPERAGENT_MEMORY_BYTES',
        effect: 'nextboot',
        desc: 'SuperAgent 容器专用内存上限（0 表示继承默认内存上限，非零最低 64 MiB）',
        minBytes: 0,
        defaultUnit: 'GiB',
    },
    {
        key: 'superAgentMaxKeepAlive',
        group: 'quotas',
        type: 'count',
        label: 'SuperAgent 常驻实例上限',
        env: 'HARNESS_CLOUD_SUPERAGENT_MAX_KEEP_ALIVE',
        effect: 'immediate',
        desc: '全节点允许开启 Keep-Alive 免休眠的 SuperAgent 实例总数上限（0 表示不限制）',
    },
    // Group 3: Network & Runtime
    {
        key: 'previewBaseDomain',
        group: 'network',
        essential: true,
        type: 'text_optional',
        label: '应用预览泛域名',
        env: 'HARNESS_CLOUD_PREVIEW_BASE_DOMAIN',
        effect: 'immediate',
        desc: '独立应用预览子域根域名（如 preview.example.com，配 *.preview.example.com 泛解析与通配证书；本地 localhost 访问自动启用 *.localhost）',
        placeholder: '留空（生产建议填 preview.example.com）',
    },
    {
        key: 'previewPathFallbackEnabled',
        group: 'network',
        type: 'bool',
        label: '允许同域路径预览回退',
        env: 'HARNESS_CLOUD_PREVIEW_PATH_FALLBACK_ENABLED',
        effect: 'immediate',
        desc: '未配置泛域名时自动通过 /u/<tenant>/p/[pi/]<port>/ 开箱预览（默认开启；配泛域名或本地 localhost 时优先走子域；如需严格跨源隔离可关闭）',
    },
    {
        key: 'previewSharingEnabled',
        group: 'network',
        type: 'bool',
        label: '允许应用预览对外分享',
        env: 'HARNESS_CLOUD_PREVIEW_SHARING_ENABLED',
        effect: 'immediate',
        desc: '允许成员为指定预览端口生成 1h/24h/7d 可撤销临时分享链接（默认关闭；访客访问休眠实例不会触发唤醒）',
    },
    {
        key: 'outboundHttpProxy',
        group: 'network',
        essential: true,
        type: 'url_optional',
        label: '容器出口代理',
        env: 'HARNESS_CLOUD_OUTBOUND_HTTP_PROXY',
        effect: 'nextboot',
        desc: '容器内 HTTP/HTTPS 代理地址，留空直连',
        placeholder: '直连（可选 http://proxy:3128）',
    },
    {
        key: 'containerImage',
        group: 'network',
        type: 'text_required',
        label: 'Podman Guest 镜像',
        env: 'HARNESS_CLOUD_IMAGE',
        effect: 'nextboot',
        desc: 'Podman 驱动拉起 DSH 实例使用的 OCI 镜像',
        placeholder: 'localhost/harness-cloud-dsh:latest',
    },
    {
        key: 'piEnabled',
        group: 'network',
        essential: true,
        type: 'bool',
        label: '启用 Pi Agent 工作区',
        env: 'HARNESS_CLOUD_PI_ENABLED',
        effect: 'immediate',
        desc: '在 Podman/Docker 驱动下开放 Pi Web 与 Pi Roam 工作区入口与容器编排',
    },
    {
        key: 'piRoamSharingEnabled',
        group: 'network',
        type: 'bool',
        label: '允许 Pi Roam 邀请协作',
        env: 'HARNESS_CLOUD_PI_ROAM_SHARING_ENABLED',
        effect: 'immediate',
        desc: '允许租户通过单域名 /r/<tenant>/_pi-roam/invite/... 邀请外部匿名访客或平台用户协作访问 Pi Roam（默认关闭）',
    },
    {
        key: 'piContainerImage',
        group: 'network',
        type: 'text_required',
        label: 'Pi Agent 容器镜像',
        env: 'HARNESS_CLOUD_PI_IMAGE',
        effect: 'nextboot',
        desc: 'Podman 驱动拉起 Pi Agent（预装 pi-web 与 Pi Roam）使用的 OCI 镜像',
        placeholder: 'localhost/harness-cloud-pi:latest',
    },
    {
        key: 'superAgentEnabled',
        group: 'network',
        type: 'bool',
        label: '启用 SuperAgent 工作区',
        env: 'HARNESS_CLOUD_SUPERAGENT_ENABLED',
        effect: 'immediate',
        desc: '在 Podman/Docker 或 Local 驱动下开放 DeepSeek Super-agent（/s/<tenant>/）与 Webhook 唤醒能力',
    },
    {
        key: 'superAgentContainerImage',
        group: 'network',
        type: 'text_required',
        label: 'SuperAgent 容器镜像',
        env: 'HARNESS_CLOUD_SUPERAGENT_IMAGE',
        effect: 'nextboot',
        desc: 'Podman 驱动拉起 dsh --profile superagent 使用的衍生 OCI 镜像（含 gh 与 dsh-superagent 插件）',
        placeholder: 'localhost/harness-cloud-superagent:latest',
    },
    {
        key: 'cubeSandboxTemplateId',
        group: 'network',
        type: 'text_optional',
        label: 'CubeSandbox 模板 ID',
        env: 'HARNESS_CLOUD_CUBE_TEMPLATE_ID',
        effect: 'newtenant',
        desc: 'CubeSandbox 驱动创建新租户 MicroVM 使用的模板 ID',
        placeholder: 'tpl-xxxxxxxxxxxxxxxxxxxxxxxx',
    },
    {
        key: 'llmProxyContainerHost',
        group: 'network',
        type: 'hostname',
        label: 'LLM 代理主机名',
        env: 'HARNESS_CLOUD_LLM_PROXY_CONTAINER_HOST',
        effect: 'nextboot',
        desc: '容器访问宿主机 LLM 代理的主机名',
        placeholder: 'host.containers.internal',
    },
    {
        key: 'llmProxyAllowAllPaths',
        group: 'network',
        type: 'bool',
        label: 'LLM 代理允许全路径透传',
        env: 'HARNESS_CLOUD_LLM_PROXY_ALLOW_ALL_PATHS',
        effect: 'immediate',
        desc: '默认仅放行标准推理接口（/chat/completions、/messages 等）；开启后放行上游任意路径（谨慎开启）',
    },
    // Group 4: Auth & Fallback LLM
    {
        key: 'allowSelfRegistration',
        group: 'auth',
        essential: true,
        type: 'bool',
        label: '开放自助注册',
        env: 'HARNESS_CLOUD_ALLOW_SELF_REGISTRATION',
        effect: 'immediate',
        desc: '允许新用户通过 /auth/register 自助注册账号并立即登录',
    },
    {
        key: 'defaultWorkspace',
        group: 'auth',
        type: 'select',
        label: '新用户默认工作区',
        env: 'HARNESS_CLOUD_DEFAULT_WORKSPACE',
        effect: 'newtenant',
        desc: '新注册用户默认进入的工作区类型（启用 Pi Agent 时可选 Pi Web 或 Pi Roam）',
        options: [
            { value: 'dsh', label: 'DeepSeek Harness (dsh)' },
            { value: 'pi-web', label: 'Pi Agent · Pi Web (pi-web)' },
            { value: 'pi-roam', label: 'Pi Agent · Pi Roam (pi-roam)' },
            { value: 'superagent', label: 'DeepSeek Super-agent (superagent)' },
        ],
    },
    {
        key: 'workspaceShellEnabled',
        group: 'auth',
        essential: true,
        type: 'bool',
        label: '工作区云控浮层',
        env: 'HARNESS_CLOUD_WORKSPACE_SHELL_ENABLED',
        effect: 'immediate',
        desc: '在工作区页面无侵入注入悬浮云控胶囊、休眠一键唤醒与工作区切换抽屉',
    },
    {
        key: 'allowUserLogs',
        group: 'auth',
        essential: true,
        type: 'bool',
        label: '允许用户查看运行日志',
        env: 'HARNESS_CLOUD_ALLOW_USER_LOGS',
        effect: 'immediate',
        desc: '允许普通用户在个人工作台与悬浮抽屉中自助查看经脱敏处理的本人实例日志',
    },
    {
        key: 'sessionTtl',
        group: 'auth',
        essential: true,
        type: 'duration',
        label: '普通会话时长',
        env: 'HARNESS_CLOUD_SESSION_TTL',
        effect: 'immediate',
        desc: '标准登录会话的有效期（过半自动滑动续期）',
        minSeconds: 300,
    },
    {
        key: 'rememberSessionTtl',
        group: 'auth',
        type: 'duration',
        label: '记住我会话时长',
        env: 'HARNESS_CLOUD_REMEMBER_SESSION_TTL',
        effect: 'immediate',
        desc: '勾选「记住我」后的长期会话有效期（需不小于普通会话时长）',
        minSeconds: 300,
    },
    {
        key: 'oidcIssuer',
        group: 'auth',
        type: 'text_optional',
        label: 'OIDC Issuer',
        env: 'HARNESS_CLOUD_OIDC_ISSUER',
        effect: 'immediate',
        desc: 'RS256 OIDC JWT 期望的 iss 声明',
        placeholder: 'https://accounts.example.com',
    },
    {
        key: 'oidcJwksUrl',
        group: 'auth',
        type: 'url_optional',
        label: 'OIDC JWKS URL',
        env: 'HARNESS_CLOUD_OIDC_JWKS_URL',
        effect: 'immediate',
        desc: '验签 OIDC JWT 的公钥地址，变更清空缓存',
        placeholder: 'https://accounts.example.com/.well-known/jwks.json',
    },
    {
        key: 'oidcAudience',
        group: 'auth',
        type: 'text_optional',
        label: 'OIDC Audience',
        env: 'HARNESS_CLOUD_OIDC_AUDIENCE',
        effect: 'immediate',
        desc: '可选校验 OIDC JWT 的 aud 声明（留空不校验）',
        placeholder: 'harness-cloud',
    },
    {
        key: 'upstreamLlmBaseUrl',
        group: 'auth',
        type: 'url_required',
        label: '单上游回退地址',
        env: 'HARNESS_CLOUD_UPSTREAM_LLM_URL',
        effect: 'immediate',
        desc: '未配置统一 LLM 目录时的默认上游地址',
        placeholder: 'https://api.deepseek.com',
    },
    {
        key: 'masterDeepSeekApiKey',
        group: 'auth',
        type: 'secret',
        label: '单上游回退 API Key',
        env: 'DEEPSEEK_API_KEY',
        effect: 'immediate',
        desc: '仅存宿主机，用于单上游回退路径',
    },
];
export const FIELD_BY_KEY = Object.fromEntries(CONFIG_FIELDS.map((f) => [f.key, f]));
export const EFFECT_META = {
    immediate: { text: '立即生效', dot: 'e-immediate' },
    nextboot: { text: '下次启动生效', dot: 'e-nextboot' },
    newtenant: { text: '新租户生效', dot: 'e-newtenant' },
};
export function formatDefaultValue(field, defaults) {
    if (field.type === 'secret') {
        return defaults.hasMasterDeepSeekApiKey
            ? `已配置 (${defaults.masterDeepSeekApiKeyPreview ?? ''})`
            : '未设置';
    }
    const v = defaults[field.key];
    if (field.type === 'duration')
        return String(v);
    if (field.type === 'cpu') {
        if (field.key === 'superAgentCpuMilli' && Number(v) === 0)
            return '0（继承默认）';
        return `${(Number(v) / 1000).toFixed(2).replace(/\.?0+$/, '')} vCPU (${v} mCPU)`;
    }
    if (field.type === 'bytes') {
        if (field.key === 'superAgentMemoryBytes' && Number(v) === 0)
            return '0（继承默认）';
        return formatBytesHuman(v);
    }
    if (field.type === 'percent')
        return Number(v) === 0 ? '0%（自动）' : `${Number(v)}%`;
    if (field.type === 'tokens')
        return Number(v) === 0 ? '0（不限制）' : `${Number(v).toLocaleString('en-US')} tokens`;
    if (field.type === 'count')
        return Number(v) === 0 ? '0（不限制）' : `${Number(v).toLocaleString('en-US')} 实例`;
    if (field.type === 'bool')
        return v ? '开启' : '关闭';
    if (field.type === 'select' && field.options) {
        const matched = field.options.find((o) => o.value === String(v));
        if (matched)
            return matched.label;
    }
    return v ? String(v) : '（空）';
}
export function validateFieldValue(field, val) {
    if (field.type === 'duration') {
        const sec = parseGoDurationToSeconds(val);
        if (sec === null || sec < (field.minSeconds ?? 1)) {
            return `请输入大于等于 ${field.minSeconds ?? 1} 秒的有效时长`;
        }
    }
    else if (field.type === 'cpu') {
        const n = Number(val);
        const allowZero = field.key === 'superAgentCpuMilli';
        if (!Number.isInteger(n) || (allowZero && n === 0 ? false : n < 100 || n > 256000)) {
            return allowZero ? 'CPU 覆盖值需为 0（继承默认）或 0.1 – 256 vCPU' : 'CPU 配额需在 0.1 – 256 vCPU 之间';
        }
    }
    else if (field.type === 'bytes') {
        const b = Number(val);
        if (field.key === 'superAgentMemoryBytes') {
            if (!Number.isFinite(b) || (b !== 0 && b < 64 * MIB)) {
                return '需为 0（继承默认）或不小于 64 MiB';
            }
        }
        else if (!Number.isFinite(b) || b < (field.minBytes ?? 0)) {
            return `最小允许值为 ${formatBytesHuman(field.minBytes ?? 0)}`;
        }
    }
    else if (field.type === 'percent') {
        const p = Number(val);
        if (!Number.isInteger(p) || (p !== 0 && (p < 10 || p > 90))) {
            return '请输入 0（自动）或 10–90 之间的整数百分比';
        }
    }
    else if (field.type === 'tokens') {
        const t = Number(val);
        if (!Number.isInteger(t) || t < 0) {
            return 'Token 配额必须为非负整数（0 表示不限制）';
        }
    }
    else if (field.type === 'count') {
        const c = Number(val);
        if (!Number.isInteger(c) || c < 0 || c > 10000) {
            return '请输入 0（不限制）到 10000 之间的整数';
        }
    }
    else if (field.type === 'select') {
        const s = String(val ?? '').trim();
        if (field.options && !field.options.some((o) => o.value === s)) {
            return '请选择有效的选项';
        }
    }
    else if (field.type === 'url_required') {
        try {
            const u = new URL(String(val ?? '').trim());
            if (u.protocol !== 'http:' && u.protocol !== 'https:')
                return '必须以 http:// 或 https:// 开头';
        }
        catch {
            return '请输入有效的 http:// 或 https:// URL';
        }
    }
    else if (field.type === 'url_optional') {
        const trimmed = String(val ?? '').trim();
        if (trimmed) {
            try {
                const uo = new URL(trimmed);
                const allowed = field.key === 'outboundHttpProxy' ? ['http:', 'https:', 'socks5:', 'socks5h:'] : ['http:', 'https:'];
                if (!allowed.includes(uo.protocol))
                    return `协议不受支持，请使用 ${allowed.join(' / ')}`;
            }
            catch {
                return '请输入合法 URL 或留空';
            }
        }
    }
    else if (field.type === 'text_required') {
        const s = String(val ?? '').trim();
        if (!s || /\s/.test(s))
            return '不能为空且不能包含空格';
    }
    else if (field.type === 'hostname') {
        const h = String(val ?? '').trim();
        if (!h || /[\s/:]/.test(h))
            return '请输入合法主机名（不含协议和端口）';
    }
    return '';
}
export function createConfigDraft(data) {
    const draftValues = {};
    CONFIG_FIELDS.forEach((f) => {
        if (f.key === 'masterDeepSeekApiKey')
            return;
        draftValues[f.key] = data.dynamic[f.key];
    });
    return {
        draftValues,
        pendingResets: {},
        secretAction: 'keep',
        secretDraft: '',
    };
}
export function isFieldDirty(key, configData, draft) {
    if (!configData)
        return false;
    if (key === 'masterDeepSeekApiKey') {
        return draft.secretAction !== 'keep';
    }
    if (draft.pendingResets[key]) {
        return Boolean(configData.overriddenFields[key]);
    }
    return draft.draftValues[key] !== configData.dynamic[key];
}
export function getDirtyKeys(configData, draft) {
    return CONFIG_FIELDS.map((f) => f.key).filter((key) => isFieldDirty(key, configData, draft));
}
export function validateDirtyFields(dirtyKeys, draft) {
    const errors = {};
    let firstInvalidKey = null;
    for (const key of dirtyKeys) {
        const field = FIELD_BY_KEY[key];
        if (!field || field.type === 'secret' || field.type === 'bool' || draft.pendingResets[key])
            continue;
        const msg = validateFieldValue(field, draft.draftValues[key]);
        errors[key] = msg;
        if (msg && !firstInvalidKey)
            firstInvalidKey = key;
    }
    return { errors, firstInvalidKey };
}
export function buildConfigUpdatePayload(dirtyKeys, draft) {
    const overrides = {};
    dirtyKeys.forEach((key) => {
        if (key === 'masterDeepSeekApiKey')
            return;
        overrides[key] = draft.pendingResets[key] ? null : (draft.draftValues[key] ?? null);
    });
    const payload = { overrides };
    if (draft.secretAction !== 'keep') {
        payload.masterDeepSeekApiKeyAction = draft.secretAction;
        if (draft.secretAction === 'set') {
            payload.masterDeepSeekApiKey = draft.secretDraft.trim();
        }
    }
    return payload;
}
export function parseCpuVcpuToMilli(vcpu) {
    if (typeof vcpu === 'string' && vcpu.trim() === '')
        return -1;
    const n = Number(vcpu);
    if (!Number.isFinite(n))
        return -1;
    return Math.round(n * 1000);
}
export function parseBytesInput(num, unit) {
    if (typeof num === 'string' && num.trim() === '')
        return -1;
    const mult = unit === 'GiB' ? GIB : MIB;
    const bytes = Math.round(Number(num) * mult);
    return Number.isFinite(bytes) ? bytes : -1;
}
export function formatSecretStatusText(dynamic, secretAction) {
    if (secretAction === 'set')
        return '待写入新密钥';
    if (secretAction === 'clear')
        return '待清空密钥';
    if (secretAction === 'reset')
        return '待恢复启动默认';
    return dynamic.hasMasterDeepSeekApiKey
        ? `已设 ${dynamic.masterDeepSeekApiKeyPreview ?? ''}`
        : '未配置';
}
export function matchesConfigSearch(field, query) {
    const q = query.trim().toLowerCase();
    if (!q)
        return true;
    return (field.label.toLowerCase().includes(q) ||
        field.key.toLowerCase().includes(q) ||
        field.env.toLowerCase().includes(q) ||
        field.desc.toLowerCase().includes(q));
}
export function isConfigGroupVisible(group, activeCategory, query) {
    if (query.trim() || activeCategory === 'all')
        return true;
    if (activeCategory === 'resources')
        return group === 'quotas' || group === 'network';
    return activeCategory === group;
}
export function isDriverIgnoredField(key, driver) {
    return (((key === 'containerImage' ||
        key === 'piContainerImage' ||
        key === 'piEnabled' ||
        key === 'piRoamSharingEnabled' ||
        key === 'superAgentContainerImage' ||
        key === 'superAgentCpuMilli' ||
        key === 'superAgentMemoryBytes') &&
        driver !== 'podman') ||
        (key === 'superAgentEnabled' && driver !== 'podman' && driver !== 'local') ||
        (key === 'cubeSandboxTemplateId' && driver !== 'cubesandbox') ||
        ((key === 'defaultCpuMilli' ||
            key === 'defaultMemoryBytes' ||
            key === 'outboundHttpProxy') &&
            driver === 'local'));
}
