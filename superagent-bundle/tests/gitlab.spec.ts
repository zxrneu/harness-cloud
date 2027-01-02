import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync, chmodSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { afterEach, describe, expect, it } from 'vitest'
import { FeishuBotSchema, GithubAccountsSchema, GitlabAccountsSchema, normalizeGitlabHost, resolveGitlabDeployment } from '../src/deployment.ts'
import { hasReusableFeishuBotConfig, hasTransientCredentials, provisionSourceCredentials, scrubSourceSecrets, syncFeishuConnectorBot } from '../src/infra/credentials.ts'
import { writeEnvironment, workerBin, workerGitConfig } from '../src/infra/environment.ts'
import { CliError, commandError, type Commands } from '../src/infra/commands.ts'
import { sendGitlab, gitlabLink } from '../src/sources/gitlab-channel.ts'
import {
  gitlabIssueTrigger,
  gitlabMergeRequestTrigger,
  gitlabNoteTrigger,
  gitlabThreadKey,
  mentionsGitlab,
} from '../src/sources/gitlab-trigger.ts'
import { testMachine } from './fixtures/deployment.ts'

const dirs: string[] = []
function tempDir(): string {
  const dir = mkdtempSync(join(tmpdir(), 'dsh-superagent-gitlab-'))
  dirs.push(dir)
  return dir
}
afterEach(() => {
  while (dirs.length) rmSync(dirs.pop()!, { recursive: true, force: true })
})

describe('gitlab-trigger', () => {
  it('detects @username and /agent mentions while ignoring substrings', () => {
    expect(mentionsGitlab('hello @zxr please fix', 'zxr')).toBe(true)
    expect(mentionsGitlab('/agent review this MR', 'zxr')).toBe(true)
    expect(mentionsGitlab('please check\n/agent: add tests', 'zxr')).toBe(true)
    expect(mentionsGitlab('email a@zxr.com', 'zxr')).toBe(false)
    expect(mentionsGitlab('hello @zxrneu', 'zxr')).toBe(false)
  })

  it('drops agent replies carrying the hidden superagent marker even when allowSelfTriggers is true', () => {
    const note = {
      id: 101,
      body: '@zxr done!\n\n<!-- dsh-superagent:msg-123 -->',
      author: { username: 'zxr' },
      created_at: '2026-12-30T10:00:00Z',
    }
    expect(gitlabNoteTrigger(note, { kind: 'mr', iid: 12, url: 'https://gitlab.dipeak.com/dipeak/ask-bi/-/merge_requests/12' }, {
      agent: 'zxr', allowSelfTriggers: true,
    })).toBeUndefined()
  })

  it('honors allowSelfTriggers for personal PAT human comments mentioning @username or /agent', () => {
    const note = {
      id: 102,
      body: '/agent 请帮我 review 这个 MR 的 SQL 拼接逻辑',
      author: { username: 'zxr' },
      created_at: '2026-12-30T10:01:00Z',
      position: { new_path: 'src/sql.ts', new_line: 42 },
    }
    const ref = { kind: 'mr' as const, iid: 12, url: 'https://gitlab.dipeak.com/dipeak/ask-bi/-/merge_requests/12' }
    expect(gitlabNoteTrigger(note, ref, { agent: 'zxr', allowSelfTriggers: false })).toBeUndefined()

    const trig = gitlabNoteTrigger(note, ref, { agent: 'zxr', allowSelfTriggers: true }, 'disc-9')
    expect(trig).toBeDefined()
    expect(trig?.source).toBe('gitlab')
    expect(trig?.human).toBe(true)
    expect(trig?.addressed).toBe('mention')
    expect(trig?.threads).toEqual([{ source: 'gitlab', id: 'mr:12' }])
    expect(trig?.channel?.address).toMatchObject({ kind: 'mr', iid: '12', discussionId: 'disc-9' })
    expect(trig?.text).toContain('src/sql.ts:42')
  })

  it('ignores unaddressed self-authored comments even when allowSelfTriggers is true', () => {
    const note = {
      id: 103,
      body: 'just leaving a normal comment without invoking agent',
      author: { username: 'zxr' },
      created_at: '2026-12-30T10:02:00Z',
    }
    expect(gitlabNoteTrigger(note, { kind: 'mr', iid: 12 }, { agent: 'zxr', allowSelfTriggers: true })).toBeUndefined()
  })

  it('creates separate thread keys for MR and Issue with the same IID', () => {
    const mr = gitlabMergeRequestTrigger({
      iid: 7, title: 'Fix query', description: '/agent check', state: 'opened',
      web_url: 'https://gitlab.dipeak.com/dipeak/ask-bi/-/merge_requests/7',
      created_at: '2026-12-30T10:00:00Z', source_branch: 'feat/sql', author: { username: 'alice' },
    }, { agent: 'zxr', allowSelfTriggers: false })
    const issue = gitlabIssueTrigger({
      iid: 7, title: 'Bug', description: '@zxr please look', state: 'opened',
      web_url: 'https://gitlab.dipeak.com/dipeak/ask-bi/-/issues/7',
      created_at: '2026-12-30T10:00:00Z', author: { username: 'alice' },
    }, { agent: 'zxr', allowSelfTriggers: false })
    expect(mr?.threads[0]).toEqual({ source: 'gitlab', id: 'mr:7' })
    expect(issue?.threads[0]).toEqual({ source: 'gitlab', id: 'issue:7' })
    expect(gitlabThreadKey('mr', 7)).not.toBe(gitlabThreadKey('issue', 7))
  })
})

