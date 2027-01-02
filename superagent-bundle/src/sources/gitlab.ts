/** GitLab source kind definition, MR/Issue/Todo/Note polling loops, and Cordis plugin entry. */
import type { Context } from '@deepseek-ai/cordis'
import { z } from 'zod'
import { GitlabAccountsSchema } from '../deployment.ts'
import { KV } from '../kv.ts'
import { sendGitlab, gitlabLink } from './gitlab-channel.ts'
import { mergeRequestsOf, observeMergeRequest, readMergeRequest } from './gitlab-mr.ts'
import { gitlabThreadContext } from './gitlab-read.ts'
import {
  GitlabDiscussionSchema,
  GitlabIssueSchema,
  GitlabMergeRequestSchema,
  gitlabIssueTrigger,
  gitlabMergeRequestTrigger,
  gitlabNoteTrigger,
  gitlabThreadKey,
  SOURCE,
  type GitlabTargetKind,
} from './gitlab-trigger.ts'
import { health, sourceContext, type SourceContext } from './host.ts'
import type { Localized, SourceKind } from './kind.ts'
import { cursorAt, pause } from './poll.ts'
import { pollFailure } from './github.ts'

export { gitlabNoteTrigger, gitlabMergeRequestTrigger, gitlabIssueTrigger } from './gitlab-trigger.ts'

const GitlabConfigSchema = GitlabAccountsSchema.extend({
  pollSeconds: z.number().int().min(15).max(3600).default(30),
  failuresBeforeError: z.number().int().min(1).max(20).default(3),
  allowSelfTriggers: z.boolean().default(false),
  observeMergeRequests: z.boolean().default(false),
  observeIssues: z.boolean().default(false),
  observeComments: z.boolean().default(false),
}).strict()
export type GitlabConfig = z.infer<typeof GitlabConfigSchema>

const OBSERVED = { issues: 'observeIssues', mrs: 'observeMergeRequests', comments: 'observeComments' } as const
type Scope = keyof typeof OBSERVED
function scopeOf(meta: Record<string, unknown>): Scope | undefined {
  if (meta.kind === 'issue') return 'issues'
  if (meta.kind === 'mr') return 'mrs'
  return meta.kind === 'comment' ? 'comments' : undefined
}

const TodoSchema = z.looseObject({
  id: z.number(),
  action_name: z.string().optional(),
  target_type: z.string().optional(),
  project: z.looseObject({ id: z.number().optional(), path_with_namespace: z.string().optional() }).nullish(),
  target: z.looseObject({ iid: z.number().optional() }).nullish(),
  created_at: z.string().optional(),
})

