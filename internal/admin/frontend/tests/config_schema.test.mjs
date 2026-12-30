import { describe, it } from 'node:test';
import assert from 'node:assert/strict';

import {
  CONFIG_FIELDS,
  CONFIG_GROUPS,
  EFFECT_META,
  FIELD_BY_KEY,
  buildConfigUpdatePayload,
  createConfigDraft,
  formatDefaultValue,
  formatSecretStatusText,
  getDirtyKeys,
  isConfigGroupVisible,
  isDriverIgnoredField,
  isFieldDirty,
  matchesConfigSearch,
  parseBytesInput,
  parseCpuVcpuToMilli,
  validateDirtyFields,
  validateFieldValue,
} from '../../assets/config_schema.js';
import { GIB, MIB } from '../../assets/format.js';

function makeDynamicConfig(overrides = {}) {
  return {
    idleTimeout: '30m',
    idleCheckInterval: '1m',
    scheduleWakeLead: '2m',
    scheduleMinAwake: '5m',
    bootTimeout: '45s',
    wakeHoldTimeout: '30s',
    stopGracePeriod: '15s',
    defaultCpuMilli: 2000,
    defaultMemoryBytes: 4 * GIB,
    nodeMaxOldSpacePercent: 50,
    defaultDiskQuotaBytes: 10 * GIB,
    defaultLlmTokenQuota: 0,
    maxRunningInstances: 0,
    maxImportArchiveBytes: 512 * MIB,
    outboundHttpProxy: '',
    containerImage: 'localhost/dsh-cloud-guest:latest',
    piEnabled: true,
    piRoamSharingEnabled: false,
    piContainerImage: 'localhost/dsh-cloud-pi:latest',
    superAgentEnabled: false,
    superAgentContainerImage: 'localhost/harness-cloud-superagent:latest',
    superAgentCpuMilli: 0,
    superAgentMemoryBytes: 0,
    superAgentMaxKeepAlive: 0,
    superAgentWebhookMinAwake: '5m',
    defaultWorkspace: 'dsh',
    cubeSandboxTemplateId: '',
    llmProxyContainerHost: 'host.containers.internal',
    llmProxyAllowAllPaths: false,
    allowSelfRegistration: false,
    workspaceShellEnabled: true,
    allowUserLogs: true,
    sessionTtl: '24h',
    rememberSessionTtl: '720h',
    oidcIssuer: '',
    oidcJwksUrl: '',
    oidcAudience: '',
    upstreamLlmBaseUrl: 'https://api.deepseek.com',
    hasMasterDeepSeekApiKey: true,
    masterDeepSeekApiKeyPreview: 'sk-***abcd',
    ...overrides,
  };
}

function makeConfigResponse(overrides = {}) {
  const defaults = makeDynamicConfig();
  return {
    filePath: '/var/lib/dsh-cloud/runtime-config.json',
    fileExists: false,
    runningInstances: 0,
    static: { driver: 'podman' },
    dynamic: { ...defaults },
    defaults,
    overriddenFields: {},
    ...overrides,
  };
}

describe('CONFIG_FIELDS catalog integrity', () => {
  it('contains exactly 43 unique fields across 4 groups with 13 essential fields', () => {
    assert.equal(CONFIG_FIELDS.length, 43);
    assert.equal(Object.keys(FIELD_BY_KEY).length, 43);
    assert.deepEqual(CONFIG_GROUPS, ['lifecycle', 'quotas', 'network', 'auth']);

    const byGroup = CONFIG_GROUPS.map((g) => CONFIG_FIELDS.filter((f) => f.group === g).length);
    assert.deepEqual(byGroup, [8, 11, 13, 11]);
    assert.equal(CONFIG_FIELDS.filter((f) => f.essential).length, 13);

    for (const f of CONFIG_FIELDS) {
      assert.ok(EFFECT_META[f.effect], `missing EFFECT_META for ${f.key}`);
    }
  });
});

