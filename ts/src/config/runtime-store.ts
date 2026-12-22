import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import type { Config } from './config.js';
import { formatGoDuration, parseGoDuration } from './duration.js';

export const RUNTIME_CONFIG_FILENAME = 'runtime-config.json';

export interface DynamicOverrides {
  idleTimeout?: string;
  idleCheckInterval?: string;
  scheduleWakeLead?: string;
  scheduleMinAwake?: string;
  bootTimeout?: string;
  wakeHoldTimeout?: string;
  stopGracePeriod?: string;
  defaultCpuMilli?: number;
  defaultMemoryBytes?: number;
  nodeMaxOldSpacePercent?: number;
  defaultDiskQuotaBytes?: number;
  defaultLlmTokenQuota?: number;
  maxImportArchiveBytes?: number;
  outboundHttpProxy?: string;
  containerImage?: string;
  llmProxyContainerHost?: string;
  allowDevLogin?: boolean;
  oidcIssuer?: string;
  oidcJwksUrl?: string;
  upstreamLlmBaseUrl?: string;
  masterDeepSeekApiKey?: string;
}

export const DYNAMIC_OVERRIDE_KEYS: readonly (keyof DynamicOverrides)[] = [
  'idleTimeout',
  'idleCheckInterval',
  'scheduleWakeLead',
  'scheduleMinAwake',
  'bootTimeout',
  'wakeHoldTimeout',
  'stopGracePeriod',
  'defaultCpuMilli',
  'defaultMemoryBytes',
  'nodeMaxOldSpacePercent',
  'defaultDiskQuotaBytes',
  'defaultLlmTokenQuota',
  'maxImportArchiveBytes',
  'outboundHttpProxy',
  'containerImage',
  'llmProxyContainerHost',
  'allowDevLogin',
  'oidcIssuer',
  'oidcJwksUrl',
  'upstreamLlmBaseUrl',
  'masterDeepSeekApiKey',
] as const;

const DYNAMIC_KEY_SET = new Set<string>(DYNAMIC_OVERRIDE_KEYS);

export interface RuntimeSnapshot {
  base: Config;
  overrides: DynamicOverrides;
  effective: Config;
  filePath: string;
  fileExists: boolean;
  updatedAt: Date | null;
}

export type ConfigChangeListener = (oldCfg: Config, newCfg: Config) => void;

export function cloneOverrides(o: DynamicOverrides): DynamicOverrides {
  const out: DynamicOverrides = {};
  for (const key of DYNAMIC_OVERRIDE_KEYS) {
    if (o[key] !== undefined) {
      (out as Record<string, unknown>)[key] = o[key];
    }
  }
  return out;
}

export function overriddenMap(o: DynamicOverrides): Record<string, boolean> {
  const map: Record<string, boolean> = {};
  for (const key of DYNAMIC_OVERRIDE_KEYS) {
    map[key] = o[key] !== undefined;
  }
  return map;
}

export function countOverrides(o: DynamicOverrides): number {
  let n = 0;
  for (const key of DYNAMIC_OVERRIDE_KEYS) {
    if (o[key] !== undefined) n++;
  }
  return n;
}

export function clearOverrideField(o: DynamicOverrides, name: string): boolean {
  if (!DYNAMIC_KEY_SET.has(name)) {
    return false;
  }
  delete (o as Record<string, unknown>)[name];
  return true;
}

function parsePositiveDuration(field: string, raw: string, minMs: number): { ms: number; formatted: string } {
  const trimmed = raw.trim();
  if (trimmed === '') {
    throw new Error(`${field} must be a valid Go duration (e.g. 20m, 15s)`);
  }
  let ms: number;
  try {
    ms = parseGoDuration(trimmed);
  } catch (err) {
    throw new Error(`${field} invalid duration ${JSON.stringify(trimmed)}: ${(err as Error).message}`);
  }
  if (ms < minMs) {
    throw new Error(`${field} must be at least ${formatGoDuration(minMs)}`);
  }
  return { ms, formatted: formatGoDuration(ms) };
}

function assertInteger(field: string, val: unknown): number {
  if (typeof val !== 'number' || !Number.isInteger(val)) {
    throw new Error(`${field} must be an integer`);
  }
  return val;
}

function assertString(field: string, val: unknown): string {
  if (typeof val !== 'string') {
    throw new Error(`${field} must be a string`);
  }
  return val;
}

