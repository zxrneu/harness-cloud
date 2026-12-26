import { describe, it } from 'node:test';
import assert from 'node:assert/strict';

import {
  GIB,
  MIB,
  errorMessage,
  esc,
  formatAbsoluteTime,
  formatBytesCompact,
  formatBytesHuman,
  formatDurationCanonical,
  formatNodeHeapReadout,
  formatRelativeTime,
  formatTokensCompact,
  formatUptime,
  parseDownloadFilename,
  parseGoDurationToSeconds,
  splitBytesDisplay,
  splitDurationDisplay,
} from '../../assets/format.js';

describe('format.js constants & escaping', () => {
  it('defines exact binary MIB and GIB', () => {
    assert.equal(MIB, 1024 * 1024);
    assert.equal(GIB, 1024 * 1024 * 1024);
  });

  it('escapes HTML special characters and nullish values', () => {
    assert.equal(esc(null), '');
    assert.equal(esc(undefined), '');
    assert.equal(esc(42), '42');
    assert.equal(esc(`<div class="x" data-a='1'>&</div>`), '&lt;div class=&quot;x&quot; data-a=&#39;1&#39;&gt;&amp;&lt;/div&gt;');
  });

  it('extracts readable error messages', () => {
    assert.equal(errorMessage(new Error('boom')), 'boom');
    assert.equal(errorMessage('plain text'), 'plain text');
    assert.equal(errorMessage(404), '404');
  });
});

describe('duration helpers', () => {
  it('parses single and compound Go durations', () => {
    assert.equal(parseGoDurationToSeconds(''), null);
    assert.equal(parseGoDurationToSeconds(null), null);
    assert.equal(parseGoDurationToSeconds('500ms'), 0.5);
    assert.equal(parseGoDurationToSeconds('30s'), 30);
    assert.equal(parseGoDurationToSeconds('15m'), 900);
    assert.equal(parseGoDurationToSeconds('2h'), 7200);
    assert.equal(parseGoDurationToSeconds('1h30m15s'), 5415);
    assert.equal(parseGoDurationToSeconds('1.5h'), 5400);
    assert.equal(parseGoDurationToSeconds('-5s'), null);
    assert.equal(parseGoDurationToSeconds('120'), null);
    assert.equal(parseGoDurationToSeconds('5d'), null);
    assert.equal(parseGoDurationToSeconds('1h2x'), null);
  });

  it('splits durations into display number + unit', () => {
    assert.deepEqual(splitDurationDisplay(''), { num: 15, unit: 's' });
    assert.deepEqual(splitDurationDisplay('0s'), { num: 15, unit: 's' });
    assert.deepEqual(splitDurationDisplay('2h'), { num: 2, unit: 'h' });
    assert.deepEqual(splitDurationDisplay('7200s'), { num: 2, unit: 'h' });
    assert.deepEqual(splitDurationDisplay('15m'), { num: 15, unit: 'm' });
    assert.deepEqual(splitDurationDisplay('90m'), { num: 90, unit: 'm' });
    assert.deepEqual(splitDurationDisplay('45s'), { num: 45, unit: 's' });
    assert.deepEqual(splitDurationDisplay('1m30s'), { num: 90, unit: 's' });
  });

  it('formats canonical Go durations', () => {
    assert.equal(formatDurationCanonical('', 's'), '');
    assert.equal(formatDurationCanonical(0, 'm'), '');
    assert.equal(formatDurationCanonical(-5, 's'), '');
    assert.equal(formatDurationCanonical('NaN', 's'), '');
    assert.equal(formatDurationCanonical(60, 's'), '1m');
    assert.equal(formatDurationCanonical(60, 'm'), '1h');
    assert.equal(formatDurationCanonical(2, 'h'), '2h');
    assert.equal(formatDurationCanonical(90, 's'), '90s');
  });
});

