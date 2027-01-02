/**
 * One-shot CLI credential provisioning (via stdin, never persisted in SQLite) and automatic DSH Feishu Connector
 * reuse into an isolated `strictMode: "bot"` config directory.
 */
import { spawn } from 'node:child_process'
import { chmodSync, existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { FeishuBotSchema, GithubAccountsSchema, GitlabAccountsSchema, executable, normalizeGitlabHost, type Machine } from '../deployment.ts'
import { SetupError } from '../setup.ts'
import { withoutDirectory, workerBin } from './environment.ts'

const CONNECTOR_SYNC_MARKER = '.synced-from-connector'
const reason = (error: unknown): string => error instanceof Error ? error.message : String(error)

/** True when a submitted source config carries one-shot credentials (PAT / App Secret) that must be provisioned via stdin and never persisted. */
export function hasTransientCredentials(sourceId: string, config: Record<string, unknown> | undefined): boolean {
  if (!config) return false
  if (sourceId === 'github' || sourceId === 'gitlab') {
    return typeof config.token === 'string' && config.token.trim().length > 0
  }
  if (sourceId === 'feishu') {
    return typeof config.appSecret === 'string' && config.appSecret.trim().length > 0
  }
  return false
}

/** Removes one-shot secret fields (`token`, `appSecret`) before persisting settings to SQLite or history. */
export function scrubSourceSecrets<T extends { enabled: boolean; config: Record<string, unknown> }>(sourceId: string, value: T): T {
  const nextConfig = { ...value.config }
  if (sourceId === 'github' || sourceId === 'gitlab') {
    delete nextConfig.token
  } else if (sourceId === 'feishu') {
    delete nextConfig.appSecret
  }
  return { ...value, config: nextConfig }
}

function readFeishuConfigApps(filePath: string): { raw: Record<string, unknown>; apps: Record<string, unknown>[] } | undefined {
  if (!existsSync(filePath)) return undefined
  try {
    const parsed = JSON.parse(readFileSync(filePath, 'utf8')) as unknown
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return undefined
    const raw = parsed as Record<string, unknown>
    const apps = Array.isArray(raw.apps)
      ? raw.apps.filter((item): item is Record<string, unknown> =>
        Boolean(item && typeof item === 'object' && typeof (item as Record<string, unknown>).appId === 'string' && String((item as Record<string, unknown>).appId).trim()))
      : []
    return apps.length > 0 ? { raw, apps } : undefined
  } catch {
    return undefined
  }
}

/**
 * Returns true when the cloud default Feishu bot CLI already has an isolated bot config or can automatically
 * reuse the DSH Feishu Connector config (`DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR/config.json`).
 */
export function hasReusableFeishuBotConfig(cliName?: unknown): boolean {
  const defaultCli = (process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI ?? '').trim()
  if (!defaultCli) return false
  const effective = typeof cliName === 'string' && cliName.trim() ? cliName.trim() : defaultCli
  if (effective !== defaultCli) return false
  const botDir = (process.env.DSH_SUPERAGENT_LARK_BOT_DIR ?? '').trim()
  const connectorDir = (process.env.DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR ?? '').trim()
  if (botDir && readFeishuConfigApps(join(botDir, 'config.json'))) return true
  if (connectorDir && readFeishuConfigApps(join(connectorDir, 'config.json'))) return true
  return false
}

/**
 * Mirrors app credentials from the DSH Feishu Connector (`DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR`) into the isolated
 * bot directory (`DSH_SUPERAGENT_LARK_BOT_DIR`) with `strictMode: "bot"` and all human `users` stripped.
 * Updates automatically when the bot dir was connector-synced (`.synced-from-connector`), while never overwriting
 * a custom bot configured manually via SuperAgent settings or terminal.
 */
export function syncFeishuConnectorBot(cliName: string): boolean {
  const defaultCli = (process.env.DSH_SUPERAGENT_DEFAULT_LARK_CLI ?? '').trim()
  const botDir = (process.env.DSH_SUPERAGENT_LARK_BOT_DIR ?? '').trim()
  const connectorDir = (process.env.DSH_SUPERAGENT_FEISHU_CONNECTOR_DIR ?? '').trim()
  if (!defaultCli || !botDir || !connectorDir || cliName.trim() !== defaultCli) return false

  const botConfigPath = join(botDir, 'config.json')
  const markerPath = join(botDir, CONNECTOR_SYNC_MARKER)
  const existingBot = readFeishuConfigApps(botConfigPath)
  const managedByConnector = existsSync(markerPath)
  if (existingBot && !managedByConnector) return false

  const connector = readFeishuConfigApps(join(connectorDir, 'config.json'))
  if (!connector) return false

  const sanitizedApps = connector.apps.map(app => {
    const { users: _users, ...rest } = app
    return rest
  })
  const nextJson = `${JSON.stringify({ ...connector.raw, strictMode: 'bot', apps: sanitizedApps }, null, 2)}\n`
  if (existingBot && existsSync(botConfigPath)) {
    try {
      if (readFileSync(botConfigPath, 'utf8') === nextJson) return false
    } catch { /* Rewrite below. */ }
  }
  mkdirSync(botDir, { recursive: true, mode: 0o700 })
  writeFileSync(botConfigPath, nextJson, { mode: 0o600 })
  writeFileSync(markerPath, 'connector\n', { mode: 0o600 })
  try { chmodSync(botConfigPath, 0o600) } catch { /* Best-effort on filesystems without POSIX chmod. */ }
  return true
}

function runWithStdin(program: string, args: string[], stdinText: string, cwd: string, env: Record<string, string | undefined>, signal: AbortSignal): Promise<string> {
  return new Promise((resolvePromise, reject) => {
    const child = spawn(program, args, { cwd, env, stdio: ['pipe', 'pipe', 'pipe'], signal })
    let stdout = ''
    let stderr = ''
    const timer = setTimeout(() => { child.kill('SIGTERM') }, 30_000)
    child.stdout.setEncoding('utf8')
    child.stderr.setEncoding('utf8')
    child.stdout.on('data', chunk => { stdout += chunk })
    child.stderr.on('data', chunk => { stderr += chunk })
    child.on('error', err => { clearTimeout(timer); reject(err) })
    child.on('close', code => {
      clearTimeout(timer)
      if (code === 0) resolvePromise(stdout)
      else reject(new Error(stderr.trim() || `${program} exited with code ${code ?? 'unknown'}`))
    })
    child.stdin.end(stdinText)
  })
}

/**
 * Automates CLI login (`gh auth login --with-token`, `glab auth login --stdin`, or `lark-cli config init --app-secret-stdin` + `strict-mode bot`)
 * using stdin piping so credentials never appear in argv, process lists, logs, or SQLite.
 */
export async function provisionSourceCredentials(
  sourceId: string,
  machine: Machine,
  rawConfig: Record<string, unknown> | undefined,
  signal: AbortSignal,
  path = process.env.PATH ?? '',
): Promise<boolean> {
  if (!hasTransientCredentials(sourceId, rawConfig)) return false
  const cleanPath = withoutDirectory(path, workerBin(machine.stateDir))
  const baseEnv: Record<string, string | undefined> = {
    ...process.env,
    PATH: cleanPath,
    GH_PROMPT_DISABLED: '1',
    GLAB_NO_PROMPT: '1',
    LARKSUITE_CLI_NO_UPDATE_NOTIFIER: '1',
    LARKSUITE_CLI_NO_SKILLS_NOTIFIER: '1',
  }

  if (sourceId === 'gitlab') {
    const accounts = GitlabAccountsSchema.parse(rawConfig ?? {})
    const normalized = normalizeGitlabHost(accounts.host)
    if (!normalized) throw new SetupError('gitlabHostUnset')
    if (!accounts.cli) throw new SetupError('gitlabCliUnset')
    let cli: string
    try { cli = executable(accounts.cli, path, workerBin(machine.stateDir)) } catch (error) { throw new SetupError('gitlabCliMissing', { output: reason(error) }) }
    const apiProto = normalized.origin.startsWith('http://') ? 'http' : 'https'
    await runWithStdin(
      cli,
      ['auth', 'login', '--hostname', normalized.host, '--api-protocol', apiProto, '--git-protocol', apiProto, '--stdin'],
      `${accounts.token!.trim()}\n`,
      machine.stateDir,
      { ...baseEnv, GITLAB_HOST: normalized.host },
      signal,
    ).catch((error: unknown) => { throw new SetupError('gitlabCliSignedOut', { host: normalized.host, output: reason(error) }) })
    return true
  }

  if (sourceId === 'github') {
    const accounts = GithubAccountsSchema.parse(rawConfig ?? {})
    if (!accounts.cli) throw new SetupError('agentCliUnset')
    let cli: string
    try { cli = executable(accounts.cli, path, workerBin(machine.stateDir)) } catch (error) { throw new SetupError('agentCliMissing', { output: reason(error) }) }
    await runWithStdin(
      cli,
      ['auth', 'login', '--hostname', 'github.com', '--git-protocol', 'https', '--with-token'],
      `${accounts.token!.trim()}\n`,
      machine.stateDir,
      baseEnv,
      signal,
    ).catch((error: unknown) => { throw new SetupError('agentCliSignedOut', { output: reason(error) }) })
    return true
  }

  if (sourceId === 'feishu') {
    const bot = FeishuBotSchema.parse(rawConfig ?? {})
    if (!bot.cli) throw new SetupError('feishuCliFailed', { output: 'The bot lark-cli is not set.' })
    if (!bot.appId) throw new SetupError('feishuCliFailed', { output: 'App ID (cli_...) is required when setting App Secret.' })
    let cli: string
    try { cli = executable(bot.cli, path, workerBin(machine.stateDir)) } catch (error) { throw new SetupError('feishuCliFailed', { output: reason(error) }) }
    const brand = bot.brand ?? 'feishu'
    await runWithStdin(
      cli,
      ['config', 'init', '--app-id', bot.appId, '--app-secret-stdin', '--brand', brand, '--force-init'],
      `${bot.appSecret!.trim()}\n`,
      machine.stateDir,
      baseEnv,
      signal,
    ).catch((error: unknown) => { throw new SetupError('feishuCliFailed', { output: reason(error) }) })
    await runWithStdin(
      cli,
      ['config', 'strict-mode', 'bot', '--global'],
      '',
      machine.stateDir,
      baseEnv,
      signal,
    ).catch((error: unknown) => { throw new SetupError('feishuCliFailed', { output: reason(error) }) })
    // User explicitly configured a dedicated bot app; stop auto-syncing from DSH Feishu Connector.
    const botDir = (process.env.DSH_SUPERAGENT_LARK_BOT_DIR ?? '').trim()
    if (botDir) rmSync(join(botDir, CONNECTOR_SYNC_MARKER), { force: true })
    return true
  }

  return false
}
