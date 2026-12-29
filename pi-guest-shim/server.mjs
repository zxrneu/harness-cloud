#!/usr/bin/env node
/**
 * Lightweight container-side gateway shim for Pi Agent instances in dsh-cloud.
 *
 * Responsibilities:
 * 1. Read and immediately unlink the per-boot gateway secret file, enforcing constant-time
 *    verification of `x-dsh-cloud-gateway-secret` on every HTTP and WebSocket request.
 * 2. Serve `GET /_dsh_cloud/status` aggregating live activity from @agegr/pi-web and Pi Roam
 *    so dsh-cloud's idle reaper accurately detects running agent sessions and terminals.
 * 3. Lazy-spawn and reverse-proxy both `@agegr/pi-web` (loopback :30141) and official
 *    `Pi Roam` (loopback :8799) based on the gateway-injected `x-dsh-cloud-pi-ui` header.
 * 4. Expose `GET /_dsh_cloud/pi-roam-sso` to mint a one-time Pi Roam owner link via
 *    `pi-roam login --link` and redirect the authenticated browser into seamless owner sign-in.
 * 5. Intercept `/sw.js` with a self-unregistering Service Worker so pi-web's PWA worker never
 *    hijacks dsh-cloud control-plane routes (`/admin`, `/account`, `/u/*`) or Pi Roam.
 */

import { timingSafeEqual } from 'node:crypto';
import { execFile, spawn } from 'node:child_process';
import { readFileSync, unlinkSync } from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import { pathToFileURL } from 'node:url';

import {
  hasRoamOwnerRow,
  normalizeOwnerName,
  resolveRoamConfigDir,
  resolveRoamOwnerSyncStatePath,
  resolveRoamStorePath,
  syncRoamOwnerName,
  syncRoamPublicBasePlugin,
} from './sync-roam-owner.mjs';
import {
  PORTS_PATH,
  PORT_PROXY_PREFIX,
  PORT_WS_PATH,
  PREVIEW_PATH_HEADER,
  PREVIEW_PORT_HEADER,
  discoverListeningPorts,
  parsePortProxyPath,
  proxyPortHttp,
  proxyPortUpgrade,
} from './port-proxy.mjs';

const SECRET_HEADER = 'x-dsh-cloud-gateway-secret';
const PI_UI_HEADER = 'x-dsh-cloud-pi-ui';
const STATUS_PATH = '/_dsh_cloud/status';
const ROAM_SSO_PATH = '/_dsh_cloud/pi-roam-sso';
const MIN_SECRET_LEN = 32;

const SELF_UNREGISTER_SW = [
  '/* dsh-cloud: disable root-scoped PWA service worker to prevent route hijacking */',
  'self.addEventListener("install", () => self.skipWaiting());',
  'self.addEventListener("activate", (e) => {',
  '  e.waitUntil(self.registration.unregister().then(() => self.clients.claim()));',
  '});',
  '',
].join('\n');

export function loadGatewaySecret(secretFile, unlinkAfterRead = true) {
  if (!secretFile || typeof secretFile !== 'string') {
    throw new Error('pi-cloud-shim: DSH_CLOUD_SECRET_FILE is required');
  }
  const raw = readFileSync(secretFile, 'utf8').trim();
  if (unlinkAfterRead) {
    try {
      unlinkSync(secretFile);
    } catch (err) {
      if (err && err.code !== 'ENOENT') throw err;
    }
  }
  if (raw.length < MIN_SECRET_LEN || !/^[A-Za-z0-9_-]+$/u.test(raw)) {
    throw new Error(`pi-cloud-shim: gateway secret must be at least ${MIN_SECRET_LEN} base64url chars`);
  }
  return Buffer.from(raw, 'ascii');
}

function readSingleHeader(headers, name) {
  const val = headers[name];
  if (typeof val !== 'string' || val.includes(',')) return undefined;
  return val.trim();
}

export function matchesSecret(actualValue, expectedBuf) {
  if (typeof actualValue !== 'string' || actualValue.length !== expectedBuf.length) return false;
  const actualBuf = Buffer.from(actualValue, 'ascii');
  return actualBuf.length === expectedBuf.length && timingSafeEqual(actualBuf, expectedBuf);
}

export function resolveBackendUI(req) {
  const explicit = (readSingleHeader(req.headers, PI_UI_HEADER) || '').toLowerCase();
  if (explicit === 'pi-roam' || explicit === 'pi-web') {
    return explicit;
  }
  const rawPath = (req.url || '/').split('?')[0];
  if (
    rawPath === '/chord' ||
    rawPath.startsWith('/chord/') ||
    rawPath === '/_chord' ||
    rawPath.startsWith('/_chord/') ||
    rawPath === '/_pi-roam' ||
    rawPath.startsWith('/_pi-roam/') ||
    rawPath === '/_p4' ||
    rawPath.startsWith('/_p4/') ||
    rawPath.startsWith('/x/') ||
    rawPath.startsWith('/v1/')
  ) {
    return 'pi-roam';
  }
  return 'pi-web';
}

