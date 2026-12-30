/** Normalizes GitLab merge requests, issues, and notes into domain Triggers with self-reply loop prevention. */
import { z } from 'zod'
import { key, type ChannelRef, type Trigger } from '../core/index.ts'
import { escapeRegExp, sameName } from '../infra/text.ts'

export const SOURCE = 'gitlab'
export const SUPERAGENT_MARKER_PREFIX = '<!-- dsh-superagent:'

export type GitlabTargetKind = 'mr' | 'issue'
export const gitlabThreadId = (kind: GitlabTargetKind, iid: number): string => `${kind}:${iid}`
export const gitlabThreadKey = (kind: GitlabTargetKind, iid: number): string => `${SOURCE}:${gitlabThreadId(kind, iid)}`

export const gitlabChannel = (kind: GitlabTargetKind, iid: number, options?: { url?: string; discussionId?: string }): ChannelRef => ({
  source: SOURCE,
  thread: gitlabThreadKey(kind, iid),
  address: {
    kind,
    iid: String(iid),
    ...(options?.discussionId ? { discussionId: options.discussionId } : {}),
    ...(options?.url ? { url: options.url } : {}),
  },
})

export const gitlabPage = (origin: string, project: string, kind: GitlabTargetKind, iid: number): string =>
  `${origin.replace(/\/+$/, '')}/${project}/-/${kind === 'mr' ? 'merge_requests' : 'issues'}/${iid}`

export const GitlabUserSchema = z.looseObject({
  id: z.number().optional(),
  username: z.string(),
  name: z.string().optional(),
  bot: z.boolean().optional(),
}).nullable().transform(user => user ?? { username: 'ghost', bot: false })

export const GitlabNoteSchema = z.looseObject({
  id: z.number(),
  body: z.string().nullish(),
  author: GitlabUserSchema,
  created_at: z.string().nullish(),
  updated_at: z.string().nullish(),
  system: z.boolean().optional(),
  noteable_iid: z.number().nullish(),
  noteable_type: z.string().nullish(),
  position: z.looseObject({
    new_path: z.string().nullish(),
    old_path: z.string().nullish(),
    new_line: z.number().nullish(),
    old_line: z.number().nullish(),
  }).nullish(),
})
export type GitlabNote = z.infer<typeof GitlabNoteSchema>

export const GitlabDiscussionSchema = z.looseObject({
  id: z.string(),
  individual_note: z.boolean().optional(),
  notes: z.array(GitlabNoteSchema).default([]),
})
export type GitlabDiscussion = z.infer<typeof GitlabDiscussionSchema>

export const GitlabMergeRequestSchema = z.looseObject({
  iid: z.number().int().positive(),
  title: z.string(),
  description: z.string().nullish(),
  state: z.string(),
  draft: z.boolean().optional(),
  web_url: z.string(),
  created_at: z.string(),
  updated_at: z.string().optional(),
  merged_at: z.string().nullish(),
  closed_at: z.string().nullish(),
  source_branch: z.string(),
  target_branch: z.string().optional(),
  source_project_id: z.number().optional(),
  sha: z.string().nullish(),
  author: GitlabUserSchema,
})
export type GitlabMergeRequest = z.infer<typeof GitlabMergeRequestSchema>

export const GitlabIssueSchema = z.looseObject({
  iid: z.number().int().positive(),
  title: z.string(),
  description: z.string().nullish(),
  state: z.string(),
  web_url: z.string(),
  created_at: z.string(),
  updated_at: z.string().optional(),
  author: GitlabUserSchema,
})
export type GitlabIssue = z.infer<typeof GitlabIssueSchema>

export interface GitlabTargetRef {
  kind: GitlabTargetKind
  iid: number
  url?: string
  mrAuthor?: string
  sourceBranch?: string
}

export const hasSuperagentMarker = (text: string): boolean => text.includes(SUPERAGENT_MARKER_PREFIX)

export const isHumanGitlabUser = (user: { username: string; bot?: boolean }): boolean =>
  user.bot !== true && !/^(?:project|group)_\d+_bot/i.test(user.username) && !/\[bot\]$/i.test(user.username)

export const mentionsGitlab = (text: string, username: string): boolean => {
  const mentionRe = new RegExp(`(?:^|[^a-zA-Z0-9_@])@${escapeRegExp(username)}(?![a-zA-Z0-9_.-])`, 'i')
  const commandRe = /(?:^|\s)\/agent(?:\s|$|[:：,，.。!?！？])/i
  return mentionRe.test(text) || commandRe.test(text)
}

function notePlace(note: GitlabNote): string {
  const pos = note.position
  if (!pos) return ''
  const file = pos.new_path ?? pos.old_path
  if (!file) return ''
  const line = pos.new_line ?? pos.old_line
  return line != null ? `${file}:${line}` : file
}

export interface TriggerBuildOptions {
  agent: string
  allowSelfTriggers: boolean
}