export const gitlabKind: SourceKind<GitlabConfig> = {
  kind: SOURCE,
  title: { zh: 'GitLab', en: 'GitLab' },
  description: {
    zh: '自建或托管的 GitLab 仓库；监听 Merge Request、Issue、讨论评论与 @/agent 触发，支持独立机器人账号或个人 PAT（防自回复回环）。',
    en: 'Self-hosted or hosted GitLab repository; listens to Merge Requests, Issues, discussions, and @/agent triggers with either a dedicated bot account or a personal PAT (loop-guarded).',
  },
  schema: GitlabConfigSchema,
  fields: [
    {
      key: 'host', type: 'text',
      label: { zh: 'GitLab 地址', en: 'GitLab host' },
      hint: { zh: '例如 gitlab.dipeak.com 或 https://gitlab.dipeak.com。保存时校验账号与仓库权限并重启 dsh-superagent。', en: 'For example gitlab.dipeak.com or https://gitlab.dipeak.com. Saving checks account and project permissions, then restarts dsh-superagent.' },
    },
    {
      key: 'project', type: 'text', pattern: '[A-Za-z0-9_.\\-]+(/[A-Za-z0-9_.\\-]+)+',
      label: { zh: '监听的项目路径', en: 'Project path' },
      placeholder: { zh: '例如 dipeak/ask-bi', en: 'e.g. dipeak/ask-bi' },
      hint: { zh: '写作 group/project（支持多级群组，如 dipeak/ask-bi）。保存时检查账号是否具备 Developer 及以上推送权限。', en: 'Written group/project (nested groups supported, e.g. dipeak/ask-bi). Saving checks Developer+ push access.' },
    },
    {
      key: 'token', type: 'text', secret: true,
      label: { zh: '访问令牌 (Personal Access Token，留空保留已登录凭据)', en: 'Access Token (leave blank to keep existing login)' },
      placeholder: { zh: 'glpat-...', en: 'glpat-...' },
      hint: { zh: '填入带 api、read_repository、write_repository 权限的 PAT 后点击保存，系统自动通过 stdin 完成 glab 登录；令牌不会存入数据库或回显。', en: 'Enter a PAT with api, read_repository, write_repository scopes and save to sign glab in automatically via stdin; the token is never stored in SQLite or returned.' },
    },
    {
      key: 'cli', type: 'text',
      label: { zh: '智能体的 GitLab CLI (glab)', en: 'Agent GitLab CLI (glab)' },
      hint: { zh: '默认已预置隔离包装脚本 /home/harness/.local/bin/glab-agent，通常无需修改。', en: 'Defaults to the isolated wrapper /home/harness/.local/bin/glab-agent; usually no change needed.' },
    },
    {
      key: 'allowSelfTriggers', type: 'switch',
      label: { zh: '允许当前账号自身触发（个人 PAT 适用）', en: 'Allow self-authored triggers (personal PAT)' },
      hint: { zh: '使用个人 GitLab PAT 时开启：你自己在 MR/Issue 评论里写 @账号 或 /agent 会触发工单；Agent 自身回复带隐藏标记会自动跳过，不会死循环。', en: 'Enable when using a personal GitLab PAT: your own comments mentioning @username or /agent trigger work, while agent replies carry a hidden marker and are always skipped.' },
    },
    {
      key: 'observeMergeRequests', type: 'switch',
      label: { zh: '接收项目里的新 MR', en: 'Receive new Merge Requests' },
      hint: { zh: '打开后，没有 @ 智能体的新 MR 也会收到，由策略的接收表决定是否成为候选。', en: 'New Merge Requests without a mention are received too; the Policy admission table decides whether they become candidates.' },
    },
    {
      key: 'observeIssues', type: 'switch',
      label: { zh: '接收项目里的新 Issue', en: 'Receive new Issues' },
      hint: { zh: '打开后，没有 @ 智能体的新 Issue 也会收到，由策略的接收表决定是否成为候选。', en: 'New Issues without a mention are received too; the Policy admission table decides whether they become candidates.' },
    },
    {
      key: 'observeComments', type: 'switch',
      label: { zh: '接收项目里的全部评论', en: 'Receive all project comments' },
      hint: { zh: '打开后，MR 和 Issue 上未 @ 智能体的普通评论也会收到，由策略的接收表决定是否成为候选。', en: 'Comments on MRs and Issues without a mention are received too; the Policy admission table decides whether they become candidates.' },
    },
    {
      key: 'pollSeconds', type: 'number', advanced: true, min: 15, max: 3600,
      label: { zh: '轮询间隔 / 秒', en: 'Polling interval / seconds' },
      hint: { zh: '内网 GitLab 默认每 30 秒轮询一次；配合 Webhook 可实现休眠按需秒级唤醒。', en: 'Default 30s for internal GitLab; pair with GitLab Webhook for instant wake from idle.' },
    },
    {
      key: 'failuresBeforeError', type: 'number', advanced: true, min: 1, max: 20,
      label: { zh: '连续失败几次后报告异常', en: 'Failed polls before reporting an error' },
      hint: { zh: '单次网络波动会在下次轮询自动重试，不必报错。', en: 'Transient errors retry automatically on the next poll.' },
    },
  ],
  scope: ({ meta }, config) => {
    const row = scopeOf(meta)
    return { listened: true, observed: row !== undefined && config[OBSERVED[row]], ...(row ? { row } : {}) }
  },
  health: ['gitlab'],
  channel: { send: sendGitlab, link: gitlabLink },
  threadContext: gitlabThreadContext,
  find: query => {
    const trimmed = query.trim()
    const mrMatch = /^!(\d+)$/.exec(trimmed) ?? /\/-\/merge_requests\/(\d+)/.exec(trimmed)
    if (mrMatch) return { threads: [gitlabThreadKey('mr', Number(mrMatch[1]))], terms: [] }
    const issueMatch = /^#(\d+)$/.exec(trimmed) ?? /\/-\/issues\/(\d+)/.exec(trimmed)
    if (issueMatch) return { threads: [gitlabThreadKey('issue', Number(issueMatch[1]))], terms: [] }
    if (/^\d+$/.test(trimmed)) {
      const n = Number(trimmed)
      return { threads: [gitlabThreadKey('mr', n), gitlabThreadKey('issue', n)], terms: [] }
    }
    return { threads: [], terms: [] }
  },
  policy: {
    schema: z.object({
      allowed: z.array(z.object({ id: z.string().regex(/^[A-Za-z0-9_.-]+$/) }).strict()).default([]),
      bots: z.array(z.object({ id: z.string().regex(/^[A-Za-z0-9_.-]+$/) }).strict()).optional(),
    }).strict(),
    fields: [
      {
        key: 'allowed', type: 'rows',
        label: { zh: '能发起工作的 GitLab 账号', en: 'GitLab accounts that may originate work' },
        columns: [{ key: 'id', type: 'text', label: { zh: '用户名', en: 'Username' }, pattern: '[A-Za-z0-9_.\\-]+' }],
      },
      {
        key: 'bots', type: 'rows',
        label: { zh: '评论可以成为候选的机器人', en: 'Bots whose comments may become candidates' },
        columns: [{ key: 'id', type: 'text', label: { zh: '用户名', en: 'Username' }, pattern: '[A-Za-z0-9_.\\-]+' }],
      },
    ],
    explicit: {
      zh: '名单里的账号在 MR 或 Issue 评论里 @ 智能体账号或以 /agent 发起请求。',
      en: 'An account on the list mentions the agent account or writes /agent in an MR or Issue comment.',
    },
    rows(stored) {
      const config = GitlabConfigSchema.partial().parse(stored)
      const note = (observed: boolean | undefined) => observed ? { zh: '全部', en: 'All' } : { zh: '仅 @ / /agent', en: '@ / /agent only' }
      const row = (id: Scope, label: { zh: string; en: string }) => ({
        id, label, note: note(config[OBSERVED[id]]),
        cells: { listedUnaddressed: !!config[OBSERVED[id]], unlistedAddressed: true, unlistedUnaddressed: !!config[OBSERVED[id]] },
      })
      return [
        row('mrs', { zh: '新 MR', en: 'New Merge Requests' }),
        row('issues', { zh: '新 Issue', en: 'New Issues' }),
        row('comments', { zh: '评论', en: 'Comments' }),
      ]
    },
  },
  environment: {
    variables: [
      { key: 'DSH_SUPERAGENT_GITLAB_HOST', description: { zh: 'GitLab 主机名（如 gitlab.dipeak.com）', en: 'GitLab hostname (e.g. gitlab.dipeak.com)' } },
      { key: 'DSH_SUPERAGENT_GITLAB_ORIGIN', description: { zh: 'GitLab 基础地址（如 https://gitlab.dipeak.com）', en: 'GitLab origin URL (e.g. https://gitlab.dipeak.com)' } },
      { key: 'DSH_SUPERAGENT_GITLAB_PROJECT', description: { zh: '监听的 GitLab 项目路径（如 dipeak/ask-bi）', en: 'Watched GitLab project path (e.g. dipeak/ask-bi)' } },
      { key: 'DSH_SUPERAGENT_GITLAB_ACCOUNT', description: { zh: '智能体的 GitLab 用户名；glab 以该账号运行，推分支和提 MR 均使用 glab', en: 'Agent GitLab username; glab runs as this account for all GitLab operations' } },
      { key: 'DSH_SUPERAGENT_GITLAB_COMMIT_EMAIL', description: { zh: '智能体 GitLab 账号的提交邮箱', en: 'Commit email of the agent GitLab account' } },
      { key: 'DSH_SUPERAGENT_GITLAB_IID', description: { zh: '触发工单的 MR 或 Issue 编号；非 GitLab 触发时为空', en: 'MR or Issue IID that originated the ticket; empty otherwise' } },
      { key: 'DSH_SUPERAGENT_GITLAB_MR_REF', description: { zh: '触发工单的 MR 引用 refs/merge-requests/<iid>/head；非 MR 时为空', en: 'Git ref refs/merge-requests/<iid>/head when originated from an MR; empty otherwise' } },
    ],
    values: ({ deployment, trigger }): Record<string, string> => {
      const gitlab = deployment.gitlab
      if (!gitlab) return {}
      const iid = trigger?.source === SOURCE ? Number(trigger.meta.iid) || 0 : 0
      const isMr = trigger?.source === SOURCE && trigger.meta.targetKind === 'mr'
      return {
        DSH_SUPERAGENT_GITLAB_HOST: gitlab.host,
        DSH_SUPERAGENT_GITLAB_ORIGIN: gitlab.origin,
        DSH_SUPERAGENT_GITLAB_PROJECT: gitlab.project,
        DSH_SUPERAGENT_GITLAB_ACCOUNT: gitlab.username,
        DSH_SUPERAGENT_GITLAB_COMMIT_EMAIL: gitlab.email,
        DSH_SUPERAGENT_GITLAB_IID: iid ? String(iid) : '',
        DSH_SUPERAGENT_GITLAB_MR_REF: iid && isMr ? `refs/merge-requests/${iid}/head` : '',
      }
    },
  },
  facts: (deployment): Record<string, Localized | string> => deployment?.gitlab ? {
    token: { zh: `已登录账号 @${deployment.gitlab.username} (${deployment.gitlab.host})`, en: `Signed in as @${deployment.gitlab.username} (${deployment.gitlab.host})` },
    cli: { zh: `当前账号 @${deployment.gitlab.username} (${deployment.gitlab.host})`, en: `Current account @${deployment.gitlab.username} (${deployment.gitlab.host})` },
  } : {},
}