function waitForTCPPort(host, port, timeoutMs = 30000, isAlive = () => true) {
  const deadline = Date.now() + timeoutMs;
  return new Promise((resolve, reject) => {
    const attempt = () => {
      if (!isAlive()) {
        reject(new Error(`backend exited before listening on ${host}:${port}`));
        return;
      }
      const sock = net.createConnection({ host, port });
      let settled = false;
      const onSuccess = () => {
        if (settled) return;
        settled = true;
        sock.destroy();
        resolve();
      };
      const onFail = () => {
        if (settled) return;
        settled = true;
        sock.destroy();
        if (Date.now() >= deadline) {
          reject(new Error(`timed out waiting for ${host}:${port}`));
          return;
        }
        setTimeout(attempt, 150);
      };
      sock.once('connect', onSuccess);
      sock.once('error', onFail);
      sock.setTimeout(1000, onFail);
    };
    attempt();
  });
}

function fetchLocalJSON(port, reqPath, timeoutMs = 1500) {
  return new Promise((resolve, reject) => {
    const req = http.request(
      {
        hostname: '127.0.0.1',
        port,
        path: reqPath,
        method: 'GET',
        headers: { Host: `127.0.0.1:${port}`, Accept: 'application/json' },
        timeout: timeoutMs,
      },
      (res) => {
        if (res.statusCode !== 200) {
          res.resume();
          reject(new Error(`HTTP ${res.statusCode}`));
          return;
        }
        const chunks = [];
        let size = 0;
        res.on('data', (chunk) => {
          size += chunk.length;
          if (size <= 512 * 1024) chunks.push(chunk);
        });
        res.on('end', () => {
          try {
            resolve(JSON.parse(Buffer.concat(chunks).toString('utf8')));
          } catch (err) {
            reject(err);
          }
        });
      },
    );
    req.on('error', reject);
    req.on('timeout', () => {
      req.destroy(new Error('timeout'));
    });
    req.end();
  });
}

function execFileText(cmd, args, env, timeoutMs = 5000) {
  return new Promise((resolve, reject) => {
    execFile(cmd, args, { env, timeout: timeoutMs, maxBuffer: 256 * 1024 }, (err, stdout, stderr) => {
      if (err) {
        reject(new Error(`${cmd} ${args.join(' ')} failed: ${stderr || err.message}`));
        return;
      }
      resolve(String(stdout || ''));
    });
  });
}

function parseRoamOwnerLinkPath(output) {
  const text = String(output || '');
  const match = text.match(/(\/(?:_pi-roam|_p4)\/sign-in\/owner\/#[A-Za-z0-9._~-]+)/);
  if (match) return match[1];
  const hashMatch = text.match(/#([A-Za-z0-9._~-]{16,})/);
  if (hashMatch) return `/_pi-roam/sign-in/owner/#${hashMatch[1]}`;
  return null;
}

function buildBackendEnv(extra = {}) {
  const env = { ...process.env };
  // Never pass gateway-secret path or launch-only shim knobs down to agent subprocesses.
  for (const key of Object.keys(env)) {
    if (key.startsWith('DSH_CLOUD_')) {
      delete env[key];
    }
  }
  return { ...env, ...extra };
}

function buildRoamEnv(extra = {}) {
  const home = process.env.HOME || '/home/harness';
  return buildBackendEnv({
    XDG_CONFIG_HOME: process.env.XDG_CONFIG_HOME || `${home}/.config`,
    XDG_DATA_HOME: process.env.XDG_DATA_HOME || `${home}/.local/share`,
    XDG_STATE_HOME: process.env.XDG_STATE_HOME || `${home}/.local/state`,
    XDG_CACHE_HOME: process.env.XDG_CACHE_HOME || `${home}/.cache`,
    ...extra,
  });
}

export function parsePiRoamStatusWorkers(output) {
  const text = String(output || '').trim();
  if (!text) return 0;
  // Forward-compatible with any future Pi Roam version that emits JSON status output.
  if (text.startsWith('{')) {
    try {
      const parsed = JSON.parse(text);
      if (Array.isArray(parsed?.workers)) {
        return parsed.workers.length;
      }
    } catch {
      // fall through to plain-text parsing
    }
  }
  const match = text.match(/^\s*workers\s+(.+?)\s*$/im);
  if (!match) return 0;
  const val = match[1].trim();
  if (!val || val.toLowerCase() === 'none') return 0;
  return val.split(/\s+/).filter(Boolean).length;
}

function createManagedBackend(name, opts) {
  let child = null;
  let readyPromise = null;
  let ready = false;
  let restarting = false;

  const isAlive = () => Boolean(child && child.exitCode === null && !child.killed);

  async function spawnAndWaitReady() {
    const spawned = opts.spawnFn();
    child = spawned;
    ready = false;
    let spawnErr = null;
    spawned.once('error', (err) => {
      spawnErr = err;
      console.error(`[pi-cloud-shim] ${name} spawn error: ${err instanceof Error ? err.message : String(err)}`);
      if (child === spawned) {
        child = null;
        ready = false;
        if (!restarting) {
          readyPromise = null;
        }
      }
    });
    spawned.once('exit', (code, signal) => {
      console.error(`[pi-cloud-shim] ${name} exited (code=${code} signal=${signal})`);
      if (child === spawned) {
        child = null;
        ready = false;
        if (!restarting) {
          readyPromise = null;
        }
      }
    });
    try {
      await waitForTCPPort('127.0.0.1', opts.port, opts.bootTimeoutMs || 35000, () => !spawnErr && isAlive());
    } catch (err) {
      if (spawnErr) throw spawnErr;
      throw err;
    }
  }

  function stopAndWait(timeoutMs = 8000) {
    const current = child;
    if (!current || current.exitCode !== null) {
      child = null;
      ready = false;
      return Promise.resolve();
    }
    return new Promise((resolve) => {
      let settled = false;
      const finish = () => {
        if (settled) return;
        settled = true;
        clearTimeout(killTimer);
        if (child === current) {
          child = null;
          ready = false;
        }
        resolve();
      };
      current.once('exit', finish);
      const pid = current.pid;
      const sendSig = (sig) => {
        try {
          process.kill(-pid, sig);
        } catch {
          try {
            current.kill(sig);
          } catch {
            // ignore
          }
        }
      };
      const killTimer = setTimeout(() => {
        sendSig('SIGKILL');
        setTimeout(finish, 1000).unref();
      }, timeoutMs);
      killTimer.unref();
      sendSig('SIGTERM');
    });
  }

  async function ensureStarted() {
    if (ready && isAlive()) return;
    if (readyPromise) return readyPromise;

    readyPromise = (async () => {
      let ctx = undefined;
      if (typeof opts.beforeStart === 'function') {
        ctx = await opts.beforeStart();
      }
      await spawnAndWaitReady();
      if (typeof opts.afterFirstReady === 'function') {
        const shouldRestart = await opts.afterFirstReady(ctx);
        if (shouldRestart) {
          restarting = true;
          try {
            await stopAndWait(8000);
            if (typeof opts.beforeRestart === 'function') {
              await opts.beforeRestart(ctx);
            }
            await spawnAndWaitReady();
          } finally {
            restarting = false;
          }
        }
      }
      ready = true;
    })().catch((err) => {
      ready = false;
      readyPromise = null;
      throw err;
    });

    return readyPromise;
  }

  function stop() {
    if (!child || child.exitCode !== null) return;
    const pid = child.pid;
    try {
      process.kill(-pid, 'SIGTERM');
    } catch {
      try {
        child.kill('SIGTERM');
      } catch {
        // ignore
      }
    }
  }

  return {
    port: opts.port,
    isRunning: () => ready && isAlive(),
    ensureStarted,
    stop,
    stopAndWait,
  };
}

async function waitForCondition(checkFn, timeoutMs = 3000, intervalMs = 100) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      if (await checkFn()) return true;
    } catch {
      // retry until deadline
    }
    await new Promise((r) => setTimeout(r, intervalMs));
  }
  try {
    return Boolean(await checkFn());
  } catch {
    return false;
  }
}

