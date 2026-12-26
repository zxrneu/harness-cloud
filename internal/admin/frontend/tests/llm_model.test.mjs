import { describe, it } from 'node:test';
import assert from 'node:assert/strict';

import {
  LEVELS,
  LLM_PRESETS,
  buildUpsertProviderPayload,
  defaultReasoningRows,
  filterDiscoveredModels,
  fromApiModel,
  getLLMPreset,
  mergeDiscoveredModels,
  newEmptyModel,
  nextUnusedReasoningLevel,
  normalizeImportErrorResponse,
  parseImportJSONText,
  toApiModel,
} from '../../assets/llm_model.js';

describe('LEVELS, defaultReasoningRows, and nextUnusedReasoningLevel', () => {
  it('preserves canonical 7-level ordering and fresh default rows', () => {
    assert.deepEqual(LEVELS, ['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']);

    const a = defaultReasoningRows();
    const b = defaultReasoningRows();
    assert.deepEqual(a, [
      { level: 'low', value: 'low' },
      { level: 'medium', value: 'medium' },
      { level: 'high', value: 'high' },
    ]);
    a[0].value = 'mutated';
    assert.equal(b[0].value, 'low');
  });

  it('picks the next unused reasoning level in canonical order', () => {
    assert.equal(nextUnusedReasoningLevel([]), 'off');
    assert.equal(nextUnusedReasoningLevel([{ level: 'off', value: '' }]), 'minimal');
    assert.equal(nextUnusedReasoningLevel(defaultReasoningRows()), 'off');
    assert.equal(
      nextUnusedReasoningLevel(LEVELS.map((level) => ({ level, value: level }))),
      null,
    );
  });
});

describe('LLM_PRESETS and getLLMPreset', () => {
  it('exposes all 4 presets with exact fields and rejects unknown/prototype keys', () => {
    assert.deepEqual(Object.keys(LLM_PRESETS), ['deepseek', 'openai', 'anthropic', 'gemini']);

    const ds = getLLMPreset('deepseek');
    assert.equal(ds.providerId, 'deepseek-corp');
    assert.equal(ds.protocol, 'anthropic-messages');
    assert.equal(ds.baseUrl, 'https://api.deepseek.com/anthropic');
    assert.equal(ds.models.length, 2);
    assert.equal(ds.models[1].reasoningEnabled, true);
    assert.equal(ds.models[1].reasoningRows.length, 3);

    assert.equal(getLLMPreset('openai').protocol, 'openai-completions');
    assert.equal(getLLMPreset('anthropic').models[0].id, 'claude-sonnet-4-6');
    assert.equal(getLLMPreset('gemini').protocol, 'google-generative-ai');

    assert.equal(getLLMPreset('unknown'), null);
    assert.equal(getLLMPreset(''), null);
    assert.equal(getLLMPreset('toString'), null);
    assert.equal(getLLMPreset('constructor'), null);
    assert.equal(getLLMPreset('__proto__'), null);
  });

  it('deep-clones preset models so in-place UI edits cannot pollute presets', () => {
    const first = getLLMPreset('deepseek');
    first.models[0].id = 'hacked';
    first.models[0].input.push('image');
    first.models[1].reasoningRows[0].value = 'hacked';

    const second = getLLMPreset('deepseek');
    assert.equal(second.models[0].id, 'deepseek-chat');
    assert.deepEqual(second.models[0].input, ['text']);
    assert.equal(second.models[1].reasoningRows[0].value, 'low');
  });
});