describe('gitlab-channel', () => {
  it('posts discussion notes idempotently with hidden marker and detects gone errors', async () => {
    const calls: string[] = []
    const deployment = {
      ...testMachine(),
      repository: 'dipeak/ask-bi',
      gitlab: {
        host: 'gitlab.dipeak.com', origin: 'https://gitlab.dipeak.com',
        project: 'dipeak/ask-bi', projectId: 42, cli: '/bin/false', username: 'zxr', email: 'zxr@dipeak.com',
      },
    }
    const commands = {
      deployment,
      gitlabApi: async (_schema: unknown, path: string, ...flags: string[]) => {
        calls.push(`${path} ${flags.join(' ')}`.trim())
        if (path === 'merge_requests/12/discussions/disc-1') return { id: 'disc-1', notes: [] }
        return {}
      },
      gitlabPages: async () => [],
    } as unknown as Commands

    const status = await sendGitlab({ commands }, {
      id: 'reply-1',
      kind: 'reply',
      text: '已修复并提交更新',
      channel: { source: 'gitlab', thread: 'gitlab:mr:12', address: { kind: 'mr', iid: '12', discussionId: 'disc-1' } },
    })
    expect(status).toBe('sent')
    expect(calls[1]).toContain('merge_requests/12/discussions/disc-1/notes')
    expect(calls[1]).toContain('<!-- dsh-superagent:reply-1 -->')

    const goneCommands = {
      deployment,
      gitlabApi: async () => { throw new CliError('Gone', 410) },
      gitlabPages: async () => { throw new CliError('Gone', 410) },
    } as unknown as Commands
    expect(await sendGitlab({ commands: goneCommands }, {
      id: 'reply-2', kind: 'reply', text: 'test',
      channel: { source: 'gitlab', thread: 'gitlab:issue:5', address: { kind: 'issue', iid: '5' } },
    })).toBe('gone')

    const link = gitlabLink({ kind: 'mr', iid: '12' }, { gitlab: deployment.gitlab })
    expect(link.url).toBe('https://gitlab.dipeak.com/dipeak/ask-bi/-/merge_requests/12')
  })
})

