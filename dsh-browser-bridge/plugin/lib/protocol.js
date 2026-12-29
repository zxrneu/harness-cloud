/**
 * Shared wire protocol, security classifiers, and pairing codec for DSH Browser Bridge.
 * Zero runtime dependencies: runs identically in Node.js 22+ and Chrome MV3 Extension contexts.
 * @module @deepseek-ai/dsh-browser-bridge-protocol
 */

export const PROTOCOL_VERSION = '1';
export const WS_SUBPROTOCOL = 'dsh-browser-bridge.v1';
export const WS_AUTH_SUBPROTOCOL_PREFIX = 'dsh-bridge-auth.';
export const TOKEN_PREFIX = 'dshbb_v1_';
export const PAIR_CODE_PREFIX = 'dsh-bridge-pair:';

export const DEFAULT_WS_PATH = '/_browser_bridge/ws';
export const DEFAULT_TRANSFER_PREFIX = '/_browser_bridge/transfer/';
export const TRANSFER_TOKEN_HEADER = 'x-dsh-bridge-token';
export const TRANSFER_TICKET_HEADER = 'x-dsh-bridge-ticket';

export const MANAGED_TAB_GROUP_TITLE = 'DSH';
export const MANAGED_TAB_GROUP_COLOR = 'blue';

export const WSS_INLINE_MAX_BYTES = 4 * 1024 * 1024;
export const WSS_CHUNK_BYTES = 256 * 1024;
export const DEFAULT_MAX_FILE_BYTES = 50 * 1024 * 1024;
export const HARD_MAX_FILE_BYTES = 100 * 1024 * 1024;
export const TICKET_TTL_MS = 60_000;

export const BridgeErrorCode = Object.freeze({
  UNAUTHORIZED: 'UNAUTHORIZED',
  FORBIDDEN: 'FORBIDDEN',
  TAB_NOT_AUTHORIZED: 'TAB_NOT_AUTHORIZED',
  TAB_NOT_FOUND: 'TAB_NOT_FOUND',
  CAPABILITY_DISABLED: 'CAPABILITY_DISABLED',
  APPROVAL_DENIED: 'APPROVAL_DENIED',
  APPROVAL_UNAVAILABLE: 'APPROVAL_UNAVAILABLE',
  EXTENSION_DISCONNECTED: 'EXTENSION_DISCONNECTED',
  CDP_ERROR: 'CDP_ERROR',
  FILE_TOO_LARGE: 'FILE_TOO_LARGE',
  FILE_INTEGRITY_MISMATCH: 'FILE_INTEGRITY_MISMATCH',
  PATH_OUTSIDE_WORKSPACE: 'PATH_OUTSIDE_WORKSPACE',
  TICKET_INVALID: 'TICKET_INVALID',
  TIMEOUT: 'TIMEOUT',
  INVALID_PARAMS: 'INVALID_PARAMS',
  INTERNAL_ERROR: 'INTERNAL_ERROR',
});

/** Fail-closed defaults for extension capability toggles. */
export const DEFAULT_EXTENSION_CAPABILITIES = Object.freeze({
  allowNavigation: true,
  allowInteraction: true,
  allowDebugRead: true,
  allowEval: false,
  allowCookies: false,
  allowFileTransfer: false,
  blockedOriginPatterns: Object.freeze([]),
});

const TOKEN_RE = /^dshbb_v1_[A-Za-z0-9_-]{32,128}$/;
const TICKET_RE = /^[A-Za-z0-9_-]{16,128}$/;
const EXTENSION_ORIGIN_RE = /^(?:chrome-extension|moz-extension):\/\/[A-Za-z0-9_-]{8,128}$/;

/**
 * Normalize untrusted capability payloads with fail-closed defaults.
 * @param {unknown} raw
 */
