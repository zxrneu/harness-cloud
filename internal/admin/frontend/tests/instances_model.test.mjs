import { describe, it } from 'node:test';
import assert from 'node:assert/strict';

import { GIB, MIB } from '../../assets/format.js';
import {
  POLL_INTERVAL_MS,
  TENANT_ID_RE,
  computeQuotaBar,
  matchesInstanceFilter,
  stateBadgeClass,
  stateLabel,
  validateCreateTenantInput,
  validateQuotaUpdateInput,
} from '../../assets/instances_model.js';
import { filterUsers } from '../../assets/users.js';

describe('instances_model constants & state formatting', () => {
  it('validates tenant ID regex and poll interval', () => {
    assert.equal(POLL_INTERVAL_MS, 5000);
    for (const valid of ['a', 'alice', 'dev-01_x', 'a'.repeat(63)]) {
      assert.equal(TENANT_ID_RE.test(valid), true, `expected valid: ${valid}`);
    }
    for (const invalid of ['', '-bad', '_bad', 'Upper', 'a/b', 'a b', 'a'.repeat(64)]) {
      assert.equal(TENANT_ID_RE.test(invalid), false, `expected invalid: ${invalid}`);
    }
  });

  it('maps all 4 InstanceState values to labels and badge classes', () => {
    assert.equal(stateLabel('running'), '运行中');
    assert.equal(stateLabel('starting'), '启动中');
    assert.equal(stateLabel('stopping'), '停止中');
    assert.equal(stateLabel('stopped'), '已停止');

    assert.equal(stateBadgeClass('running'), 'state-badge state-running');
    assert.equal(stateBadgeClass('starting'), 'state-badge state-starting');
    assert.equal(stateBadgeClass('stopping'), 'state-badge state-stopping');
    assert.equal(stateBadgeClass('stopped'), 'state-badge state-stopped');
  });
});

describe('matchesInstanceFilter', () => {
  const sample = [
    { tenantId: 'alice', state: 'running', driver: 'podman', nodeId: 'node-a', runtimeId: 'ctr-1234' },
    { tenantId: 'bob', state: 'stopped', driver: 'local', nodeId: 'node-b' },
    { tenantId: 'carol', state: 'starting', driver: 'cubesandbox', nodeId: 'node-a', runtimeId: 'sbx-99' },
    { tenantId: 'dave', state: 'stopping', driver: 'firecracker', nodeId: 'node-c' },
  ];

  it('filters by state tabs including transitioning (starting + stopping)', () => {
    assert.equal(sample.filter((i) => matchesInstanceFilter(i, 'all', '')).length, 4);
    assert.deepEqual(
      sample.filter((i) => matchesInstanceFilter(i, 'running', '')).map((i) => i.tenantId),
      ['alice'],
    );
    assert.deepEqual(
      sample.filter((i) => matchesInstanceFilter(i, 'stopped', '')).map((i) => i.tenantId),
      ['bob'],
    );
    assert.deepEqual(
      sample.filter((i) => matchesInstanceFilter(i, 'transitioning', '')).map((i) => i.tenantId),
      ['carol', 'dave'],
    );
  });

  it('matches case-insensitively across tenantId, runtimeId, nodeId, and driver', () => {
    assert.deepEqual(
      sample.filter((i) => matchesInstanceFilter(i, 'all', '  CTR-12 ')).map((i) => i.tenantId),
      ['alice'],
    );
    assert.deepEqual(
      sample.filter((i) => matchesInstanceFilter(i, 'all', 'FIRECRACKER')).map((i) => i.tenantId),
      ['dave'],
    );
    assert.deepEqual(
      sample.filter((i) => matchesInstanceFilter(i, 'all', 'node-a')).map((i) => i.tenantId),
      ['alice', 'carol'],
    );
    assert.deepEqual(
      sample.filter((i) => matchesInstanceFilter(i, 'running', 'node-a')).map((i) => i.tenantId),
      ['alice'],
    );
  });
});

describe('computeQuotaBar', () => {
  it('returns null when quota is 0 or invalid and clamps negative/overflow usage', () => {
    assert.equal(computeQuotaBar(100, 0), null);
    assert.equal(computeQuotaBar(100, -10), null);
    assert.equal(computeQuotaBar(100, Number.NaN), null);

    assert.deepEqual(computeQuotaBar(-50, 100), { pct: 0, level: '', fillClass: 'quota-bar-fill' });
    assert.deepEqual(computeQuotaBar(150, 100), { pct: 100, level: 'danger', fillClass: 'quota-bar-fill is-danger' });
  });

  it('preserves 80% token warning threshold and 85% disk warning threshold', () => {
    assert.deepEqual(computeQuotaBar(79, 100, 80), { pct: 79, level: '', fillClass: 'quota-bar-fill' });
    assert.deepEqual(computeQuotaBar(80, 100, 80), { pct: 80, level: 'warn', fillClass: 'quota-bar-fill is-warn' });
    assert.deepEqual(computeQuotaBar(100, 100, 80), { pct: 100, level: 'danger', fillClass: 'quota-bar-fill is-danger' });

    assert.deepEqual(computeQuotaBar(84, 100, 85), { pct: 84, level: '', fillClass: 'quota-bar-fill' });
    assert.deepEqual(computeQuotaBar(85, 100, 85), { pct: 85, level: 'warn', fillClass: 'quota-bar-fill is-warn' });
    assert.deepEqual(computeQuotaBar(100, 100, 85), { pct: 100, level: 'danger', fillClass: 'quota-bar-fill is-danger' });
  });
});