describe('gitlab deployment and multi-source environment', () => {
  it('normalizes host inputs and validates Developer+ access level', async () => {
    expect(normalizeGitlabHost('gitlab.dipeak.com')).toEqual({ host: 'gitlab.dipeak.com', origin: 'https://gitlab.dipeak.com' })
    expect(normalizeGitlabHost('https://gitlab.dipeak.com/')).toEqual({ host: 'gitlab.dipeak.com', origin: 'https://gitlab.dipeak.com' })

    const dir = tempDir()
    const fakeGlab = join(dir, 'glab-agent')
    writeFileSync(fakeGlab, '#!/bin/sh\nexit 0\n')
    chmodSync(fakeGlab, 0o755)
    const machine = testMachine({ stateDir: dir })

    const ok = await resolveGitlabDeployment(machine, {
      host: 'https://gitlab.dipeak.com', project: 'dipeak/ask-bi', cli: fakeGlab,
    }, async argv => {
      if (argv.at(-1) === 'user') return JSON.stringify({ id: 9, username: 'zxr', email: 'zxr@dipeak.com' })
      return JSON.stringify({ id: 42, path_with_namespace: 'dipeak/ask-bi', permissions: { project_access: { access_level: 30 } } })
    })
    expect(ok).toMatchObject({ host: 'gitlab.dipeak.com', project: 'dipeak/ask-bi', projectId: 42, username: 'zxr' })

    await expect(resolveGitlabDeployment(machine, {
      host: 'gitlab.dipeak.com', project: 'dipeak/ask-bi', cli: fakeGlab,
    }, async argv => {
      if (argv.at(-1) === 'user') return JSON.stringify({ id: 9, username: 'zxr' })
      return JSON.stringify({ id: 42, path_with_namespace: 'dipeak/ask-bi', permissions: { project_access: { access_level: 20 } } })
    })).rejects.toThrow(/cannot push/)
  })

  it('writes glab shim and GitLab credential helper without requiring GitHub', async () => {
    const dir = tempDir()
    await writeEnvironment({
      stateDir: dir,
      repository: 'dipeak/ask-bi',
      gitlab: {
        host: 'gitlab.dipeak.com', origin: 'https://gitlab.dipeak.com',
        project: 'dipeak/ask-bi', projectId: 42, cli: '/home/harness/.local/bin/glab-agent',
        username: 'zxr', email: 'zxr@dipeak.com',
      },
    }, [])

    const glabShim = readFileSync(join(workerBin(dir), 'glab'), 'utf8')
    const ghShim = readFileSync(join(workerBin(dir), 'gh'), 'utf8')
    const gitcfg = readFileSync(workerGitConfig(dir), 'utf8')
    expect(glabShim).toContain("GITLAB_HOST='gitlab.dipeak.com'")
    expect(glabShim).toContain('/home/harness/.local/bin/glab-agent')
    expect(ghShim).toContain('no GitHub Source configured')
    expect(gitcfg).toContain('[credential "https://gitlab.dipeak.com"]')
    expect(gitcfg).toContain('insteadOf = git@gitlab.dipeak.com:')
    expect(gitcfg).not.toContain('github.com')
  })

  it('uses optional cloud env defaults for CLI paths and GitLab host when set', () => {
    const prev = {
      gh: process.env.DSH_SUPERAGENT_DEFAULT_GH_CLI,
      glab: process.env.DSH_SUPERAGENT_DEFAULT_GLAB_CLI,
      lark: process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI,
      host: process.env.DSH_SUPERAGENT_DEFAULT_GITLAB_HOST,
    }
    try {
      process.env.DSH_SUPERAGENT_DEFAULT_GH_CLI = '/home/harness/.local/bin/gh-agent'
      process.env.DSH_SUPERAGENT_DEFAULT_GLAB_CLI = '/home/harness/.local/bin/glab-agent'
      process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI = '/home/harness/.local/bin/lark-bot'
      process.env.DSH_SUPERAGENT_DEFAULT_GITLAB_HOST = 'gitlab.dipeak.com'
      expect(GithubAccountsSchema.parse({}).cli).toBe('/home/harness/.local/bin/gh-agent')
      expect(GitlabAccountsSchema.parse({})).toMatchObject({ host: 'gitlab.dipeak.com', cli: '/home/harness/.local/bin/glab-agent' })
      expect(FeishuBotSchema.parse({}).cli).toBe('/home/harness/.local/bin/lark-bot')
    } finally {
      if (prev.gh === undefined) delete process.env.DSH_SUPERAGENT_DEFAULT_GH_CLI; else process.env.DSH_SUPERAGENT_DEFAULT_GH_CLI = prev.gh
      if (prev.glab === undefined) delete process.env.DSH_SUPERAGENT_DEFAULT_GLAB_CLI; else process.env.DSH_SUPERAGENT_DEFAULT_GLAB_CLI = prev.glab
      if (prev.lark === undefined) delete process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI; else process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI = prev.lark
      if (prev.host === undefined) delete process.env.DSH_SUPERAGENT_DEFAULT_GITLAB_HOST; else process.env.DSH_SUPERAGENT_DEFAULT_GITLAB_HOST = prev.host
    }
  })

  it('extracts HTTP status codes from glab stderr formats', () => {
    const err404 = commandError({ stderr: 'glab: 404 Project Not Found', code: 1 }, 'glab')
    expect(err404).toBeInstanceOf(CliError)
    expect((err404 as CliError).code).toBe(404)

    const err403 = commandError({ stderr: 'POST https://gitlab.dipeak.com/api/v4/projects/1/notes: 403 {message: 403 Forbidden}', code: 1 }, 'glab')
    expect(err403).toBeInstanceOf(CliError)
    expect((err403 as CliError).code).toBe(403)
  })

  it('provisions GitLab PAT and Feishu App Secret via stdin and scrubs secrets before persistence', async () => {
    const dir = tempDir()
    const capturedGlab = join(dir, 'glab-out.txt')
    const fakeGlab = join(dir, 'glab-agent')
    writeFileSync(fakeGlab, `#!/bin/sh\necho "ARGS:$*" > "${capturedGlab}"\ncat >> "${capturedGlab}"\n`)
    chmodSync(fakeGlab, 0o755)

    const capturedLark = join(dir, 'lark-out.txt')
    const fakeLark = join(dir, 'lark-bot')
    writeFileSync(fakeLark, `#!/bin/sh\necho "ARGS:$*" >> "${capturedLark}"\ncat >> "${capturedLark}"\n`)
    chmodSync(fakeLark, 0o755)

    const machine = testMachine({ stateDir: dir })
    const ac = new AbortController()

    expect(hasTransientCredentials('gitlab', { token: 'glpat-secret-123' })).toBe(true)
    expect(await provisionSourceCredentials('gitlab', machine, {
      host: 'gitlab.dipeak.com', project: 'dipeak/ask-bi', cli: fakeGlab, token: 'glpat-secret-123',
    }, ac.signal)).toBe(true)
    const glabOut = readFileSync(capturedGlab, 'utf8')
    expect(glabOut).toContain('ARGS:auth login --hostname gitlab.dipeak.com --api-protocol https --git-protocol https --stdin')
    expect(glabOut).not.toContain('ARGS:auth login --token')
    expect(glabOut).toContain('glpat-secret-123')

    const scrubbedGlab = scrubSourceSecrets('gitlab', {
      enabled: true,
      config: { host: 'gitlab.dipeak.com', project: 'dipeak/ask-bi', cli: fakeGlab, token: 'glpat-secret-123' },
    })
    expect(scrubbedGlab.config).not.toHaveProperty('token')

    expect(await provisionSourceCredentials('feishu', machine, {
      cli: fakeLark, appId: 'cli_a12345', appSecret: 'sec-feishu-999',
    }, ac.signal)).toBe(true)
    const larkOut = readFileSync(capturedLark, 'utf8')
    expect(larkOut).toContain('ARGS:config init --app-id cli_a12345 --app-secret-stdin --brand feishu --force-init')
    expect(larkOut).toContain('sec-feishu-999')
    expect(larkOut).toContain('ARGS:config strict-mode bot --global')

    const scrubbedFeishu = scrubSourceSecrets('feishu', {
      enabled: true,
      config: { cli: fakeLark, appId: 'cli_a12345', appSecret: 'sec-feishu-999' },
    })
    expect(scrubbedFeishu.config).not.toHaveProperty('appSecret')
    expect(scrubbedFeishu.config.appId).toBe('cli_a12345')
  })

  it('reuses DSH Feishu Connector config in isolated strict-mode bot dir without overwriting custom bot', () => {
    const dir = tempDir()
    const connectorDir = join(dir, 'connector')
    const botDir = join(dir, 'bot')
    mkdirSync(connectorDir, { recursive: true })
    writeFileSync(join(connectorDir, 'config.json'), JSON.stringify({
      apps: [{
        appId: 'cli_conn123',
        appSecret: 'sec-conn-456',
        brand: 'feishu',
        users: [{ userOpenId: 'ou_human', userName: 'Alice' }],
      }],
    }))

    const prev = {
      cli: process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI,
      bot: process.env.DSH_SUPERAGENT_LARK_BOT_DIR,
      conn: process.env.DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR,
    }
    try {
      process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI = '/home/harness/.local/bin/lark-bot'
      process.env.DSH_SUPERAGENT_LARK_BOT_DIR = botDir
      process.env.DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR = connectorDir

      expect(hasReusableFeishuBotConfig(undefined)).toBe(true)
      expect(hasReusableFeishuBotConfig('/home/harness/.local/bin/lark-bot')).toBe(true)
      expect(hasReusableFeishuBotConfig('/custom/lark-cli')).toBe(false)

      expect(syncFeishuConnectorBot('/home/harness/.local/bin/lark-bot')).toBe(true)
      const synced = JSON.parse(readFileSync(join(botDir, 'config.json'), 'utf8'))
      expect(synced.strictMode).toBe('bot')
      expect(synced.apps).toEqual([{ appId: 'cli_conn123', appSecret: 'sec-conn-456', brand: 'feishu' }])
      expect(synced.apps[0]).not.toHaveProperty('users')

      // Connector app switch updates a connector-synced bot config automatically.
      writeFileSync(join(connectorDir, 'config.json'), JSON.stringify({
        apps: [{ appId: 'cli_conn789', appSecret: 'sec-conn-789', brand: 'feishu', users: [{ userOpenId: 'ou_human' }] }],
      }))
      expect(syncFeishuConnectorBot('/home/harness/.local/bin/lark-bot')).toBe(true)
      expect(JSON.parse(readFileSync(join(botDir, 'config.json'), 'utf8')).apps[0].appId).toBe('cli_conn789')

      // Manual bot config (without connector marker) is never overwritten by Connector sync.
      rmSync(join(botDir, '.synced-from-connector'), { force: true })
      writeFileSync(join(botDir, 'config.json'), JSON.stringify({
        strictMode: 'bot',
        apps: [{ appId: 'cli_custom999', appSecret: 'sec-custom', brand: 'feishu' }],
      }))
      expect(syncFeishuConnectorBot('/home/harness/.local/bin/lark-bot')).toBe(false)
      const preserved = JSON.parse(readFileSync(join(botDir, 'config.json'), 'utf8'))
      expect(preserved.apps[0].appId).toBe('cli_custom999')
    } finally {
      if (prev.cli === undefined) delete process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI
      else process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI = prev.cli
      if (prev.bot === undefined) delete process.env.DSH_SUPERAGENT_LARK_BOT_DIR
      else process.env.DSH_SUPERAGENT_LARK_BOT_DIR = prev.bot
      if (prev.conn === undefined) delete process.env.DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR
      else process.env.DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR = prev.conn
    }
  })
})