export function mergeAndValidate(
  base: Config,
  overrides: DynamicOverrides,
): { normalized: DynamicOverrides; merged: Config } {
  const norm = cloneOverrides(overrides);
  const merged: Config = { ...base };

  if (norm.idleTimeout !== undefined) {
    const r = parsePositiveDuration('idleTimeout', assertString('idleTimeout', norm.idleTimeout), 1000);
    norm.idleTimeout = r.formatted;
    merged.idleTimeoutMs = r.ms;
  }
  if (norm.idleCheckInterval !== undefined) {
    const r = parsePositiveDuration('idleCheckInterval', assertString('idleCheckInterval', norm.idleCheckInterval), 1000);
    norm.idleCheckInterval = r.formatted;
    merged.idleCheckIntervalMs = r.ms;
  }
  if (norm.scheduleWakeLead !== undefined) {
    const r = parsePositiveDuration('scheduleWakeLead', assertString('scheduleWakeLead', norm.scheduleWakeLead), 1000);
    norm.scheduleWakeLead = r.formatted;
    merged.scheduleWakeLeadMs = r.ms;
  }
  if (norm.scheduleMinAwake !== undefined) {
    const r = parsePositiveDuration('scheduleMinAwake', assertString('scheduleMinAwake', norm.scheduleMinAwake), 1000);
    norm.scheduleMinAwake = r.formatted;
    merged.scheduleMinAwakeMs = r.ms;
  }
  if (norm.bootTimeout !== undefined) {
    const r = parsePositiveDuration('bootTimeout', assertString('bootTimeout', norm.bootTimeout), 1000);
    norm.bootTimeout = r.formatted;
    merged.bootTimeoutMs = r.ms;
  }
  if (norm.wakeHoldTimeout !== undefined) {
    const r = parsePositiveDuration('wakeHoldTimeout', assertString('wakeHoldTimeout', norm.wakeHoldTimeout), 1000);
    norm.wakeHoldTimeout = r.formatted;
    merged.wakeHoldTimeoutMs = r.ms;
  }
  if (norm.stopGracePeriod !== undefined) {
    const r = parsePositiveDuration('stopGracePeriod', assertString('stopGracePeriod', norm.stopGracePeriod), 1000);
    norm.stopGracePeriod = r.formatted;
    merged.stopGracePeriodMs = r.ms;
  }

  if (norm.defaultCpuMilli !== undefined) {
    const v = assertInteger('defaultCpuMilli', norm.defaultCpuMilli);
    if (v < 100 || v > 256_000) {
      throw new Error('defaultCpuMilli must be between 100 and 256000 (0.1–256 vCPU)');
    }
    norm.defaultCpuMilli = v;
    merged.defaultCpuMilli = v;
  }
  if (norm.defaultMemoryBytes !== undefined) {
    const v = assertInteger('defaultMemoryBytes', norm.defaultMemoryBytes);
    const minMem = 64 * 1024 * 1024;
    if (v < minMem) {
      throw new Error('defaultMemoryBytes must be at least 64 MiB');
    }
    norm.defaultMemoryBytes = v;
    merged.defaultMemoryBytes = v;
  }
  if (norm.nodeMaxOldSpacePercent !== undefined) {
    const pct = assertInteger('nodeMaxOldSpacePercent', norm.nodeMaxOldSpacePercent);
    if (pct !== 0 && (pct < 10 || pct > 90)) {
      throw new Error('nodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90');
    }
    norm.nodeMaxOldSpacePercent = pct;
    merged.nodeMaxOldSpacePercent = pct;
  }
  if (norm.defaultDiskQuotaBytes !== undefined) {
    const v = assertInteger('defaultDiskQuotaBytes', norm.defaultDiskQuotaBytes);
    if (v < 0) {
      throw new Error('defaultDiskQuotaBytes must be >= 0');
    }
    norm.defaultDiskQuotaBytes = v;
    merged.defaultDiskQuotaBytes = v;
  }
  if (norm.defaultLlmTokenQuota !== undefined) {
    const v = assertInteger('defaultLlmTokenQuota', norm.defaultLlmTokenQuota);
    if (v < 0) {
      throw new Error('defaultLlmTokenQuota must be >= 0');
    }
    norm.defaultLlmTokenQuota = v;
    merged.defaultLlmTokenQuota = v;
  }
  if (norm.maxImportArchiveBytes !== undefined) {
    const v = assertInteger('maxImportArchiveBytes', norm.maxImportArchiveBytes);
    const minImport = 1 * 1024 * 1024;
    if (v < minImport) {
      throw new Error('maxImportArchiveBytes must be at least 1 MiB');
    }
    norm.maxImportArchiveBytes = v;
    merged.maxImportArchiveBytes = v;
  }

  if (norm.outboundHttpProxy !== undefined) {
    const v = assertString('outboundHttpProxy', norm.outboundHttpProxy).trim();
    if (v !== '') {
      let parsed: URL;
      try {
        parsed = new URL(v);
      } catch {
        throw new Error('outboundHttpProxy must be empty or a valid http/https/socks5 URL');
      }
      if (
        !parsed.host ||
        (parsed.protocol !== 'http:' &&
          parsed.protocol !== 'https:' &&
          parsed.protocol !== 'socks5:' &&
          parsed.protocol !== 'socks5h:')
      ) {
        throw new Error('outboundHttpProxy must be empty or a valid http/https/socks5 URL');
      }
    }
    norm.outboundHttpProxy = v;
    merged.outboundHttpProxy = v;
  }

  if (norm.containerImage !== undefined) {
    const v = assertString('containerImage', norm.containerImage).trim();
    if (v === '' || v.startsWith('-') || /[ \t\r\n]/.test(v)) {
      throw new Error('containerImage must be a non-empty OCI image reference without leading \'-\' or whitespace');
    }
    norm.containerImage = v;
    merged.containerImage = v;
  }

  if (norm.llmProxyContainerHost !== undefined) {
    const v = assertString('llmProxyContainerHost', norm.llmProxyContainerHost).trim();
    if (v === '' || v.startsWith('-') || /[ \t\r\n/:]/.test(v)) {
      throw new Error('llmProxyContainerHost must be a valid hostname without leading \'-\', scheme, or port');
    }
    norm.llmProxyContainerHost = v;
    merged.llmProxyContainerHost = v;
  }

  if (norm.allowDevLogin !== undefined) {
    if (typeof norm.allowDevLogin !== 'boolean') {
      throw new Error('allowDevLogin must be a boolean');
    }
    merged.allowDevLogin = norm.allowDevLogin;
  }

  if (norm.oidcIssuer !== undefined) {
    const v = assertString('oidcIssuer', norm.oidcIssuer).trim();
    if (/[ \t\r\n]/.test(v)) {
      throw new Error('oidcIssuer must not contain whitespace');
    }
    norm.oidcIssuer = v;
    merged.oidcIssuer = v;
  }

  if (norm.oidcJwksUrl !== undefined) {
    const v = assertString('oidcJwksUrl', norm.oidcJwksUrl).trim();
    if (v !== '') {
      let parsed: URL;
      try {
        parsed = new URL(v);
      } catch {
        throw new Error('oidcJwksUrl must be empty or a valid http:// or https:// URL');
      }
      if (!parsed.host || (parsed.protocol !== 'http:' && parsed.protocol !== 'https:')) {
        throw new Error('oidcJwksUrl must be empty or a valid http:// or https:// URL');
      }
    }
    norm.oidcJwksUrl = v;
    merged.oidcJwksUrl = v;
  }

  if (norm.upstreamLlmBaseUrl !== undefined) {
    const v = assertString('upstreamLlmBaseUrl', norm.upstreamLlmBaseUrl).trim().replace(/\/+$/, '');
    let parsed: URL;
    try {
      parsed = new URL(v);
    } catch {
      throw new Error('upstreamLlmBaseUrl must be a valid http:// or https:// URL');
    }
    if (!parsed.host || (parsed.protocol !== 'http:' && parsed.protocol !== 'https:')) {
      throw new Error('upstreamLlmBaseUrl must be a valid http:// or https:// URL');
    }
    norm.upstreamLlmBaseUrl = v;
    merged.upstreamLlmBaseUrl = v;
  }

  if (norm.masterDeepSeekApiKey !== undefined) {
    const v = assertString('masterDeepSeekApiKey', norm.masterDeepSeekApiKey).trim();
    norm.masterDeepSeekApiKey = v;
    merged.masterDeepSeekApiKey = v;
  }

  return { normalized: norm, merged };
}

