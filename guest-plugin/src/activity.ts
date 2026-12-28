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
  /** Interactive browser or agent terminals currently in the running state. */
  readonly runningTerminals: number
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

/**
 * Inspect live agents, background jobs, running terminals, and the earliest armed schedule.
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
  let runningAgents = 0
  let queuedAgents = 0
  for (const agent of liveAgents) {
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
  if (terminalController !== undefined) {
    const sessionIds = new Set<SessionId>()
    for (const agent of liveAgents) sessionIds.add(agent.id)
    if (sessions !== undefined) {
      for (const session of sessions.list()) sessionIds.add(session.id)
    }
    for (const sessionId of sessionIds) {
      for (const terminal of terminalController.list(sessionId)) {
        if (terminal.state === 'running') runningTerminals += 1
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
    },
    nextScheduledAt,
  }
}
