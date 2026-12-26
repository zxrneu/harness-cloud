export const LEVELS = [
    'off',
    'minimal',
    'low',
    'medium',
    'high',
    'xhigh',
    'max',
];
export function defaultReasoningRows() {
    return [
        { level: 'low', value: 'low' },
        { level: 'medium', value: 'medium' },
        { level: 'high', value: 'high' },
    ];
}
export function nextUnusedReasoningLevel(rows) {
    const used = new Set(rows.map((r) => r.level));
    return LEVELS.find((lvl) => !used.has(lvl)) ?? null;
}
export const LLM_PRESETS = {
    deepseek: {
        providerId: 'deepseek-corp',
        displayName: 'DeepSeek 统一平台',
        protocol: 'anthropic-messages',
        baseUrl: 'https://api.deepseek.com/anthropic',
        models: [
            {
                id: 'deepseek-chat',
                name: 'DeepSeek Chat',
                contextWindow: 128000,
                maxTokens: 8192,
                input: ['text'],
                reasoningEnabled: false,
                reasoningRows: [],
            },
            {
                id: 'deepseek-reasoner',
                name: 'DeepSeek Reasoner',
                contextWindow: 128000,
                maxTokens: 32768,
                input: ['text'],
                reasoningEnabled: true,
                reasoningRows: defaultReasoningRows(),
            },
        ],
    },
    openai: {
        providerId: 'openai-gateway',
        displayName: 'OpenAI 兼容网关',
        protocol: 'openai-completions',
        baseUrl: 'https://api.openai.com/v1',
        models: [
            {
                id: 'gpt-4o',
                name: 'GPT-4o',
                contextWindow: 128000,
                maxTokens: 16384,
                input: ['text', 'image'],
                reasoningEnabled: false,
                reasoningRows: [],
            },
        ],
    },
    anthropic: {
        providerId: 'anthropic-corp',
        displayName: 'Anthropic Claude',
        protocol: 'anthropic-messages',
        baseUrl: 'https://api.anthropic.com',
        models: [
            {
                id: 'claude-sonnet-4-6',
                name: 'Claude Sonnet 4.6',
                contextWindow: 200000,
                maxTokens: 16384,
                input: ['text', 'image'],
                reasoningEnabled: true,
                reasoningRows: defaultReasoningRows(),
            },
        ],
    },
    gemini: {
        providerId: 'gemini-corp',
        displayName: 'Google Gemini',
        protocol: 'google-generative-ai',
        baseUrl: 'https://generativelanguage.googleapis.com/v1beta',
        models: [
            {
                id: 'gemini-2.5-pro',
                name: 'Gemini 2.5 Pro',
                contextWindow: 1000000,
                maxTokens: 65536,
                input: ['text', 'image'],
                reasoningEnabled: true,
                reasoningRows: defaultReasoningRows(),
            },
        ],
    },
};
export function cloneDraftModel(m) {
    return {
        id: m.id,
        name: m.name,
        contextWindow: m.contextWindow,
        maxTokens: m.maxTokens,
        input: m.input.slice(),
        reasoningEnabled: m.reasoningEnabled,
        reasoningRows: m.reasoningRows.map((r) => ({ level: r.level, value: r.value })),
    };
}
export function getLLMPreset(key) {
    if (!Object.prototype.hasOwnProperty.call(LLM_PRESETS, key))
        return null;
    const preset = LLM_PRESETS[key];
    return {
        providerId: preset.providerId,
        displayName: preset.displayName,
        protocol: preset.protocol,
        baseUrl: preset.baseUrl,
        models: preset.models.map(cloneDraftModel),
    };
}
export function newEmptyModel() {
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
export function fromApiModel(m) {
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
export function toApiModel(m) {
    const out = {
        id: m.id.trim(),
        input: m.input.length ? m.input.slice() : ['text'],
    };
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
export function buildUpsertProviderPayload(form, draftModels) {
    return {
        displayName: form.displayName.trim(),
        protocol: form.protocol,
        baseUrl: form.baseUrl.trim(),
        apiKey: form.apiKey.trim(),
        models: draftModels.filter((m) => m.id.trim() !== '').map(toApiModel),
        enabled: form.enabled,
        isDefault: form.isDefault,
        defaultModelId: form.defaultModelId,
    };
}
export function filterDiscoveredModels(discovered, query) {
    const q = query.trim().toLowerCase();
    return discovered.filter((m) => !q || m.id.toLowerCase().includes(q) || Boolean(m.name && m.name.toLowerCase().includes(q)));
}
export function mergeDiscoveredModels(draftModels, discovered, selectedIds) {
    const existing = new Set(draftModels.map((m) => m.id.trim()));
    const next = draftModels.filter((m) => m.id.trim() !== '');
    selectedIds.forEach((id) => {
        if (existing.has(id))
            return;
        const found = discovered.find((d) => d.id === id);
        if (found) {
            next.push(fromApiModel(found));
            existing.add(id);
        }
    });
    return next;
}
export function parseImportJSONText(rawText) {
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
export function normalizeImportErrorResponse(body, httpStatus, fallbackLabel) {
    if (body && typeof body === 'object') {
        const errBody = body;
        if (Array.isArray(errBody.errors) && errBody.errors.length > 0) {
            return errBody.errors;
        }
        if (errBody.error) {
            return [{ index: -1, message: errBody.error }];
        }
    }
    return [{ index: -1, message: `${fallbackLabel} (HTTP ${httpStatus})` }];
}
