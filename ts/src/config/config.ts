import crypto from 'node:crypto';
import os from 'node:os';
import path from 'node:path';
import { formatGoDuration, parseGoDuration } from './duration.js';

export const DEFAULT_LLM_PROXY_CONTAINER_HOST = 'host.containers.internal';

export type DriverType = 'podman' | 'firecracker' | 'local';

export interface Config {
  listenAddr: string;
  llmProxyListenAddr: string;
  llmProxyContainerHost: string;
  publicBaseUrl: string;
  dataDir: string;
  nodeId: string;
  driver: string;
  podmanBinary: string;
  containerImage: string;
  hostDataDir: string;
  containerNetwork: string;
  cloudRoot: string;
  devRepoMount: string;
  authSigningSecret: string;
  adminUsername: string;
  adminPassword: string;
  adminToken: string;
  oidcIssuer: string;
  oidcJwksUrl: string;
  allowDevLogin: boolean;
  upstreamLlmBaseUrl: string;
  masterDeepSeekApiKey: string;
  outboundHttpProxy: string;
  idleTimeoutMs: number;
  idleCheckIntervalMs: number;
  scheduleWakeLeadMs: number;
  scheduleMinAwakeMs: number;
  bootTimeoutMs: number;
  wakeHoldTimeoutMs: number;
  stopGracePeriodMs: number;
  defaultCpuMilli: number;
  defaultMemoryBytes: number;
  nodeMaxOldSpacePercent: number;
  defaultDiskQuotaBytes: number;
  defaultLlmTokenQuota: number;
  maxImportArchiveBytes: number;
  firecrackerKernelPath: string;
  firecrackerRootfsPath: string;
  firecrackerJailerPath: string;
  firecrackerEnableSnap: boolean;
}

function envOr(env: NodeJS.ProcessEnv, key: string, fallback: string): string {
  const v = env[key]?.trim();
  return v ? v : fallback;
}

function envBool(env: NodeJS.ProcessEnv, key: string, fallback: boolean): boolean {
  const v = env[key]?.trim().toLowerCase();
  if (!v) return fallback;
  if (v === '1' || v === 't' || v === 'true') return true;
  if (v === '0' || v === 'f' || v === 'false') return false;
  return fallback;
}

function envInt(env: NodeJS.ProcessEnv, key: string, fallback: number): number {
  const v = env[key]?.trim();
  if (!v || !/^-?\d+$/.test(v)) return fallback;
  const parsed = Number.parseInt(v, 10);
  return Number.isSafeInteger(parsed) ? parsed : fallback;
}

function envDuration(env: NodeJS.ProcessEnv, key: string, fallbackMs: number): number {
  const v = env[key]?.trim();
  if (!v) return fallbackMs;
  try {
    return parseGoDuration(v);
  } catch {
    return fallbackMs;
  }
}