export function extractHostname(authority) {
  const raw = String(authority || '').trim();
  if (!raw) return '';
  // Bare IPv6 literal without brackets (e.g. "::1" or "2001:db8::1").
  if (!raw.startsWith('[') && raw.indexOf(':') !== raw.lastIndexOf(':')) {
    return raw.toLowerCase();
  }
  try {
    const parsed = new URL(`http://${raw}`);
    return parsed.hostname.replace(/^\[|\]$/g, '').toLowerCase();
  } catch {
    return raw.replace(/:\d+$/, '').replace(/^\[|\]$/g, '').toLowerCase();
  }
}

export function isLoopbackHost(authority) {
  const host = extractHostname(authority);
  return host === '127.0.0.1' || host === 'localhost' || host === '::1' || host.endsWith('.localhost');
}

export function buildPiWebAllowedHosts(trustedHosts) {
  const out = new Set(['127.0.0.1', 'localhost']);
  for (const raw of trustedHosts) {
    const trimmed = String(raw || '').trim();
    if (!trimmed) continue;
    out.add(trimmed);
    const bare = extractHostname(trimmed);
    if (bare) out.add(bare);
  }
  return [...out].join(',');
}

export function normalizePublicAuthority(authority) {
  const raw = String(authority || '').trim();
  if (!raw) return '';
  try {
    const parsed = new URL(`https://${raw}`);
    const host = parsed.hostname.toLowerCase();
    const port = parsed.port;
    if (!host) return '';
    // URL.hostname already preserves brackets for IPv6 literals (e.g. "[2001:db8::1]").
    return port && port !== '443' ? `${host}:${port}` : host;
  } catch {
    return raw.toLowerCase();
  }
}

export function resolveRoamPublicHost(trustedHosts, publicBaseURL = '') {
  // Pi Roam's --public-host mode always treats admitted remote hosts as HTTPS (emitting https://
  // script-src / wss:// connect-src CSP and requiring Origin: https://<host>). For plain http://
  // deployments, return empty so the shim bridges through loopback admission and rewrites CSP/Origin.
  const pub = String(publicBaseURL || '').trim().toLowerCase();
  if (pub.startsWith('http://')) {
    return '';
  }
  for (const raw of trustedHosts) {
    const authority = normalizePublicAuthority(raw);
    if (authority && !isLoopbackHost(authority)) {
      return authority;
    }
  }
  return '';
}