describe('newEmptyModel, fromApiModel, and toApiModel', () => {
  it('creates fresh empty draft models', () => {
    const a = newEmptyModel();
    const b = newEmptyModel();
    assert.deepEqual(a, {
      id: '',
      name: '',
      contextWindow: 128000,
      maxTokens: 8192,
      input: ['text'],
      reasoningEnabled: false,
      reasoningRows: [],
    });
    a.input.push('image');
    assert.deepEqual(b.input, ['text']);
  });

  it('converts API models to draft models preserving 0 and canonical reasoning order', () => {
    const minimal = fromApiModel({ id: 'm1' });
    assert.deepEqual(minimal, {
      id: 'm1',
      name: '',
      contextWindow: '',
      maxTokens: '',
      input: ['text'],
      reasoningEnabled: false,
      reasoningRows: [],
    });

    const explicitZero = fromApiModel({ id: 'm0', contextWindow: 0, maxTokens: 0, input: [] });
    assert.equal(explicitZero.contextWindow, 0);
    assert.equal(explicitZero.maxTokens, 0);
    assert.deepEqual(explicitZero.input, ['text']);

    const apiInput = ['text', 'image'];
    const ordered = fromApiModel({
      id: 'r1',
      name: 'Reasoner',
      contextWindow: 128000,
      maxTokens: 32768,
      input: apiInput,
      reasoningEfforts: { high: 'h', bogus: 'ignore', off: '', low: 'l' },
    });
    ordered.input.push('audio');
    assert.deepEqual(apiInput, ['text', 'image']);
    assert.equal(ordered.reasoningEnabled, true);
    assert.deepEqual(ordered.reasoningRows, [
      { level: 'off', value: '' },
      { level: 'low', value: 'l' },
      { level: 'high', value: 'h' },
    ]);

    const onlyBogus = fromApiModel({ id: 'b1', reasoningEfforts: { bogus: 'x' } });
    assert.equal(onlyBogus.reasoningEnabled, false);
    assert.deepEqual(onlyBogus.reasoningRows, []);
  });

  it('converts draft models back to API specs with exact trimming and reasoning semantics', () => {
    const spec = toApiModel({
      id: '  deepseek-reasoner  ',
      name: '   ',
      contextWindow: '128000',
      maxTokens: '0',
      input: [],
      reasoningEnabled: true,
      reasoningRows: [
        { level: 'off', value: '   ' },
        { level: 'low', value: '  ' },
        { level: 'high', value: '  max_effort  ' },
      ],
    });
    assert.deepEqual(spec, {
      id: 'deepseek-reasoner',
      input: ['text'],
      contextWindow: 128000,
      reasoningEfforts: {
        off: '',
        low: 'low',
        high: 'max_effort',
      },
    });
    assert.equal('name' in spec, false);
    assert.equal('maxTokens' in spec, false);

    // Disabled reasoning omits reasoningEfforts even when rows exist
    const disabled = toApiModel({
      id: 'm1',
      name: 'Model 1',
      contextWindow: -5,
      maxTokens: 'abc',
      input: ['text', 'image'],
      reasoningEnabled: false,
      reasoningRows: [{ level: 'low', value: 'low' }],
    });
    assert.deepEqual(disabled, {
      id: 'm1',
      name: 'Model 1',
      input: ['text', 'image'],
    });
    assert.equal('reasoningEfforts' in disabled, false);

    // Round-trip canonical spec
    const canonical = {
      id: 'claude-sonnet-4-6',
      name: 'Claude Sonnet 4.6',
      contextWindow: 200000,
      maxTokens: 16384,
      input: ['text', 'image'],
      reasoningEfforts: { off: '', low: 'low', high: 'high' },
    };
    assert.deepEqual(toApiModel(fromApiModel(canonical)), canonical);
  });
});

