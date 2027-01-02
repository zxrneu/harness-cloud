/** GitLab Merge Request binding, lifecycle observation, and terminal IM notification helpers. */
import { key, liveTicket, type Follow, type OutboundMessage, type Ticket } from '../core/index.ts'
import type { Deployment } from '../deployment.ts'
import { sameName } from '../infra/text.ts'
import type { SourceContext } from './host.ts'
import { ticketBranch } from './github-pull.ts'
import { GitlabMergeRequestSchema, gitlabPage, gitlabThreadId, gitlabThreadKey, SOURCE, type GitlabMergeRequest } from './gitlab-trigger.ts'

export type MergeRequest = GitlabMergeRequest

export const readMergeRequest = async (ctx: SourceContext, iid: number, signal?: AbortSignal): Promise<MergeRequest> =>
  ctx.commands.withSignal(signal).gitlabApi(GitlabMergeRequestSchema, `merge_requests/${iid}`)

const mrNumber = (thread: string): number | undefined => {
  const prefix = `${SOURCE}:mr:`
  return thread.startsWith(prefix) ? Number(thread.slice(prefix.length)) || undefined : undefined
}

export const mergeRequestsOf = (ticket: Pick<Ticket, 'follows'>, open = false): number[] =>
  (ticket.follows ?? []).filter(item => !open || !item.closed).flatMap(item => mrNumber(item.thread) ?? [])

export const mergeRequestOf = (ticket: Pick<Ticket, 'follows'>): number | undefined =>
  mergeRequestsOf(ticket, true).at(-1) ?? mergeRequestsOf(ticket).at(-1)

/** True when the MR was opened by the configured GitLab agent account from the configured project. */
export const agentMergeRequest = (
  mr: Pick<MergeRequest, 'author' | 'source_project_id'>,
  deployment: Pick<Deployment, 'gitlab'>,
): boolean => {
  const gitlab = deployment.gitlab
  if (!gitlab) return false
  const sameProject = mr.source_project_id == null || mr.source_project_id === gitlab.projectId
  return sameName(mr.author.username, gitlab.username) && sameProject
}

/**
 * Validates and binds an open GitLab MR to a ticket when it is either the ticket's origin MR
 * or an agent-authored MR on a branch ending in `DSH_SUPERAGENT_NAME` (e.g. `agent/<name>`).
 */
export function claimMergeRequest(ctx: SourceContext, ticketId: string, mr: MergeRequest): string | undefined {
  const ticket = ctx.tickets.get(ticketId)
  if (!ticket || !liveTicket(ticket)) return 'Ticket ended because its MR was closed'
  const source = ctx.triggers.get(ticket.origin.triggerId)
  const started = source?.source === SOURCE && source.meta.targetKind === 'mr' && source.meta.iid === mr.iid
  const opened = agentMergeRequest(mr, ctx.deployment) && ticketBranch(ticket, mr.source_branch)
  if (!started && !opened) {
    const username = ctx.deployment.gitlab?.username ?? 'the agent'
    return `MR does not belong to this ticket: use the source MR or an MR by ${username} from a branch whose last path segment is DSH_SUPERAGENT_NAME; omit mr_number when no MR exists`
  }
  const owner = ctx.tickets.open().find(item => mergeRequestsOf(item, true).includes(mr.iid))
  if (owner && owner.id !== ticketId) return 'MR already belongs to another active ticket'
  const follow = ticket.follows?.find(item => item.thread === gitlabThreadKey('mr', mr.iid))
  if (mr.state === 'opened' && (!follow || follow.closed || (opened && !follow.own))) bindMergeRequest(ctx, ticketId, mr, opened)
  return undefined
}

/** Reconciles a polled GitLab MR's open/merged/closed state with bound or branch-matching tickets. */
export async function observeMergeRequest(ctx: SourceContext, mr: MergeRequest): Promise<boolean> {
  const ended = mr.state === 'merged' || mr.state === 'closed'
  if (ended) {
    closeMergeRequest(ctx, mr)
  } else {
    const candidates = agentMergeRequest(mr, ctx.deployment)
      ? ctx.tickets.open().filter(ticket => ticketBranch(ticket, mr.source_branch))
      : []
    const ticket = candidates.length === 1 ? candidates[0]! : undefined
    const reopened = ticket?.follows?.some(item => item.thread === gitlabThreadKey('mr', mr.iid) && item.closed)
    if (ticket && (reopened || mergeRequestsOf(ticket, true).every(iid => iid === mr.iid))) {
      claimMergeRequest(ctx, ticket.id, mr)
    }
  }
  return ended
}

function bindMergeRequest(ctx: SourceContext, ticketId: string, mr: MergeRequest, own: boolean): void {
  ctx.atomic(() => {
    ctx.tickets.bindThread(ticketId, { source: SOURCE, id: gitlabThreadId('mr', mr.iid) }, own)
    ctx.threads.patch(gitlabThreadKey('mr', mr.iid), {
      targetKind: 'mr',
      iid: mr.iid,
      isMr: true,
      url: mr.web_url,
      mrAuthor: mr.author.username,
      sourceBranch: mr.source_branch,
    })
  })
}

function closeMergeRequest(ctx: SourceContext, mr: MergeRequest): void {
  if (!ctx.tickets.open().some(ticket => mergeRequestsOf(ticket, true).includes(mr.iid))) return
  const at = mr.merged_at ?? mr.closed_at ?? new Date().toISOString()
  ctx.tickets.threadClosed(
    { source: SOURCE, id: gitlabThreadId('mr', mr.iid) },
    mr.state === 'merged' ? 'merged' : 'closed',
    at,
  )
}

/** Builds idempotent outbound notices for IM channels (e.g. Feishu) when a ticket ends via its GitLab MR. */
export function mergeRequestEndNotices(ticket: Ticket, request: string, deployment: Pick<Deployment, 'gitlab'>): OutboundMessage[] {
  const gitlab = deployment.gitlab
  if (!gitlab) return []
  const outcome = ticket.ended?.outcome
  const follows = (ticket.follows ?? []).filter(item => item.closed && mrNumber(item.thread) !== undefined)
  const latest = (items: Follow[]) => items.sort((a, b) => b.closed!.at.localeCompare(a.closed!.at))[0]
  const follow = latest(follows.filter(item => item.own)) ?? latest(follows)
  if ((outcome !== 'merged' && outcome !== 'closed') || !follow) return []
  const iid = mrNumber(follow.thread)!
  const url = gitlabPage(gitlab.origin, gitlab.project, 'mr', iid)
  const chinese = /\p{Script=Han}/u.test(request) && !/[\p{Script=Hiragana}\p{Script=Katakana}]/u.test(request)
  const text = chinese
    ? outcome === 'merged' ? `[MR !${iid}](${url}) 已合并。` : `[MR !${iid}](${url}) 已关闭，未合并。`
    : outcome === 'merged' ? `[MR !${iid}](${url}) has merged.` : `[MR !${iid}](${url}) was closed without merging.`
  return ticket.channels.filter(channel => channel.source !== SOURCE).map(channel => ({
    id: key('mr-terminal', String(iid), channel.source, JSON.stringify(channel.address), outcome),
    channel,
    text,
    kind: 'notice',
    ticketId: ticket.id,
  }))
}