export function defaultConfig(env: NodeJS.ProcessEnv = process.env): Config {
  let defaultDataDir = path.join(os.tmpdir(), 'dsh-cloud-data');
  try {
    const home = os.homedir();
    if (home) {
      defaultDataDir = path.join(home, '.dsh-cloud-data');
    }
  } catch {
    // keep tmpdir fallback
  }

  return {
    listenAddr: envOr(env, 'DSH_CLOUD_LISTEN', '127.0.0.1:8090'),
    llmProxyListenAddr: envOr(env, 'DSH_CLOUD_LLM_PROXY_LISTEN', '127.0.0.1:18091'),
    llmProxyContainerHost: envOr(env, 'DSH_CLOUD_LLM_PROXY_CONTAINER_HOST', DEFAULT_LLM_PROXY_CONTAINER_HOST),
    publicBaseUrl: envOr(env, 'DSH_CLOUD_PUBLIC_URL', 'http://127.0.0.1:8090'),
    dataDir: envOr(env, 'DSH_CLOUD_DATA_DIR', defaultDataDir),
    nodeId: envOr(env, 'DSH_CLOUD_NODE_ID', 'node-local-1'),
    driver: envOr(env, 'DSH_CLOUD_DRIVER', 'podman'),
    podmanBinary: envOr(env, 'DSH_CLOUD_PODMAN_BIN', 'podman'),
    containerImage: envOr(env, 'DSH_CLOUD_IMAGE', 'localhost/dsh-cloud-guest:latest'),
    hostDataDir: (env.DSH_CLOUD_HOST_DATA_DIR ?? '').trim(),
    containerNetwork: (env.DSH_CLOUD_CONTAINER_NETWORK ?? '').trim(),
    cloudRoot: env.DSH_CLOUD_ROOT ?? '',
    devRepoMount: env.DSH_CLOUD_DEV_REPO_MOUNT ?? '',
    authSigningSecret: env.DSH_CLOUD_AUTH_SECRET ?? '',
    adminUsername: envOr(env, 'DSH_CLOUD_ADMIN_USERNAME', 'admin'),
    adminPassword: (env.DSH_CLOUD_ADMIN_PASSWORD ?? '').trim(),
    adminToken: (env.DSH_CLOUD_ADMIN_TOKEN ?? '').trim(),
    oidcIssuer: env.DSH_CLOUD_OIDC_ISSUER ?? '',
    oidcJwksUrl: env.DSH_CLOUD_OIDC_JWKS_URL ?? '',
    allowDevLogin: envBool(env, 'DSH_CLOUD_ALLOW_DEV_LOGIN', true),
    upstreamLlmBaseUrl: envOr(env, 'DSH_CLOUD_UPSTREAM_LLM_URL', 'https://api.deepseek.com'),
    masterDeepSeekApiKey: env.DEEPSEEK_API_KEY ?? '',
    outboundHttpProxy: env.DSH_CLOUD_OUTBOUND_HTTP_PROXY ?? '',
    idleTimeoutMs: envDuration(env, 'DSH_CLOUD_IDLE_TIMEOUT', 10 * 60_000),
    idleCheckIntervalMs: envDuration(env, 'DSH_CLOUD_IDLE_CHECK_INTERVAL', 15_000),
    scheduleWakeLeadMs: envDuration(env, 'DSH_CLOUD_SCHEDULE_WAKE_LEAD', 15_000),
    scheduleMinAwakeMs: envDuration(env, 'DSH_CLOUD_SCHEDULE_MIN_AWAKE', 2 * 60_000),
    bootTimeoutMs: envDuration(env, 'DSH_CLOUD_BOOT_TIMEOUT', 45_000),
    wakeHoldTimeoutMs: envDuration(env, 'DSH_CLOUD_WAKE_HOLD_TIMEOUT', 25_000),
    stopGracePeriodMs: envDuration(env, 'DSH_CLOUD_STOP_GRACE', 10_000),
    defaultCpuMilli: envInt(env, 'DSH_CLOUD_CPU_MILLI', 2000),
    defaultMemoryBytes: envInt(env, 'DSH_CLOUD_MEMORY_BYTES', 2 * 1024 * 1024 * 1024),
    nodeMaxOldSpacePercent: envInt(env, 'DSH_CLOUD_NODE_MAX_OLD_SPACE_PERCENT', 50),
    defaultDiskQuotaBytes: envInt(env, 'DSH_CLOUD_DISK_QUOTA_BYTES', 20 * 1024 * 1024 * 1024),
    defaultLlmTokenQuota: envInt(env, 'DSH_CLOUD_LLM_TOKEN_QUOTA', 0),
    maxImportArchiveBytes: envInt(env, 'DSH_CLOUD_MAX_IMPORT_BYTES', 512 * 1024 * 1024),
    firecrackerKernelPath: env.DSH_CLOUD_FC_KERNEL ?? '',
    firecrackerRootfsPath: env.DSH_CLOUD_FC_ROOTFS ?? '',
    firecrackerJailerPath: env.DSH_CLOUD_FC_JAILER ?? '',
    firecrackerEnableSnap: envBool(env, 'DSH_CLOUD_FC_SNAPSHOT', false),
  };
}