export function normalizeCapabilities(raw) {
  const src = raw && typeof raw === 'object' ? raw : {};
  const patterns = Array.isArray(src.blockedOriginPatterns)
    ? src.blockedOriginPatterns
        .filter((v) => typeof v === 'string')
        .map((v) => v.trim().toLowerCase())
        .filter((v) => v.length > 0 && v.length <= 256)
        .slice(0, 128)
    : [];
  return {
    allowNavigation: typeof src.allowNavigation === 'boolean' ? src.allowNavigation : DEFAULT_EXTENSION_CAPABILITIES.allowNavigation,
    allowInteraction: typeof src.allowInteraction === 'boolean' ? src.allowInteraction : DEFAULT_EXTENSION_CAPABILITIES.allowInteraction,
    allowDebugRead: typeof src.allowDebugRead === 'boolean' ? src.allowDebugRead : DEFAULT_EXTENSION_CAPABILITIES.allowDebugRead,
    allowEval: typeof src.allowEval === 'boolean' ? src.allowEval : DEFAULT_EXTENSION_CAPABILITIES.allowEval,
    allowCookies: typeof src.allowCookies === 'boolean' ? src.allowCookies : DEFAULT_EXTENSION_CAPABILITIES.allowCookies,
    allowFileTransfer: typeof src.allowFileTransfer === 'boolean' ? src.allowFileTransfer : DEFAULT_EXTENSION_CAPABILITIES.allowFileTransfer,
    blockedOriginPatterns: patterns,
  };
}

/** Validate pairing token syntax without checking cryptographic equality. */
export function isValidBridgeTokenFormat(token) {
  return typeof token === 'string' && TOKEN_RE.test(token);
}

/** Validate transfer ticket or transfer ID syntax. */
export function isValidTicketId(value) {
  return typeof value === 'string' && TICKET_RE.test(value);
}

/**
 * Parse RFC 6455 Sec-WebSocket-Protocol header for bridge version & bearer token.
 * Rejects duplicate auth subprotocols to prevent ambiguity.
 * @param {string | string[] | undefined} headerValue
 */
export function parseBridgeSubprotocols(headerValue) {
  const raw = Array.isArray(headerValue) ? headerValue.join(',') : (headerValue ?? '');
  if (typeof raw !== 'string' || raw.trim().length === 0) {
    return { hasVersionProtocol: false, token: null, duplicateAuth: false };
  }
  const items = raw
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);

  let hasVersionProtocol = false;
  let token = null;
  let duplicateAuth = false;

  for (const item of items) {
    if (item === WS_SUBPROTOCOL) {
      hasVersionProtocol = true;
    } else if (item.startsWith(WS_AUTH_SUBPROTOCOL_PREFIX)) {
      if (token !== null) {
        duplicateAuth = true;
      } else {
        const candidate = item.slice(WS_AUTH_SUBPROTOCOL_PREFIX.length);
        token = isValidBridgeTokenFormat(candidate) ? candidate : '';
      }
    }
  }

  return {
    hasVersionProtocol,
    token: duplicateAuth ? null : (token || null),
    duplicateAuth,
  };
}

/**
 * Check whether an Origin header is permitted for browser-bridge routes.
 * Permits chrome-extension://, moz-extension://, or exact same-origin as expectedHost.
 * Rejects all third-party http(s) web origins.
 * @param {string | undefined} originHeader
 * @param {string | undefined} expectedHost
 * @param {{ allowMissingOrigin?: boolean }} [opts]
 */
export function isAllowedBridgeOrigin(originHeader, expectedHost, opts = {}) {
  const origin = typeof originHeader === 'string' ? originHeader.trim() : '';
  if (!origin) {
    return opts.allowMissingOrigin === true;
  }
  if (EXTENSION_ORIGIN_RE.test(origin)) {
    return true;
  }
  if (!expectedHost || typeof expectedHost !== 'string') {
    return false;
  }
  try {
    const parsed = new URL(origin);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
      return false;
    }
    if (parsed.username || parsed.password || parsed.search || parsed.hash || (parsed.pathname !== '' && parsed.pathname !== '/')) {
      return false;
    }
    return parsed.host.toLowerCase() === expectedHost.trim().toLowerCase();
  } catch {
    return false;
  }
}

/**
 * Match a hostname/origin against a user-configured blocked pattern (e.g. "bank.com", "*.corp.local", "https://pay.example.com").
 * @param {URL} url
 * @param {readonly string[]} blockedPatterns
 */