describe('validateFieldValue', () => {
  it('validates duration bounds including 300s session TTL floor', () => {
    assert.equal(validateFieldValue(FIELD_BY_KEY.idleTimeout, '30m'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.idleTimeout, '0s'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.idleTimeout, 'bad'), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.sessionTtl, '5m'), '');
    assert.match(validateFieldValue(FIELD_BY_KEY.sessionTtl, '4m'), /300 秒/);
  });

  it('validates cpu, bytes, percent, tokens, and count', () => {
    assert.equal(validateFieldValue(FIELD_BY_KEY.defaultCpuMilli, 100), '');
    assert.equal(validateFieldValue(FIELD_BY_KEY.defaultCpuMilli, 256000), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.defaultCpuMilli, 50), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.defaultCpuMilli, 256001), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.defaultCpuMilli, 100.5), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.defaultMemoryBytes, 64 * MIB), '');
    assert.match(validateFieldValue(FIELD_BY_KEY.defaultMemoryBytes, 32 * MIB), /64 MiB/);
    assert.equal(validateFieldValue(FIELD_BY_KEY.defaultDiskQuotaBytes, 0), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.defaultDiskQuotaBytes, -1), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.nodeMaxOldSpacePercent, 0), '');
    assert.equal(validateFieldValue(FIELD_BY_KEY.nodeMaxOldSpacePercent, 50), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.nodeMaxOldSpacePercent, 9), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.nodeMaxOldSpacePercent, 91), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.defaultLlmTokenQuota, 0), '');
    assert.equal(validateFieldValue(FIELD_BY_KEY.defaultLlmTokenQuota, 100000), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.defaultLlmTokenQuota, -1), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.defaultLlmTokenQuota, 1.5), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.maxRunningInstances, 0), '');
    assert.equal(validateFieldValue(FIELD_BY_KEY.maxRunningInstances, 10000), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.maxRunningInstances, 10001), '');
  });

  it('validates URLs (including outboundHttpProxy SOCKS5), required text, and hostname', () => {
    assert.equal(validateFieldValue(FIELD_BY_KEY.upstreamLlmBaseUrl, 'https://api.deepseek.com'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.upstreamLlmBaseUrl, 'ftp://example.com'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.upstreamLlmBaseUrl, 'not a url'), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.outboundHttpProxy, ''), '');
    assert.equal(validateFieldValue(FIELD_BY_KEY.outboundHttpProxy, 'socks5h://proxy:1080'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.outboundHttpProxy, 'ftp://proxy:21'), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.oidcJwksUrl, 'https://id.example.com/jwks.json'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.oidcJwksUrl, 'socks5://id.example.com/jwks.json'), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.containerImage, 'localhost/dsh:latest'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.containerImage, 'bad image'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.containerImage, '   '), '');

    assert.equal(validateFieldValue(FIELD_BY_KEY.llmProxyContainerHost, 'host.containers.internal'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.llmProxyContainerHost, 'http://host'), '');
    assert.notEqual(validateFieldValue(FIELD_BY_KEY.llmProxyContainerHost, 'host:8080'), '');
  });
});

describe('draft state, dirty detection, validation, and payload builder', () => {
  it('detects dirty fields, null reset semantics, and secret actions', () => {
    const cfg = makeConfigResponse({
      dynamic: makeDynamicConfig({ idleTimeout: '10m', maxRunningInstances: 5 }),
      overriddenFields: { idleTimeout: true, maxRunningInstances: true },
    });
    const draft = createConfigDraft(cfg);
    assert.deepEqual(getDirtyKeys(cfg, draft), []);

    // Modifying a non-secret field marks it dirty
    draft.draftValues.bootTimeout = '60s';
    assert.equal(isFieldDirty('bootTimeout', cfg, draft), true);

    // Pending reset is dirty ONLY when field was overridden
    draft.pendingResets.idleTimeout = true;
    draft.draftValues.idleTimeout = cfg.defaults.idleTimeout;
    draft.pendingResets.wakeHoldTimeout = true; // not overridden in cfg
    assert.equal(isFieldDirty('idleTimeout', cfg, draft), true);
    assert.equal(isFieldDirty('wakeHoldTimeout', cfg, draft), false);

    // Secret action marks masterDeepSeekApiKey dirty
    draft.secretAction = 'set';
    draft.secretDraft = '  sk-live-secret  ';
    assert.equal(isFieldDirty('masterDeepSeekApiKey', cfg, draft), true);

    const dirty = getDirtyKeys(cfg, draft);
    assert.deepEqual(dirty, ['idleTimeout', 'bootTimeout', 'masterDeepSeekApiKey']);

    const payload = buildConfigUpdatePayload(dirty, draft);
    assert.deepEqual(payload, {
      overrides: {
        idleTimeout: null,
        bootTimeout: '60s',
      },
      masterDeepSeekApiKeyAction: 'set',
      masterDeepSeekApiKey: 'sk-live-secret',
    });
    assert.equal('masterDeepSeekApiKey' in payload.overrides, false);
  });

  it('omits masterDeepSeekApiKey value for clear and reset actions', () => {
    const cfg = makeConfigResponse({ overriddenFields: { masterDeepSeekApiKey: true } });
    const draft = createConfigDraft(cfg);
    draft.secretAction = 'clear';
    draft.secretDraft = 'ignored';
    assert.deepEqual(buildConfigUpdatePayload(['masterDeepSeekApiKey'], draft), {
      overrides: {},
      masterDeepSeekApiKeyAction: 'clear',
    });

    draft.secretAction = 'reset';
    assert.deepEqual(buildConfigUpdatePayload(['masterDeepSeekApiKey'], draft), {
      overrides: {},
      masterDeepSeekApiKeyAction: 'reset',
    });
  });

  it('validateDirtyFields skips secret, bool, and pendingResets', () => {
    const cfg = makeConfigResponse({ overriddenFields: { idleTimeout: true } });
    const draft = createConfigDraft(cfg);
    draft.pendingResets.idleTimeout = true;
    draft.draftValues.idleTimeout = 'INVALID_BUT_RESETTING';
    draft.draftValues.allowSelfRegistration = true;
    draft.draftValues.defaultCpuMilli = 50; // invalid
    draft.secretAction = 'clear';

    const { errors, firstInvalidKey } = validateDirtyFields(
      ['idleTimeout', 'allowSelfRegistration', 'defaultCpuMilli', 'masterDeepSeekApiKey'],
      draft,
    );
    assert.equal(firstInvalidKey, 'defaultCpuMilli');
    assert.equal(errors.idleTimeout, undefined);
    assert.equal(errors.allowSelfRegistration, undefined);
    assert.equal(errors.masterDeepSeekApiKey, undefined);
    assert.ok(errors.defaultCpuMilli);
  });
});

