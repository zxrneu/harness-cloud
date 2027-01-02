/** Bounded GitLab repository, resource, and thread context reader for MR/Issue descriptions and discussion notes. */
import { z } from 'zod'
import type { Trigger } from '../core/index.ts'
import type { Commands } from '../infra/commands.ts'
import type { ContextMessage, ContextPart, ContextPartName, ThreadContext } from './kind.ts'
import {
  GitlabDiscussionSchema,
  GitlabIssueSchema,
  GitlabMergeRequestSchema,
  GitlabNoteSchema,
  isHumanGitlabUser,
  type GitlabTargetKind,
} from './gitlab-trigger.ts'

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

/** Reads a non-hidden file or directory listing from the GitLab repository's default branch via the GitLab REST API v4. */
export async function readGitlabRepositoryPath(commands: Commands, path: string, kind: 'file' | 'directory'): Promise<string> {
  const parts = path.split('/').filter(part => part && part !== '.')
  if (parts.some(part => part === '..' || part.startsWith('.') || part === 'node_modules')) {
    throw new Error('Only non-hidden repository source paths are available')
  }
  const joined = parts.join('/')
  if (kind === 'file') {
    if (!joined) throw new Error('File path is required')
    return commands.gitlabApi(`repository/files/${encodeURIComponent(joined)}/raw`)
  }
  const query = joined ? `repository/tree?path=${encodeURIComponent(joined)}&per_page=100` : 'repository/tree?per_page=100'
  const entries = await commands.gitlabPages(z.looseObject({ name: z.string() }), query)
  return entries.map(entry => entry.name).filter(name => !name.startsWith('.') && name !== 'node_modules').sort().join('\n')
}

/** Reads a GitLab Issue, Merge Request, or a page of its notes/discussions as model-facing messages. */
export async function readGitlab(commands: Commands, resource: string): Promise<unknown> {
  const match = /^gitlab\/(issues|merge_requests)\/([1-9]\d*)(?:\/(notes|discussions)(?:\/([1-9]\d*))?)?$/.exec(resource)
  if (!match) {
    throw new Error('Use gitlab/issues/<iid>, gitlab/merge_requests/<iid>, or append /notes/<page> or /discussions/<page>')
  }
  const [, kind, iidStr, section, pageStr = '1'] = match
  const path = `${kind}/${iidStr}`
  if (!section) {
    if (kind === 'merge_requests') {
      const mr = await commands.gitlabApi(GitlabMergeRequestSchema, path)
      return {
        id: `mr:${mr.iid}`,
        iid: mr.iid,
        from: mr.author.username,
        at: mr.created_at,
        title: mr.title,
        text: `${mr.title}\n\n${mr.description ?? ''}`.trim(),
        state: mr.state,
        source_branch: mr.source_branch,
        target_branch: mr.target_branch ?? '',
        url: mr.web_url,
        ...(!isHumanGitlabUser(mr.author) ? { bot: true as const } : {}),
      }
    }
    const issue = await commands.gitlabApi(GitlabIssueSchema, path)
    return {
      id: `issue:${issue.iid}`,
      iid: issue.iid,
      from: issue.author.username,
      at: issue.created_at,
      title: issue.title,
      text: `${issue.title}\n\n${issue.description ?? ''}`.trim(),
      state: issue.state,
      url: issue.web_url,
      ...(!isHumanGitlabUser(issue.author) ? { bot: true as const } : {}),
    }
  }
  const page = Math.max(1, Number(pageStr) || 1)
  const perPage = 20
  const baseUrl = commands.deployment.gitlab
    ? `${commands.deployment.gitlab.origin.replace(/\/+$/, '')}/${commands.deployment.gitlab.project}/-/${kind}/${iidStr}`
    : ''
  if (section === 'discussions') {
    const raw = await commands.gitlabApi(GitlabDiscussionSchema.array(), `${path}/discussions?per_page=${perPage}&page=${page}`)
    const items = raw.map(disc => ({
      discussion_id: disc.id,
      messages: disc.notes.filter(n => !n.system && (n.body ?? '').trim() !== '').map(n => noteToMessage(n, baseUrl)),
    })).filter(d => d.messages.length > 0)
    return {
      items,
      ...(raw.length >= perPage ? { next_resource: `gitlab/${kind}/${iidStr}/discussions/${page + 1}` } : {}),
    }
  }
  const rawNotes = await commands.gitlabApi(
    GitlabNoteSchema.array(),
    `${path}/notes?per_page=${perPage}&page=${page}&sort=asc&order_by=created_at`,
  )
  const items = rawNotes.filter(n => !n.system && (n.body ?? '').trim() !== '').map(n => noteToMessage(n, baseUrl))
  return {
    items,
    ...(rawNotes.length >= perPage ? { next_resource: `gitlab/${kind}/${iidStr}/notes/${page + 1}` } : {}),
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

    if (part === 'parent') {
      const discussionId = typeof trigger.meta.discussionId === 'string' ? trigger.meta.discussionId.trim() : ''
      if (discussionId) {
        const disc = await commands.gitlabApi(GitlabDiscussionSchema, `${resource}/discussions/${encodeURIComponent(discussionId)}`)
        const baseUrl = typeof trigger.url === 'string' ? trigger.url.split('#')[0]! : ''
        const messages = disc.notes.filter(n => !n.system && (n.body ?? '').trim() !== '').map(n => noteToMessage(n, baseUrl))
        return { messages, body: { kind, iid, discussionId, messages } }
      }
      part = 'root'
    }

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