export function isOriginBlocked(url, blockedPatterns) {
  if (!Array.isArray(blockedPatterns) || blockedPatterns.length === 0) return false;
  const host = url.hostname.toLowerCase();
  const origin = url.origin.toLowerCase();
  for (const raw of blockedPatterns) {
    const pattern = String(raw).trim().toLowerCase();
    if (!pattern) continue;
    if (pattern.startsWith('http://') || pattern.startsWith('https://')) {
      if (origin === pattern || origin.startsWith(pattern + '/')) return true;
      continue;
    }
    if (pattern.startsWith('*.')) {
      const suffix = pattern.slice(2);
      if (host === suffix || host.endsWith('.' + suffix)) return true;
      continue;
    }
    if (host === pattern || host.endsWith('.' + pattern)) return true;
  }
  return false;
}

/**
 * Validate whether a tab URL may be inspected or navigated by the bridge.
 * Only http: and https: are permitted; chrome://, file://, javascript:, data:, etc. are always rejected.
 * @param {string | undefined} rawUrl
 * @param {readonly string[]} [blockedPatterns]
 */
export function isAllowedTabUrl(rawUrl, blockedPatterns = []) {
  if (typeof rawUrl !== 'string' || rawUrl.trim().length === 0) {
    return { allowed: false, reason: 'empty url' };
  }
  let parsed;
  try {
    parsed = new URL(rawUrl);
  } catch {
    return { allowed: false, reason: 'malformed url' };
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    return { allowed: false, reason: `disallowed scheme "${parsed.protocol}"` };
  }
  if (isOriginBlocked(parsed, blockedPatterns)) {
    return { allowed: false, reason: `origin "${parsed.origin}" is in blockedOriginPatterns` };
  }
  return { allowed: true, url: parsed };
}

const EVAL_CDP_METHODS = new Set([
  'Runtime.evaluate',
  'Runtime.callFunctionOn',
  'Runtime.compileScript',
  'Runtime.runScript',
  'Page.addScriptToEvaluateOnNewDocument',
  'Page.addScriptToEvaluateOnLoad',
]);

const COOKIE_CDP_METHODS = new Set([
  'Network.getCookies',
  'Network.getAllCookies',
  'Network.setCookie',
  'Network.setCookies',
  'Network.deleteCookies',
  'Network.clearBrowserCookies',
  'Storage.getCookies',
  'Storage.setCookies',
  'Storage.clearCookies',
]);

const ALWAYS_BLOCKED_CDP_METHODS = new Set([
  'Browser.close',
  'Browser.crash',
  'Browser.crashGpuProcess',
  'Browser.setDownloadBehavior',
  'Page.setDownloadBehavior',
  'SystemInfo.getProcessInfo',
  'Security.setIgnoreCertificateErrors',
]);

export function isCdpMethodEval(method) {
  return typeof method === 'string' && EVAL_CDP_METHODS.has(method);
}

export function isCdpMethodCookie(method) {
  return typeof method === 'string' && COOKIE_CDP_METHODS.has(method);
}

export function isCdpMethodAlwaysBlocked(method) {
  return typeof method === 'string' && ALWAYS_BLOCKED_CDP_METHODS.has(method);
}

/**
 * Evaluate whether a raw CDP method is permitted by extension capability toggles.
 * Internal whitelisted helper calls (marked with internalHelper=true by the extension itself)
 * bypass only the eval toggle when executing trusted built-in DOM helpers.
 * @param {string} method
 * @param {ReturnType<typeof normalizeCapabilities>} capabilities
 * @param {{ params?: Record<string, unknown> }} [opts]
 */