describe('display, unit conversion, and filter helpers', () => {
  it('formats default values and secret status text', () => {
    const defaults = makeDynamicConfig();
    assert.equal(formatDefaultValue(FIELD_BY_KEY.defaultCpuMilli, defaults), '2 vCPU (2000 mCPU)');
    assert.equal(formatDefaultValue(FIELD_BY_KEY.defaultMemoryBytes, defaults), '4 GiB');
    assert.equal(formatDefaultValue(FIELD_BY_KEY.defaultLlmTokenQuota, defaults), '0（不限制）');
    assert.equal(formatDefaultValue(FIELD_BY_KEY.allowSelfRegistration, defaults), '关闭');
    assert.equal(formatDefaultValue(FIELD_BY_KEY.oidcIssuer, defaults), '（空）');
    assert.equal(formatDefaultValue(FIELD_BY_KEY.masterDeepSeekApiKey, defaults), '已配置 (sk-***abcd)');
    assert.equal(
      formatDefaultValue(FIELD_BY_KEY.masterDeepSeekApiKey, makeDynamicConfig({ hasMasterDeepSeekApiKey: false })),
      '未设置',
    );

    assert.equal(formatSecretStatusText(defaults, 'keep'), '已设 sk-***abcd');
    assert.equal(formatSecretStatusText(defaults, 'set'), '待写入新密钥');
    assert.equal(formatSecretStatusText(defaults, 'clear'), '待清空密钥');
    assert.equal(formatSecretStatusText(defaults, 'reset'), '待恢复启动默认');
  });

  it('converts vCPU and bytes inputs safely and rejects blank bytes strings', () => {
    assert.equal(parseCpuVcpuToMilli('2.5'), 2500);
    assert.equal(parseCpuVcpuToMilli('0'), 0);
    assert.equal(parseCpuVcpuToMilli(''), -1);
    assert.equal(parseCpuVcpuToMilli('abc'), -1);
    assert.notEqual(
      validateFieldValue(FIELD_BY_KEY.superAgentCpuMilli, parseCpuVcpuToMilli('')),
      '',
    );
    assert.equal(parseBytesInput('2', 'GiB'), 2 * GIB);
    assert.equal(parseBytesInput('128', 'MiB'), 128 * MIB);
    assert.equal(parseBytesInput('0', 'GiB'), 0);
    assert.equal(parseBytesInput(0, 'GiB'), 0);
    assert.equal(parseBytesInput('', 'GiB'), -1);
    assert.equal(parseBytesInput('   ', 'MiB'), -1);
    assert.equal(parseBytesInput('abc', 'GiB'), -1);
    assert.notEqual(
      validateFieldValue(FIELD_BY_KEY.defaultDiskQuotaBytes, parseBytesInput('', 'GiB')),
      '',
    );
  });

  it('handles search, group visibility, and driver-ignored flags', () => {
    assert.equal(matchesConfigSearch(FIELD_BY_KEY.idleTimeout, 'HARNESS_CLOUD_IDLE'), true);
    assert.equal(matchesConfigSearch(FIELD_BY_KEY.idleTimeout, '休眠'), true);
    assert.equal(matchesConfigSearch(FIELD_BY_KEY.idleTimeout, 'oidc'), false);

    assert.equal(isConfigGroupVisible('quotas', 'resources', ''), true);
    assert.equal(isConfigGroupVisible('network', 'resources', ''), true);
    assert.equal(isConfigGroupVisible('auth', 'resources', ''), false);
    assert.equal(isConfigGroupVisible('auth', 'essential', 'oidc'), true);
    assert.equal(isConfigGroupVisible('lifecycle', 'all', ''), true);

    assert.equal(isDriverIgnoredField('containerImage', 'podman'), false);
    assert.equal(isDriverIgnoredField('containerImage', 'local'), true);
    assert.equal(isDriverIgnoredField('piRoamSharingEnabled', 'podman'), false);
    assert.equal(isDriverIgnoredField('piRoamSharingEnabled', 'local'), true);
    assert.equal(isDriverIgnoredField('cubeSandboxTemplateId', 'cubesandbox'), false);
    assert.equal(isDriverIgnoredField('cubeSandboxTemplateId', 'podman'), true);
    assert.equal(isDriverIgnoredField('defaultCpuMilli', 'local'), true);
    assert.equal(isDriverIgnoredField('defaultCpuMilli', 'podman'), false);
  });
});