export const name = 'dsh-superagent-gitlab'
export const inject = ['orchestrator']

export function apply(ctx: Context): void {
  ctx.effect(() => ctx.orchestrator.sources.register(gitlabKind), 'gitlab: source kind')
  ctx.effect(() => {
    const source = sourceContext(ctx.orchestrator, gitlabKind)
    const controller = new AbortController()
    const running = watch(source, controller.signal)
      .catch((error: unknown) => { source.report('gitlab', { state: 'error', detail: String(error) }) })
    return async () => { controller.abort(); await running }
  })
}

async function watch(ctx: SourceContext, signal: AbortSignal): Promise<void> {
  let interval = 30
  let failures = 0
  await ctx.ready
  if (!ctx.configured()) { ctx.report('gitlab', health('paused', 'setupPending')); return }
  while (!signal.aborted) {
    const config = ctx.config<GitlabConfig>(SOURCE)
    try {
      if (config && ctx.deployment.gitlab) {
        interval = await pollRound(ctx, config, signal)
      } else if (config) {
        ctx.report('gitlab', health('paused', 'setupPending'))
      } else {
        ctx.report('gitlab', health('paused', 'sourceOff'))
      }
      failures = 0
    } catch (error) {
      if (signal.aborted) break
      failures += 1
      const threshold = config?.failuresBeforeError ?? 3
      const failed = pollFailure(failures, threshold, error)
      if (failed) ctx.report('gitlab', failed)
    }
    await pause(interval * 1000, signal)
  }
}

