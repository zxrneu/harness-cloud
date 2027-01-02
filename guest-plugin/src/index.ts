/**
 * Cloud guest authentication provider and orchestrator status probe for dsh-cloud instances.
 * Reads a per-boot gateway secret once, unlinks its transport file, authenticates proxied owner
 * requests on ConnectionAuthentication, and serves a secret-authenticated activity snapshot.
 * @module @deepseek-ai/dsh-cloud-guest
 */

import { timingSafeEqual } from 'node:crypto'
import { readFileSync, unlinkSync } from 'node:fs'
import type { Context } from '@deepseek-ai/cordis'
import type {} from '@deepseek-ai/dsh-client-connection'
import type {} from '@deepseek-ai/dsh-host-webserver'
import { inspectCloudGuestStatus } from './activity.ts'
import {
  CLOUD_COLLABORATOR_PRINCIPAL_KIND,
  CollaboratorPeerRegistry,
  DEFAULT_ACTOR_HEADER,
  DEFAULT_PEER_REVOKE_PATH,
  DEFAULT_ROLE_HEADER,
  createCollaboratorAccessPolicy,
  isValidActorName,
  isValidCollaboratorRole,
} from './collaborator-access.ts'
import {
  DEFAULT_PORTS_PATH,
  DEFAULT_PORT_PROXY_PREFIX,
  DEFAULT_PORT_WS_PATH,
  PREVIEW_PATH_HEADER,
  PREVIEW_PORT_HEADER,
  discoverListeningPorts,
  parsePortProxyPath,
  proxyPortHttp,
  proxyPortUpgrade,
} from './port-proxy.ts'

export type { CloudGuestActivityBreakdown, CloudGuestStatusSnapshot } from './activity.ts'
export type { DiscoveredPort } from './port-proxy.ts'

/** Stable Cordis plugin name. */
export const name = 'cloud-guest'

/** Required Host services: Connection owns Peer creation and verifiers; WebServer hosts the status probe. */
export const inject = ['connection', 'connection:authentication', 'webServer'] as const

/** Default HTTP header carrying the per-boot gateway secret between dsh-cloud and the guest Host. */
const DEFAULT_SECRET_HEADER = 'x-dsh-cloud-gateway-secret'

/** Default exact pathname serving the orchestrator readiness, activity, and schedule snapshot. */
const DEFAULT_STATUS_PATH = '/_dsh_cloud/status'

/** Minimum accepted secret byte length so weak or empty credentials fail at plugin load. */
const MIN_SECRET_BYTES = 32

/** Validated configuration for the cloud guest integration plugin. */
export interface Config {
  /** Absolute path of the ephemeral file carrying the per-boot gateway secret. */
  readonly secretFile: string
  /** Remove {@link secretFile} immediately after reading it into memory; defaults to true. */
  readonly unlinkSecretFile?: boolean
  /** Lowercase HTTP header name verified against the gateway secret. */
  readonly secretHeader?: string
  /** Exact HTTP pathname for the orchestrator status probe. */
  readonly statusPath?: string
}