describe('validateCreateTenantInput & validateQuotaUpdateInput', () => {
  it('validates minimal and full create-tenant inputs', () => {
    assert.deepEqual(
      validateCreateTenantInput({
        tenantId: '  alice-01  ',
        tokenQuotaRaw: '',
        diskNumRaw: '',
        diskUnit: 'GiB',
        startNow: false,
      }),
      { ok: true, payload: { tenantId: 'alice-01', startNow: false } },
    );

    assert.deepEqual(
      validateCreateTenantInput({
        tenantId: 'bob',
        tokenQuotaRaw: '500000',
        diskNumRaw: '2.5',
        diskUnit: 'GiB',
        startNow: true,
      }),
      {
        ok: true,
        payload: {
          tenantId: 'bob',
          llmTokenQuota: 500000,
          diskQuotaBytes: Math.round(2.5 * GIB),
          startNow: true,
        },
      },
    );

    assert.deepEqual(
      validateCreateTenantInput({
        tenantId: 'carol',
        tokenQuotaRaw: '0',
        diskNumRaw: '256',
        diskUnit: 'MiB',
        startNow: false,
      }),
      {
        ok: true,
        payload: {
          tenantId: 'carol',
          llmTokenQuota: 0,
          diskQuotaBytes: 256 * MIB,
          startNow: false,
        },
      },
    );
  });

  it('returns field-scoped errors for invalid create-tenant inputs', () => {
    const badId = validateCreateTenantInput({
      tenantId: 'Bad_ID',
      tokenQuotaRaw: '',
      diskNumRaw: '',
      diskUnit: 'GiB',
      startNow: false,
    });
    assert.equal(badId.ok, false);
    assert.equal(badId.field, 'tenantId');

    const badTok = validateCreateTenantInput({
      tenantId: 'alice',
      tokenQuotaRaw: '12.5',
      diskNumRaw: '',
      diskUnit: 'GiB',
      startNow: false,
    });
    assert.equal(badTok.ok, false);
    assert.equal(badTok.field, 'tokenQuota');

    const badDisk = validateCreateTenantInput({
      tenantId: 'alice',
      tokenQuotaRaw: '',
      diskNumRaw: '-1',
      diskUnit: 'GiB',
      startNow: false,
    });
    assert.equal(badDisk.ok, false);
    assert.equal(badDisk.field, 'diskQuota');
  });

  it('validates quota updates including empty string -> 0 and unit conversion', () => {
    assert.deepEqual(validateQuotaUpdateInput('', '', 'GiB'), {
      ok: true,
      llmTokenQuota: 0,
      diskQuotaBytes: 0,
    });
    assert.deepEqual(validateQuotaUpdateInput('10000', '1.5', 'GiB'), {
      ok: true,
      llmTokenQuota: 10000,
      diskQuotaBytes: Math.round(1.5 * GIB),
    });
    assert.deepEqual(validateQuotaUpdateInput('0', '512', 'MiB'), {
      ok: true,
      llmTokenQuota: 0,
      diskQuotaBytes: 512 * MIB,
    });
    assert.equal(validateQuotaUpdateInput('-1', '1', 'GiB').ok, false);
    assert.equal(validateQuotaUpdateInput('1.5', '1', 'GiB').ok, false);
    assert.equal(validateQuotaUpdateInput('0', '-2', 'MiB').ok, false);
  });
});

describe('filterUsers (imported cleanly from compiled users.js with zero DOM side effects)', () => {
  const users = [
    { username: 'alice', displayName: 'Alice Wang', email: 'alice@corp.dev', status: 'active' },
    { username: 'bob', displayName: '', email: '', status: 'disabled' },
    { username: 'carol', displayName: 'Carol Li', email: 'carol@example.com', status: 'active' },
  ];

  it('filters by status and searches username, displayName, and email', () => {
    assert.equal(filterUsers(users, 'all', '').length, 3);
    assert.deepEqual(
      filterUsers(users, 'active', '').map((u) => u.username),
      ['alice', 'carol'],
    );
    assert.deepEqual(
      filterUsers(users, 'disabled', '').map((u) => u.username),
      ['bob'],
    );
    assert.deepEqual(
      filterUsers(users, 'all', '  WANG ').map((u) => u.username),
      ['alice'],
    );
    assert.deepEqual(
      filterUsers(users, 'all', 'example.com').map((u) => u.username),
      ['carol'],
    );
    assert.deepEqual(
      filterUsers(users, 'active', 'bob').map((u) => u.username),
      [],
    );
  });
});