export function checkCdpMethodAllowed(method, capabilities, opts = {}) {
  if (typeof method !== 'string' || !method.includes('.')) {
    return { allowed: false, code: BridgeErrorCode.INVALID_PARAMS, reason: 'invalid CDP method' };
  }
  if (isCdpMethodAlwaysBlocked(method)) {
    return { allowed: false, code: BridgeErrorCode.FORBIDDEN, reason: `CDP method "${method}" is permanently blocked` };
  }
  if (isCdpMethodEval(method) && !capabilities.allowEval) {
    return { allowed: false, code: BridgeErrorCode.CAPABILITY_DISABLED, reason: `CDP method "${method}" requires allowEval to be enabled in the extension` };
  }
  if (isCdpMethodCookie(method) && !capabilities.allowCookies) {
    return { allowed: false, code: BridgeErrorCode.CAPABILITY_DISABLED, reason: `CDP method "${method}" requires allowCookies to be enabled in the extension` };
  }
  if (method === 'Page.navigate') {
    const targetUrl = opts.params && typeof opts.params.url === 'string' ? opts.params.url : '';
    const check = isAllowedTabUrl(targetUrl, capabilities.blockedOriginPatterns);
    if (!check.allowed) {
      return { allowed: false, code: BridgeErrorCode.FORBIDDEN, reason: `navigation rejected: ${check.reason}` };
    }
    if (!capabilities.allowNavigation) {
      return { allowed: false, code: BridgeErrorCode.CAPABILITY_DISABLED, reason: 'navigation disabled in extension' };
    }
  }
  if ((method.startsWith('Input.') || method === 'DOM.focus') && !capabilities.allowInteraction) {
    return { allowed: false, code: BridgeErrorCode.CAPABILITY_DISABLED, reason: 'interaction disabled in extension' };
  }
  if (method === 'DOM.setFileInputFiles' && !capabilities.allowFileTransfer) {
    return { allowed: false, code: BridgeErrorCode.CAPABILITY_DISABLED, reason: 'file transfer disabled in extension' };
  }
  return { allowed: true };
}

/**
 * Sanitize an untrusted filename from a webpage download before writing to /workspace/downloads/.
 * @param {string | undefined} rawName
 */
export function sanitizeDownloadFilename(rawName) {
  const input = typeof rawName === 'string' ? rawName : '';
  const base = input.replaceAll('\\', '/').split('/').pop() ?? '';
  let clean = base
    .replace(/[\u0000-\u001f\u007f<>:"|?*]/g, '_')
    .replace(/^\.+/, '')
    .trim();
  if (!clean || clean === '.' || clean === '..') {
    clean = 'download.bin';
  }
  if (clean.length > 180) {
    const dot = clean.lastIndexOf('.');
    if (dot > 0 && clean.length - dot <= 16) {
      const ext = clean.slice(dot);
      clean = clean.slice(0, 180 - ext.length) + ext;
    } else {
      clean = clean.slice(0, 180);
    }
  }
  return clean;
}

/** Encode a pairing payload into a single copy-pasteable string. */
export function encodePairingCode(payload) {
  if (!payload || typeof payload.wsUrl !== 'string' || !isValidBridgeTokenFormat(payload.token)) {
    throw new Error('invalid pairing payload');
  }
  const parsed = new URL(payload.wsUrl);
  if (parsed.protocol !== 'ws:' && parsed.protocol !== 'wss:') {
    throw new Error('wsUrl must use ws:// or wss://');
  }
  const json = JSON.stringify({
    v: PROTOCOL_VERSION,
    wsUrl: parsed.toString(),
    token: payload.token,
    ...(typeof payload.label === 'string' && payload.label.trim() ? { label: payload.label.trim().slice(0, 80) } : {}),
  });
  return PAIR_CODE_PREFIX + toBase64Url(json);
}

/** Decode and validate a copy-pasteable pairing string. */
export function decodePairingCode(raw) {
  if (typeof raw !== 'string') {
    throw new Error('pairing code must be a string');
  }
  const trimmed = raw.trim();
  if (!trimmed.startsWith(PAIR_CODE_PREFIX)) {
    throw new Error('pairing code must start with "dsh-bridge-pair:"');
  }
  const encoded = trimmed.slice(PAIR_CODE_PREFIX.length);
  const json = fromBase64Url(encoded);
  const obj = JSON.parse(json);
  if (!obj || typeof obj !== 'object') {
    throw new Error('invalid pairing payload');
  }
  if (typeof obj.wsUrl !== 'string' || !isValidBridgeTokenFormat(obj.token)) {
    throw new Error('pairing code missing valid wsUrl or token');
  }
  const parsed = new URL(obj.wsUrl);
  if (parsed.protocol !== 'ws:' && parsed.protocol !== 'wss:') {
    throw new Error('pairing code wsUrl must use ws:// or wss://');
  }
  return {
    v: String(obj.v ?? PROTOCOL_VERSION),
    wsUrl: parsed.toString(),
    token: obj.token,
    label: typeof obj.label === 'string' ? obj.label : undefined,
  };
}

function toBase64Url(str) {
  const bytes = new TextEncoder().encode(str);
  let bin = '';
  for (let i = 0; i < bytes.length; i += 1) {
    bin += String.fromCharCode(bytes[i]);
  }
  return btoa(bin).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/g, '');
}

function fromBase64Url(b64url) {
  const b64 = b64url.replaceAll('-', '+').replaceAll('_', '/');
  const padded = b64 + '='.repeat((4 - (b64.length % 4)) % 4);
  const bin = atob(padded);
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) {
    bytes[i] = bin.charCodeAt(i);
  }
  return new TextDecoder().decode(bytes);
}