describe('buildUpsertProviderPayload & discovery helpers', () => {
  it('trims provider fields, keeps empty apiKey, and filters blank model IDs', () => {
    const payload = buildUpsertProviderPayload(
      {
        displayName: '  Corp LLM  ',
        protocol: 'openai-completions',
        baseUrl: '  https://api.example.com/v1  ',
        apiKey: '   ',
        enabled: true,
        isDefault: false,
        defaultModelId: 'gpt-4o',
      },
      [newEmptyModel(), fromApiModel({ id: 'gpt-4o', name: 'GPT-4o', contextWindow: 128000 })],
    );
    assert.deepEqual(payload, {
      displayName: 'Corp LLM',
      protocol: 'openai-completions',
      baseUrl: 'https://api.example.com/v1',
      apiKey: '',
      models: [{ id: 'gpt-4o', name: 'GPT-4o', contextWindow: 128000, input: ['text'] }],
      enabled: true,
      isDefault: false,
      defaultModelId: 'gpt-4o',
    });
  });

  it('filters and merges discovered models cleanly without mutating inputs', () => {
    const discovered = [
      { id: 'deepseek-chat', name: 'DeepSeek Chat' },
      { id: 'deepseek-reasoner', name: 'DeepSeek Reasoner' },
      { id: 'gpt-4o', name: 'OpenAI Flagship' },
    ];
    assert.equal(filterDiscoveredModels(discovered, '').length, 3);
    assert.deepEqual(
      filterDiscoveredModels(discovered, '  FLAGSHIP ').map((m) => m.id),
      ['gpt-4o'],
    );

    const existingDraft = [newEmptyModel(), fromApiModel({ id: 'deepseek-chat', name: 'Custom Chat' })];
    const merged = mergeDiscoveredModels(existingDraft, discovered, [
      'deepseek-chat',
      'gpt-4o',
      'gpt-4o',
      'non-existent',
    ]);
    assert.equal(existingDraft.length, 2); // input untouched
    assert.deepEqual(
      merged.map((m) => m.id),
      ['deepseek-chat', 'gpt-4o'],
    );
    assert.equal(merged[0].name, 'Custom Chat');
  });
});

describe('parseImportJSONText & normalizeImportErrorResponse', () => {
  it('validates import JSON text with exact Chinese error messages', () => {
    assert.deepEqual(parseImportJSONText('   '), {
      ok: false,
      message: '请先选择 .json 文件或粘贴统一 LLM 配置 JSON',
    });

    const badSyntax = parseImportJSONText('{');
    assert.equal(badSyntax.ok, false);
    assert.ok(badSyntax.message.startsWith('JSON 语法错误：'));

    for (const nonObj of ['null', '123', '"str"', 'true', '[]']) {
      assert.deepEqual(parseImportJSONText(nonObj), {
        ok: false,
        message: '根节点必须是 JSON 对象（包含 providers 数组）',
      });
    }

    for (const noArr of ['{}', '{"providers":null}', '{"providers":{}}']) {
      assert.deepEqual(parseImportJSONText(noArr), {
        ok: false,
        message: '缺少 providers 数组字段',
      });
    }

    for (const badVer of ['{"schemaVersion":0,"providers":[]}', '{"schemaVersion":-1,"providers":[]}', '{"schemaVersion":1.5,"providers":[]}', '{"schemaVersion":"1","providers":[]}', '{"schemaVersion":null,"providers":[]}']) {
      assert.deepEqual(parseImportJSONText(badVer), {
        ok: false,
        message: 'schemaVersion 必须是正整数（当前支持 1）',
      });
    }

    assert.deepEqual(parseImportJSONText('{"providers":[]}'), {
      ok: true,
      payload: { schemaVersion: 0, providers: [] },
    });
    assert.deepEqual(parseImportJSONText('{"schemaVersion":1,"providers":[{"providerId":"a"}]}'), {
      ok: true,
      payload: { schemaVersion: 1, providers: [{ providerId: 'a' }] },
    });
    assert.deepEqual(parseImportJSONText('{"schemaVersion":2,"providers":[]}'), {
      ok: true,
      payload: { schemaVersion: 2, providers: [] },
    });
  });

  it('normalizes structured, top-level, and empty import error responses', () => {
    const structured = [{ index: 0, providerId: 'p1', message: 'invalid url' }];
    assert.deepEqual(normalizeImportErrorResponse({ errors: structured }, 400, '校验失败'), structured);
    assert.deepEqual(normalizeImportErrorResponse({ error: 'bad mode' }, 400, '校验失败'), [
      { index: -1, message: 'bad mode' },
    ]);
    assert.deepEqual(normalizeImportErrorResponse({}, 400, '校验失败'), [
      { index: -1, message: '校验失败 (HTTP 400)' },
    ]);
    assert.deepEqual(normalizeImportErrorResponse(null, 500, '导入失败'), [
      { index: -1, message: '导入失败 (HTTP 500)' },
    ]);
  });
});