/**
 * Builds a Trigger for a GitLab MR/Issue note, returning `undefined` for system logs,
 * agent-authored replies carrying our `<!-- dsh-superagent:... -->` marker, or unaddressed self-authored comments.
 */
export function gitlabNoteTrigger(
  note: GitlabNote,
  ref: GitlabTargetRef,
  options: TriggerBuildOptions,
  discussionId?: string,
): Trigger | undefined {
  if (note.system) return undefined
  const body = (note.body ?? '').trim()
  if (!body || hasSuperagentMarker(body)) return undefined

  const isSelf = sameName(note.author.username, options.agent)
  const addressed = mentionsGitlab(body, options.agent)
  if (isSelf && (!options.allowSelfTriggers || !addressed)) return undefined

  const at = note.updated_at ?? note.created_at ?? new Date().toISOString()
  const version = note.updated_at ?? ''
  const noteUrl = ref.url ? `${ref.url}#note_${note.id}` : undefined
  const place = notePlace(note)
  const text = [place, body].filter(Boolean).join('\n\n')
  const id = key('gitlab-note', gitlabThreadKey(ref.kind, ref.iid), String(note.id), version)
  const human = isHumanGitlabUser(note.author) && (!isSelf || options.allowSelfTriggers)

  return {
    id,
    source: SOURCE,
    threads: [{ source: SOURCE, id: gitlabThreadId(ref.kind, ref.iid) }],
    actor: { source: SOURCE, id: note.author.username },
    human,
    at,
    text,
    ...(addressed ? { addressed: 'mention' as const } : {}),
    channel: gitlabChannel(ref.kind, ref.iid, { ...(noteUrl ? { url: noteUrl } : {}), ...(discussionId ? { discussionId } : {}) }),
    ...(noteUrl ?? ref.url ? { url: noteUrl ?? ref.url } : {}),
    meta: {
      kind: 'comment',
      targetKind: ref.kind,
      iid: ref.iid,
      isMr: ref.kind === 'mr',
      noteId: note.id,
      ...(discussionId ? { discussionId } : {}),
      ...(ref.mrAuthor ? { mrAuthor: ref.mrAuthor } : {}),
      ...(ref.sourceBranch ? { sourceBranch: ref.sourceBranch } : {}),
      ...(place ? { place } : {}),
    },
  }
}

/** Builds a Trigger for a newly opened GitLab Merge Request. */
export function gitlabMergeRequestTrigger(mr: GitlabMergeRequest, options: TriggerBuildOptions): Trigger | undefined {
  const description = mr.description ?? ''
  if (hasSuperagentMarker(description)) return undefined
  const isSelf = sameName(mr.author.username, options.agent)
  const combined = `${mr.title}\n\n${description}`.trim()
  const addressed = mentionsGitlab(combined, options.agent)
  if (isSelf && (!options.allowSelfTriggers || !addressed)) return undefined
  const human = isHumanGitlabUser(mr.author) && (!isSelf || options.allowSelfTriggers)
  return {
    id: key('gitlab-mr', String(mr.iid)),
    source: SOURCE,
    threads: [{ source: SOURCE, id: gitlabThreadId('mr', mr.iid) }],
    actor: { source: SOURCE, id: mr.author.username },
    human,
    at: mr.created_at,
    text: combined,
    ...(addressed ? { addressed: 'mention' as const } : {}),
    channel: gitlabChannel('mr', mr.iid, { url: mr.web_url }),
    url: mr.web_url,
    meta: {
      kind: 'mr',
      targetKind: 'mr',
      iid: mr.iid,
      isMr: true,
      mrAuthor: mr.author.username,
      sourceBranch: mr.source_branch,
    },
  }
}

/** Builds a Trigger for a newly opened GitLab Issue. */
export function gitlabIssueTrigger(issue: GitlabIssue, options: TriggerBuildOptions): Trigger | undefined {
  const description = issue.description ?? ''
  if (hasSuperagentMarker(description)) return undefined
  const isSelf = sameName(issue.author.username, options.agent)
  const combined = `${issue.title}\n\n${description}`.trim()
  const addressed = mentionsGitlab(combined, options.agent)
  if (isSelf && (!options.allowSelfTriggers || !addressed)) return undefined
  const human = isHumanGitlabUser(issue.author) && (!isSelf || options.allowSelfTriggers)
  return {
    id: key('gitlab-issue', String(issue.iid)),
    source: SOURCE,
    threads: [{ source: SOURCE, id: gitlabThreadId('issue', issue.iid) }],
    actor: { source: SOURCE, id: issue.author.username },
    human,
    at: issue.created_at,
    text: combined,
    ...(addressed ? { addressed: 'mention' as const } : {}),
    channel: gitlabChannel('issue', issue.iid, { url: issue.web_url }),
    url: issue.web_url,
    meta: {
      kind: 'issue',
      targetKind: 'issue',
      iid: issue.iid,
      isMr: false,
    },
  }
}