const FIRST_BOOT_BUFFER_MS = 2 * 60_000

const tsOf = (iso: string | null | undefined): number => {
  if (!iso) return Number.NaN
  return Date.parse(iso)
}

async function pollRound(ctx: SourceContext, config: GitlabConfig, signal: AbortSignal): Promise<number> {
  const gitlab = ctx.deployment.gitlab!
  const cmds = ctx.commands.withSignal(signal)
  const triggerOpts = { agent: gitlab.username, allowSelfTriggers: config.allowSelfTriggers }
  const nowMs = Date.now()
  const nowIso = new Date(nowMs).toISOString()
  const since = ctx.state.get(KV.gitlab.since) ?? new Date(nowMs - FIRST_BOOT_BUFFER_MS).toISOString()
  const checkedMrs = new Set<number>()
  const checkedIssues = new Set<number>()
  const matchedTodoIds: number[] = []

  // 1. Poll pending GitLab To-Dos (mentions / assignments for the agent account).
  const todos = await cmds.glab<unknown[]>(['api', `todos?state=pending&per_page=50`])
    .then(list => z.array(TodoSchema).parse(list))
    .catch(() => [] as z.infer<typeof TodoSchema>[])
  for (const todo of todos) {
    if (todo.project?.id !== gitlab.projectId) continue
    const iid = todo.target?.iid
    if (!iid) continue
    if (todo.target_type === 'MergeRequest') {
      checkedMrs.add(iid)
      matchedTodoIds.push(todo.id)
    } else if (todo.target_type === 'Issue') {
      checkedIssues.add(iid)
      matchedTodoIds.push(todo.id)
    }
  }

  // 2. Poll recently updated MRs & Issues so personal PAT comments (which don't create self To-Dos) and observed events arrive promptly.
  const mrStream = ctx.state.get(KV.gitlab.stream('mr')) ?? { since: nowIso, started: {} }
  const mrStartAt = mrStream.started.mr ?? nowIso
  if (!mrStream.started.mr) ctx.state.set(KV.gitlab.stream('mr'), { since: nowIso, started: { ...mrStream.started, mr: mrStartAt } })
  const mrStartMs = tsOf(mrStartAt)

  const recentMrs = await cmds.gitlabPages(
    GitlabMergeRequestSchema,
    `merge_requests?updated_after=${encodeURIComponent(since)}&order_by=updated_at&sort=asc&per_page=100`,
  )
  for (const mr of recentMrs) {
    checkedMrs.add(mr.iid)
    await observeMergeRequest(ctx, mr)
    const createdMs = tsOf(mr.created_at)
    if (Number.isFinite(createdMs) && Number.isFinite(mrStartMs) ? createdMs >= mrStartMs : mr.created_at >= mrStartAt) {
      const trig = gitlabMergeRequestTrigger(mr, triggerOpts)
      if (trig) await ctx.receive(trig)
    }
  }

  const issueStream = ctx.state.get(KV.gitlab.stream('issue')) ?? { since: nowIso, started: {} }
  const issueStartAt = issueStream.started.issue ?? nowIso
  if (!issueStream.started.issue) ctx.state.set(KV.gitlab.stream('issue'), { since: nowIso, started: { ...issueStream.started, issue: issueStartAt } })
  const issueStartMs = tsOf(issueStartAt)

  const recentIssues = await cmds.gitlabPages(
    GitlabIssueSchema,
    `issues?updated_after=${encodeURIComponent(since)}&order_by=updated_at&sort=asc&per_page=100`,
  )
  for (const issue of recentIssues) {
    checkedIssues.add(issue.iid)
    const createdMs = tsOf(issue.created_at)
    if (Number.isFinite(createdMs) && Number.isFinite(issueStartMs) ? createdMs >= issueStartMs : issue.created_at >= issueStartAt) {
      const trig = gitlabIssueTrigger(issue, triggerOpts)
      if (trig) await ctx.receive(trig)
    }
  }

  // 3. Also refresh subscribed threads and open tickets' tracked MRs.
  for (const thread of ctx.threads.subscribed(SOURCE)) {
    if (thread.ref.id.startsWith('mr:')) {
      const iid = Number(thread.ref.id.slice(3))
      if (iid) checkedMrs.add(iid)
    } else if (thread.ref.id.startsWith('issue:')) {
      const iid = Number(thread.ref.id.slice(6))
      if (iid) checkedIssues.add(iid)
    }
  }
  for (const ticket of ctx.tickets.open()) {
    for (const iid of mergeRequestsOf(ticket, true)) checkedMrs.add(iid)
  }

  // 4. Read discussions/notes for touched MRs and Issues.
  for (const iid of checkedMrs) {
    await pollTarget(ctx, 'mr', iid, since, triggerOpts, signal)
  }
  for (const iid of checkedIssues) {
    await pollTarget(ctx, 'issue', iid, since, triggerOpts, signal)
  }

  // Mark matched To-Dos as done after their targets have been polled so they are not re-scanned every round.
  for (const todoId of matchedTodoIds) {
    await cmds.glab(['api', `todos/${todoId}/mark_as_done`, '-X', 'POST']).catch(() => {})
  }

  ctx.state.set(KV.gitlab.since, cursorAt(nowIso))
  ctx.report('gitlab', { state: 'ready', detail: `${gitlab.project} (@${gitlab.username})`, at: nowIso })
  return config.pollSeconds
}

