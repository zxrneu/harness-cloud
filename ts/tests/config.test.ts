import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, expect, it } from 'vitest';
import {
  defaultConfig,
  isPublicHttps,
  parseCliArgs,
  publicAuthority,
  validateConfig,
} from '../src/config/config.js';
import { formatGoDuration, parseGoDuration } from '../src/config/duration.js';
import {
  RUNTIME_CONFIG_FILENAME,
  RuntimeStore,
  clearOverrideField,
  overriddenMap,
} from '../src/config/runtime-store.js';

const tmpDirs: string[] = [];
function makeTmpDir(): string {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-cfg-'));
  tmpDirs.push(dir);
  return dir;
}

afterEach(() => {
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('duration', () => {
  it('parses and formats Go duration strings', () => {
    expect(parseGoDuration('10m')).toBe(600_000);
    expect(parseGoDuration('15s')).toBe(15_000);
    expect(parseGoDuration('1h30m')).toBe(5_400_000);
    expect(parseGoDuration('250ms')).toBe(250);
    expect(parseGoDuration('0')).toBe(0);
    expect(() => parseGoDuration('')).toThrow();
    expect(() => parseGoDuration('10x')).toThrow();

    expect(formatGoDuration(3_600_000)).toBe('1h');
    expect(formatGoDuration(1_200_000)).toBe('20m');
    expect(formatGoDuration(15_000)).toBe('15s');
    expect(formatGoDuration(90_000)).toBe('90s');
    expect(formatGoDuration(1_500)).toBe('1.5s');
    expect(formatGoDuration(250)).toBe('250ms');
  });
});

describe('config validation & CLI args', () => {
  it('validates defaults and rejects invalid configurations', () => {
    const dir = makeTmpDir();
    const cfg = validateConfig({
      ...defaultConfig({}),
      dataDir: dir,
      publicBaseUrl: 'https://cloud.example.com/',
    });
    expect(cfg.publicBaseUrl).toBe('https://cloud.example.com');
    expect(publicAuthority(cfg)).toBe('cloud.example.com');
    expect(isPublicHttps(cfg)).toBe(true);
    expect(cfg.authSigningSecret.length).toBeGreaterThan(20);
    expect(cfg.adminPassword).toBe('admin123');

    expect(() =>
      validateConfig({
        ...defaultConfig({}),
        dataDir: dir,
        allowDevLogin: false,
        authSigningSecret: '',
      }),
    ).toThrow(/DSH_CLOUD_AUTH_SECRET/);

    expect(() =>
      validateConfig({
        ...defaultConfig({}),
        dataDir: dir,
        hostDataDir: 'relative/path',
      }),
    ).toThrow(/absolute path/);

    expect(() =>
      validateConfig({
        ...defaultConfig({}),
        dataDir: dir,
        containerNetwork: '-bad',
      }),
    ).toThrow(/ContainerNetwork/);

    expect(() =>
      validateConfig({
        ...defaultConfig({}),
        dataDir: dir,
        nodeMaxOldSpacePercent: 95,
      }),
    ).toThrow(/NodeMaxOldSpacePercent/);
  });

  it('parses Go-style CLI flags including single dash, equals, and booleans', () => {
    const base = defaultConfig({});
    const parsed = parseCliArgs(
      [
        '--driver',
        'local',
        '-listen=0.0.0.0:9090',
        '--idle-timeout',
        '20m',
        '--allow-dev-login=false',
        '--admin-token=secret-tok',
      ],
      base,
    );
    expect(parsed.help).toBe(false);
    expect(parsed.config.driver).toBe('local');
    expect(parsed.config.listenAddr).toBe('0.0.0.0:9090');
    expect(parsed.config.idleTimeoutMs).toBe(20 * 60_000);
    expect(parsed.config.allowDevLogin).toBe(false);
    expect(parsed.config.adminToken).toBe('secret-tok');

    expect(parseCliArgs(['--help'], base).help).toBe(true);
    expect(() => parseCliArgs(['--unknown-flag'], base)).toThrow(/not defined/);
  });
});

describe('RuntimeStore', () => {
  it('persists overrides atomically (0600), notifies subscribers, and rejects invalid disk JSON', () => {
    const dir = makeTmpDir();
    const base = validateConfig({ ...defaultConfig({}), dataDir: dir });
    const store = new RuntimeStore(base);
    expect(store.snapshot().fileExists).toBe(false);

    const events: Array<{ oldIdle: number; newIdle: number }> = [];
    store.subscribe((oldCfg, newCfg) => {
      events.push({ oldIdle: oldCfg.idleTimeoutMs, newIdle: newCfg.idleTimeoutMs });
    });

    const eff = store.apply({
      idleTimeout: '25m',
      defaultCpuMilli: 4000,
      allowDevLogin: false,
      upstreamLlmBaseUrl: 'https://llm.example.com/',
    });
    expect(eff.idleTimeoutMs).toBe(25 * 60_000);
    expect(eff.defaultCpuMilli).toBe(4000);
    expect(eff.allowDevLogin).toBe(false);
    expect(eff.upstreamLlmBaseUrl).toBe('https://llm.example.com');
    expect(events).toHaveLength(1);
    expect(events[0].newIdle).toBe(25 * 60_000);

    const cfgPath = path.join(dir, RUNTIME_CONFIG_FILENAME);
    const stat = fs.statSync(cfgPath);
    expect(stat.mode & 0o777).toBe(0o600);

    // Reload into a fresh store instance
    const reloaded = new RuntimeStore(base);
    expect(reloaded.current().idleTimeoutMs).toBe(25 * 60_000);
    expect(overriddenMap(reloaded.snapshot().overrides).idleTimeout).toBe(true);

    // Unknown field on disk is rejected without mutating live config
    fs.writeFileSync(cfgPath, JSON.stringify({ unknownField: 123 }), { mode: 0o600 });
    expect(() => reloaded.reloadFromDisk()).toThrow(/unknown field/);
    expect(reloaded.current().idleTimeoutMs).toBe(25 * 60_000);

    // Deleting file reverts cleanly to baseline
    fs.rmSync(cfgPath);
    const reverted = reloaded.reloadFromDisk();
    expect(reverted.idleTimeoutMs).toBe(base.idleTimeoutMs);
    expect(reloaded.snapshot().fileExists).toBe(false);

    // ClearField helper
    const overrides = { idleTimeout: '5m' };
    expect(clearOverrideField(overrides, 'idleTimeout')).toBe(true);
    expect(clearOverrideField(overrides, 'nope')).toBe(false);
  });
});
