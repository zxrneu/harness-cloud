import { initInstancesModule } from './instances.js';
import { initUsersModule } from './users.js';
const THEME_KEY = 'dsh-admin-color-scheme';
const LEVELS = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'];
const MIB = 1024 * 1024;
const GIB = 1024 * 1024 * 1024;
// Dynamic configuration field catalog (all 23 hot-reloadable fields)
const CONFIG_FIELDS = [
    // Group 1: Lifecycle
    {
        key: 'idleTimeout',
        group: 'lifecycle',
        essential: true,
        type: 'duration',
        label: '空闲回收时长',
        env: 'DSH_CLOUD_IDLE_TIMEOUT',
        effect: 'immediate',
        desc: '无流量且无活跃任务达到该时长后自动休眠',
        minSeconds: 1,
    },
    {
        key: 'idleCheckInterval',
        group: 'lifecycle',
        type: 'duration',
        label: '空闲检测间隔',
        env: 'DSH_CLOUD_IDLE_CHECK_INTERVAL',
        effect: 'immediate',
        desc: '后台巡检空闲实例的轮询周期',
        minSeconds: 1,
    },
    {
        key: 'scheduleWakeLead',
        group: 'lifecycle',
        type: 'duration',
        label: '定时提前唤醒',
        env: 'DSH_CLOUD_SCHEDULE_WAKE_LEAD',
        effect: 'immediate',
        desc: '定时任务到期前提前拉起休眠实例的时间',
        minSeconds: 1,
    },
    {
        key: 'scheduleMinAwake',
        group: 'lifecycle',
        type: 'duration',
        label: '定时最短保活',
        env: 'DSH_CLOUD_SCHEDULE_MIN_AWAKE',
        effect: 'immediate',
        desc: '定时唤醒后至少保持运行的时长',
        minSeconds: 1,
    },
    {
        key: 'bootTimeout',
        group: 'lifecycle',
        type: 'duration',
        label: '冷启动超时',
        env: 'DSH_CLOUD_BOOT_TIMEOUT',
        effect: 'nextboot',
        desc: '等待实例启动并就绪的最长时长',
        minSeconds: 1,
    },
    {
        key: 'wakeHoldTimeout',
        group: 'lifecycle',
        type: 'duration',
        label: '请求等待冷启动超时',
        env: 'DSH_CLOUD_WAKE_HOLD_TIMEOUT',
        effect: 'immediate',
        desc: 'API 请求等待休眠实例唤醒的最长时长',
        minSeconds: 1,
    },
    {
        key: 'stopGracePeriod',
        group: 'lifecycle',
        type: 'duration',
        label: '优雅停机宽限期',
        env: 'DSH_CLOUD_STOP_GRACE',
        effect: 'nextboot',
        desc: 'SIGTERM 后等待优雅退出的宽限时间',
        minSeconds: 1,
    },
    // Group 2: Quotas
    {
        key: 'defaultCpuMilli',
        group: 'quotas',
        essential: true,
        type: 'cpu',
        label: '默认 CPU 配额',
        env: 'DSH_CLOUD_CPU_MILLI',
        effect: 'nextboot',
        desc: '每个租户容器分配的 vCPU 核数',
    },
    {
        key: 'defaultMemoryBytes',
        group: 'quotas',
        essential: true,
        type: 'bytes',
        label: '默认内存上限',
        env: 'DSH_CLOUD_MEMORY_BYTES',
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
        env: 'DSH_CLOUD_NODE_MAX_OLD_SPACE_PERCENT',
        effect: 'nextboot',
        desc: '按默认内存上限计算的 dsh web --max-old-space-size 占比（10–90%，默认 50%，0 为交由 Node 自动）',
    },
    {
        key: 'defaultDiskQuotaBytes',
        group: 'quotas',
        essential: true,
        type: 'bytes',
        label: '默认磁盘配额',
        env: 'DSH_CLOUD_DISK_QUOTA_BYTES',
        effect: 'newtenant',
        desc: '新租户的初始磁盘配额（0 表示不限制）',
        minBytes: 0,
        defaultUnit: 'GiB',
    },
    {
        key: 'defaultLlmTokenQuota',
        group: 'quotas',
        essential: true,
        type: 'tokens',
        label: '默认 LLM Token 配额',
        env: 'DSH_CLOUD_LLM_TOKEN_QUOTA',
        effect: 'newtenant',
        desc: '新租户的累计 Token 上限（0 表示不限制）',
    },
    {
        key: 'maxRunningInstances',
        group: 'quotas',
        essential: true,
        type: 'count',
        label: '最大活跃并发实例数',
        env: 'DSH_CLOUD_MAX_RUNNING_INSTANCES',
        effect: 'immediate',
        desc: '全局同时运行/启动中租户实例上限（0 表示不限制；内存受限节点建议设上限防 OOM）',
    },
    {
        key: 'maxImportArchiveBytes',
        group: 'quotas',
        type: 'bytes',
        label: '归档导入上限',
        env: 'DSH_CLOUD_MAX_IMPORT_BYTES',
        effect: 'immediate',
        desc: '单次上传 $DSH_HOME 归档的最大体积',
        minBytes: 1 * MIB,
        defaultUnit: 'MiB',
    },
    // Group 3: Network & Runtime
    {
        key: 'outboundHttpProxy',
        group: 'network',
        essential: true,
        type: 'url_optional',
        label: '容器出口代理',
        env: 'DSH_CLOUD_OUTBOUND_HTTP_PROXY',
        effect: 'nextboot',
        desc: '容器内 HTTP/HTTPS 代理地址，留空直连',
        placeholder: '直连（可选 http://proxy:3128）',
    },
    {
        key: 'containerImage',
        group: 'network',
        type: 'text_required',
        label: 'Podman Guest 镜像',
        env: 'DSH_CLOUD_IMAGE',
        effect: 'nextboot',
        desc: 'Podman 驱动拉起实例使用的 OCI 镜像',
        placeholder: 'localhost/dsh-cloud-guest:latest',
    },
    {
        key: 'cubeSandboxTemplateId',
        group: 'network',
        type: 'text_optional',
        label: 'CubeSandbox 模板 ID',
        env: 'DSH_CLOUD_CUBE_TEMPLATE_ID',
        effect: 'newtenant',
        desc: 'CubeSandbox 驱动创建新租户 MicroVM 使用的模板 ID',
        placeholder: 'tpl-xxxxxxxxxxxxxxxxxxxxxxxx',
    },
    {
        key: 'llmProxyContainerHost',
        group: 'network',
        type: 'hostname',
        label: 'LLM 代理主机名',
        env: 'DSH_CLOUD_LLM_PROXY_CONTAINER_HOST',
        effect: 'nextboot',
        desc: '容器访问宿主机 LLM 代理的主机名',
        placeholder: 'host.containers.internal',
    },
    // Group 4: Auth & Fallback LLM
    {
        key: 'allowSelfRegistration',
        group: 'auth',
        essential: true,
        type: 'bool',
        label: '开放自助注册',
        env: 'DSH_CLOUD_ALLOW_SELF_REGISTRATION',
        effect: 'immediate',
        desc: '允许新用户通过 /auth/register 自助注册账号并立即登录',
    },
    {
        key: 'workspaceShellEnabled',
        group: 'auth',
        essential: true,
        type: 'bool',
        label: '工作区云控浮层',
        env: 'DSH_CLOUD_WORKSPACE_SHELL_ENABLED',
        effect: 'immediate',
        desc: '在 /u/<tenant>/ 页面无侵入注入悬浮云控胶囊、休眠一键唤醒与配额提醒抽屉',
    },
    {
        key: 'allowUserLogs',
        group: 'auth',
        essential: true,
        type: 'bool',
        label: '允许用户查看运行日志',
        env: 'DSH_CLOUD_ALLOW_USER_LOGS',
        effect: 'immediate',
        desc: '允许普通用户在个人工作台与悬浮抽屉中自助查看经脱敏处理的本人实例日志',
    },
    {
        key: 'sessionTtl',
        group: 'auth',
        essential: true,
        type: 'duration',
        label: '普通会话时长',
        env: 'DSH_CLOUD_SESSION_TTL',
        effect: 'immediate',
        desc: '标准登录会话的有效期（过半自动滑动续期）',
        minSeconds: 300,
    },
    {
        key: 'rememberSessionTtl',
        group: 'auth',
        type: 'duration',
        label: '记住我会话时长',
        env: 'DSH_CLOUD_REMEMBER_SESSION_TTL',
        effect: 'immediate',
        desc: '勾选「记住我」后的长期会话有效期（需不小于普通会话时长）',
        minSeconds: 300,
    },
    {
        key: 'oidcIssuer',
        group: 'auth',
        type: 'text_optional',
        label: 'OIDC Issuer',
        env: 'DSH_CLOUD_OIDC_ISSUER',
        effect: 'immediate',
        desc: 'RS256 OIDC JWT 期望的 iss 声明',
        placeholder: 'https://accounts.example.com',
    },
    {
        key: 'oidcJwksUrl',
        group: 'auth',
        type: 'url_optional',
        label: 'OIDC JWKS URL',
        env: 'DSH_CLOUD_OIDC_JWKS_URL',
        effect: 'immediate',
        desc: '验签 OIDC JWT 的公钥地址，变更清空缓存',
        placeholder: 'https://accounts.example.com/.well-known/jwks.json',
    },
    {
        key: 'upstreamLlmBaseUrl',
        group: 'auth',
        type: 'url_required',
        label: '单上游回退地址',
        env: 'DSH_CLOUD_UPSTREAM_LLM_URL',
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
const FIELD_BY_KEY = Object.fromEntries(CONFIG_FIELDS.map((f) => [f.key, f]));
const EFFECT_META = {
    immediate: { text: '立即生效', dot: 'e-immediate' },
    nextboot: { text: '下次启动生效', dot: 'e-nextboot' },
    newtenant: { text: '新租户生效', dot: 'e-newtenant' },
};
const VIEW_META = {
    instances: {
        title: '实例管理',
        subtitle: '管理所有租户实例生命周期、配额、磁盘占用与运行日志',
    },
    users: {
        title: '用户管理',
        subtitle: '管理普通用户账号、密码重置、停用封禁与活跃登录会话',
    },
    config: {
        title: '动态配置',
        subtitle: '修改即写入 runtime-config.json 并实时生效',
    },
    llm: {
        title: '统一 LLM',
        subtitle: '集中管理多厂商模型目录与宿主机侧 API Key 代理',
    },
    overview: {
        title: '节点概览',
        subtitle: '只读展示启动参数、运行驱动、数据目录与安全状态',
    },
};
const state = {
    activeView: 'instances',
    activeCategory: 'essential',
    searchQuery: '',
    configData: null,
    draftValues: {},
    pendingResets: {},
    secretAction: 'keep',
    secretDraft: '',
    fieldErrors: {},
    savingConfig: false,
    providers: [],
    draftModels: [],
    discovered: [],
};
// Typed DOM lookup helper
function byId(id) {
    const el = document.getElementById(id);
    if (!el) {
        throw new Error(`Missing required DOM element #${id}`);
    }
    return el;
}
const toastEl = byId('toast');
const sidebarEl = byId('sidebar');
const mobileMenuBtn = byId('btn-mobile-menu');
const confirmDialog = byId('confirm-dialog');
let toastTimer = null;
function esc(value) {
    return String(value ?? '').replace(/[&<>"']/g, (c) => {
        switch (c) {
            case '&':
                return '&amp;';
            case '<':
                return '&lt;';
            case '>':
                return '&gt;';
            case '"':
                return '&quot;';
            default:
                return '&#39;';
        }
    });
}
function showToast(msg, ok) {
    toastEl.textContent = msg;
    toastEl.className = `toast ${ok ? 'is-ok' : 'is-err'}`;
    toastEl.hidden = false;
    if (toastTimer !== null) {
        window.clearTimeout(toastTimer);
    }
    toastTimer = window.setTimeout(() => {
        toastEl.hidden = true;
    }, ok ? 5500 : 8000);
}
async function fetchJSON(url, init) {
    const resp = await fetch(url, init);
    if (!resp.ok) {
        const text = (await resp.text()).trim();
        throw new Error(text || `HTTP ${resp.status}`);
    }
    return (await resp.json());
}
function askConfirm(opts) {
    return new Promise((resolve) => {
        byId('confirm-title').textContent = opts.title ?? '确认操作';
        byId('confirm-desc').textContent = opts.message ?? '';
        const okBtn = byId('confirm-ok-btn');
        okBtn.textContent = opts.confirmText ?? '确认';
        okBtn.className = `btn ${opts.danger ? 'btn-danger' : 'btn-primary'}`;
        const extraWrap = byId('confirm-extra-wrap');
        const extraCheck = byId('confirm-extra-checkbox');
        const extraLabel = byId('confirm-extra-label');
        if (opts.extraCheckboxLabel) {
            extraWrap.hidden = false;
            extraCheck.checked = Boolean(opts.extraChecked);
            extraLabel.textContent = opts.extraCheckboxLabel;
        }
        else {
            extraWrap.hidden = true;
            extraCheck.checked = false;
        }
        confirmDialog.returnValue = '';
        const onClose = () => {
            confirmDialog.removeEventListener('close', onClose);
            const confirmed = confirmDialog.returnValue === 'confirm';
            confirmDialog.returnValue = '';
            resolve({ confirmed, extraChecked: extraCheck.checked });
        };
        confirmDialog.addEventListener('close', onClose);
        confirmDialog.showModal();
    });
}
// Theme management (dark / light / system) synced across tabs
function applyTheme(pref) {
    const val = pref === 'light' || pref === 'dark' || pref === 'system' ? pref : 'dark';
    const meta = document.querySelector('meta[name="color-scheme"]');
    if (meta) {
        meta.content = val === 'system' ? 'light dark' : val;
    }
    document.querySelectorAll('.theme-btn').forEach((btn) => {
        btn.setAttribute('aria-pressed', String(btn.dataset.theme === val));
    });
}
function initTheme() {
    let stored = 'dark';
    try {
        stored = localStorage.getItem(THEME_KEY) ?? 'dark';
    }
    catch {
        stored = 'dark';
    }
    applyTheme(stored);
    document.querySelectorAll('.theme-btn').forEach((btn) => {
        btn.addEventListener('click', () => {
            const next = btn.dataset.theme ?? 'dark';
            try {
                localStorage.setItem(THEME_KEY, next);
            }
            catch {
                // Ignore storage restrictions; apply theme in memory regardless.
            }
            applyTheme(next);
        });
    });
    window.addEventListener('storage', (ev) => {
        if (ev.key === THEME_KEY) {
            applyTheme(ev.newValue ?? 'dark');
        }
    });
}
function isViewId(v) {
    return v === 'instances' || v === 'users' || v === 'config' || v === 'llm' || v === 'overview';
}
function switchView(view, updateHash = true) {
    state.activeView = view;
    byId('page-title').textContent = VIEW_META[view].title;
    byId('page-subtitle').textContent = VIEW_META[view].subtitle;
    document.querySelectorAll('.nav-item').forEach((btn) => {
        const active = btn.dataset.nav === view;
        btn.classList.toggle('is-active', active);
        if (active)
            btn.setAttribute('aria-current', 'page');
        else
            btn.removeAttribute('aria-current');
    });
    ['instances', 'users', 'config', 'llm', 'overview'].forEach((v) => {
        byId(`view-${v}`).hidden = v !== view;
    });
    const onInstances = view === 'instances';
    const onUsers = view === 'users';
    const onLLM = view === 'llm';
    byId('btn-new-tenant').hidden = !onInstances;
    byId('btn-toggle-poll').hidden = !onInstances;
    byId('btn-reload-instances').hidden = !onInstances;
    byId('btn-new-user').hidden = !onUsers;
    byId('btn-reload-users').hidden = !onUsers;
    byId('btn-reload-disk').hidden = view !== 'config';
    byId('btn-import-llm').hidden = !onLLM;
    byId('btn-export-llm').hidden = !onLLM;
    instancesCtrl.onViewChange(onInstances);
    usersCtrl.onViewChange(onUsers);
    if (updateHash) {
        try {
            history.replaceState(null, '', `#${view}`);
        }
        catch {
            // Ignore history errors in restricted contexts.
        }
    }
    if (sidebarEl.classList.contains('is-open')) {
        sidebarEl.classList.remove('is-open');
        mobileMenuBtn.setAttribute('aria-expanded', 'false');
    }
}
// Duration & unit helpers
function parseGoDurationToSeconds(str) {
    if (!str)
        return null;
    const s = String(str).trim();
    const single = s.match(/^(\d+(?:\.\d+)?)(h|m|s|ms)$/);
    if (single) {
        const n = parseFloat(single[1]);
        if (single[2] === 'h')
            return n * 3600;
        if (single[2] === 'm')
            return n * 60;
        if (single[2] === 's')
            return n;
        if (single[2] === 'ms')
            return n / 1000;
    }
    let total = 0;
    let matched = false;
    const rest = s.replace(/(\d+(?:\.\d+)?)(h|m|s)/g, (_m, num, unit) => {
        matched = true;
        const v = parseFloat(num);
        if (unit === 'h')
            total += v * 3600;
        else if (unit === 'm')
            total += v * 60;
        else if (unit === 's')
            total += v;
        return '';
    });
    return matched && rest === '' ? total : null;
}
function splitDurationDisplay(str) {
    const sec = parseGoDurationToSeconds(str);
    if (sec === null || sec <= 0)
        return { num: 15, unit: 's' };
    if (sec >= 3600 && sec % 3600 === 0)
        return { num: sec / 3600, unit: 'h' };
    if (sec >= 60 && sec % 60 === 0)
        return { num: sec / 60, unit: 'm' };
    return { num: Math.round(sec), unit: 's' };
}
function formatDurationCanonical(num, unit) {
    const n = Number(num);
    if (!Number.isFinite(n) || n <= 0)
        return '';
    const totalSec = unit === 'h' ? Math.round(n * 3600) : unit === 'm' ? Math.round(n * 60) : Math.round(n);
    if (totalSec <= 0)
        return '';
    if (totalSec % 3600 === 0)
        return `${totalSec / 3600}h`;
    if (totalSec % 60 === 0)
        return `${totalSec / 60}m`;
    return `${totalSec}s`;
}
function splitBytesDisplay(bytes, preferredUnit) {
    const b = Number(bytes) || 0;
    if (b === 0)
        return { num: 0, unit: preferredUnit ?? 'GiB' };
    if (b >= GIB && b % GIB === 0)
        return { num: b / GIB, unit: 'GiB' };
    if (b >= MIB && b % MIB === 0)
        return { num: b / MIB, unit: 'MiB' };
    if (b >= GIB)
        return { num: Number((b / GIB).toFixed(2)), unit: 'GiB' };
    return { num: Number((b / MIB).toFixed(1)), unit: 'MiB' };
}
function formatBytesHuman(bytes) {
    const b = Number(bytes) || 0;
    if (b === 0)
        return '0（不限制）';
    if (b >= GIB && b % GIB === 0)
        return `${b / GIB} GiB`;
    if (b >= MIB && b % MIB === 0)
        return `${b / MIB} MiB`;
    if (b >= GIB)
        return `${(b / GIB).toFixed(2)} GiB`;
    return `${(b / MIB).toFixed(1)} MiB`;
}
function formatNodeHeapReadout(memoryBytes, percent) {
    if (!Number.isInteger(percent) || (percent !== 0 && (percent < 10 || percent > 90))) {
        return '无效百分比（需为 0 或 10–90）';
    }
    if (percent === 0) {
        return '自动（不注入 --max-old-space-size）';
    }
    if (!Number.isFinite(memoryBytes) || memoryBytes <= 0) {
        return `${percent}%`;
    }
    const memMB = Math.floor(memoryBytes / MIB);
    let mb = Math.floor((memMB * percent) / 100);
    if (mb < 256)
        mb = memMB >= 256 ? 256 : memMB;
    if (mb > memMB)
        mb = memMB;
    return `≈ --max-old-space-size=${mb} MiB`;
}
function formatDefaultValue(field, defaults) {
    if (field.type === 'secret') {
        return defaults.hasMasterDeepSeekApiKey
            ? `已配置 (${defaults.masterDeepSeekApiKeyPreview ?? ''})`
            : '未设置';
    }
    const v = defaults[field.key];
    if (field.type === 'duration')
        return String(v);
    if (field.type === 'cpu')
        return `${(Number(v) / 1000).toFixed(2).replace(/\.?0+$/, '')} vCPU (${v} mCPU)`;
    if (field.type === 'bytes')
        return formatBytesHuman(v);
    if (field.type === 'percent')
        return Number(v) === 0 ? '0%（自动）' : `${Number(v)}%`;
    if (field.type === 'tokens')
        return Number(v) === 0 ? '0（不限制）' : `${Number(v).toLocaleString('en-US')} tokens`;
    if (field.type === 'count')
        return Number(v) === 0 ? '0（不限制）' : `${Number(v).toLocaleString('en-US')} 实例`;
    if (field.type === 'bool')
        return v ? '开启' : '关闭';
    return v ? String(v) : '（空）';
}
function hydrateConfigDraft(data) {
    state.configData = data;
    state.draftValues = {};
    state.pendingResets = {};
    state.fieldErrors = {};
    state.secretAction = 'keep';
    state.secretDraft = '';
    CONFIG_FIELDS.forEach((f) => {
        if (f.key === 'masterDeepSeekApiKey')
            return;
        state.draftValues[f.key] = data.dynamic[f.key];
    });
}
function isFieldDirty(key) {
    if (!state.configData)
        return false;
    if (key === 'masterDeepSeekApiKey') {
        return state.secretAction !== 'keep';
    }
    if (state.pendingResets[key]) {
        return Boolean(state.configData.overriddenFields[key]);
    }
    return state.draftValues[key] !== state.configData.dynamic[key];
}
function getDirtyKeys() {
    return CONFIG_FIELDS.map((f) => f.key).filter(isFieldDirty);
}
function updateDirtyBar() {
    const dirtyKeys = getDirtyKeys();
    const bar = byId('dirty-bar');
    byId('dirty-count').textContent = String(dirtyKeys.length);
    byId('dirty-fields-preview').textContent = dirtyKeys.length
        ? dirtyKeys.slice(0, 4).join(', ') + (dirtyKeys.length > 4 ? ' …' : '')
        : '';
    bar.hidden = dirtyKeys.length === 0;
}
function renderConfigSummary() {
    const d = state.configData;
    if (!d)
        return;
    byId('sidebar-driver').textContent = d.static.driver;
    byId('sidebar-running').textContent = `${d.runningInstances} 实例`;
    byId('cfg-running-count').textContent = String(d.runningInstances);
    const pathEl = byId('cfg-file-path');
    pathEl.textContent = d.filePath;
    pathEl.title = d.filePath;
    const statusChip = byId('cfg-file-status');
    statusChip.textContent = d.fileExists ? '0600 已持久化' : '基线默认';
    statusChip.className = `dot-tag ${d.fileExists ? 'dot-ok' : 'dot-muted'}`;
    const updatedEl = byId('cfg-updated-at');
    if (d.updatedAt) {
        const dt = new Date(d.updatedAt);
        updatedEl.textContent = `同步于 ${dt.toLocaleTimeString('zh-CN', { hour12: false })}`;
    }
    else {
        updatedEl.textContent = '沿用启动参数';
    }
    const overrideCount = CONFIG_FIELDS.filter((f) => Boolean(d.overriddenFields[f.key])).length;
    byId('cfg-override-count').textContent = String(overrideCount);
    byId('btn-reset-all').disabled = overrideCount === 0;
    const navBadge = byId('nav-override-count');
    navBadge.textContent = String(overrideCount);
    navBadge.hidden = overrideCount === 0;
    instancesCtrl.syncDefaults(d.dynamic.defaultLlmTokenQuota, d.dynamic.defaultDiskQuotaBytes);
}
const RESET_ICON_SVG = '<svg viewBox="0 0 24 24" width="13" height="13" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' +
    '<path d="M3 12a9 9 0 1 0 3-6.7L3 8"/><path d="M3 3v5h5"/>' +
    '</svg>';
function renderConfigCardHTML(field) {
    const d = state.configData;
    if (!d)
        return '';
    const overridden = Boolean(d.overriddenFields[field.key]) && !state.pendingResets[field.key];
    const dirty = isFieldDirty(field.key);
    const errText = state.fieldErrors[field.key] ?? '';
    const eff = EFFECT_META[field.effect];
    const val = field.key === 'masterDeepSeekApiKey' ? '' : state.draftValues[field.key];
    const defText = formatDefaultValue(field, d.defaults);
    let controlHTML = '';
    let subInfoHTML = '';
    if (field.type === 'duration') {
        const parts = splitDurationDisplay(val);
        controlHTML =
            `<div class="joined-input">` +
                `<input type="number" min="1" step="1" data-cfg-num="${field.key}" value="${esc(parts.num)}" aria-label="${esc(field.label)}数值" />` +
                `<select data-cfg-unit="${field.key}" aria-label="${esc(field.label)}单位">` +
                `<option value="s"${parts.unit === 's' ? ' selected' : ''}>秒</option>` +
                `<option value="m"${parts.unit === 'm' ? ' selected' : ''}>分钟</option>` +
                `<option value="h"${parts.unit === 'h' ? ' selected' : ''}>小时</option>` +
                `</select>` +
                `</div>`;
    }
    else if (field.type === 'cpu') {
        const vcpu = Number((Number(val) / 1000).toFixed(2));
        controlHTML =
            `<div class="joined-input">` +
                `<input type="number" min="0.1" max="256" step="0.25" data-cfg-cpu="${field.key}" value="${esc(vcpu)}" aria-label="${esc(field.label)} (vCPU)" />` +
                `<span class="joined-suffix">vCPU</span>` +
                `</div>`;
    }
    else if (field.type === 'bytes') {
        const bParts = splitBytesDisplay(val, field.defaultUnit);
        controlHTML =
            `<div class="joined-input">` +
                `<input type="number" min="${field.minBytes === 0 ? '0' : '1'}" step="any" data-cfg-bytes-num="${field.key}" value="${esc(bParts.num)}" aria-label="${esc(field.label)}数值" />` +
                `<select data-cfg-bytes-unit="${field.key}" aria-label="${esc(field.label)}单位">` +
                `<option value="MiB"${bParts.unit === 'MiB' ? ' selected' : ''}>MiB</option>` +
                `<option value="GiB"${bParts.unit === 'GiB' ? ' selected' : ''}>GiB</option>` +
                `</select>` +
                `</div>`;
    }
    else if (field.type === 'percent') {
        const pct = Number(val);
        const memBytes = Number(state.draftValues.defaultMemoryBytes ?? d.dynamic.defaultMemoryBytes);
        controlHTML =
            `<div class="joined-input joined-wide">` +
                `<input type="number" min="0" max="90" step="5" data-cfg-percent="${field.key}" value="${esc(val)}" aria-label="${esc(field.label)} (%)" />` +
                `<span class="joined-suffix">%</span>` +
                `<button type="button" class="joined-btn" data-cfg-unlimited="${field.key}">自动</button>` +
                `</div>`;
        subInfoHTML = `<span data-readout="${field.key}">${esc(formatNodeHeapReadout(memBytes, pct))}</span>`;
    }
    else if (field.type === 'tokens') {
        controlHTML =
            `<div class="joined-input joined-wide">` +
                `<input type="number" min="0" step="1000" data-cfg-tokens="${field.key}" value="${esc(val)}" aria-label="${esc(field.label)}" />` +
                `<button type="button" class="joined-btn" data-cfg-unlimited="${field.key}">不限制</button>` +
                `</div>`;
    }
    else if (field.type === 'count') {
        controlHTML =
            `<div class="joined-input joined-wide">` +
                `<input type="number" min="0" max="10000" step="1" data-cfg-count="${field.key}" value="${esc(val)}" aria-label="${esc(field.label)}" />` +
                `<span class="joined-suffix">实例</span>` +
                `<button type="button" class="joined-btn" data-cfg-unlimited="${field.key}">不限制</button>` +
                `</div>`;
    }
    else if (field.type === 'bool') {
        const checked = Boolean(val);
        controlHTML =
            `<label class="switch-control" aria-label="${esc(field.label)}">` +
                `<input type="checkbox" data-cfg-bool="${field.key}"${checked ? ' checked' : ''} />` +
                `<span class="switch-track" aria-hidden="true"></span>` +
                `</label>`;
    }
    else if (field.type === 'secret') {
        let statusText = d.dynamic.hasMasterDeepSeekApiKey
            ? `已设 ${d.dynamic.masterDeepSeekApiKeyPreview ?? ''}`
            : '未配置';
        if (state.secretAction === 'set')
            statusText = '待写入新密钥';
        else if (state.secretAction === 'clear')
            statusText = '待清空密钥';
        else if (state.secretAction === 'reset')
            statusText = '待恢复启动默认';
        controlHTML =
            `<div class="secret-control">` +
                `<input type="password" id="cfg-secret-input" data-cfg-secret="masterDeepSeekApiKey" autocomplete="new-password" placeholder="${esc(statusText)}" value="${esc(state.secretDraft)}" />` +
                `<button type="button" class="icon-btn" data-toggle-secret="cfg-secret-input" aria-pressed="false" aria-label="显示密钥">` +
                `<svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7-10-7-10-7Z"/><circle cx="12" cy="12" r="3"/></svg>` +
                `</button>` +
                `<button type="button" class="btn btn-ghost btn-xs" data-cfg-clear-secret="1">清空</button>` +
                `</div>`;
        subInfoHTML = `<span data-readout="masterDeepSeekApiKey">${esc(statusText)}</span>`;
    }
    else {
        const inputType = field.type === 'url_optional' || field.type === 'url_required' ? 'url' : 'text';
        const required = field.type === 'text_required' || field.type === 'url_required' || field.type === 'hostname';
        controlHTML =
            `<div class="text-control"><input type="${inputType}" data-cfg-text="${field.key}" value="${esc(val ?? '')}" placeholder="${esc(field.placeholder ?? '')}" autocorrect="off" autocapitalize="none" spellcheck="false"${required ? ' required' : ''} /></div>`;
    }
    let extraNote = '';
    if ((field.key === 'containerImage' && d.static.driver !== 'podman') ||
        (field.key === 'cubeSandboxTemplateId' && d.static.driver !== 'cubesandbox') ||
        ((field.key === 'defaultCpuMilli' || field.key === 'defaultMemoryBytes' || field.key === 'outboundHttpProxy') &&
            d.static.driver === 'local')) {
        extraNote = `<span class="chip chip-muted">${esc(d.static.driver)} 忽略</span>`;
    }
    const canReset = overridden || dirty;
    if (overridden || dirty) {
        subInfoHTML = `${subInfoHTML ? `${subInfoHTML} · ` : ''}<span>默认 ${esc(defText)}</span>`;
    }
    const rowClasses = ['setting-row'];
    if (overridden)
        rowClasses.push('is-overridden');
    if (dirty)
        rowClasses.push('is-dirty');
    if (errText)
        rowClasses.push('is-invalid');
    return (`<div class="${rowClasses.join(' ')}" data-card-key="${field.key}">` +
        `<div class="setting-info">` +
        `<div class="setting-title-line">` +
        `<span class="e-dot ${eff.dot}" title="${eff.text}"></span>` +
        `<span class="setting-label">${esc(field.label)}</span>` +
        (overridden ? '<span class="chip chip-override">已覆盖</span>' : '') +
        extraNote +
        `<span class="setting-env">${esc(field.env)}</span>` +
        `</div>` +
        `<p class="setting-desc" title="${esc(field.desc)}">${esc(field.desc)}</p>` +
        `</div>` +
        `<div class="setting-control-col">` +
        `<div class="setting-control-main">` +
        controlHTML +
        `<button type="button" class="reset-icon-btn" data-cfg-reset="${field.key}" title="恢复启动默认：${esc(defText)}" aria-label="恢复 ${esc(field.label)} 为启动默认"${canReset ? '' : ' disabled'}>${RESET_ICON_SVG}</button>` +
        `</div>` +
        (subInfoHTML ? `<div class="setting-sub-row">${subInfoHTML}</div>` : '') +
        (errText ? `<div class="cfg-error" role="alert">${esc(errText)}</div>` : '') +
        `</div>` +
        `</div>`);
}
function renderConfigGrid() {
    if (!state.configData)
        return;
    renderConfigSummary();
    const q = state.searchQuery.trim().toLowerCase();
    const matchesQuery = (f) => !q ||
        f.label.toLowerCase().includes(q) ||
        f.key.toLowerCase().includes(q) ||
        f.env.toLowerCase().includes(q) ||
        f.desc.toLowerCase().includes(q);
    const essentialSec = document.querySelector('.setting-section[data-group="essential"]');
    const essentialGrid = byId('grid-essential');
    const groups = ['lifecycle', 'quotas', 'network', 'auth'];
    // When searching, always search across all 4 grouped sections so nothing is hidden.
    const showEssential = state.activeCategory === 'essential' && !q;
    if (essentialSec)
        essentialSec.hidden = !showEssential;
    if (showEssential) {
        essentialGrid.innerHTML = CONFIG_FIELDS.filter((f) => f.essential).map(renderConfigCardHTML).join('');
    }
    else {
        essentialGrid.innerHTML = '';
    }
    groups.forEach((g) => {
        const groupEl = document.querySelector(`.setting-section[data-group="${g}"]`);
        const gridEl = byId(`grid-${g}`);
        let groupVisible = false;
        if (q || state.activeCategory === 'all') {
            groupVisible = true;
        }
        else if (state.activeCategory === 'resources') {
            groupVisible = g === 'quotas' || g === 'network';
        }
        else if (state.activeCategory === g) {
            groupVisible = true;
        }
        const fields = groupVisible ? CONFIG_FIELDS.filter((f) => f.group === g && matchesQuery(f)) : [];
        if (groupEl)
            groupEl.hidden = !groupVisible || fields.length === 0;
        gridEl.innerHTML = fields.map(renderConfigCardHTML).join('');
    });
    updateDirtyBar();
}
function validateFieldValue(field, val) {
    if (field.type === 'duration') {
        const sec = parseGoDurationToSeconds(val);
        if (sec === null || sec < (field.minSeconds ?? 1)) {
            return `请输入大于等于 ${field.minSeconds ?? 1} 秒的有效时长`;
        }
    }
    else if (field.type === 'cpu') {
        const n = Number(val);
        if (!Number.isInteger(n) || n < 100 || n > 256000) {
            return 'CPU 配额需在 0.1 – 256 vCPU 之间';
        }
    }
    else if (field.type === 'bytes') {
        const b = Number(val);
        if (!Number.isFinite(b) || b < (field.minBytes ?? 0)) {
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
function refreshSingleCardState(key) {
    const row = document.querySelector(`.setting-row[data-card-key="${key}"]`);
    if (!row || !state.configData)
        return;
    const overridden = Boolean(state.configData.overriddenFields[key]) && !state.pendingResets[key];
    const dirty = isFieldDirty(key);
    const errText = state.fieldErrors[key] ?? '';
    row.classList.toggle('is-overridden', overridden);
    row.classList.toggle('is-dirty', dirty);
    row.classList.toggle('is-invalid', Boolean(errText));
    const resetBtn = row.querySelector('[data-cfg-reset]');
    if (resetBtn)
        resetBtn.disabled = !(overridden || dirty);
    const existingErr = row.querySelector('.cfg-error');
    if (errText) {
        if (existingErr) {
            existingErr.textContent = errText;
        }
        else {
            const errDiv = document.createElement('div');
            errDiv.className = 'cfg-error';
            errDiv.setAttribute('role', 'alert');
            errDiv.textContent = errText;
            row.querySelector('.setting-control-col')?.appendChild(errDiv);
        }
    }
    else if (existingErr) {
        existingErr.remove();
    }
    updateDirtyBar();
}
function bindConfigFormEvents() {
    const form = byId('dynamic-config-form');
    form.addEventListener('input', (ev) => {
        const el = ev.target;
        if (!(el instanceof HTMLInputElement || el instanceof HTMLSelectElement))
            return;
        const durKey = (el.getAttribute('data-cfg-num') ?? el.getAttribute('data-cfg-unit'));
        if (durKey) {
            const numEl = form.querySelector(`[data-cfg-num="${durKey}"]`);
            const unitEl = form.querySelector(`[data-cfg-unit="${durKey}"]`);
            if (!numEl || !unitEl)
                return;
            const formatted = formatDurationCanonical(numEl.value, unitEl.value);
            delete state.pendingResets[durKey];
            state.draftValues[durKey] = formatted || `${numEl.value}${unitEl.value}`;
            state.fieldErrors[durKey] = '';
            const ro = form.querySelector(`[data-readout="${durKey}"]`);
            if (ro)
                ro.textContent = `Go 时长值：${formatted || '无效'}`;
            refreshSingleCardState(durKey);
            return;
        }
        const cpuKey = el.getAttribute('data-cfg-cpu');
        if (cpuKey) {
            const milli = Math.round(Number(el.value) * 1000);
            delete state.pendingResets[cpuKey];
            state.draftValues[cpuKey] = Number.isFinite(milli) ? milli : 0;
            state.fieldErrors[cpuKey] = '';
            const roCpu = form.querySelector(`[data-readout="${cpuKey}"]`);
            if (roCpu)
                roCpu.textContent = `= ${Number.isFinite(milli) ? milli : 0} mCPU`;
            refreshSingleCardState(cpuKey);
            return;
        }
        const bytesKey = (el.getAttribute('data-cfg-bytes-num') ??
            el.getAttribute('data-cfg-bytes-unit'));
        if (bytesKey) {
            const bNum = form.querySelector(`[data-cfg-bytes-num="${bytesKey}"]`);
            const bUnit = form.querySelector(`[data-cfg-bytes-unit="${bytesKey}"]`);
            if (!bNum || !bUnit)
                return;
            const mult = bUnit.value === 'GiB' ? GIB : MIB;
            const bytes = Math.round(Number(bNum.value) * mult);
            delete state.pendingResets[bytesKey];
            state.draftValues[bytesKey] = Number.isFinite(bytes) ? bytes : -1;
            state.fieldErrors[bytesKey] = '';
            const roB = form.querySelector(`[data-readout="${bytesKey}"]`);
            if (roB)
                roB.textContent = `= ${Number.isFinite(bytes) && bytes >= 0 ? bytes.toLocaleString('en-US') : '无效'} bytes`;
            if (bytesKey === 'defaultMemoryBytes') {
                const roPct = form.querySelector('[data-readout="nodeMaxOldSpacePercent"]');
                if (roPct) {
                    roPct.textContent = formatNodeHeapReadout(bytes, Number(state.draftValues.nodeMaxOldSpacePercent ?? 0));
                }
            }
            refreshSingleCardState(bytesKey);
            return;
        }
        const pctKey = el.getAttribute('data-cfg-percent');
        if (pctKey) {
            const pct = el.value === '' ? -1 : Number(el.value);
            delete state.pendingResets[pctKey];
            state.draftValues[pctKey] = pct;
            state.fieldErrors[pctKey] = '';
            const roP = form.querySelector(`[data-readout="${pctKey}"]`);
            if (roP && state.configData) {
                const memBytes = Number(state.draftValues.defaultMemoryBytes ?? state.configData.dynamic.defaultMemoryBytes);
                roP.textContent = formatNodeHeapReadout(memBytes, pct);
            }
            refreshSingleCardState(pctKey);
            return;
        }
        const tokKey = el.getAttribute('data-cfg-tokens');
        if (tokKey) {
            const tok = el.value === '' ? -1 : Number(el.value);
            delete state.pendingResets[tokKey];
            state.draftValues[tokKey] = tok;
            state.fieldErrors[tokKey] = '';
            const roT = form.querySelector(`[data-readout="${tokKey}"]`);
            if (roT) {
                roT.textContent =
                    tok === 0 ? '当前：不限制 Token 消耗' : tok > 0 ? `上限：${tok.toLocaleString('en-US')} tokens` : '无效数值';
            }
            refreshSingleCardState(tokKey);
            return;
        }
        const cntKey = el.getAttribute('data-cfg-count');
        if (cntKey) {
            const cnt = el.value === '' ? -1 : Number(el.value);
            delete state.pendingResets[cntKey];
            state.draftValues[cntKey] = cnt;
            state.fieldErrors[cntKey] = '';
            refreshSingleCardState(cntKey);
            return;
        }
        const textKey = el.getAttribute('data-cfg-text');
        if (textKey) {
            delete state.pendingResets[textKey];
            state.draftValues[textKey] = el.value;
            state.fieldErrors[textKey] = '';
            refreshSingleCardState(textKey);
            return;
        }
        if (el.getAttribute('data-cfg-secret')) {
            state.secretDraft = el.value;
            state.secretAction = el.value.trim() ? 'set' : 'keep';
            state.fieldErrors.masterDeepSeekApiKey = '';
            const roSec = form.querySelector('[data-readout="masterDeepSeekApiKey"]');
            if (roSec && state.configData) {
                roSec.textContent =
                    state.secretAction === 'set'
                        ? '待保存：将写入新的上游 API Key'
                        : state.configData.dynamic.hasMasterDeepSeekApiKey
                            ? `当前有效：${state.configData.dynamic.masterDeepSeekApiKeyPreview ?? ''}`
                            : '当前未配置回退密钥';
            }
            refreshSingleCardState('masterDeepSeekApiKey');
        }
    });
    form.addEventListener('change', (ev) => {
        const el = ev.target;
        if (!(el instanceof HTMLInputElement || el instanceof HTMLSelectElement))
            return;
        const boolKey = el.getAttribute('data-cfg-bool');
        if (boolKey && el instanceof HTMLInputElement) {
            delete state.pendingResets[boolKey];
            state.draftValues[boolKey] = el.checked;
            refreshSingleCardState(boolKey);
        }
        else if (el.getAttribute('data-cfg-unit') || el.getAttribute('data-cfg-bytes-unit')) {
            el.dispatchEvent(new Event('input', { bubbles: true }));
        }
    });
    form.addEventListener('blur', (ev) => {
        if (!(ev.target instanceof Element))
            return;
        const card = ev.target.closest('.setting-row');
        if (!card)
            return;
        const key = card.dataset.cardKey;
        if (!key)
            return;
        const field = FIELD_BY_KEY[key];
        if (!field || field.type === 'secret' || field.type === 'bool')
            return;
        state.fieldErrors[key] = validateFieldValue(field, state.draftValues[key]);
        refreshSingleCardState(key);
    }, true);
    form.addEventListener('click', (ev) => {
        if (!(ev.target instanceof Element))
            return;
        const btn = ev.target.closest('button');
        if (!btn)
            return;
        const unlimitedKey = btn.getAttribute('data-cfg-unlimited');
        if (unlimitedKey) {
            delete state.pendingResets[unlimitedKey];
            state.draftValues[unlimitedKey] = 0;
            state.fieldErrors[unlimitedKey] = '';
            renderConfigGrid();
            return;
        }
        if (btn.getAttribute('data-cfg-clear-secret')) {
            state.secretDraft = '';
            state.secretAction = 'clear';
            renderConfigGrid();
            return;
        }
        const resetKey = btn.getAttribute('data-cfg-reset');
        if (resetKey && state.configData) {
            if (resetKey === 'masterDeepSeekApiKey') {
                state.secretDraft = '';
                state.secretAction = state.configData.overriddenFields.masterDeepSeekApiKey ? 'reset' : 'keep';
            }
            else {
                state.draftValues[resetKey] = state.configData.defaults[resetKey];
                if (state.configData.overriddenFields[resetKey]) {
                    state.pendingResets[resetKey] = true;
                }
                else {
                    delete state.pendingResets[resetKey];
                }
                state.fieldErrors[resetKey] = '';
            }
            renderConfigGrid();
        }
    });
    form.addEventListener('submit', (ev) => {
        ev.preventDefault();
        void saveDynamicConfig();
    });
    byId('btn-discard-config').addEventListener('click', () => {
        if (!state.configData)
            return;
        hydrateConfigDraft(state.configData);
        renderConfigGrid();
        showToast('已放弃未保存更改', true);
    });
}
async function saveDynamicConfig() {
    if (!state.configData || state.savingConfig)
        return;
    const dirtyKeys = getDirtyKeys();
    if (dirtyKeys.length === 0)
        return;
    let firstInvalidKey = null;
    for (const key of dirtyKeys) {
        const f = FIELD_BY_KEY[key];
        if (!f || f.type === 'secret' || f.type === 'bool' || state.pendingResets[key])
            continue;
        const msg = validateFieldValue(f, state.draftValues[key]);
        state.fieldErrors[key] = msg;
        if (msg && !firstInvalidKey)
            firstInvalidKey = key;
    }
    if (firstInvalidKey) {
        const currentlyVisible = Boolean(document.querySelector(`.setting-row[data-card-key="${firstInvalidKey}"]`));
        if (!currentlyVisible || state.searchQuery.trim() !== '') {
            state.activeCategory = 'all';
            state.searchQuery = '';
            byId('cfg-search').value = '';
            document.querySelectorAll('.pill-btn').forEach((p) => {
                const isAll = p.dataset.cat === 'all';
                p.classList.toggle('is-active', isAll);
                p.setAttribute('aria-selected', String(isAll));
            });
        }
        renderConfigGrid();
        const badCard = document.querySelector(`.setting-row[data-card-key="${firstInvalidKey}"] input`);
        if (badCard) {
            badCard.scrollIntoView({ behavior: 'smooth', block: 'center' });
            badCard.focus();
        }
        showToast('部分配置值校验未通过，请检查标红项', false);
        return;
    }
    const overrides = {};
    dirtyKeys.forEach((key) => {
        if (key === 'masterDeepSeekApiKey')
            return;
        overrides[key] = state.pendingResets[key] ? null : state.draftValues[key];
    });
    const payload = { overrides };
    if (state.secretAction !== 'keep') {
        payload.masterDeepSeekApiKeyAction = state.secretAction;
        if (state.secretAction === 'set') {
            payload.masterDeepSeekApiKey = state.secretDraft.trim();
        }
    }
    const saveBtn = byId('btn-save-config');
    state.savingConfig = true;
    saveBtn.disabled = true;
    try {
        const data = await fetchJSON('/cloud-api/v1/admin/config', {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(payload),
        });
        hydrateConfigDraft(data);
        renderConfigGrid();
        renderOverview();
        showToast('动态配置已保存至 runtime-config.json 并热生效', true);
        maybeShowRefreshBanner(data);
    }
    catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        showToast(`保存配置失败：${msg}`, false);
    }
    finally {
        state.savingConfig = false;
        saveBtn.disabled = false;
    }
}
function maybeShowRefreshBanner(data) {
    const banner = byId('refresh-banner');
    if (data && data.requiresInstanceRefresh) {
        const names = (data.affectedContainerFields ?? []).map((k) => FIELD_BY_KEY[k]?.label ?? k);
        byId('refresh-banner-title').textContent = '容器级参数已保存';
        byId('refresh-banner-text').textContent =
            `已更新容器级参数（${names.join('、')}）。当前有 ${data.runningInstances} 个运行中实例，可立即滚动刷新使其生效。`;
        banner.hidden = false;
    }
}
async function loadAdminConfig() {
    try {
        const data = await fetchJSON('/cloud-api/v1/admin/config', { cache: 'no-store' });
        hydrateConfigDraft(data);
        renderConfigGrid();
        renderOverview();
    }
    catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        showToast(`加载动态配置失败：${msg}`, false);
    }
}
function renderOverview() {
    const d = state.configData;
    const grid = byId('overview-grid');
    if (!d)
        return;
    const s = d.static;
    const row = (k, v) => `<div class="kv-row"><span class="kv-key">${esc(k)}</span><span class="kv-val">${v}</span></div>`;
    const boolBadge = (ok, yesText, noText) => `<span class="chip ${ok ? 'chip-immediate' : 'chip-muted'}">${esc(ok ? yesText : noText)}</span>`;
    grid.innerHTML =
        `<section class="panel">` +
            `<div class="panel-head"><div><h2>节点与网络入口</h2><p class="muted-text">控制面监听地址与对外访问基址（启动期只读）</p></div></div>` +
            `<div class="kv-list">` +
            row('Node ID', esc(s.nodeId)) +
            row('运行时驱动 (Driver)', `<span class="chip chip-nextboot">${esc(s.driver)}</span>`) +
            row('对外网关监听', esc(s.listenAddr)) +
            row('内部 LLM 代理监听', esc(s.llmProxyListenAddr)) +
            row('公网访问 URL', `${esc(s.publicBaseUrl)} ${boolBadge(s.isPublicHttps, 'HTTPS', 'HTTP')}`) +
            row('当前运行中租户实例', esc(String(d.runningInstances))) +
            `</div>` +
            `</section>` +
            `<section class="panel">` +
            `<div class="panel-head"><div><h2>存储路径与本地工具链</h2><p class="muted-text">持久化目录、动态覆盖文件与运行时二进制路径</p></div></div>` +
            `<div class="kv-list">` +
            row('数据根目录 (DataDir)', esc(s.dataDir)) +
            row('动态覆盖文件', esc(d.filePath)) +
            row('Podman / Docker 命令', esc(s.podmanBinary || '—')) +
            row('CloudRoot', esc(s.cloudRoot || '（当前工作目录）')) +
            row('DevRepoMount', esc(s.devRepoMount || '（自动探测子模块）')) +
            `</div>` +
            `</section>` +
            `<section class="panel">` +
            `<div class="panel-head"><div><h2>安全与管理员凭据状态</h2><p class="muted-text">所有敏感密钥仅驻留宿主机，此处仅显示配置状态</p></div></div>` +
            `<div class="kv-list">` +
            row('管理员账号', esc(s.adminUsername)) +
            row('管理员密码', boolBadge(s.hasAdminPassword, '已配置', '未设置')) +
            row('静态 Admin Bearer Token', boolBadge(s.hasAdminToken, '已启用', '未设置')) +
            row('会话 HS256 签名密钥', boolBadge(s.hasAuthSigningSecret, '已就绪', '未设置')) +
            row('开放自助注册（实时）', boolBadge(d.dynamic.allowSelfRegistration, '开启', '已关闭')) +
            row('工作区云控浮层（实时）', boolBadge(d.dynamic.workspaceShellEnabled, '开启', '已关闭')) +
            row('用户自助日志（实时）', boolBadge(d.dynamic.allowUserLogs, '开启', '已关闭')) +
            row('会话时长 / 记住我', esc(`${d.dynamic.sessionTtl} / ${d.dynamic.rememberSessionTtl}`)) +
            `</div>` +
            `</section>` +
            `<section class="panel">` +
            `<div class="panel-head"><div><h2>Firecracker MicroVM (Phase 2)</h2><p class="muted-text">Linux KVM 虚拟机内核与镜像配置</p></div></div>` +
            `<div class="kv-list">` +
            row('Kernel 镜像路径', esc(s.firecrackerKernelPath || '—')) +
            row('Rootfs 镜像路径', esc(s.firecrackerRootfsPath || '—')) +
            row('Jailer 路径', esc(s.firecrackerJailerPath || '—')) +
            row('快照状态支持', boolBadge(s.firecrackerEnableSnap, '已启用', '未启用')) +
            `</div>` +
            `</section>` +
            `<section class="panel">` +
            `<div class="panel-head"><div><h2>CubeSandbox MicroVM</h2><p class="muted-text">E2B 兼容远程 KVM 沙箱集群连接配置（启动期只读）</p></div></div>` +
            `<div class="kv-list">` +
            row('CubeAPI 地址', esc(s.cubeSandboxApiUrl || '—')) +
            row('CubeProxy 地址', esc(s.cubeSandboxProxyUrl || '—')) +
            row('路由域名后缀', esc(s.cubeSandboxDomain || 'cube.app')) +
            row('CubeAPI Key', boolBadge(s.hasCubeSandboxApiKey, '已配置', '未设置')) +
            row('自签 CA 证书路径', esc(s.cubeSandboxCaCertPath || '（系统信任池 / HTTP）')) +
            row('沙箱 TTL / 当前模板', esc(`${s.cubeSandboxTimeout || '30m'} / ${d.dynamic.cubeSandboxTemplateId || '—'}`)) +
            `</div>` +
            `</section>`;
}
async function triggerRefreshInstances() {
    const res = await askConfirm({
        title: '应用配置到运行中实例？',
        message: '将对所有运行中的租户实例执行优雅滚动重启，以同步最新统一 LLM 目录与容器级配置。存在活跃任务的实例默认会被跳过。',
        confirmText: '开始滚动刷新',
        extraCheckboxLabel: '强制中断正在运行任务的实例（force=1）',
        extraChecked: false,
    });
    if (!res.confirmed)
        return;
    showToast('正在滚动刷新运行中的租户实例…', true);
    try {
        const url = `/cloud-api/v1/admin/llm/refresh-instances${res.extraChecked ? '?force=1' : ''}`;
        const summary = await fetchJSON(url, { method: 'POST' });
        byId('refresh-banner').hidden = true;
        showToast(`刷新完成：重启 ${(summary.restarted ?? []).length} 个，跳过活跃任务 ${(summary.skippedActive ?? []).length} 个，失败 ${(summary.failed ?? []).length} 个`, (summary.failed ?? []).length === 0);
        await Promise.all([loadAdminConfig(), instancesCtrl.loadInstances({ silent: true })]);
    }
    catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        showToast(`刷新失败：${msg}`, false);
    }
}
// ===========================================================================
// Unified LLM Providers section
// ===========================================================================
const listEl = byId('provider-list');
const editorEl = byId('models-editor');
const defaultSelectEl = byId('f-default-model');
const providerForm = byId('provider-form');
function newEmptyModel() {
    return {
        id: '',
        name: '',
        contextWindow: 128000,
        maxTokens: 8192,
        input: ['text'],
        reasoningEnabled: false,
        reasoningRows: [],
    };
}
function fromApiModel(m) {
    const rows = [];
    if (m.reasoningEfforts) {
        LEVELS.forEach((lvl) => {
            if (Object.prototype.hasOwnProperty.call(m.reasoningEfforts, lvl)) {
                rows.push({ level: lvl, value: m.reasoningEfforts?.[lvl] ?? '' });
            }
        });
    }
    return {
        id: m.id ?? '',
        name: m.name ?? '',
        contextWindow: m.contextWindow ?? '',
        maxTokens: m.maxTokens ?? '',
        input: m.input && m.input.length ? m.input.slice() : ['text'],
        reasoningEnabled: rows.length > 0,
        reasoningRows: rows,
    };
}
function toApiModel(m) {
    const out = { id: m.id.trim(), input: m.input.length ? m.input : ['text'] };
    if (m.name.trim())
        out.name = m.name.trim();
    if (Number(m.contextWindow) > 0)
        out.contextWindow = Number(m.contextWindow);
    if (Number(m.maxTokens) > 0)
        out.maxTokens = Number(m.maxTokens);
    if (m.reasoningEnabled && m.reasoningRows.length > 0) {
        const map = {};
        m.reasoningRows.forEach((r) => {
            map[r.level] = r.level === 'off' ? r.value.trim() : r.value.trim() || r.level;
        });
        out.reasoningEfforts = map;
    }
    return out;
}
function syncDefaultModelSelect(selectedId) {
    const current = selectedId !== undefined ? selectedId : defaultSelectEl.value;
    let opts = '<option value="">（自动取首个模型）</option>';
    state.draftModels.forEach((m) => {
        if (!m.id.trim())
            return;
        const label = m.name ? `${m.name} (${m.id})` : m.id;
        opts += `<option value="${esc(m.id)}"${m.id === current ? ' selected' : ''}>${esc(label)}</option>`;
    });
    defaultSelectEl.innerHTML = opts;
}
function renderModelsEditor() {
    if (!state.draftModels.length) {
        editorEl.innerHTML = '<div class="muted-text">请点击“+ 添加模型”或“从上游拉取模型”。</div>';
        syncDefaultModelSelect();
        return;
    }
    editorEl.innerHTML = state.draftModels
        .map((m, idx) => {
        const hasText = m.input.includes('text');
        const hasImage = m.input.includes('image');
        let reasoningHTML = '';
        if (m.reasoningEnabled) {
            const rowsHTML = m.reasoningRows
                .map((r, rIdx) => {
                const opts = LEVELS.map((l) => `<option value="${l}"${r.level === l ? ' selected' : ''}>${l}</option>`).join('');
                const ph = r.level === 'off' ? '留空表示关闭指令' : r.level;
                return (`<div class="reasoning-row" data-ridx="${rIdx}">` +
                    `<select data-rfield="level">${opts}</select>` +
                    `<input type="text" data-rfield="value" value="${esc(r.value)}" placeholder="API 发送值（默认 ${ph}）" />` +
                    `<button type="button" class="btn btn-danger btn-xs" data-raction="del">删</button>` +
                    `</div>`);
            })
                .join('');
            reasoningHTML =
                `<div class="reasoning-rows">${rowsHTML}` +
                    `<div><button type="button" class="btn btn-secondary btn-xs" data-maction="add-level">+ 添加思考档位</button></div></div>`;
        }
        return (`<div class="model-item" data-midx="${idx}">` +
            `<div class="model-item-head">` +
            `<span class="model-item-title">${esc(m.id || `模型 #${idx + 1}`)}</span>` +
            `<button type="button" class="btn btn-danger btn-xs" data-maction="remove">移除</button>` +
            `</div>` +
            `<div class="form-grid-2">` +
            `<div class="field"><label>模型 ID *</label><input type="text" data-mfield="id" value="${esc(m.id)}" placeholder="deepseek-chat" autocorrect="off" autocapitalize="none" spellcheck="false" required /></div>` +
            `<div class="field"><label>显示名称</label><input type="text" data-mfield="name" value="${esc(m.name)}" placeholder="DeepSeek Chat" /></div>` +
            `</div>` +
            `<div class="form-grid-2">` +
            `<div class="field"><label>上下文窗口 (tokens)</label><input type="number" min="1" data-mfield="contextWindow" value="${esc(m.contextWindow)}" placeholder="128000" /></div>` +
            `<div class="field"><label>最大输出 (tokens)</label><input type="number" min="1" data-mfield="maxTokens" value="${esc(m.maxTokens)}" placeholder="8192" /></div>` +
            `</div>` +
            `<div class="checks-row">` +
            `<span class="muted-text">输入模态：</span>` +
            `<label class="check-inline"><input type="checkbox" data-minput="text"${hasText ? ' checked' : ''} /> 文本 (Text)</label>` +
            `<label class="check-inline"><input type="checkbox" data-minput="image"${hasImage ? ' checked' : ''} /> 图像 (Image)</label>` +
            `</div>` +
            `<div class="reasoning-box">` +
            `<label class="check-inline"><input type="checkbox" data-mfield="reasoningEnabled"${m.reasoningEnabled ? ' checked' : ''} /> 启用思考强度（Reasoning Levels）</label>` +
            reasoningHTML +
            `</div>` +
            `</div>`);
    })
        .join('');
    syncDefaultModelSelect();
}
function fillProviderForm(p) {
    const idInput = byId('f-id');
    idInput.value = p ? p.providerId : '';
    idInput.readOnly = Boolean(p);
    byId('f-name').value = p ? p.displayName : '';
    byId('f-protocol').value = p ? p.protocol : 'anthropic-messages';
    byId('f-url').value = p ? p.baseUrl : '';
    byId('f-key').value = '';
    byId('f-enabled').checked = p ? Boolean(p.enabled) : true;
    byId('f-default').checked = p ? Boolean(p.isDefault) : false;
    byId('llm-form-title').textContent = p ? `编辑提供商：${p.providerId}` : '新增 LLM 提供商';
    state.draftModels = p && p.models && p.models.length ? p.models.map(fromApiModel) : [newEmptyModel()];
    renderModelsEditor();
    syncDefaultModelSelect(p ? p.defaultModelId ?? '' : '');
}
function renderProviderList() {
    byId('nav-provider-count').textContent = String(state.providers.length);
    if (!state.providers.length) {
        listEl.innerHTML = '<div class="muted-text">尚未配置统一 LLM 提供商，可使用右侧快捷模板快速添加。</div>';
        return;
    }
    listEl.innerHTML = state.providers
        .map((p) => {
        let badges = `<span class="chip chip-nextboot">${esc(p.protocol)}</span>`;
        if (p.isDefault)
            badges += '<span class="chip chip-immediate">默认</span>';
        if (!p.enabled)
            badges += '<span class="chip chip-danger">已禁用</span>';
        const mRows = (p.models ?? [])
            .map((m) => {
            let caps = '';
            const inputs = m.input && m.input.length ? m.input : ['text'];
            if (inputs.includes('text'))
                caps += '<span class="chip chip-muted">文本</span>';
            if (inputs.includes('image'))
                caps += '<span class="chip chip-newtenant">图像</span>';
            if (m.reasoningEfforts && Object.keys(m.reasoningEfforts).length) {
                caps += `<span class="chip chip-override">思考: ${esc(Object.keys(m.reasoningEfforts).join('/'))}</span>`;
            }
            return (`<div class="model-summary">` +
                `<div><code>${esc(m.id)}</code>${m.name ? ` <span class="muted-text">${esc(m.name)}</span>` : ''}</div>` +
                `<div class="inline-actions">${caps}</div>` +
                `</div>`);
        })
            .join('');
        return (`<div class="provider-card" data-id="${esc(p.providerId)}">` +
            `<div class="provider-title">${esc(p.displayName)} <code>(${esc(p.providerId)})</code> ${badges}</div>` +
            `<div class="provider-sub">Base URL: <code>${esc(p.baseUrl)}</code></div>` +
            `<div class="provider-sub">API Key: ${p.hasApiKey ? `<code>${esc(p.apiKeyPreview)}</code>` : '未设置'}${p.defaultModelId ? ` · 默认模型: <code>${esc(p.defaultModelId)}</code>` : ''}</div>` +
            `<div class="model-summary-list">${mRows}</div>` +
            `<div class="inline-actions">` +
            `<button type="button" class="btn btn-secondary btn-xs" data-action="edit">编辑</button>` +
            `<button type="button" class="btn btn-secondary btn-xs" data-action="test">测试连通性</button>` +
            `<button type="button" class="btn btn-ghost btn-xs" data-action="export">导出</button>` +
            `<button type="button" class="btn btn-danger btn-xs" data-action="delete">删除</button>` +
            `</div>` +
            `</div>`);
    })
        .join('');
}
async function loadProviders() {
    try {
        const data = await fetchJSON('/cloud-api/v1/admin/llm/providers', {
            cache: 'no-store',
        });
        state.providers = data.providers ?? [];
        renderProviderList();
    }
    catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        showToast(`加载提供商失败：${msg}`, false);
    }
}
function renderDiscoverList() {
    const q = byId('discover-filter').value.trim().toLowerCase();
    const el = byId('discover-list');
    const items = state.discovered.filter((m) => !q || m.id.toLowerCase().includes(q) || (m.name && m.name.toLowerCase().includes(q)));
    if (!items.length) {
        el.innerHTML = '<div class="muted-text">无匹配候选模型</div>';
        return;
    }
    el.innerHTML = items
        .map((m) => `<label class="discover-row"><input type="checkbox" value="${esc(m.id)}" /> <code>${esc(m.id)}</code> ${m.name ? `<span class="muted-text">${esc(m.name)}</span>` : ''}</label>`)
        .join('');
}
function bindLLMEvents() {
    editorEl.addEventListener('input', (ev) => {
        const target = ev.target;
        if (!(target instanceof HTMLInputElement || target instanceof HTMLSelectElement))
            return;
        const item = target.closest('.model-item');
        if (!item)
            return;
        const idx = Number(item.dataset.midx);
        const m = state.draftModels[idx];
        if (!m)
            return;
        const field = target.getAttribute('data-mfield');
        if (field === 'id' || field === 'name' || field === 'contextWindow' || field === 'maxTokens') {
            m[field] = target.value;
            if (field === 'id') {
                const titleEl = item.querySelector('.model-item-title');
                if (titleEl)
                    titleEl.textContent = m.id || `模型 #${idx + 1}`;
                syncDefaultModelSelect();
            }
            return;
        }
        const rRow = target.closest('.reasoning-row');
        if (rRow) {
            const rIdx = Number(rRow.dataset.ridx);
            const rField = target.getAttribute('data-rfield');
            const row = m.reasoningRows[rIdx];
            if (row && rField === 'value') {
                row.value = target.value;
            }
        }
    });
    editorEl.addEventListener('change', (ev) => {
        const target = ev.target;
        if (!(target instanceof HTMLInputElement || target instanceof HTMLSelectElement))
            return;
        const item = target.closest('.model-item');
        if (!item)
            return;
        const idx = Number(item.dataset.midx);
        const m = state.draftModels[idx];
        if (!m)
            return;
        const minput = target.getAttribute('data-minput');
        if (minput && target instanceof HTMLInputElement) {
            const set = new Set(m.input);
            if (target.checked)
                set.add(minput);
            else
                set.delete(minput);
            let forcedDefault = false;
            if (set.size === 0) {
                set.add('text');
                forcedDefault = true;
            }
            m.input = Array.from(set);
            if (forcedDefault)
                renderModelsEditor();
            return;
        }
        if (target.getAttribute('data-mfield') === 'reasoningEnabled' && target instanceof HTMLInputElement) {
            m.reasoningEnabled = target.checked;
            if (m.reasoningEnabled && !m.reasoningRows.length) {
                m.reasoningRows = [
                    { level: 'low', value: 'low' },
                    { level: 'medium', value: 'medium' },
                    { level: 'high', value: 'high' },
                ];
            }
            renderModelsEditor();
            return;
        }
        const rRow = target.closest('.reasoning-row');
        if (rRow && target.getAttribute('data-rfield') === 'level') {
            const rIdx = Number(rRow.dataset.ridx);
            const nextLvl = target.value;
            const row = m.reasoningRows[rIdx];
            if (row) {
                row.level = nextLvl;
                row.value = nextLvl === 'off' ? '' : nextLvl;
                renderModelsEditor();
            }
        }
    });
    editorEl.addEventListener('click', (ev) => {
        if (!(ev.target instanceof Element))
            return;
        const item = ev.target.closest('.model-item');
        if (!item)
            return;
        const idx = Number(item.dataset.midx);
        const m = state.draftModels[idx];
        if (!m)
            return;
        const mAct = ev.target.getAttribute('data-maction');
        if (mAct === 'remove') {
            state.draftModels.splice(idx, 1);
            renderModelsEditor();
            return;
        }
        if (mAct === 'add-level') {
            const used = new Set(m.reasoningRows.map((r) => r.level));
            const next = LEVELS.find((l) => !used.has(l));
            if (!next) {
                showToast('全部 7 个思考强度档位已添加', false);
                return;
            }
            m.reasoningRows.push({ level: next, value: next === 'off' ? '' : next });
            renderModelsEditor();
            return;
        }
        if (ev.target.getAttribute('data-raction') === 'del') {
            const rRow = ev.target.closest('.reasoning-row');
            if (rRow) {
                m.reasoningRows.splice(Number(rRow.dataset.ridx), 1);
                renderModelsEditor();
            }
        }
    });
    document.querySelector('.presets')?.addEventListener('click', (ev) => {
        if (!(ev.target instanceof Element))
            return;
        const preset = ev.target.getAttribute('data-preset');
        if (!preset)
            return;
        const idEl = byId('f-id');
        const nameEl = byId('f-name');
        const protoEl = byId('f-protocol');
        const urlEl = byId('f-url');
        idEl.readOnly = false;
        if (preset === 'deepseek') {
            idEl.value = 'deepseek-corp';
            nameEl.value = 'DeepSeek 统一平台';
            protoEl.value = 'anthropic-messages';
            urlEl.value = 'https://api.deepseek.com/anthropic';
            state.draftModels = [
                { id: 'deepseek-chat', name: 'DeepSeek Chat', contextWindow: 128000, maxTokens: 8192, input: ['text'], reasoningEnabled: false, reasoningRows: [] },
                {
                    id: 'deepseek-reasoner',
                    name: 'DeepSeek Reasoner',
                    contextWindow: 128000,
                    maxTokens: 32768,
                    input: ['text'],
                    reasoningEnabled: true,
                    reasoningRows: [
                        { level: 'low', value: 'low' },
                        { level: 'medium', value: 'medium' },
                        { level: 'high', value: 'high' },
                    ],
                },
            ];
        }
        else if (preset === 'openai') {
            idEl.value = 'openai-gateway';
            nameEl.value = 'OpenAI 兼容网关';
            protoEl.value = 'openai-completions';
            urlEl.value = 'https://api.openai.com/v1';
            state.draftModels = [
                { id: 'gpt-4o', name: 'GPT-4o', contextWindow: 128000, maxTokens: 16384, input: ['text', 'image'], reasoningEnabled: false, reasoningRows: [] },
            ];
        }
        else if (preset === 'anthropic') {
            idEl.value = 'anthropic-corp';
            nameEl.value = 'Anthropic Claude';
            protoEl.value = 'anthropic-messages';
            urlEl.value = 'https://api.anthropic.com';
            state.draftModels = [
                {
                    id: 'claude-sonnet-4-6',
                    name: 'Claude Sonnet 4.6',
                    contextWindow: 200000,
                    maxTokens: 16384,
                    input: ['text', 'image'],
                    reasoningEnabled: true,
                    reasoningRows: [
                        { level: 'low', value: 'low' },
                        { level: 'medium', value: 'medium' },
                        { level: 'high', value: 'high' },
                    ],
                },
            ];
        }
        else if (preset === 'gemini') {
            idEl.value = 'gemini-corp';
            nameEl.value = 'Google Gemini';
            protoEl.value = 'google-generative-ai';
            urlEl.value = 'https://generativelanguage.googleapis.com/v1beta';
            state.draftModels = [
                {
                    id: 'gemini-2.5-pro',
                    name: 'Gemini 2.5 Pro',
                    contextWindow: 1000000,
                    maxTokens: 65536,
                    input: ['text', 'image'],
                    reasoningEnabled: true,
                    reasoningRows: [
                        { level: 'low', value: 'low' },
                        { level: 'medium', value: 'medium' },
                        { level: 'high', value: 'high' },
                    ],
                },
            ];
        }
        renderModelsEditor();
        syncDefaultModelSelect(state.draftModels[0]?.id ?? '');
    });
    byId('discover-filter').addEventListener('input', renderDiscoverList);
    byId('btn-discover-close').addEventListener('click', () => {
        byId('discover-box').hidden = true;
    });
    byId('btn-discover').addEventListener('click', async () => {
        const payload = {
            providerId: byId('f-id').value.trim(),
            protocol: byId('f-protocol').value,
            baseUrl: byId('f-url').value.trim(),
            apiKey: byId('f-key').value.trim(),
        };
        if (!payload.baseUrl) {
            showToast('请先填写上游 Base URL', false);
            return;
        }
        showToast('正在从上游拉取可用模型…', true);
        try {
            const data = await fetchJSON('/cloud-api/v1/admin/llm/discover-models', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(payload),
            });
            state.discovered = data.models ?? [];
            byId('discover-box').hidden = false;
            renderDiscoverList();
            showToast(`拉取到 ${state.discovered.length} 个上游模型`, true);
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            showToast(`拉取模型失败：${msg}`, false);
        }
    });
    byId('btn-discover-apply').addEventListener('click', () => {
        const checked = Array.from(document.querySelectorAll('#discover-list input:checked')).map((el) => el.value);
        const existing = new Set(state.draftModels.map((m) => m.id.trim()));
        state.draftModels = state.draftModels.filter((m) => m.id.trim() !== '');
        checked.forEach((id) => {
            if (existing.has(id))
                return;
            const found = state.discovered.find((d) => d.id === id);
            if (found)
                state.draftModels.push(fromApiModel(found));
        });
        byId('discover-box').hidden = true;
        renderModelsEditor();
    });
    listEl.addEventListener('click', async (ev) => {
        if (!(ev.target instanceof Element))
            return;
        const btn = ev.target.closest('button[data-action]');
        if (!btn)
            return;
        const card = btn.closest('.provider-card');
        const id = card?.dataset.id;
        const action = btn.dataset.action;
        if (!id || !action)
            return;
        const target = state.providers.find((p) => p.providerId === id);
        if (!target)
            return;
        if (action === 'edit') {
            fillProviderForm(target);
        }
        else if (action === 'export') {
            void exportLLMProviders(id);
        }
        else if (action === 'test') {
            showToast(`正在测试 ${id} 连通性…`, true);
            try {
                const res = await fetchJSON(`/cloud-api/v1/admin/llm/providers/${encodeURIComponent(id)}/test`, { method: 'POST' });
                showToast(`[${id}] ${res.message}`, Boolean(res.ok));
            }
            catch (err) {
                const msg = err instanceof Error ? err.message : String(err);
                showToast(`测试失败：${msg}`, false);
            }
        }
        else if (action === 'delete') {
            const res = await askConfirm({
                title: '删除 LLM 提供商？',
                message: `确认删除提供商 “${id}”？删除后宿主机 LLM 代理将立即停止转发该提供商的请求。`,
                confirmText: '确认删除',
                danger: true,
            });
            if (!res.confirmed)
                return;
            try {
                await fetchJSON(`/cloud-api/v1/admin/llm/providers/${encodeURIComponent(id)}`, { method: 'DELETE' });
                showToast(`已删除 ${id}`, true);
                fillProviderForm(null);
                await loadProviders();
            }
            catch (err) {
                const msg = err instanceof Error ? err.message : String(err);
                showToast(`删除失败：${msg}`, false);
            }
        }
    });
    providerForm.addEventListener('submit', async (ev) => {
        ev.preventDefault();
        const id = byId('f-id').value.trim();
        const payload = {
            displayName: byId('f-name').value.trim(),
            protocol: byId('f-protocol').value,
            baseUrl: byId('f-url').value.trim(),
            apiKey: byId('f-key').value.trim(),
            models: state.draftModels.filter((m) => m.id.trim() !== '').map(toApiModel),
            enabled: byId('f-enabled').checked,
            isDefault: byId('f-default').checked,
            defaultModelId: defaultSelectEl.value,
        };
        try {
            await fetchJSON(`/cloud-api/v1/admin/llm/providers/${encodeURIComponent(id)}`, {
                method: 'PUT',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(payload),
            });
            showToast(`已保存 ${id}（上游 Key/URL 已热生效；模型目录变更可点击右上角“应用到运行中实例”）`, true);
            fillProviderForm(null);
            await loadProviders();
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            showToast(`保存失败：${msg}`, false);
        }
    });
    byId('btn-add-model').addEventListener('click', () => {
        state.draftModels.push(newEmptyModel());
        renderModelsEditor();
    });
    byId('btn-new-provider').addEventListener('click', () => fillProviderForm(null));
    byId('btn-reset-provider').addEventListener('click', () => fillProviderForm(null));
    byId('btn-export-llm').addEventListener('click', () => {
        void exportLLMProviders();
    });
    bindLLMImportDialog();
}
function parseDownloadFilename(contentDisposition, fallback) {
    if (!contentDisposition)
        return fallback;
    const match = contentDisposition.match(/filename="?([^";\r\n]+)"?/i);
    return match && match[1] ? match[1] : fallback;
}
async function exportLLMProviders(providerId) {
    if (!providerId && state.providers.length === 0) {
        showToast('当前没有可导出的 LLM 提供商', false);
        return;
    }
    try {
        const resp = await fetch('/cloud-api/v1/admin/llm/export', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(providerId ? { providerId } : {}),
        });
        if (!resp.ok) {
            const msg = (await resp.text()).trim();
            throw new Error(msg || `HTTP ${resp.status}`);
        }
        const blob = await resp.blob();
        const fallbackName = providerId
            ? `dsh-cloud-llm-${providerId}.json`
            : 'dsh-cloud-llm-providers.json';
        const filename = parseDownloadFilename(resp.headers.get('Content-Disposition'), fallbackName);
        const url = URL.createObjectURL(blob);
        const link = document.createElement('a');
        link.href = url;
        link.download = filename;
        document.body.appendChild(link);
        link.click();
        link.remove();
        setTimeout(() => URL.revokeObjectURL(url), 1000);
        const label = providerId ? `提供商 ${providerId}` : `${state.providers.length} 个 LLM 提供商`;
        showToast(`已导出 ${label}（文件包含明文 API Key，请妥善保管）`, true);
    }
    catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        showToast(`导出失败：${msg}`, false);
    }
}
function parseImportJSONText(rawText) {
    const trimmed = rawText.trim();
    if (!trimmed) {
        return { ok: false, message: '请先选择 .json 文件或粘贴统一 LLM 配置 JSON' };
    }
    let parsed;
    try {
        parsed = JSON.parse(trimmed);
    }
    catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        return { ok: false, message: `JSON 语法错误：${msg}` };
    }
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
        return { ok: false, message: '根节点必须是 JSON 对象（包含 providers 数组）' };
    }
    const obj = parsed;
    if (!Array.isArray(obj.providers)) {
        return { ok: false, message: '缺少 providers 数组字段' };
    }
    let schemaVersion = 0;
    if (obj.schemaVersion !== undefined) {
        if (typeof obj.schemaVersion !== 'number' || !Number.isInteger(obj.schemaVersion) || obj.schemaVersion < 1) {
            return { ok: false, message: 'schemaVersion 必须是正整数（当前支持 1）' };
        }
        schemaVersion = obj.schemaVersion;
    }
    return { ok: true, payload: { schemaVersion, providers: obj.providers } };
}
function bindLLMImportDialog() {
    const dialog = byId('llm-import-dialog');
    const form = byId('llm-import-form');
    const fileInput = byId('llm-import-file');
    const pickFileBtn = byId('llm-import-pick-file');
    const previewBtn = byId('llm-import-preview-btn');
    const jsonArea = byId('llm-import-json');
    const previewBox = byId('llm-import-preview');
    const replaceWarn = byId('llm-import-replace-warn');
    const cancelBtn = byId('llm-import-cancel-btn');
    const submitBtn = byId('llm-import-submit-btn');
    const modeRadios = Array.from(dialog.querySelectorAll('input[name="llmImportMode"]'));
    let previewValidated = false;
    let lastPreviewKey = '';
    let submitting = false;
    let previewSeq = 0;
    let previewAbort = null;
    const getMode = () => {
        const checked = modeRadios.find((r) => r.checked);
        return checked?.value === 'replace' ? 'replace' : 'merge';
    };
    const syncModeUI = () => {
        const isReplace = getMode() === 'replace';
        replaceWarn.hidden = !isReplace;
        submitBtn.textContent = isReplace ? '确认全量替换' : '确认导入';
        submitBtn.className = `btn btn-sm ${isReplace ? 'btn-danger' : 'btn-primary'}`;
    };
    const invalidatePreview = () => {
        previewValidated = false;
        lastPreviewKey = '';
        submitBtn.disabled = true;
    };
    const cancelPendingPreview = () => {
        previewSeq++;
        if (previewAbort) {
            previewAbort.abort();
            previewAbort = null;
        }
    };
    const renderPreviewErrors = (errors) => {
        previewBox.hidden = false;
        previewBox.className = 'import-preview is-error';
        const items = errors
            .map((e) => {
            const prefix = e.index >= 0
                ? `第 ${e.index + 1} 项${e.providerId ? ` (${e.providerId})` : ''}：`
                : '';
            return `<li>${esc(prefix + e.message)}</li>`;
        })
            .join('');
        previewBox.innerHTML =
            `<div><strong>校验未通过（共 ${errors.length} 处错误）</strong></div>` +
                `<ul class="import-preview-list is-err">${items}</ul>`;
    };
    const renderPreviewSummary = (summary) => {
        previewBox.hidden = false;
        previewBox.className = 'import-preview is-ok';
        const renderChips = (ids, chipClass) => ids.length
            ? ids.map((id) => `<span class="chip ${chipClass}"><code>${esc(id)}</code></span>`).join('')
            : '<span class="muted-text">无</span>';
        let html = `<div class="import-preview-row"><span class="import-preview-label">将新增 (${summary.created.length})</span><div class="import-preview-chips">${renderChips(summary.created, 'chip-immediate')}</div></div>` +
            `<div class="import-preview-row"><span class="import-preview-label">将更新 (${summary.updated.length})</span><div class="import-preview-chips">${renderChips(summary.updated, 'chip-nextboot')}</div></div>`;
        if (getMode() === 'replace' || summary.deleted.length > 0) {
            html += `<div class="import-preview-row"><span class="import-preview-label">将删除 (${summary.deleted.length})</span><div class="import-preview-chips">${renderChips(summary.deleted, 'chip-danger')}</div></div>`;
        }
        if (summary.warnings.length > 0) {
            const warnItems = summary.warnings.map((w) => `<li>${esc(w)}</li>`).join('');
            html +=
                `<div><strong>注意事项</strong></div>` +
                    `<ul class="import-preview-list is-warn">${warnItems}</ul>`;
        }
        previewBox.innerHTML = html;
    };
    const runPreview = async () => {
        cancelPendingPreview();
        const mySeq = previewSeq;
        invalidatePreview();
        const rawSnapshot = jsonArea.value;
        const parsed = parseImportJSONText(rawSnapshot);
        if (!parsed.ok) {
            renderPreviewErrors([{ index: -1, message: parsed.message }]);
            return false;
        }
        const mode = getMode();
        const controller = new AbortController();
        previewAbort = controller;
        previewBtn.disabled = true;
        previewBtn.textContent = '校验中…';
        try {
            const resp = await fetch('/cloud-api/v1/admin/llm/import', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                signal: controller.signal,
                body: JSON.stringify({
                    mode,
                    dryRun: true,
                    schemaVersion: parsed.payload.schemaVersion ?? 0,
                    providers: parsed.payload.providers,
                }),
            });
            if (mySeq !== previewSeq || !dialog.open)
                return false;
            if (!resp.ok) {
                let errs = [];
                try {
                    const errBody = (await resp.json());
                    if (Array.isArray(errBody.errors) && errBody.errors.length > 0) {
                        errs = errBody.errors;
                    }
                    else if (errBody.error) {
                        errs = [{ index: -1, message: errBody.error }];
                    }
                }
                catch {
                    errs = [{ index: -1, message: `HTTP ${resp.status}` }];
                }
                if (mySeq !== previewSeq || !dialog.open)
                    return false;
                renderPreviewErrors(errs.length ? errs : [{ index: -1, message: `校验失败 (HTTP ${resp.status})` }]);
                return false;
            }
            const data = (await resp.json());
            if (mySeq !== previewSeq || !dialog.open)
                return false;
            renderPreviewSummary(data.summary);
            previewValidated = true;
            lastPreviewKey = `${mode}:${rawSnapshot.trim()}`;
            submitBtn.disabled = false;
            return true;
        }
        catch (err) {
            if (controller.signal.aborted || mySeq !== previewSeq || !dialog.open)
                return false;
            const msg = err instanceof Error ? err.message : String(err);
            renderPreviewErrors([{ index: -1, message: `预览请求失败：${msg}` }]);
            return false;
        }
        finally {
            if (mySeq === previewSeq) {
                previewAbort = null;
                previewBtn.disabled = false;
                previewBtn.textContent = '校验并预览';
            }
        }
    };
    const resetDialogState = () => {
        cancelPendingPreview();
        previewBtn.disabled = false;
        previewBtn.textContent = '校验并预览';
        modeRadios.forEach((r) => {
            r.checked = r.value === 'merge';
        });
        fileInput.value = '';
        jsonArea.value = '';
        previewBox.hidden = true;
        previewBox.innerHTML = '';
        invalidatePreview();
        syncModeUI();
    };
    byId('btn-import-llm').addEventListener('click', () => {
        resetDialogState();
        dialog.showModal();
    });
    cancelBtn.addEventListener('click', () => dialog.close('cancel'));
    dialog.addEventListener('close', () => {
        dialog.returnValue = '';
        resetDialogState();
    });
    pickFileBtn.addEventListener('click', () => {
        fileInput.value = '';
        fileInput.click();
    });
    fileInput.addEventListener('change', async () => {
        const file = fileInput.files?.[0];
        if (!file)
            return;
        try {
            jsonArea.value = await file.text();
            await runPreview();
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            invalidatePreview();
            renderPreviewErrors([{ index: -1, message: `读取文件失败：${msg}` }]);
        }
    });
    jsonArea.addEventListener('input', () => {
        if (previewValidated && lastPreviewKey !== `${getMode()}:${jsonArea.value.trim()}`) {
            invalidatePreview();
        }
    });
    modeRadios.forEach((radio) => {
        radio.addEventListener('change', () => {
            syncModeUI();
            if (jsonArea.value.trim()) {
                void runPreview();
            }
            else {
                cancelPendingPreview();
                invalidatePreview();
            }
        });
    });
    previewBtn.addEventListener('click', () => {
        void runPreview();
    });
    form.addEventListener('submit', async (ev) => {
        ev.preventDefault();
        if (submitting)
            return;
        const currentKey = `${getMode()}:${jsonArea.value.trim()}`;
        if (!previewValidated || lastPreviewKey !== currentKey) {
            const ok = await runPreview();
            if (!ok)
                return;
        }
        const parsed = parseImportJSONText(jsonArea.value);
        if (!parsed.ok) {
            invalidatePreview();
            renderPreviewErrors([{ index: -1, message: parsed.message }]);
            return;
        }
        submitting = true;
        submitBtn.disabled = true;
        const mode = getMode();
        try {
            const resp = await fetch('/cloud-api/v1/admin/llm/import', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    mode,
                    dryRun: false,
                    schemaVersion: parsed.payload.schemaVersion ?? 0,
                    providers: parsed.payload.providers,
                }),
            });
            if (!resp.ok) {
                let errs = [];
                try {
                    const errBody = (await resp.json());
                    if (Array.isArray(errBody.errors) && errBody.errors.length > 0) {
                        errs = errBody.errors;
                    }
                    else if (errBody.error) {
                        errs = [{ index: -1, message: errBody.error }];
                    }
                }
                catch {
                    errs = [{ index: -1, message: `HTTP ${resp.status}` }];
                }
                invalidatePreview();
                renderPreviewErrors(errs.length ? errs : [{ index: -1, message: `导入失败 (HTTP ${resp.status})` }]);
                return;
            }
            const data = (await resp.json());
            const s = data.summary;
            if (Array.isArray(data.providers)) {
                state.providers = data.providers;
                renderProviderList();
            }
            else {
                await loadProviders();
            }
            fillProviderForm(null);
            dialog.close('imported');
            const parts = [`新增 ${s.created.length}`, `更新 ${s.updated.length}`];
            if (s.deleted.length > 0)
                parts.push(`删除 ${s.deleted.length}`);
            showToast(`导入成功：${parts.join('、')}（宿主机代理已热生效）`, true);
            if (s.runningInstances > 0) {
                const banner = byId('refresh-banner');
                byId('refresh-banner-title').textContent = '统一 LLM 配置已导入';
                byId('refresh-banner-text').textContent =
                    `配置已热加载至宿主机代理；当前有 ${s.runningInstances} 个运行中实例，可立即滚动刷新以更新容器内模型目录。`;
                banner.hidden = false;
            }
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            invalidatePreview();
            renderPreviewErrors([{ index: -1, message: `导入请求失败：${msg}` }]);
        }
        finally {
            submitting = false;
            submitBtn.disabled = !previewValidated;
        }
    });
}
function initGlobalEvents() {
    document.querySelectorAll('.nav-item').forEach((btn) => {
        btn.addEventListener('click', () => {
            const target = btn.dataset.nav ?? 'config';
            switchView(isViewId(target) ? target : 'config', true);
        });
    });
    mobileMenuBtn.addEventListener('click', () => {
        const open = sidebarEl.classList.toggle('is-open');
        mobileMenuBtn.setAttribute('aria-expanded', String(open));
    });
    document.querySelectorAll('#view-config .pill-btn').forEach((btn) => {
        btn.addEventListener('click', () => {
            state.activeCategory = (btn.dataset.cat ?? 'all');
            document.querySelectorAll('#view-config .pill-btn').forEach((p) => {
                const active = p === btn;
                p.classList.toggle('is-active', active);
                p.setAttribute('aria-selected', String(active));
            });
            renderConfigGrid();
        });
    });
    byId('cfg-search').addEventListener('input', (ev) => {
        if (ev.target instanceof HTMLInputElement) {
            state.searchQuery = ev.target.value;
            renderConfigGrid();
        }
    });
    byId('btn-copy-path').addEventListener('click', async () => {
        const text = byId('cfg-file-path').textContent ?? '';
        if (!text || text === '—')
            return;
        try {
            await navigator.clipboard.writeText(text);
            showToast('已复制配置文件路径', true);
        }
        catch {
            showToast('复制失败，请手动选中复制', false);
        }
    });
    byId('btn-reload-disk').addEventListener('click', async () => {
        showToast('正在从磁盘重新加载 runtime-config.json…', true);
        try {
            const data = await fetchJSON('/cloud-api/v1/admin/config/reload', { method: 'POST' });
            hydrateConfigDraft(data);
            renderConfigGrid();
            renderOverview();
            showToast('已从磁盘重载 runtime-config.json 并生效', true);
            maybeShowRefreshBanner(data);
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            showToast(`磁盘重载失败（已保留原运行配置）：${msg}`, false);
        }
    });
    byId('btn-reset-all').addEventListener('click', async () => {
        const res = await askConfirm({
            title: '全部恢复启动默认值？',
            message: '将清空 runtime-config.json 中的所有自定义覆盖项，恢复为进程启动时的 CLI 参数与环境变量基线并立即生效。',
            confirmText: '全部恢复默认',
            danger: true,
        });
        if (!res.confirmed)
            return;
        try {
            const data = await fetchJSON('/cloud-api/v1/admin/config/reset', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ all: true }),
            });
            hydrateConfigDraft(data);
            renderConfigGrid();
            renderOverview();
            showToast('已全部恢复为启动默认值', true);
            maybeShowRefreshBanner(data);
        }
        catch (err) {
            const msg = err instanceof Error ? err.message : String(err);
            showToast(`恢复默认失败：${msg}`, false);
        }
    });
    byId('btn-refresh-instances').addEventListener('click', () => void triggerRefreshInstances());
    byId('btn-banner-refresh').addEventListener('click', () => void triggerRefreshInstances());
    byId('btn-banner-dismiss').addEventListener('click', () => {
        byId('refresh-banner').hidden = true;
    });
    window.addEventListener('beforeunload', (ev) => {
        if (getDirtyKeys().length > 0) {
            ev.preventDefault();
            ev.returnValue = '';
        }
    });
    document.addEventListener('click', (ev) => {
        if (!(ev.target instanceof Element))
            return;
        const btn = ev.target.closest('button[data-toggle-secret]');
        if (!btn)
            return;
        const targetId = btn.dataset.toggleSecret;
        if (!targetId)
            return;
        const target = document.getElementById(targetId);
        if (!(target instanceof HTMLInputElement))
            return;
        const show = target.type === 'password';
        target.type = show ? 'text' : 'password';
        btn.setAttribute('aria-pressed', String(show));
        btn.setAttribute('aria-label', show ? '隐藏密钥' : '显示密钥');
    });
}
// Boot
const instancesCtrl = initInstancesModule({
    byId,
    esc,
    showToast,
    askConfirm,
    isViewActive: () => state.activeView === 'instances',
    onCountsUpdated: (running, _total, driver) => {
        byId('sidebar-running').textContent = `${running} 实例`;
        if (driver) {
            byId('sidebar-driver').textContent = driver;
        }
    },
});
const usersCtrl = initUsersModule({
    byId,
    esc,
    showToast,
    askConfirm,
    onUsersMutated: () => {
        void instancesCtrl.loadInstances({ silent: true });
    },
});
initTheme();
initGlobalEvents();
bindConfigFormEvents();
bindLLMEvents();
fillProviderForm(null);
const initialHash = (window.location.hash || '').replace(/^#/, '');
const initialView = isViewId(initialHash) ? initialHash : 'instances';
switchView(initialView, false);
if (initialView !== 'instances') {
    void instancesCtrl.loadInstances({ silent: true });
}
if (initialView !== 'users') {
    void usersCtrl.loadUsers({ silent: true });
}
void loadAdminConfig();
void loadProviders();
