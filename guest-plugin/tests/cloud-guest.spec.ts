/** Gateway secret authentication, one-time file unlinking, and activity/schedule probe tests. */

import { existsSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { Context } from '@deepseek-ai/cordis'
import * as Connection from '@deepseek-ai/dsh-client-connection'
import { WebServer } from '@deepseek-ai/dsh-host-webserver'
import { describe, expect, it, onTestFinished } from 'vitest'
import * as CloudGuest from '../src/index.ts'
import type { CloudGuestStatusSnapshot } from '../src/index.ts'

const VALID_SECRET = 'A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8S9t0U1v'

function createSecretFile(contents: string): string {
  const dir = mkdtempSync(join(tmpdir(), 'dsh-cloud-guest-'))
  onTestFinished(() => { rmSync(dir, { recursive: true, force: true }) })
  const file = join(dir, 'gateway-secret')
  writeFileSync(file, contents, { encoding: 'utf8', mode: 0o600 })
  return file
}

describe('@deepseek-ai/dsh-cloud-guest', () => {
  it('authenticates matching gateway headers, unlinks the secret file, and revokes on dispose', async () => {
    const ctx = new Context()
    onTestFinished(() => ctx.fiber.dispose())
    await ctx.plugin(WebServer, { host: '127.0.0.1', port: 0 }).await()
    await ctx.plugin(Connection).await()

    const secretFile = createSecretFile(`${VALID_SECRET}\n`)
    const plugin = ctx.plugin(CloudGuest, { secretFile })
    await plugin.await()

    expect(existsSync(secretFile)).toBe(false)

    const validHeaders = { 'x-dsh-cloud-gateway-secret': VALID_SECRET }
    const admitted = ctx.connection.authentication.authenticate({ headers: validHeaders })
    expect('peer' in admitted).toBe(true)
    if (!('peer' in admitted)) throw new Error('expected admitted peer')
    expect(admitted.peer.principal).toEqual({ kind: 'owner' })
    expect(admitted.peer).not.toBe(ctx.connection.browserPeer)

    expect(ctx.connection.authentication.authenticate({ headers: new Headers(validHeaders) })).toEqual({ peer: admitted.peer })
    expect(ctx.connection.authentication.authenticate({ headers: new Headers() })).toEqual({ rejection: 401 })
    expect(ctx.connection.authentication.authenticate({ headers: { 'x-dsh-cloud-gateway-secret': 'wrong'.padEnd(VALID_SECRET.length, 'x') } })).toEqual({ rejection: 401 })
    expect(ctx.connection.authentication.authenticate({ headers: { 'x-dsh-cloud-gateway-secret': `${VALID_SECRET}, ${VALID_SECRET}` } })).toEqual({ rejection: 401 })

    await plugin.dispose()
    expect(admitted.peer.signal.aborted).toBe(true)
    expect(ctx.connection.authentication.authenticate({ headers: validHeaders })).toEqual({ rejection: 401 })
  })

  it('rejects weak or malformed gateway secrets at plugin load', async () => {
    const ctx = new Context()
    onTestFinished(() => ctx.fiber.dispose())
    await ctx.plugin(WebServer, { host: '127.0.0.1', port: 0 }).await()
    await ctx.plugin(Connection).await()

    const secretFile = createSecretFile('too-short')
    await expect(ctx.plugin(CloudGuest, { secretFile, unlinkSecretFile: false }).await()).rejects.toThrow(/at least 32/u)
  })

  it('serves authenticated status snapshots reflecting agents, jobs, terminals, and earliest active schedule', async () => {
    const ctx = new Context()
    onTestFinished(() => ctx.fiber.dispose())
    await ctx.plugin(WebServer, { host: '127.0.0.1', port: 0 }).await()
    await ctx.plugin(Connection).await()

    const mockAgents = [
      { id: 'sess-1', status: 'idle', inbox: { nextTurn: [], nextStep: [] } },
    ]
    const mockJobs: Array<{ id: string; status: string }> = []
    const mockTerminals: Array<{ state: string }> = []
    let mockSchedules: Array<{ status: string; scheduledAt: string }> = []

    ctx.provide('agents', { list: () => mockAgents } as never)
    ctx.provide('jobs', { list: () => mockJobs } as never)
    ctx.provide('sessions', { list: () => [{ id: 'sess-1' }] } as never)
    ctx.provide('terminalController', { list: (id: string) => (id === 'sess-2' ? mockTerminals : []) } as never)
    ctx.provide('schedule', { list: async () => ({ items: mockSchedules }) } as never)

    const secretFile = createSecretFile(VALID_SECRET)
    await ctx.plugin(CloudGuest, { secretFile }).await()

    const baseUrl = `http://127.0.0.1:${ctx.webServer.port}`

    const unauth = await fetch(`${baseUrl}/_dsh_cloud/status`)
    expect(unauth.status).toBe(401)

    const methodNotAllowed = await fetch(`${baseUrl}/_dsh_cloud/status`, {
      method: 'POST',
      headers: { 'x-dsh-cloud-gateway-secret': VALID_SECRET },
    })
    expect(methodNotAllowed.status).toBe(405)

    const idleRes = await fetch(`${baseUrl}/_dsh_cloud/status`, {
      headers: { 'x-dsh-cloud-gateway-secret': VALID_SECRET },
    })
    expect(idleRes.status).toBe(200)
    const idleBody = await idleRes.json() as CloudGuestStatusSnapshot
    expect(idleBody).toEqual({
      ready: true,
      activeTasks: false,
      activity: { runningAgents: 0, queuedAgents: 0, activeJobs: 0, runningTerminals: 0 },
      nextScheduledAt: null,
    })

    mockAgents.push({ id: 'sess-2', status: 'running', inbox: { nextTurn: [{}], nextStep: [] } })
    mockJobs.push({ id: 'job-1', status: 'running' })
    mockTerminals.push({ state: 'running' }, { state: 'exited' })
    mockSchedules = [{ status: 'active', scheduledAt: '2026-12-22T09:00:00.000Z' }]

    const busyRes = await fetch(`${baseUrl}/_dsh_cloud/status`, {
      headers: { 'x-dsh-cloud-gateway-secret': VALID_SECRET },
    })
    expect(busyRes.status).toBe(200)
    const busyBody = await busyRes.json() as CloudGuestStatusSnapshot
    expect(busyBody).toEqual({
      ready: true,
      activeTasks: true,
      activity: { runningAgents: 1, queuedAgents: 1, activeJobs: 1, runningTerminals: 1 },
      nextScheduledAt: '2026-12-22T09:00:00.000Z',
    })
  })

  it('returns 503 instead of 400 when status inspection throws', async () => {
    const ctx = new Context()
    onTestFinished(() => ctx.fiber.dispose())
    await ctx.plugin(WebServer, { host: '127.0.0.1', port: 0 }).await()
    await ctx.plugin(Connection).await()
    ctx.provide('schedule', { list: async () => { throw new Error('schedule store unavailable') } } as never)

    const secretFile = createSecretFile(VALID_SECRET)
    await ctx.plugin(CloudGuest, { secretFile }).await()

    const baseUrl = `http://127.0.0.1:${ctx.webServer.port}`
    const res = await fetch(`${baseUrl}/_dsh_cloud/status`, {
      headers: { 'x-dsh-cloud-gateway-secret': VALID_SECRET },
    })
    expect(res.status).toBe(503)
    const body = await res.json() as { error: string; detail: string }
    expect(body.error).toBe('status probe unavailable')
    expect(body.detail).toContain('schedule store unavailable')
  })
})
