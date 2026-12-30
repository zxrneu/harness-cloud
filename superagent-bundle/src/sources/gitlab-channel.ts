/** GitLab outbound channel: posts MR/Issue notes and discussion replies idempotently with hidden loop-prevention markers. */
import { z } from 'zod'
import type { OutboundMessage } from '../core/index.ts'
import { CliError } from '../infra/commands.ts'
import { sameName } from '../infra/text.ts'
import type { SourceContext } from './host.ts'
import type { ChannelLink, ChannelLinks } from './kind.ts'
import { GitlabDiscussionSchema, GitlabNoteSchema, gitlabPage, type GitlabTargetKind } from './gitlab-trigger.ts'

const gone = (error: unknown): boolean =>
  error instanceof CliError && (error.code === 410 || (error.code === 403 && /locked/i.test(error.message)))
const missing = (error: unknown): boolean =>
  error instanceof CliError && (error.code === 404 || error.code === 410)

/**
 * Posts a GitLab note or MR discussion reply with an embedded HTML marker (`<!-- dsh-superagent:<id> -->`)
 * so retries never duplicate comments and the poller ignores our own replies even under personal PATs.
 */
export async function sendGitlab(host: Pick<SourceContext, 'commands'>, message: OutboundMessage): Promise<'sent' | 'gone'> {
  const { commands } = host
  const gitlab = commands.deployment.gitlab
  if (!gitlab) throw new Error('The GitLab Source is not configured')

  const kind: GitlabTargetKind = message.channel.address.kind === 'issue' ? 'issue' : 'mr'
  const iid = Number(message.channel.address.iid)
  if (!iid) throw new Error('Missing GitLab reply target iid')
  const discussionId = message.channel.address.discussionId?.trim() || undefined
  const resource = kind === 'mr' ? `merge_requests/${iid}` : `issues/${iid}`
  const marker = `<!-- dsh-superagent:${message.id} -->`
  const payload = `${message.text}\n\n${marker}`

  const isDuplicate = (note: z.infer<typeof GitlabNoteSchema>) =>
    sameName(note.author.username, gitlab.username) && (note.body ?? '').includes(marker)

  try {
    if (discussionId) {
      const existing = await commands.gitlabApi(GitlabDiscussionSchema, `${resource}/discussions/${encodeURIComponent(discussionId)}`)
        .catch((error: unknown) => { if (missing(error)) return undefined; throw error })
      if (existing) {
        if (existing.notes.some(isDuplicate)) return 'sent'
        await commands.gitlabApi(
          z.unknown(),
          `${resource}/discussions/${encodeURIComponent(discussionId)}/notes`,
          '-X', 'POST', '-f', `body=${payload}`,
        )
        return 'sent'
      }
    }

    const notesPath = `${resource}/notes`
    const notes = await commands.gitlabApi(GitlabNoteSchema.array(), `${notesPath}?per_page=100&sort=desc`)
    if (notes.some(isDuplicate)) return 'sent'
    await commands.gitlabApi(z.unknown(), notesPath, '-X', 'POST', '-f', `body=${payload}`)
    return 'sent'
  } catch (error) {
    if (gone(error)) return 'gone'
    throw error
  }
}

export function gitlabLink(address: Record<string, string>, links: ChannelLinks): ChannelLink {
  const kind: GitlabTargetKind = address.kind === 'issue' ? 'issue' : 'mr'
  const iid = Number(address.iid) || 0
  const symbol = kind === 'mr' ? `!${iid}` : `#${iid}`
  const url = address.url || (links.gitlab && iid ? gitlabPage(links.gitlab.origin, links.gitlab.project, kind, iid) : '')
  const review = Boolean(address.discussionId)
  return {
    url,
    label: review
      ? { zh: `GitLab ${symbol} 的评审讨论`, en: `Review discussion on GitLab ${symbol}` }
      : { zh: `GitLab ${symbol}`, en: `GitLab ${symbol}` },
  }
}