/** Resolve and validate plugin configuration with explicit defaults. */
function resolveConfig(config: Config): {
  readonly secretFile: string
  readonly unlinkSecretFile: boolean
  readonly secretHeader: string
  readonly statusPath: string
} {
  if (typeof config.secretFile !== 'string' || config.secretFile.trim().length === 0) {
    throw new Error('cloud-guest: config.secretFile must be a non-empty string')
  }
  const secretHeader = (config.secretHeader ?? DEFAULT_SECRET_HEADER).trim().toLowerCase()
  if (secretHeader.length === 0) {
    throw new Error('cloud-guest: config.secretHeader must be non-empty')
  }
  const statusPath = config.statusPath ?? DEFAULT_STATUS_PATH
  if (!/^\/[^\s?#]*$/u.test(statusPath)) {
    throw new Error(`cloud-guest: invalid statusPath "${statusPath}"`)
  }
  return {
    secretFile: config.secretFile,
    unlinkSecretFile: config.unlinkSecretFile ?? true,
    secretHeader,
    statusPath,
  }
}

/** Read and optionally unlink the one-time gateway secret file into a fixed ASCII buffer. */
function loadGatewaySecret(secretFile: string, unlinkSecretFile: boolean): Buffer {
  const raw = readFileSync(secretFile, 'utf8').trim()
  if (unlinkSecretFile) {
    try {
      unlinkSync(secretFile)
    } catch (error) {
      const code = (error as NodeJS.ErrnoException).code
      if (code !== 'ENOENT') throw error
    }
  }
  if (raw.length < MIN_SECRET_BYTES || !/^[A-Za-z0-9_-]+$/u.test(raw)) {
    throw new Error(`cloud-guest: gateway secret must be at least ${MIN_SECRET_BYTES} base64url characters`)
  }
  return Buffer.from(raw, 'ascii')
}

/** Extract a single non-duplicated header value from Fetch Headers or Node IncomingHttpHeaders. */
function readSingleHeader(
  headers: Headers | Readonly<Record<string, string | readonly string[] | undefined>>,
  headerName: string,
): string | undefined {
  if (headers instanceof Headers) {
    const value = headers.get(headerName)
    if (value === null || value.includes(',')) return undefined
    return value.trim()
  }
  const value = headers[headerName]
  if (typeof value !== 'string' || value.includes(',')) return undefined
  return value.trim()
}

/** Constant-time verification of the gateway secret header value. */
function matchesSecret(actualValue: string | undefined, expected: Buffer): boolean {
  if (actualValue === undefined || actualValue.length !== expected.length) return false
  const actual = Buffer.from(actualValue, 'ascii')
  return actual.length === expected.length && timingSafeEqual(actual, expected)
}

function resolveSelfListenPorts(ctx: Context): Set<number> {
  const blocked = new Set<number>()
  const webServer = (ctx as unknown as { webServer?: { port?: number } }).webServer
  if (typeof webServer?.port === 'number' && Number.isInteger(webServer.port) && webServer.port > 0) {
    blocked.add(webServer.port)
  }
  const envPort = Number(process.env.PORT || 0)
  if (Number.isInteger(envPort) && envPort > 0) {
    blocked.add(envPort)
  }
  return blocked
}

/**
 * Mount the cloud gateway authentication provider, orchestrator status probe, and port preview tunnel on the Host.
 * @param ctx - Plugin scope owning the owner Peer, authentication provider, and status/preview routes.
 * @param config - Validated secret file path, header name, and status route pathname.
 */
export function apply(ctx: Context, config: Config): void {
  const resolved = resolveConfig(config)
  const headerName = resolved.secretHeader
  const expectedSecret = loadGatewaySecret(resolved.secretFile, resolved.unlinkSecretFile)
  const ownerPeer = ctx.connection.createPeer({ principal: { kind: 'owner' } })

  const ctxAny = ctx as unknown as {
    get?: (name: string) => unknown
    inject?: (deps: readonly string[], callback: (scopedCtx: Context) => void) => void
    on?: (event: string, listener: (request: { url?: URL; headers?: Record<string, string | readonly string[] | undefined> }) => unknown, opts?: { prepend?: boolean }) => void
    effect?: (cb: () => () => void) => void
    webServer: {
      register: (opts: { kind: 'exact' | 'prefix'; path: string; auth: string; handler: (req: import('node:http').IncomingMessage, res: import('node:http').ServerResponse) => void | Promise<void> }) => void
      registerUpgrade?: (opts: { path: string; auth: string; handler: (req: import('node:http').IncomingMessage, socket: import('node:stream').Duplex, head: Buffer) => void }) => void
    }
  }

  let remoteAccessService: { registerPolicy?: (kind: string, policy: unknown) => (() => void) | void; invalidate?: (principal?: unknown) => void } | undefined
  const getRemoteAccess = () => {
    if (remoteAccessService) return remoteAccessService
    const svc = typeof ctxAny.get === 'function' ? ctxAny.get('remoteAccess') : (ctx as unknown as { remoteAccess?: typeof remoteAccessService }).remoteAccess
    if (svc) remoteAccessService = svc as typeof remoteAccessService
    return remoteAccessService
  }

  const collaboratorPeers = new CollaboratorPeerRegistry(
    ctx.connection as unknown as { createPeer: (opts: { principal: unknown }) => { principal?: unknown; dispose?: () => void } },
    getRemoteAccess,
  )

  const mountPolicy = (targetCtx: Context) => {
    const ra = getRemoteAccess()
    if (ra && typeof ra.registerPolicy === 'function') {
      try {
        ra.registerPolicy(CLOUD_COLLABORATOR_PRINCIPAL_KIND, createCollaboratorAccessPolicy(targetCtx))
      } catch {
        // Policy already registered or remoteAccess unavailable in minimal test host.
      }
    }
  }
  if (getRemoteAccess()) {
    mountPolicy(ctx)
  } else if (typeof ctxAny.inject === 'function') {
    ctxAny.inject(['remoteAccess'], (scopedCtx) => {
      remoteAccessService = undefined
      mountPolicy(scopedCtx)
    })
  }
  if (typeof ctxAny.effect === 'function') {
    ctxAny.effect(() => () => {
      collaboratorPeers.disposeAll()
    })
  }

  const resolveRequestPeer = (headers?: Record<string, string | readonly string[] | undefined>) => {
    if (!headers) return undefined
    const candidate = readSingleHeader(headers, headerName)
    if (!matchesSecret(candidate, expectedSecret)) return undefined
    const role = readSingleHeader(headers, DEFAULT_ROLE_HEADER)
    if (!role || role === 'owner') return ownerPeer
    if (isValidCollaboratorRole(role)) {
      const actor = readSingleHeader(headers, DEFAULT_ACTOR_HEADER)
      if (isValidActorName(actor)) {
        return collaboratorPeers.resolvePeer(actor, role) as ReturnType<typeof ctx.connection.createPeer>
      }
    }
    return undefined
  }

  ctx.connection.authentication.register({
    authenticate(request) {
      return resolveRequestPeer(request.headers)
    },
  })

  // Prepend webserver/authorize bail listener so secret-authenticated internal port-preview,
  // peer-revocation, and SuperAgent management routes bypass DSH's client-connection Origin/Host checks.
  // Note: `/orchestrator/api/*` routes use DSH's default `required` auth policy, which requires
  // `{ kind: 'allow', peer }` (omitting `peer` causes webServer.authorize to fail with 503).
  if (typeof ctxAny.on === 'function') {
    ctxAny.on(
      'webserver/authorize',
      (request) => {
        const pathname = request?.url?.pathname || ''
        if (pathname === '/orchestrator/api' || pathname.startsWith('/orchestrator/api/')) {
          const peer = resolveRequestPeer(request?.headers)
          return peer ? { kind: 'allow', peer } : { kind: 'deny', status: 401 }
        }
        if (
          pathname !== DEFAULT_PORTS_PATH &&
          pathname !== DEFAULT_PORT_WS_PATH &&
          pathname !== DEFAULT_PEER_REVOKE_PATH &&
          !pathname.startsWith(DEFAULT_PORT_PROXY_PREFIX)
        ) {
          return undefined
        }
        const candidate = request?.headers ? readSingleHeader(request.headers, headerName) : undefined
        return matchesSecret(candidate, expectedSecret) ? { kind: 'allow' } : { kind: 'deny', status: 401 }
      },
      { prepend: true },
    )
  }

  ctx.webServer.register({
    kind: 'exact',
    path: DEFAULT_PEER_REVOKE_PATH,
    auth: 'anonymous',
    handler: async (req, res) => {
      if (req.method !== 'POST') {
        res.writeHead(405, { allow: 'POST', 'cache-control': 'no-store' })
        res.end()
        return
      }
      const candidate = readSingleHeader(req.headers, headerName)
      if (!matchesSecret(candidate, expectedSecret)) {
        res.writeHead(401, { 'cache-control': 'no-store' })
        res.end()
        return
      }
      const chunks: Buffer[] = []
      let total = 0
      for await (const chunk of req) {
        const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)
        total += buf.length
        if (total > 8192) {
          res.writeHead(413, { 'cache-control': 'no-store' })
          res.end()
          return
        }
        chunks.push(buf)
      }
      let actor = ''
      try {
        const parsed = JSON.parse(Buffer.concat(chunks).toString('utf8')) as { actor?: unknown }
        if (typeof parsed?.actor === 'string') actor = parsed.actor.trim()
      } catch {
        res.writeHead(400, { 'cache-control': 'no-store' })
        res.end()
        return
      }
      if (!isValidActorName(actor)) {
        res.writeHead(400, { 'cache-control': 'no-store' })
        res.end()
        return
      }
      const revoked = collaboratorPeers.revokeActor(actor)
      const body = JSON.stringify({ revoked, actor })
      res.writeHead(200, {
        'content-type': 'application/json; charset=utf-8',
        'content-length': String(Buffer.byteLength(body)),
        'cache-control': 'no-store',
      })
      res.end(body)
    },
  })

  ctx.webServer.register({
    kind: 'exact',
    path: resolved.statusPath,
    auth: 'anonymous',
    handler: async (req, res) => {
      if (req.method !== 'GET' && req.method !== 'HEAD') {
        res.writeHead(405, { allow: 'GET, HEAD', 'cache-control': 'no-store' })
        res.end()
        return
      }
      const candidate = readSingleHeader(req.headers, headerName)
      if (!matchesSecret(candidate, expectedSecret)) {
        res.writeHead(401, { 'cache-control': 'no-store' })
        res.end()
        return
      }
      let snapshot
      try {
        snapshot = await inspectCloudGuestStatus(ctx)
      } catch (error) {
        const body = JSON.stringify({ error: 'status probe unavailable', detail: error instanceof Error ? error.message : String(error) })
        res.writeHead(503, {
          'content-type': 'application/json; charset=utf-8',
          'content-length': String(Buffer.byteLength(body)),
          'cache-control': 'no-store',
        })
        if (req.method !== 'HEAD') res.end(body)
        else res.end()
        return
      }
      const body = JSON.stringify(snapshot)
      res.writeHead(200, {
        'content-type': 'application/json; charset=utf-8',
        'content-length': String(Buffer.byteLength(body)),
        'cache-control': 'no-store',
      })
      if (req.method === 'HEAD') {
        res.end()
        return
      }
      res.end(body)
    },
  })

  ctx.webServer.register({
    kind: 'exact',
    path: DEFAULT_PORTS_PATH,
    auth: 'anonymous',
    handler: async (req, res) => {
      if (req.method !== 'GET' && req.method !== 'HEAD') {
        res.writeHead(405, { allow: 'GET, HEAD', 'cache-control': 'no-store' })
        res.end()
        return
      }
      const candidate = readSingleHeader(req.headers, headerName)
      if (!matchesSecret(candidate, expectedSecret)) {
        res.writeHead(401, { 'cache-control': 'no-store' })
        res.end()
        return
      }
      const ports = await discoverListeningPorts(resolveSelfListenPorts(ctx))
      const body = JSON.stringify({ ports })
      res.writeHead(200, {
        'content-type': 'application/json; charset=utf-8',
        'content-length': String(Buffer.byteLength(body)),
        'cache-control': 'no-store',
      })
      if (req.method === 'HEAD') {
        res.end()
        return
      }
      res.end(body)
    },
  })

  ctx.webServer.register({
    kind: 'prefix',
    path: DEFAULT_PORT_PROXY_PREFIX.replace(/\/+$/, '') || '/',
    auth: 'anonymous',
    handler: (req, res) => {
      const candidate = readSingleHeader(req.headers, headerName)
      if (!matchesSecret(candidate, expectedSecret)) {
        res.writeHead(401, { 'cache-control': 'no-store' })
        res.end()
        return
      }
      const blocked = resolveSelfListenPorts(ctx)
      const parsed = parsePortProxyPath(req.url, blocked)
      proxyPortHttp(req, res, parsed?.port, parsed?.forwardPath || '/', blocked)
    },
  })

  if (typeof ctxAny.webServer?.registerUpgrade === 'function') {
    ctxAny.webServer.registerUpgrade({
      path: DEFAULT_PORT_WS_PATH,
      auth: 'anonymous',
      handler: (req, socket, head) => {
        const candidate = readSingleHeader(req.headers, headerName)
        if (!matchesSecret(candidate, expectedSecret)) {
          if (!socket.destroyed) {
            socket.write('HTTP/1.1 401 Unauthorized\r\nCache-Control: no-store\r\nConnection: close\r\n\r\n')
            socket.destroy()
          }
          return
        }
        const blocked = resolveSelfListenPorts(ctx)
        const targetPort = readSingleHeader(req.headers, PREVIEW_PORT_HEADER)
        const forwardPath = readSingleHeader(req.headers, PREVIEW_PATH_HEADER) || '/'
        proxyPortUpgrade(req, socket, head, targetPort, forwardPath, blocked)
      },
    })
  }
}