export function validateConfig(input: Config): Config {
  const c: Config = { ...input };

  if (c.listenAddr.trim() === '') {
    throw new Error('config: ListenAddr is required');
  }
  if (c.dataDir.trim() === '') {
    throw new Error('config: DataDir is required');
  }
  c.dataDir = path.resolve(c.dataDir);

  c.hostDataDir = c.hostDataDir.trim();
  if (c.hostDataDir !== '') {
    if (!path.isAbsolute(c.hostDataDir)) {
      throw new Error(`config: HostDataDir ${JSON.stringify(c.hostDataDir)} must be an absolute path`);
    }
    c.hostDataDir = path.normalize(c.hostDataDir);
  }

  c.containerNetwork = c.containerNetwork.trim();
  if (c.containerNetwork !== '') {
    if (c.containerNetwork.startsWith('-') || /[ \t\r\n]/.test(c.containerNetwork)) {
      throw new Error(
        `config: invalid ContainerNetwork ${JSON.stringify(c.containerNetwork)} (must not start with '-' or contain whitespace)`,
      );
    }
  }

  const trimmedPublic = c.publicBaseUrl.replace(/\/+$/, '');
  let parsedPublic: URL;
  try {
    parsedPublic = new URL(trimmedPublic);
  } catch {
    throw new Error(`config: invalid PublicBaseURL ${JSON.stringify(c.publicBaseUrl)}`);
  }
  if ((parsedPublic.protocol !== 'http:' && parsedPublic.protocol !== 'https:') || !parsedPublic.host) {
    throw new Error(`config: invalid PublicBaseURL ${JSON.stringify(c.publicBaseUrl)}`);
  }
  c.publicBaseUrl = `${parsedPublic.protocol}//${parsedPublic.host}`;

  if (c.driver !== 'podman' && c.driver !== 'firecracker' && c.driver !== 'local') {
    throw new Error(`config: unsupported driver ${JSON.stringify(c.driver)} (expected podman, firecracker, or local)`);
  }
  if (c.idleTimeoutMs <= 0) {
    throw new Error('config: IdleTimeout must be positive');
  }
  if (c.bootTimeoutMs <= 0) {
    throw new Error('config: BootTimeout must be positive');
  }
  if (c.authSigningSecret === '') {
    if (!c.allowDevLogin) {
      throw new Error('config: DSH_CLOUD_AUTH_SECRET is required when dev login is disabled');
    }
    c.authSigningSecret = crypto.randomBytes(32).toString('base64url');
  }
  if (c.adminPassword === '' && c.allowDevLogin) {
    c.adminPassword = 'admin123';
  }
  if (c.defaultCpuMilli <= 0 || c.defaultMemoryBytes <= 0) {
    throw new Error('config: DefaultCPUMilli and DefaultMemoryBytes must be positive');
  }
  if (c.nodeMaxOldSpacePercent !== 0 && (c.nodeMaxOldSpacePercent < 10 || c.nodeMaxOldSpacePercent > 90)) {
    throw new Error('config: NodeMaxOldSpacePercent must be 0 (auto) or between 10 and 90');
  }

  return c;
}

export function publicAuthority(cfg: Config): string {
  try {
    return new URL(cfg.publicBaseUrl).host;
  } catch {
    return '';
  }
}

export function isPublicHttps(cfg: Config): boolean {
  return cfg.publicBaseUrl.startsWith('https://');
}

export interface ParsedCliResult {
  config: Config;
  help: boolean;
}

function parseBoolFlagValue(raw: string, flagName: string): boolean {
  const lower = raw.trim().toLowerCase();
  if (lower === '1' || lower === 't' || lower === 'true') return true;
  if (lower === '0' || lower === 'f' || lower === 'false') return false;
  throw new Error(`invalid boolean value ${JSON.stringify(raw)} for -${flagName}`);
}

/**
 * Parses Go-flag-compatible CLI arguments (-flag, --flag, --flag=value, -h/--help).
 */
