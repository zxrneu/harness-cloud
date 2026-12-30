/** Bounded GitLab thread context reader for MR/Issue descriptions and discussion notes. */
import type { Trigger } from '../core/index.ts'
import type { Commands } from '../infra/commands.ts'
import type { ContextMessage, ContextPart, ContextPartName, ThreadContext } from './kind.ts'
import { GitlabIssueSchema, GitlabMergeRequestSchema, GitlabNoteSchema, isHumanGitlabUser, type GitlabTargetKind } from './gitlab-trigger.ts'

function targetOf(trigger: Trigger): { kind: GitlabTargetKind; iid: number } {
  const kind: GitlabTargetKind = trigger.meta.targetKind === 'issue' ? 'issue' : 'mr'
  const iid = Number(trigger.meta.iid) || 0
  return { kind, iid }
}

const noteToMessage = (note: ReturnType<typeof GitlabNoteSchema.parse>, baseUrl: string): ContextMessage => {
  const pos = note.position
  const path = pos?.new_path ?? pos?.old_path ?? undefined
  const line = pos?.new_line ?? pos?.old_line ?? undefined
  return {
    id: `note:${note.id}`,
    from: note.author.username,
    at: note.created_at ?? note.updated_at ?? '',
    text: (note.body ?? '').trim(),
    ...(!isHumanGitlabUser(note.author) ? { bot: true as const } : {}),
    ...(baseUrl ? { url: `${baseUrl}#note_${note.id}` } : {}),
    ...(path ? { path } : {}),
    ...(line != null ? { line } : {}),
  }
}

export const gitlabThreadContext: ThreadContext<Record<string, unknown>> = {
  messageId(trigger) {
    if (trigger.meta.noteId != null) return `note:${String(trigger.meta.noteId)}`
    return `${trigger.meta.targetKind === 'issue' ? 'issue' : 'mr'}:${String(trigger.meta.iid ?? '')}`
  },
  async read(commands: Commands, trigger: Trigger, part: ContextPartName, cursor: string | undefined): Promise<ContextPart> {
    const { kind, iid } = targetOf(trigger)
    if (!iid) return { messages: [], body: {} }
    const resource = kind === 'mr' ? `merge_requests/${iid}` : `issues/${iid}`

    if (part === 'root') {
      if (kind === 'mr') {
        const mr = await commands.gitlabApi(GitlabMergeRequestSchema, resource)
        return {
          messages: [{
            id: `mr:${mr.iid}`,
            from: mr.author.username,
            at: mr.created_at,
            text: `${mr.title}\n\n${mr.description ?? ''}`.trim(),
            ...(!isHumanGitlabUser(mr.author) ? { bot: true as const } : {}),
            url: mr.web_url,
          }],
          body: { kind: 'mr', iid: mr.iid, title: mr.title, state: mr.state, sourceBranch: mr.source_branch, targetBranch: mr.target_branch ?? '', url: mr.web_url },
          status: mr.state,
        }
      }
      const issue = await commands.gitlabApi(GitlabIssueSchema, resource)
      return {
        messages: [{
          id: `issue:${issue.iid}`,
          from: issue.author.username,
          at: issue.created_at,
          text: `${issue.title}\n\n${issue.description ?? ''}`.trim(),
          ...(!isHumanGitlabUser(issue.author) ? { bot: true as const } : {}),
          url: issue.web_url,
        }],
        body: { kind: 'issue', iid: issue.iid, title: issue.title, state: issue.state, url: issue.web_url },
        status: issue.state,
      }
    }

    const page = Math.max(1, Number(cursor) || 1)
    const perPage = 50
    const rawNotes = await commands.gitlabApi(
      GitlabNoteSchema.array(),
      `${resource}/notes?per_page=${perPage}&page=${page}&sort=asc&order_by=created_at`,
    )
    const baseUrl = typeof trigger.url === 'string' ? trigger.url.split('#')[0]! : ''
    const messages = rawNotes
      .filter(note => !note.system && (note.body ?? '').trim() !== '')
      .map(note => noteToMessage(note, baseUrl))
    const next = rawNotes.length >= perPage ? String(page + 1) : undefined
    return { messages, ...(next ? { next } : {}), body: { kind, iid, page } }
  },
}