function sameHostOrigin(originHeader, browserHost) {
  const rawOrigin = String(originHeader || '').trim();
  const rawHost = String(browserHost || '').trim();
  if (!rawOrigin || !rawHost) return false;
  try {
    const parsedOrigin = new URL(rawOrigin);
    if (parsedOrigin.protocol !== 'http:' && parsedOrigin.protocol !== 'https:') {
      return false;
    }
    const parsedHost = new URL(`${parsedOrigin.protocol}//${rawHost}`);
    return parsedOrigin.host.toLowerCase() === parsedHost.host.toLowerCase();
  } catch {
    return false;
  }
}

export function rewriteLoopbackRoamResponseHeaders(rawHeaders, targetPort, browserHost, forwardedProto = 'http') {
  const host = String(browserHost || '').trim();
  if (!host) return rawHeaders;
  const scheme = String(forwardedProto || '').toLowerCase() === 'https' ? 'https' : 'http';
  const wsScheme = scheme === 'https' ? 'wss' : 'ws';
  const localHttpOrigin = `http://127.0.0.1:${targetPort}`;
  const localWsOrigin = `ws://127.0.0.1:${targetPort}`;
  const publicHttpOrigin = `${scheme}://${host}`;
  const publicWsOrigin = `${wsScheme}://${host}`;

  const rewriteValue = (val) => {
    if (typeof val !== 'string') return val;
    return val.replaceAll(localHttpOrigin, publicHttpOrigin).replaceAll(localWsOrigin, publicWsOrigin);
  };

  const out = {};
  for (const [k, v] of Object.entries(rawHeaders)) {
    const lower = k.toLowerCase();
    if (
      lower === 'content-security-policy' ||
      lower === 'content-security-policy-report-only' ||
      lower === 'location'
    ) {
      out[k] = Array.isArray(v) ? v.map(rewriteValue) : rewriteValue(v);
    } else {
      out[k] = v;
    }
  }
  return out;
}

/**
 * Create the Pi cloud gateway shim HTTP server.
 * Options allow injecting mock backends/hooks for deterministic unit tests.
 */