export function parseCliArgs(argv: string[], base: Config): ParsedCliResult {
  const cfg: Config = { ...base };

  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === '--') break;
    if (arg === '-h' || arg === '--help' || arg === '-help') {
      return { config: cfg, help: true };
    }
    if (!arg.startsWith('-')) {
      throw new Error(`unexpected positional argument: ${arg}`);
    }

    const stripped = arg.startsWith('--') ? arg.slice(2) : arg.slice(1);
    const eqIdx = stripped.indexOf('=');
    const name = eqIdx >= 0 ? stripped.slice(0, eqIdx) : stripped;
    const inlineVal = eqIdx >= 0 ? stripped.slice(eqIdx + 1) : undefined;

    const takeValue = (): string => {
      if (inlineVal !== undefined) return inlineVal;
      if (i + 1 >= argv.length) {
        throw new Error(`flag needs an argument: -${name}`);
      }
      i++;
      return argv[i];
    };

    switch (name) {
      case 'listen':
        cfg.listenAddr = takeValue();
        break;
      case 'llm-proxy-listen':
        cfg.llmProxyListenAddr = takeValue();
        break;
      case 'public-url':
        cfg.publicBaseUrl = takeValue();
        break;
      case 'data-dir':
        cfg.dataDir = takeValue();
        break;
      case 'host-data-dir':
        cfg.hostDataDir = takeValue();
        break;
      case 'container-network':
        cfg.containerNetwork = takeValue();
        break;
      case 'driver':
        cfg.driver = takeValue();
        break;
      case 'image':
        cfg.containerImage = takeValue();
        break;
      case 'cloud-root':
        cfg.cloudRoot = takeValue();
        break;
      case 'dev-repo-mount':
        cfg.devRepoMount = takeValue();
        break;
      case 'idle-timeout': {
        const val = takeValue();
        cfg.idleTimeoutMs = parseGoDuration(val);
        break;
      }
      case 'allow-dev-login':
        cfg.allowDevLogin = inlineVal !== undefined ? parseBoolFlagValue(inlineVal, name) : true;
        break;
      case 'admin-username':
        cfg.adminUsername = takeValue();
        break;
      case 'admin-password':
        cfg.adminPassword = takeValue();
        break;
      case 'admin-token':
        cfg.adminToken = takeValue();
        break;
      default:
        throw new Error(`flag provided but not defined: -${name}`);
    }
  }

  return { config: cfg, help: false };
}

export function cliHelpText(defaults: Config = defaultConfig()): string {
  return [
    'Usage: dsh-cloud [flags]',
    '',
    'Flags:',
    `  --listen string              Public gateway HTTP listen address (default ${JSON.stringify(defaults.listenAddr)})`,
    `  --llm-proxy-listen string    Internal host LLM proxy listen address (default ${JSON.stringify(defaults.llmProxyListenAddr)})`,
    `  --public-url string          Public origin URL advertised to browsers and DSH instances (default ${JSON.stringify(defaults.publicBaseUrl)})`,
    `  --data-dir string            Persistent directory for SQLite control-plane DB and tenant /home/dsh volumes (default ${JSON.stringify(defaults.dataDir)})`,
    '  --host-data-dir string       Optional host path mapped to --data-dir when dsh-cloud runs inside a container via host socket',
    '  --container-network string   Optional shared container network for sibling tenant containers',
    `  --driver string              Runtime driver: podman, firecracker, or local (default ${JSON.stringify(defaults.driver)})`,
    `  --image string               OCI container image running standard dsh --profile web (default ${JSON.stringify(defaults.containerImage)})`,
    '  --cloud-root string          Standalone dsh-cloud root containing images/ and guest-plugin/',
    '  --dev-repo-mount string      Optional read-only host deepseek-harness repository mount for local development',
    `  --idle-timeout duration      Idle duration before scale-to-zero (default ${formatGoDuration(defaults.idleTimeoutMs)})`,
    `  --allow-dev-login            Enable /auth/login?user=<tenant> local sign-in flow (default ${defaults.allowDevLogin})`,
    `  --admin-username string      Administrator username for /admin/login (default ${JSON.stringify(defaults.adminUsername)})`,
    '  --admin-password string      Administrator password for /admin/login',
    '  --admin-token string         Optional bearer token for headless admin API automation',
    '  -h, --help                   Show this help text',
    '',
  ].join('\n');
}