async function pollTarget(
  ctx: SourceContext,
  kind: GitlabTargetKind,
  iid: number,
  since: string,
  options: { agent: string; allowSelfTriggers: boolean },
  signal: AbortSignal,
): Promise<void> {
  const cmds = ctx.commands.withSignal(signal)
  const cursorKey = kind === 'mr' ? KV.gitlab.mrCursor(iid) : KV.gitlab.issueCursor(iid)
  const prevCursor = ctx.state.get(cursorKey)
  const effectiveCursor = prevCursor ?? since
  const effectiveCursorMs = tsOf(effectiveCursor)
  const resource = kind === 'mr' ? `merge_requests/${iid}` : `issues/${iid}`

  let url: string | undefined
  let mrAuthor: string | undefined
  let sourceBranch: string | undefined
  if (kind === 'mr') {
    const mr = await readMergeRequest(ctx, iid, signal)
    url = mr.web_url
    mrAuthor = mr.author.username
    sourceBranch = mr.source_branch
    await observeMergeRequest(ctx, mr)
  } else {
    const issue = await cmds.gitlabApi(GitlabIssueSchema, resource)
    url = issue.web_url
  }

  const discussions = await cmds.gitlabPages(GitlabDiscussionSchema, `${resource}/discussions?per_page=100`)
  let newest = effectiveCursor
  let newestMs = effectiveCursorMs
  for (const disc of discussions) {
    const discId = disc.individual_note ? undefined : disc.id
    for (const note of disc.notes) {
      const at = note.updated_at ?? note.created_at ?? ''
      const atMs = tsOf(at)
      if (effectiveCursor && at) {
        if (Number.isFinite(atMs) && Number.isFinite(effectiveCursorMs)) {
          if (atMs <= effectiveCursorMs) continue
        } else if (at <= effectiveCursor) {
          continue
        }
      }
      const trig = gitlabNoteTrigger(note, { kind, iid, url, mrAuthor, sourceBranch }, options, discId)
      if (trig) await ctx.receive(trig)
      if (at) {
        if (Number.isFinite(atMs) && (!Number.isFinite(newestMs) || atMs > newestMs)) {
          newest = new Date(atMs).toISOString()
          newestMs = atMs
        } else if (!Number.isFinite(atMs) && at > newest) {
          newest = at
        }
      }
    }
  }
  if (newest && newest !== prevCursor) {
    ctx.state.set(cursorKey, newest)
  }
}