export function createShimServer(options = {}) {
  const expectedSecret = options.expectedSecret;
  if (!Buffer.isBuffer(expectedSecret) || expectedSecret.length < MIN_SECRET_LEN) {
    throw new Error('pi-cloud-shim: valid expectedSecret Buffer is required');
  }

  const piWebPort = Number(options.piWebPort || process.env.PI_CLOUD_WEB_PORT || 30141);
  const piRoamPort = Number(options.piRoamPort || process.env.PI_CLOUD_ROAM_PORT || 8799);
  const trustedHostsRaw = String(options.trustedHosts ?? process.env.DSH_CLOUD_TRUSTED_HOST ?? '').trim();
  const trustedHosts = trustedHostsRaw
    .split(',')
    .map((h) => h.trim())
    .filter(Boolean);
  const publicBaseURL = String(options.publicBaseURL ?? process.env.DSH_CLOUD_PUBLIC_URL ?? '').trim();
  const publicHostForRoam = resolveRoamPublicHost(trustedHosts, publicBaseURL);
  const workspaceDir = options.workspaceDir || process.env.PI_CLOUD_WORKSPACE_DIR || '/workspace/default';
  const piWebBin = options.piWebBin || process.env.PI_WEB_BIN || 'pi-web';
  const piRoamBin = options.piRoamBin || process.env.PI_ROAM_BIN || 'pi-roam';
  const roamOwnerName = normalizeOwnerName(options.roamOwnerName ?? process.env.DSH_CLOUD_OWNER_NAME ?? '');
  const roamPublicBase = String(options.roamPublicBase ?? process.env.DSH_CLOUD_ROAM_PUBLIC_BASE ?? '').trim();
  const roamStorePath = options.roamStorePath || resolveRoamStorePath(process.env);
  const roamConfigDir = options.roamConfigDir || resolveRoamConfigDir(process.env);
  const roamSyncStatePath = options.roamSyncStatePath || resolveRoamOwnerSyncStatePath(process.env);
  const runSyncRoamOwner =
    options.syncRoamOwner ||
    (() => syncRoamOwnerName({ storePath: roamStorePath, statePath: roamSyncStatePath, desiredName: roamOwnerName }));
  const checkRoamOwnerRow = options.hasRoamOwnerRow || (() => hasRoamOwnerRow(roamStorePath));
  const runSyncRoamPublicBase =
    options.syncRoamPublicBase ||
    (() => syncRoamPublicBasePlugin({ configDir: roamConfigDir, publicBase: roamPublicBase }));

  const piWebBackend = options.piWebBackend || createManagedBackend('pi-web', {
    port: piWebPort,
    bootTimeoutMs: 35000,
    spawnFn: () => {
      const allowedHosts = buildPiWebAllowedHosts(trustedHosts);
      const env = buildBackendEnv({
        PORT: String(piWebPort),
        PI_WEB_HOSTNAME: '127.0.0.1',
        PI_WEB_NO_OPEN: '1',
        PI_WEB_SKIP_VERSION_CHECK: '1',
        PI_WEB_ALLOWED_HOSTS: allowedHosts,
        PI_CODING_AGENT_DIR: process.env.PI_CODING_AGENT_DIR || `${process.env.HOME || '/home/harness'}/.pi/agent`,
      });
      console.error(`[pi-cloud-shim] lazy-starting @agegr/pi-web on 127.0.0.1:${piWebPort}`);
      return spawn(piWebBin, ['--hostname', '127.0.0.1', '--port', String(piWebPort), '--no-open'], {
        cwd: workspaceDir,
        env,
        detached: true,
        stdio: 'inherit',
      });
    },
  });

  const piRoamBackend = options.piRoamBackend || createManagedBackend('pi-roam', {
    port: piRoamPort,
    bootTimeoutMs: 45000,
    beforeStart: async () => {
      try {
        const pubRes = await runSyncRoamPublicBase();
        if (pubRes && pubRes.status === 'synced') {
          console.error(`[pi-cloud-shim] pi-roam public base synced: ${pubRes.base}`);
        }
      } catch (err) {
        console.error(`[pi-cloud-shim] pi-roam public base plugin sync warning: ${err instanceof Error ? err.message : String(err)}`);
      }
      if (!roamOwnerName) {
        return { needsFirstBootSync: false };
      }
      try {
        const syncRes = await runSyncRoamOwner();
        if (syncRes && syncRes.status === 'updated') {
          console.error(`[pi-cloud-shim] pi-roam owner synced: "${syncRes.previousName}" -> "${syncRes.name}"`);
        } else if (syncRes && syncRes.status === 'missing-db' && roamOwnerName !== 'Harness') {
          return { needsFirstBootSync: true };
        }
      } catch (err) {
        console.error(`[pi-cloud-shim] pi-roam owner pre-start sync warning: ${err instanceof Error ? err.message : String(err)}`);
      }
      return { needsFirstBootSync: false };
    },
    afterFirstReady: async (ctx) => {
      if (!ctx || !ctx.needsFirstBootSync) return false;
      const ownerSeeded = await waitForCondition(checkRoamOwnerRow, 3000, 100);
      if (!ownerSeeded) {
        console.error('[pi-cloud-shim] pi-roam owner row not detected after first boot; skipping bootstrap restart');
        return false;
      }
      console.error('[pi-cloud-shim] pi-roam first-boot store initialized; restarting once to apply tenant owner name');
      return true;
    },
    beforeRestart: async () => {
      try {
        const syncRes = await runSyncRoamOwner();
        if (syncRes && syncRes.status === 'updated') {
          console.error(`[pi-cloud-shim] pi-roam first-boot owner synced: "${syncRes.previousName}" -> "${syncRes.name}"`);
        }
      } catch (err) {
        console.error(`[pi-cloud-shim] pi-roam first-boot owner sync warning: ${err instanceof Error ? err.message : String(err)}`);
      }
    },
    spawnFn: options.piRoamSpawnFn || (() => {
      const env = buildRoamEnv();
      const args = ['server', '--host', '127.0.0.1', '--port', String(piRoamPort)];
      if (publicHostForRoam) {
        args.push('--public-host', publicHostForRoam);
      }
      console.error(`[pi-cloud-shim] lazy-starting pi-roam on 127.0.0.1:${piRoamPort}`);
      return spawn(piRoamBin, args, {
        cwd: workspaceDir,
        env,
        detached: true,
        stdio: 'inherit',
      });
    }),
  });

  const getPiWebActivity = options.getPiWebActivity || (async () => {
    if (!piWebBackend.isRunning()) {
      return { runningAgents: 0, runningTerminals: 0 };
    }
    let runningAgents = 0;
    let runningTerminals = 0;
    try {
      const sess = await fetchLocalJSON(piWebBackend.port, '/api/sessions?summary=1', 1500);
      if (sess && Array.isArray(sess.runningSessionIds)) {
        runningAgents = sess.runningSessionIds.length;
      }
    } catch {
      // ignore transient probe errors
    }
    try {
      const terms = await fetchLocalJSON(piWebBackend.port, '/api/terminal', 1000);
      if (Array.isArray(terms)) {
        runningTerminals = terms.length;
      } else if (terms && Array.isArray(terms.terminals)) {
        runningTerminals = terms.terminals.length;
      } else if (terms && Array.isArray(terms.sessions)) {
        runningTerminals = terms.sessions.length;
      }
    } catch {
      // terminal listing endpoint shape may vary or return 405; treat as 0
    }
    return { runningAgents, runningTerminals };
  });

  const roamActivityCacheMs = Math.max(0, Number(options.roamActivityCacheMs ?? 3000));
  const execRoamStatus =
    options.execRoamStatus ||
    (() => execFileText(piRoamBin, ['status'], buildRoamEnv(), 1500));
  let roamActivityCache = { expiresAt: 0, value: { runningAgents: 0 } };
  let roamActivityInFlight = null;

  const getPiRoamActivity = options.getPiRoamActivity || (async () => {
    if (!piRoamBackend.isRunning()) {
      roamActivityCache = { expiresAt: 0, value: { runningAgents: 0 } };
      return { runningAgents: 0 };
    }
    const now = Date.now();
    if (roamActivityCacheMs > 0 && now < roamActivityCache.expiresAt) {
      return roamActivityCache.value;
    }
    if (roamActivityInFlight) {
      return roamActivityInFlight;
    }
    roamActivityInFlight = (async () => {
      try {
        const out = await execRoamStatus();
        const val = { runningAgents: parsePiRoamStatusWorkers(out) };
        if (roamActivityCacheMs > 0) {
          roamActivityCache = { expiresAt: Date.now() + roamActivityCacheMs, value: val };
        }
        return val;
      } catch {
        return roamActivityCache.expiresAt > 0 ? roamActivityCache.value : { runningAgents: 0 };
      } finally {
        roamActivityInFlight = null;
      }
    })();
    return roamActivityInFlight;
  });

  const fetchRoamOwnerLinkPath = options.fetchRoamOwnerLinkPath || (async () => {
    await piRoamBackend.ensureStarted();
    const out = await execFileText(piRoamBin, ['login', '--link'], buildRoamEnv(), 5000);
    const linkPath = parseRoamOwnerLinkPath(out);
    if (!linkPath) {
      throw new Error(`unable to parse Pi Roam owner link from output: ${out.trim()}`);
    }
    return linkPath;
  });

  async function inspectStatus() {
    const [webAct, roamAct] = await Promise.all([getPiWebActivity(), getPiRoamActivity()]);
    const runningAgents = (webAct.runningAgents || 0) + (roamAct.runningAgents || 0);
    const runningTerminals = webAct.runningTerminals || 0;
    const activeTasks = runningAgents > 0 || runningTerminals > 0;
    return {
      ready: true,
      activeTasks,
      nextScheduledAt: null,
      activity: {
        runningAgents,
        queuedAgents: 0,
        activeJobs: 0,
        runningTerminals,
      },
    };
  }

  function sanitizeProxyHeaders(rawHeaders, targetPort, backendUI) {
    const origHost = readSingleHeader(rawHeaders, 'host') || '';
    const forwardedProto = (readSingleHeader(rawHeaders, 'x-forwarded-proto') || '').toLowerCase();
    const loopbackRoam = backendUI === 'pi-roam' && !publicHostForRoam;
    const out = {};
    for (const [k, v] of Object.entries(rawHeaders)) {
      if (v === undefined) continue;
      const lower = k.toLowerCase();
      if (lower.startsWith('x-dsh-cloud-')) continue;
      if (loopbackRoam && (lower === 'forwarded' || lower.startsWith('x-forwarded-'))) {
        // Pi Roam's loopback admission refuses any request carrying Forwarded / X-Forwarded-* headers.
        continue;
      }
      out[k] = v;
    }
    // Preserve browser Host for pi-web (matches PI_WEB_ALLOWED_HOSTS) and HTTPS pi-roam (--public-host),
    // falling back to loopback when Host is missing.
    if (!out.host && !out.Host) {
      out.host = `127.0.0.1:${targetPort}`;
    }
    if (loopbackRoam) {
      // Loopback admission (plain http:// deployments and local dev): present 127.0.0.1:<port> so
      // Pi Roam admits the request cleanly as http://127.0.0.1:<port>, and rewrite same-origin
      // Origin headers while leaving foreign origins untouched so Pi Roam still rejects them.
      out.host = `127.0.0.1:${targetPort}`;
      delete out.Host;
      const incomingOrigin = out.origin ?? out.Origin;
      if (typeof incomingOrigin === 'string' && sameHostOrigin(incomingOrigin, origHost)) {
        out.origin = `http://127.0.0.1:${targetPort}`;
        delete out.Origin;
      }
    }
    return { headers: out, origHost, forwardedProto, loopbackRoam };
  }

  const server = http.createServer(async (req, res) => {
    try {
      const candidate = readSingleHeader(req.headers, SECRET_HEADER);
      if (!matchesSecret(candidate, expectedSecret)) {
        res.writeHead(401, { 'cache-control': 'no-store' });
        res.end('unauthorized\n');
        return;
      }

      const pathname = (req.url || '/').split('?')[0];

      if (pathname === STATUS_PATH) {
        if (req.method !== 'GET' && req.method !== 'HEAD') {
          res.writeHead(405, { allow: 'GET, HEAD', 'cache-control': 'no-store' });
          res.end();
          return;
        }
        try {
          const snapshot = await inspectStatus();
          const body = JSON.stringify(snapshot);
          res.writeHead(200, {
            'content-type': 'application/json; charset=utf-8',
            'content-length': String(Buffer.byteLength(body)),
            'cache-control': 'no-store',
          });
          if (req.method === 'HEAD') res.end();
          else res.end(body);
        } catch (err) {
          const body = JSON.stringify({ error: 'status probe unavailable', detail: String(err) });
          res.writeHead(503, {
            'content-type': 'application/json; charset=utf-8',
            'content-length': String(Buffer.byteLength(body)),
            'cache-control': 'no-store',
          });
          if (req.method === 'HEAD') res.end();
          else res.end(body);
        }
        return;
      }

      if (pathname === ROAM_SSO_PATH) {
        if (req.method !== 'GET' && req.method !== 'HEAD') {
          res.writeHead(405, { allow: 'GET, HEAD', 'cache-control': 'no-store' });
          res.end();
          return;
        }
        try {
          const linkPath = await fetchRoamOwnerLinkPath();
          res.writeHead(302, {
            location: linkPath,
            'cache-control': 'no-store',
          });
          res.end();
        } catch (err) {
          const body = `pi-roam auto sign-in failed: ${err instanceof Error ? err.message : String(err)}\n`;
          res.writeHead(503, {
            'content-type': 'text/plain; charset=utf-8',
            'content-length': String(Buffer.byteLength(body)),
            'cache-control': 'no-store',
          });
          res.end(body);
        }
        return;
      }

      if (pathname === PORTS_PATH) {
        if (req.method !== 'GET' && req.method !== 'HEAD') {
          res.writeHead(405, { allow: 'GET, HEAD', 'cache-control': 'no-store' });
          res.end();
          return;
        }
        const extraBlocked = new Set([piWebBackend.port, piRoamBackend.port]);
        const addr = server.address();
        if (addr && typeof addr === 'object' && addr.port) extraBlocked.add(addr.port);
        const ports = await discoverListeningPorts({ extraBlockedPorts: extraBlocked });
        const body = JSON.stringify({ ports });
        res.writeHead(200, {
          'content-type': 'application/json; charset=utf-8',
          'content-length': String(Buffer.byteLength(body)),
          'cache-control': 'no-store',
        });
        if (req.method === 'HEAD') res.end();
        else res.end(body);
        return;
      }

      if (pathname.startsWith(PORT_PROXY_PREFIX)) {
        const extraBlocked = new Set([piWebBackend.port, piRoamBackend.port]);
        const addr = server.address();
        if (addr && typeof addr === 'object' && addr.port) extraBlocked.add(addr.port);
        const parsed = parsePortProxyPath(req.url || '/', extraBlocked);
        proxyPortHttp(req, res, parsed?.port, parsed?.forwardPath || '/', { extraBlockedPorts: extraBlocked });
        return;
      }

      const backendUI = resolveBackendUI(req);

      // Neutralize pi-web root-scoped PWA Service Worker so it cannot hijack dsh-cloud routes.
      if (backendUI === 'pi-web' && pathname === '/sw.js' && (req.method === 'GET' || req.method === 'HEAD')) {
        res.writeHead(200, {
          'content-type': 'application/javascript; charset=utf-8',
          'content-length': String(Buffer.byteLength(SELF_UNREGISTER_SW)),
          'cache-control': 'no-store',
          'service-worker-allowed': '/',
        });
        if (req.method === 'HEAD') res.end();
        else res.end(SELF_UNREGISTER_SW);
        return;
      }

      const backend = backendUI === 'pi-roam' ? piRoamBackend : piWebBackend;
      try {
        await backend.ensureStarted();
      } catch (err) {
        if (!res.destroyed && !res.headersSent) {
          const body = `${backendUI} backend failed to start: ${err instanceof Error ? err.message : String(err)}\n`;
          res.writeHead(503, {
            'content-type': 'text/plain; charset=utf-8',
            'content-length': String(Buffer.byteLength(body)),
            'cache-control': 'no-store',
          });
          res.end(body);
        }
        return;
      }

      if (req.destroyed || res.destroyed) {
        return;
      }

      const { headers: proxyHeaders, origHost, forwardedProto, loopbackRoam } = sanitizeProxyHeaders(
        req.headers,
        backend.port,
        backendUI,
      );
      const upstreamReq = http.request(
        {
          hostname: '127.0.0.1',
          port: backend.port,
          method: req.method,
          path: req.url,
          headers: proxyHeaders,
        },
        (upstreamRes) => {
          upstreamRes.on('error', () => {
            if (!res.destroyed) res.destroy();
          });
          const resHeaders = loopbackRoam
            ? rewriteLoopbackRoamResponseHeaders(upstreamRes.headers, backend.port, origHost, forwardedProto)
            : upstreamRes.headers;
          if (!res.destroyed && !res.headersSent) {
            res.writeHead(upstreamRes.statusCode || 502, resHeaders);
          }
          upstreamRes.pipe(res);
        },
      );

      upstreamReq.setTimeout(120_000, () => {
        upstreamReq.destroy(new Error('upstream response timeout'));
      });

      upstreamReq.on('error', (err) => {
        if (res.destroyed) return;
        if (!res.headersSent) {
          const body = `upstream ${backendUI} error: ${err.message}\n`;
          res.writeHead(502, {
            'content-type': 'text/plain; charset=utf-8',
            'content-length': String(Buffer.byteLength(body)),
          });
          res.end(body);
        } else {
          res.end();
        }
      });

      req.on('error', () => {
        upstreamReq.destroy();
      });

      res.on('close', () => {
        if (!res.writableEnded) {
          upstreamReq.destroy();
        }
      });

      req.pipe(upstreamReq);
    } catch (err) {
      console.error(`[pi-cloud-shim] unhandled HTTP request error: ${err instanceof Error ? err.message : String(err)}`);
      if (!res.destroyed) {
        if (!res.headersSent) {
          res.writeHead(500, { 'content-type': 'text/plain; charset=utf-8', 'cache-control': 'no-store' });
          res.end('internal shim error\n');
        } else {
          res.destroy();
        }
      }
    }
  });

  server.on('upgrade', async (req, clientSocket, head) => {
    try {
      const candidate = readSingleHeader(req.headers, SECRET_HEADER);
      if (!matchesSecret(candidate, expectedSecret)) {
        clientSocket.write('HTTP/1.1 401 Unauthorized\r\nConnection: close\r\n\r\n');
        clientSocket.destroy();
        return;
      }

      const upgradePathname = (req.url || '/').split('?')[0];
      if (upgradePathname === PORT_WS_PATH || upgradePathname.startsWith(PORT_PROXY_PREFIX)) {
        const extraBlocked = new Set([piWebBackend.port, piRoamBackend.port]);
        const addr = server.address();
        if (addr && typeof addr === 'object' && addr.port) extraBlocked.add(addr.port);
        let targetPort = null;
        let forwardPath = '/';
        if (upgradePathname === PORT_WS_PATH) {
          targetPort = readSingleHeader(req.headers, PREVIEW_PORT_HEADER);
          forwardPath = readSingleHeader(req.headers, PREVIEW_PATH_HEADER) || '/';
        } else {
          const parsed = parsePortProxyPath(req.url || '/', extraBlocked);
          targetPort = parsed?.port;
          forwardPath = parsed?.forwardPath || '/';
        }
        proxyPortUpgrade(req, clientSocket, head, targetPort, forwardPath, { extraBlockedPorts: extraBlocked });
        return;
      }

      const backendUI = resolveBackendUI(req);
      const backend = backendUI === 'pi-roam' ? piRoamBackend : piWebBackend;
      try {
        await backend.ensureStarted();
      } catch {
        if (!clientSocket.destroyed) {
          clientSocket.write('HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\n\r\n');
          clientSocket.destroy();
        }
        return;
      }

      if (clientSocket.destroyed) {
        return;
      }

      let connected = false;
      const upstreamSocket = net.createConnection({ host: '127.0.0.1', port: backend.port }, () => {
        if (clientSocket.destroyed) {
          upstreamSocket.destroy();
          return;
        }
        connected = true;
        const { headers } = sanitizeProxyHeaders(req.headers, backend.port, backendUI);
        const lines = [`${req.method} ${req.url} HTTP/${req.httpVersion}`];
        for (const [k, v] of Object.entries(headers)) {
          if (Array.isArray(v)) {
            for (const item of v) lines.push(`${k}: ${item}`);
          } else {
            lines.push(`${k}: ${v}`);
          }
        }
        lines.push('', '');
        upstreamSocket.write(lines.join('\r\n'));
        if (head && head.length > 0) {
          upstreamSocket.write(head);
        }
        upstreamSocket.pipe(clientSocket);
        clientSocket.pipe(upstreamSocket);
      });

      const cleanup = () => {
        if (!clientSocket.destroyed) clientSocket.destroy();
        if (!upstreamSocket.destroyed) upstreamSocket.destroy();
      };

      upstreamSocket.on('error', () => {
        if (!connected && !clientSocket.destroyed) {
          clientSocket.write('HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n');
        }
        cleanup();
      });
      upstreamSocket.on('close', cleanup);
      clientSocket.on('error', cleanup);
      clientSocket.on('close', cleanup);
    } catch (err) {
      console.error(`[pi-cloud-shim] unhandled upgrade error: ${err instanceof Error ? err.message : String(err)}`);
      if (!clientSocket.destroyed) {
        clientSocket.destroy();
      }
    }
  });

  const stopBackends = () => {
    piWebBackend.stop();
    piRoamBackend.stop();
  };

  const stopBackendsAndWait = async (timeoutMs = 7000) => {
    const stopOne = (backend) => {
      if (typeof backend.stopAndWait === 'function') {
        return backend.stopAndWait(timeoutMs);
      }
      backend.stop();
      return Promise.resolve();
    };
    await Promise.allSettled([stopOne(piWebBackend), stopOne(piRoamBackend)]);
  };

  return { server, stopBackends, stopBackendsAndWait };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const secretFile = process.env.DSH_CLOUD_SECRET_FILE || '/run/dsh-cloud/gateway-secret';
  const unlinkSecret = process.env.DSH_CLOUD_KEEP_SECRET_FILE !== '1';
  const bindHost = process.env.DSH_CLOUD_BIND_HOST || '0.0.0.0';
  const bindPort = Number(process.env.DSH_CLOUD_BIND_PORT || 3080);

  const expectedSecret = loadGatewaySecret(secretFile, unlinkSecret);
  const { server, stopBackendsAndWait } = createShimServer({ expectedSecret });

  let shuttingDown = false;
  const shutdown = async (sig) => {
    if (shuttingDown) return;
    shuttingDown = true;
    console.error(`[pi-cloud-shim] received ${sig}, stopping backends cleanly...`);
    const forceExitTimer = setTimeout(() => {
      console.error('[pi-cloud-shim] graceful shutdown timed out; forcing exit');
      process.exit(0);
    }, 8000);
    forceExitTimer.unref();
    try {
      server.close();
      await stopBackendsAndWait(7000);
    } catch (err) {
      console.error(`[pi-cloud-shim] shutdown error: ${err instanceof Error ? err.message : String(err)}`);
    } finally {
      clearTimeout(forceExitTimer);
      process.exit(0);
    }
  };
  process.on('SIGTERM', () => { void shutdown('SIGTERM'); });
  process.on('SIGINT', () => { void shutdown('SIGINT'); });

  server.listen(bindPort, bindHost, () => {
    console.error(`[pi-cloud-shim] listening on http://${bindHost}:${bindPort}`);
  });
}
