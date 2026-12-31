/**
 * Host activity and schedule inspection for the dsh-cloud orchestrator idle reaper and wake scheduler.
 * @module @deepseek-ai/dsh-cloud-guest/activity
 */

import type { Context } from '@deepseek-ai/cordis'
import type {} from '@deepseek-ai/dsh-agent'
import type {} from '@deepseek-ai/dsh-api-terminal-controller'
import type {} from '@deepseek-ai/dsh-jobs'
import type {} from '@deepseek-ai/dsh-schedule'
import type { SessionId } from '@deepseek-ai/dsh-session'

/** Breakdown of live Host activity blocking idle scale-to-zero. */
export interface CloudGuestActivityBreakdown {
  /** Agents currently executing a model or tool turn. */
  readonly runningAgents: number
  /** Agents holding queued next-turn or next-step inbox messages. */
  readonly queuedAgents: number
  /** Background jobs currently running or stopping. */
  readonly activeJobs: number
  /** Interactive browser or agent terminals currently executing non-idle foreground/background work. */
  readonly runningTerminals: number
  /** Running terminals currently sitting at an idle shell prompt (do not block scale-to-zero). */
  readonly idleTerminals?: number
}

/** Complete readiness, activity, and schedule wake snapshot returned to dsh-cloud. */
export interface CloudGuestStatusSnapshot {
  /** Always true once the Host plugin tree is mounted and serving probes. */
  readonly ready: true
  /** True when stopping the Host now would interrupt active or queued work. */
  readonly activeTasks: boolean
  /** Detailed counts behind {@link activeTasks}. */
  readonly activity: CloudGuestActivityBreakdown
  /** Earliest RFC 3339 UTC instant of an active scheduled task, or null when none is armed. */
  readonly nextScheduledAt: string | null
}

type TerminalActivityState = 'idle' | 'busy' | 'unknown'

async function inspectTerminalBusy(
  terminalController: unknown,
  agent: unknown,
  hasAgentsService: boolean,
  terminal: { readonly id?: string; readonly state: string },
): Promise<boolean> {
  if (terminal.state !== 'running') return false
  const tc = terminalController as {
    inspectActivity?: (agent: unknown, id: string) => Promise<TerminalActivityState> | TerminalActivityState
  }
  const hasInspect = typeof tc?.inspectActivity === 'function' && typeof terminal.id === 'string' && terminal.id !== ''
  if (agent === undefined && hasAgentsService) {
    // Orphaned session with no live agent: only block idle sleep if inspectActivity explicitly reports busy.
    if (hasInspect) {
      try {
        const act = await tc.inspectActivity!(undefined, terminal.id!)
        return act === 'busy'
      } catch {
        return false
      }
    }
    return false
  }
  if (hasInspect && agent !== undefined) {
    try {
      const act = await tc.inspectActivity!(agent, terminal.id!)
      if (act === 'idle') return false
      return true
    } catch {
      // Fail closed (treat as busy) if inspection throws transiently for a live agent.
      return true
    }
  }
  return true
}

/**
 * Inspect live agents, background jobs, non-idle running terminals, and the earliest armed schedule.
 * Missing optional services (such as schedule or terminalController) contribute zero activity.
 * @param ctx - Host Cordis context inside the cloud guest instance.
 * @returns Snapshot consumed by the dsh-cloud idle reaper and schedule wake timer.
 */
export async function inspectCloudGuestStatus(ctx: Context): Promise<CloudGuestStatusSnapshot> {
  const agents = ctx.get('agents')
  const jobs = ctx.get('jobs')
  const sessions = ctx.get('sessions')
  const terminalController = ctx.get('terminalController')
  const schedule = ctx.get('schedule')

  const liveAgents = agents?.list() ?? []
  const agentById = new Map<SessionId, (typeof liveAgents)[number]>()
  let runningAgents = 0
  let queuedAgents = 0
  for (const agent of liveAgents) {
    agentById.set(agent.id, agent)
    if (agent.status === 'running') runningAgents += 1
    if (agent.inbox.nextTurn.length > 0 || agent.inbox.nextStep.length > 0) queuedAgents += 1
  }

  let activeJobs = 0
  if (jobs !== undefined) {
    const jobOwners: Array<SessionId | undefined> = [undefined, ...liveAgents.map(agent => agent.id)]
    const seenJobIds = new Set<string>()
    for (const owner of jobOwners) {
      for (const job of jobs.list(owner)) {
        if (seenJobIds.has(job.id)) continue
        seenJobIds.add(job.id)
        if (job.status === 'running' || job.status === 'stopping') activeJobs += 1
      }
    }
  }

  let runningTerminals = 0
  let idleTerminals = 0
  if (terminalController !== undefined) {
    const sessionIds = new Set<SessionId>()
    for (const agent of liveAgents) sessionIds.add(agent.id)
    if (sessions !== undefined) {
      for (const session of sessions.list()) sessionIds.add(session.id)
    }
    const hasAgentsService = agents !== undefined
    const pendingChecks: Array<Promise<boolean>> = []
    for (const sessionId of sessionIds) {
      const liveAgent = agentById.get(sessionId)
      for (const terminal of terminalController.list(sessionId)) {
        if (terminal.state !== 'running') continue
        pendingChecks.push(
          inspectTerminalBusy(
            terminalController,
            liveAgent,
            hasAgentsService,
            terminal as { id?: string; state: string },
          ),
        )
      }
    }
    const results = await Promise.all(pendingChecks)
    for (const busy of results) {
      if (busy) {
        runningTerminals += 1
      } else {
        idleTerminals += 1
      }
    }
  }

  let nextScheduledAt: string | null = null
  if (schedule !== undefined) {
    try {
      const result = await schedule.list({ active: true, limit: 1 })
      const earliest = result.items[0]
      if (earliest !== undefined && earliest.status === 'active') {
        nextScheduledAt = earliest.scheduledAt
      }
    } catch {
      // Degrade gracefully on transient schedule lookup errors instead of failing readiness probes.
      nextScheduledAt = null
    }
  }

  const activeTasks = runningAgents > 0 || queuedAgents > 0 || activeJobs > 0 || runningTerminals > 0
  return {
    ready: true,
    activeTasks,
    activity: {
      runningAgents,
      queuedAgents,
      activeJobs,
      runningTerminals,
      idleTerminals,
    },
    nextScheduledAt,
  }
}