function parseOverridesFileJSON(raw: string): DynamicOverrides {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return {};
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch (err) {
    throw new Error(`config: parse ${RUNTIME_CONFIG_FILENAME}: ${(err as Error).message}`);
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new Error(`config: parse ${RUNTIME_CONFIG_FILENAME}: expected JSON object`);
  }
  const obj = parsed as Record<string, unknown>;
  const out: DynamicOverrides = {};
  for (const [key, value] of Object.entries(obj)) {
    if (!DYNAMIC_KEY_SET.has(key)) {
      throw new Error(`config: parse ${RUNTIME_CONFIG_FILENAME}: unknown field ${JSON.stringify(key)}`);
    }
    if (value === null || value === undefined) {
      continue;
    }
    (out as Record<string, unknown>)[key] = value;
  }
  return out;
}

function writeOverridesAtomic(filePath: string, overrides: DynamicOverrides): void {
  const dir = path.dirname(filePath);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const encoded = `${JSON.stringify(overrides, null, 2)}\n`;
  const tmpName = path.join(dir, `.runtime-config-${crypto.randomBytes(8).toString('hex')}.tmp`);

  let fd: number | undefined;
  let committed = false;
  try {
    fd = fs.openSync(tmpName, fs.constants.O_CREAT | fs.constants.O_EXCL | fs.constants.O_WRONLY, 0o600);
    fs.fchmodSync(fd, 0o600);
    fs.writeFileSync(fd, encoded, 'utf8');
    fs.fsyncSync(fd);
    fs.closeSync(fd);
    fd = undefined;
    fs.renameSync(tmpName, filePath);
    try {
      fs.chmodSync(filePath, 0o600);
    } catch {
      // ignore on platforms without POSIX chmod
    }
    committed = true;
  } finally {
    if (fd !== undefined) {
      try {
        fs.closeSync(fd);
      } catch {
        // ignore
      }
    }
    if (!committed) {
      try {
        fs.rmSync(tmpName, { force: true });
      } catch {
        // ignore
      }
    }
  }
}