describe('byte, heap, and token formatters', () => {
  it('splits bytes for inputs with preferredUnit and <= 0 guards', () => {
    assert.deepEqual(splitBytesDisplay(0), { num: 0, unit: 'GiB' });
    assert.deepEqual(splitBytesDisplay(0, 'MiB'), { num: 0, unit: 'MiB' });
    assert.deepEqual(splitBytesDisplay(-100, 'MiB'), { num: 0, unit: 'MiB' });
    assert.deepEqual(splitBytesDisplay(Number.NaN), { num: 0, unit: 'GiB' });
    assert.deepEqual(splitBytesDisplay(4 * GIB), { num: 4, unit: 'GiB' });
    assert.deepEqual(splitBytesDisplay(512 * MIB), { num: 512, unit: 'MiB' });
    assert.deepEqual(splitBytesDisplay(Math.round(1.5 * GIB)), { num: 1536, unit: 'MiB' });
    assert.deepEqual(splitBytesDisplay(Math.round(1.5 * GIB) + 12345), { num: 1.5, unit: 'GiB' });
    assert.deepEqual(splitBytesDisplay(100 * 1024), { num: 0.1, unit: 'MiB' });
  });

  it('formats human bytes for config display vs compact bytes for instance UI', () => {
    assert.equal(formatBytesHuman(0), '0（不限制）');
    assert.equal(formatBytesHuman(2 * GIB), '2 GiB');
    assert.equal(formatBytesHuman(256 * MIB), '256 MiB');
    assert.equal(formatBytesHuman(Math.round(2.5 * GIB) + 1), '2.50 GiB');

    assert.equal(formatBytesCompact(0), '0 B');
    assert.equal(formatBytesCompact(-5), '0 B');
    assert.equal(formatBytesCompact(512), '512 B');
    assert.equal(formatBytesCompact(2048), '2.0 KiB');
    assert.equal(formatBytesCompact(64 * MIB), '64 MiB');
    assert.equal(formatBytesCompact(Math.round(1.5 * MIB)), '1.5 MiB');
    assert.equal(formatBytesCompact(2 * GIB), '2 GiB');
    assert.equal(formatBytesCompact(Math.round(1.25 * GIB)), '1.25 GiB');
  });

  it('formats Node heap readout with bounds and clamping', () => {
    assert.equal(formatNodeHeapReadout(4 * GIB, 5), '无效百分比（需为 0 或 10–90）');
    assert.equal(formatNodeHeapReadout(4 * GIB, 95), '无效百分比（需为 0 或 10–90）');
    assert.equal(formatNodeHeapReadout(4 * GIB, 50.5), '无效百分比（需为 0 或 10–90）');
    assert.equal(formatNodeHeapReadout(4 * GIB, 0), '自动（不注入 --max-old-space-size）');
    assert.equal(formatNodeHeapReadout(0, 50), '50%');
    assert.equal(formatNodeHeapReadout(4 * GIB, 50), '≈ --max-old-space-size=2048 MiB');
    assert.equal(formatNodeHeapReadout(512 * MIB, 10), '≈ --max-old-space-size=256 MiB');
    assert.equal(formatNodeHeapReadout(128 * MIB, 50), '≈ --max-old-space-size=128 MiB');
  });

  it('formats compact token counts', () => {
    assert.equal(formatTokensCompact(0), '0');
    assert.equal(formatTokensCompact(-1), '0');
    assert.equal(formatTokensCompact(9500), '9,500');
    assert.equal(formatTokensCompact(15_400), '15.4K');
    assert.equal(formatTokensCompact(2_500_000), '2.50M');
    assert.equal(formatTokensCompact(1_250_000_000), '1.25B');
  });
});

describe('download filename and time formatters', () => {
  it('parses Content-Disposition filenames with fallback', () => {
    assert.equal(parseDownloadFilename(null, 'fallback.json'), 'fallback.json');
    assert.equal(
      parseDownloadFilename('attachment; filename="dsh-cloud-llm-providers-20261226-120000.json"', 'fallback.json'),
      'dsh-cloud-llm-providers-20261226-120000.json',
    );
    assert.equal(parseDownloadFilename('attachment; filename=test.json; size=12', 'fallback.json'), 'test.json');
    assert.equal(parseDownloadFilename('attachment', 'fallback.json'), 'fallback.json');
  });

  it('formats absolute time with custom fallback and epoch rejection', () => {
    assert.equal(formatAbsoluteTime(undefined), '—');
    assert.equal(formatAbsoluteTime('', '从未登录'), '从未登录');
    assert.equal(formatAbsoluteTime('not-a-date', '从未登录'), '从未登录');
    assert.equal(formatAbsoluteTime('1970-01-01T00:00:00Z', '从未登录'), '从未登录');
    assert.equal(formatAbsoluteTime('0001-01-01T00:00:00Z'), '—');
    const formatted = formatAbsoluteTime('2026-06-15T10:30:00Z');
    assert.notEqual(formatted, '—');
    assert.match(formatted, /2026/);
  });

  it('formats relative time deterministically with nowMs', () => {
    const now = Date.parse('2026-06-15T12:00:00Z');
    assert.equal(formatRelativeTime(undefined, now), '—');
    assert.equal(formatRelativeTime('1970-01-01T00:00:00Z', now), '—');
    assert.equal(formatRelativeTime('2026-06-15T11:59:55Z', now), '刚刚');
    assert.equal(formatRelativeTime('2026-06-15T12:00:05Z', now), '即将');
    const pastMin = formatRelativeTime('2026-06-15T11:55:00Z', now);
    assert.ok(pastMin.includes('5') && pastMin.includes('分钟'), `unexpected relative time: ${pastMin}`);
    const futureHr = formatRelativeTime('2026-06-15T14:00:00Z', now);
    assert.ok(futureHr.includes('2') && futureHr.includes('小时'), `unexpected relative time: ${futureHr}`);
  });

  it('formats uptime deterministically with nowMs', () => {
    const now = Date.parse('2026-06-15T12:00:00Z');
    assert.equal(formatUptime(undefined, now), '');
    assert.equal(formatUptime('invalid', now), '');
    assert.equal(formatUptime('2026-06-15T11:59:15Z', now), '45s');
    assert.equal(formatUptime('2026-06-15T11:42:00Z', now), '18m');
    assert.equal(formatUptime('2026-06-15T09:45:00Z', now), '2h 15m');
    assert.equal(formatUptime('2026-06-13T07:00:00Z', now), '2d 5h');
  });
});