/** Build a JSON-RPC 2.0 request frame. */
export function createRpcRequest(id, method, params) {
  return params === undefined
    ? { jsonrpc: '2.0', id, method }
    : { jsonrpc: '2.0', id, method, params };
}

/** Build a JSON-RPC 2.0 success response frame. */
export function createRpcResult(id, result) {
  return { jsonrpc: '2.0', id, result };
}

/** Build a JSON-RPC 2.0 error response frame. */
export function createRpcError(id, code, message, data) {
  return {
    jsonrpc: '2.0',
    id,
    error: data === undefined ? { code, message } : { code, message, data },
  };
}

/** Build a JSON-RPC 2.0 notification frame (no id). */
export function createRpcNotification(method, params) {
  return params === undefined
    ? { jsonrpc: '2.0', method }
    : { jsonrpc: '2.0', method, params };
}

/** Parse and classify an incoming JSON-RPC 2.0 message string. */
export function parseRpcFrame(text) {
  if (typeof text !== 'string' || text.length === 0) {
    return null;
  }
  let obj;
  try {
    obj = JSON.parse(text);
  } catch {
    return null;
  }
  if (!obj || typeof obj !== 'object' || obj.jsonrpc !== '2.0') {
    return null;
  }
  const hasId = typeof obj.id === 'string' || typeof obj.id === 'number';
  const hasMethod = typeof obj.method === 'string' && obj.method.length > 0;
  if (hasId && hasMethod) {
    return { kind: 'request', id: String(obj.id), method: obj.method, params: obj.params };
  }
  if (!hasId && hasMethod) {
    return { kind: 'notification', method: obj.method, params: obj.params };
  }
  if (hasId && !hasMethod) {
    if (obj.error && typeof obj.error === 'object') {
      return {
        kind: 'error',
        id: String(obj.id),
        error: {
          code: typeof obj.error.code === 'string' ? obj.error.code : BridgeErrorCode.INTERNAL_ERROR,
          message: typeof obj.error.message === 'string' ? obj.error.message : 'unknown error',
          data: obj.error.data,
        },
      };
    }
    return { kind: 'result', id: String(obj.id), result: obj.result };
  }
  return null;
}

/**
 * Derive HTTP transfer base URL from a ws:// or wss:// bridge URL.
 * Example: wss://cloud.example.com/u/alice/_browser_bridge/ws -> https://cloud.example.com/u/alice/_browser_bridge/transfer/
 * @param {string} wsUrl
 * @param {string} [wsPathSuffix]
 * @param {string} [transferSuffix]
 */
export function deriveTransferBaseUrl(
  wsUrl,
  wsPathSuffix = DEFAULT_WS_PATH,
  transferSuffix = DEFAULT_TRANSFER_PREFIX,
) {
  const parsed = new URL(wsUrl);
  parsed.protocol = parsed.protocol === 'wss:' ? 'https:' : 'http:';
  parsed.search = '';
  parsed.hash = '';
  if (parsed.pathname.endsWith(wsPathSuffix)) {
    parsed.pathname = parsed.pathname.slice(0, -wsPathSuffix.length) + transferSuffix;
  } else {
    const idx = parsed.pathname.lastIndexOf('/');
    const parent = idx >= 0 ? parsed.pathname.slice(0, idx) : '';
    parsed.pathname = parent + '/transfer/';
  }
  return parsed.toString();
}