export class RuntimeStore {
  private readonly baseCfg: Config;
  private readonly pathOnDisk: string;
  private overrides: DynamicOverrides = {};
  private effective: Config;
  private fileExists = false;
  private updatedAt: Date | null = null;
  private readonly listeners: ConfigChangeListener[] = [];

  constructor(base: Config) {
    this.baseCfg = { ...base };
    this.effective = { ...base };
    this.pathOnDisk = path.join(base.dataDir, RUNTIME_CONFIG_FILENAME);
    this.reloadFromDisk();
  }

  filePath(): string {
    return this.pathOnDisk;
  }

  base(): Config {
    return { ...this.baseCfg };
  }

  current(): Config {
    return { ...this.effective };
  }

  snapshot(): RuntimeSnapshot {
    return {
      base: { ...this.baseCfg },
      overrides: cloneOverrides(this.overrides),
      effective: { ...this.effective },
      filePath: this.pathOnDisk,
      fileExists: this.fileExists,
      updatedAt: this.updatedAt ? new Date(this.updatedAt.getTime()) : null,
    };
  }

  subscribe(fn: ConfigChangeListener): void {
    this.listeners.push(fn);
  }

  apply(next: DynamicOverrides): Config {
    const { after } = this.update(() => next);
    return after.effective;
  }

  update(mutate: (current: RuntimeSnapshot) => DynamicOverrides): {
    before: RuntimeSnapshot;
    after: RuntimeSnapshot;
  } {
    const before = this.snapshot();
    const next = mutate(before);
    const { normalized, merged } = mergeAndValidate(this.baseCfg, next);
    writeOverridesAtomic(this.pathOnDisk, normalized);

    const oldCfg = this.effective;
    this.overrides = normalized;
    this.effective = merged;
    this.fileExists = true;
    this.updatedAt = new Date();

    for (const fn of [...this.listeners]) {
      fn({ ...oldCfg }, { ...merged });
    }
    return { before, after: this.snapshot() };
  }

  reloadFromDisk(): Config {
    const { after } = this.reloadFromDiskWithDiff();
    return after.effective;
  }

  reloadFromDiskWithDiff(): { before: RuntimeSnapshot; after: RuntimeSnapshot } {
    const before = this.snapshot();
    let stat: fs.Stats;
    try {
      stat = fs.statSync(this.pathOnDisk);
    } catch (err) {
      const code = (err as NodeJS.ErrnoException).code;
      if (code === 'ENOENT') {
        const oldCfg = this.effective;
        const changed = this.fileExists || countOverrides(this.overrides) > 0;
        this.overrides = {};
        this.effective = { ...this.baseCfg };
        this.fileExists = false;
        this.updatedAt = null;
        if (changed) {
          for (const fn of [...this.listeners]) {
            fn({ ...oldCfg }, { ...this.baseCfg });
          }
        }
        return { before, after: this.snapshot() };
      }
      throw new Error(`config: stat ${this.pathOnDisk}: ${(err as Error).message}`);
    }

    const raw = fs.readFileSync(this.pathOnDisk, 'utf8');
    const parsed = parseOverridesFileJSON(raw);
    let normalized: DynamicOverrides;
    let merged: Config;
    try {
      ({ normalized, merged } = mergeAndValidate(this.baseCfg, parsed));
    } catch (err) {
      throw new Error(`config: validate ${RUNTIME_CONFIG_FILENAME}: ${(err as Error).message}`);
    }

    const oldCfg = this.effective;
    this.overrides = normalized;
    this.effective = merged;
    this.fileExists = true;
    this.updatedAt = new Date(stat.mtimeMs);

    for (const fn of [...this.listeners]) {
      fn({ ...oldCfg }, { ...merged });
    }
    return { before, after: this.snapshot() };
  }
}
