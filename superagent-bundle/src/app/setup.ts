/** Probes repository and account CLIs, configures the worker execution environment and command shims, and tracks setup readiness. */
import type { Context } from '@deepseek-ai/cordis'
import { UserError } from '../core/index.ts'
import { SETUP_FIELDS, resolveDeployment, resolveFeishuBot, resolveGitlabDeployment, workerProbe, type Deployment, type Machine } from '../deployment.ts'
import { hasReusableFeishuBotConfig, provisionSourceCredentials } from '../infra/credentials.ts'
import { agentVariables, applyEnvironment, verifyEnvironment, withoutDirectory, workerBin, writeEnvironment } from '../infra/environment.ts'
import type { Settings, SettingsBlock } from '../policy.ts'
import { SetupError, type SetupProblem } from '../setup.ts'
import type { SourceRegistry } from '../sources/registry.ts'

export interface SetupHost {
  readonly context: Context
  readonly machine: Machine
  readonly lifetime: AbortSignal
  readonly sources?: Pick<SourceRegistry, 'instances'>
  restart(): void
}

const setupFields = (settings: Settings) =>
  JSON.stringify(Object.entries(SETUP_FIELDS).map(([id, keys]) => keys.map(key => settings.sources[id]?.config[key] ?? '')))
export const setupChanged = (before: Settings, after: Settings): boolean => setupFields(before) !== setupFields(after)
export const sourceEnabledChanged = (before: Settings, after: Settings): boolean =>
  Object.keys(SETUP_FIELDS).some(id => Boolean(before.sources[id]?.enabled) !== Boolean(after.sources[id]?.enabled))
export const sourceEnabledTurnedOn = (before: Settings, after: Settings): boolean =>
  Object.keys(SETUP_FIELDS).some(id => !before.sources[id]?.enabled && Boolean(after.sources[id]?.enabled))

/**
 * Resolves the target repository (GitHub and/or GitLab) and optional Feishu bot by probing CLIs for enabled Sources,
 * then writes and applies the isolated git and shim environment used by worker processes.
 * `Runtime` runs it at startup to gate orchestration readiness, while `Settings` uses it to validate account changes, update blocked command shims, and schedule restarts.
 */
export class Setup {
  private resolved?: Deployment
  problem?: SetupProblem
  feishuProblem?: SetupProblem
  /** PATH with the worker shim directory removed so the host's own CLI calls invoke the real binaries. */
  private readonly path: string
  /** Environment variables pointing agent subprocesses at the isolated git config and command shims. */
  private readonly variables: Record<string, string | undefined>
  private restoreEnvironment?: () => void
  constructor(private readonly host: SetupHost) {
    this.path = withoutDirectory(process.env.PATH ?? '', workerBin(host.machine.stateDir))
    this.variables = agentVariables(host.machine.stateDir)
  }
  /** Host command environment with agent git variables applied and the worker shim directory excluded from PATH. */
  get commandEnvironment(): Record<string, string | undefined> { return { ...this.variables, PATH: this.path } }
  get deployment(): Deployment {
    if (!this.resolved) throw new Error(`dsh-superagent is waiting for setup: ${this.problem?.detail ?? 'setup has not run'}`)
    return this.resolved
  }
  configured(): boolean { return this.resolved !== undefined }
  /** Resolve deployment accounts and apply the worker environment, recording `SetupError` failures in `problem`/`feishuProblem` and rethrowing unexpected errors. */
  async run(settings: Settings): Promise<boolean> {
    try { this.resolved = await this.resolve(settings); return true }
    catch (error) {
      if (!(error instanceof SetupError)) throw error
      this.problem = error.problem
      return false
    }
  }
  /** Trigger a restart to re-run setup, refusing if setup and Feishu are already healthy so running assignments are not interrupted. */
  check(): void {
    if (this.configured() && !this.feishuProblem) throw new UserError('setupComplete')
    this.restart()
  }
  /** Defer the restart to the next macrotask so the current HTTP or tool caller receives its response first. */
  restart(): void { setTimeout(this.host.restart, 0) }
  /** Provision one-shot credentials (GitHub/GitLab PAT or Feishu App ID + Secret) into the isolated CLI via stdin. */
  async provisionAccounts(block: SettingsBlock, settings: Settings): Promise<boolean> {
    if (!block.startsWith('source:')) return false
    const id = block.slice(7)
    if (settings.sources[id]?.enabled === false) return false
    return provisionSourceCredentials(id, this.host.machine, settings.sources[id]?.config, this.host.lifetime)
  }
  /** Verify account CLIs for a modified source block before saving, ignoring setup errors belonging to other blocks or disabled sources. */
  async checkAccounts(block: SettingsBlock, settings: Settings): Promise<void> {
    const { machine } = this.host
    if (!block.startsWith('source:')) return
    const id = block.slice(7)
    if (settings.sources[id]?.enabled === false) return
    const check = id === 'feishu'
      ? resolveFeishuBot(machine, settings.sources.feishu?.config, this.probe())
      : id === 'gitlab'
        ? resolveGitlabDeployment(machine, settings.sources.gitlab?.config, this.probe())
        : id === 'github'
          ? resolveDeployment(machine, settings.sources.github?.config, this.probe())
          : Promise.resolve(undefined)
    await check.catch((error: unknown) => { if (!(error instanceof SetupError) || error.place === id) throw error })
  }
  async blockCommands(blocked: readonly string[]): Promise<void> {
    if (this.resolved) await writeEnvironment(this.resolved, blocked)
  }
  restore(): void { this.restoreEnvironment?.(); this.restoreEnvironment = undefined }
  /** Probes CLIs the way worker shells run them, using `stateDir` as `cwd` since it exists even before the repository clone is valid. */
  private probe() {
    const { context, machine, lifetime } = this.host
    return workerProbe(context.subprocess, machine.stateDir, machine.stateDir, lifetime)
  }
  private isEnabled(id: 'github' | 'gitlab' | 'feishu', settings: Settings): boolean {
    const stored = settings.sources[id]
    if (stored !== undefined) return stored.enabled
    // Before a Source block has ever been saved in SQLite, only check installed Sources (or GitHub by default before plugins register).
    if (this.host.sources) {
      const inst = this.host.sources.instances(settings).find(item => item.id === id)
      if (inst) return inst.installed && inst.enabled
    }
    if (id === 'feishu') return hasReusableFeishuBotConfig(settings.sources.feishu?.config?.cli)
    return id === 'github'
  }
  private async resolve(settings: Settings): Promise<Deployment> {
    const { context, machine, lifetime } = this.host
    const probe = this.probe()
    const githubOn = this.isEnabled('github', settings)
    const gitlabOn = this.isEnabled('gitlab', settings)
    const feishuOn = this.isEnabled('feishu', settings)

    if (!githubOn && !gitlabOn && !feishuOn) {
      throw new SetupError('noSourceConfigured')
    }

    const str = (v: unknown) => typeof v === 'string' && v.trim().length > 0
    const isExplicitCli = (v: unknown, envKey: string) => {
      if (!str(v)) return false
      const def = (process.env[envKey] ?? '').trim()
      return !def || String(v).trim() !== def
    }
    const githubCfg = settings.sources.github?.config ?? {}
    const gitlabCfg = settings.sources.gitlab?.config ?? {}
    const feishuCfg = settings.sources.feishu?.config ?? {}

    const githubConfigured = githubOn && (str(githubCfg.repository) || isExplicitCli(githubCfg.cli, 'DSH_SUPERAGENT_DEFAULT_GH_CLI'))
    const gitlabConfigured = gitlabOn && (str(gitlabCfg.project) || isExplicitCli(gitlabCfg.cli, 'DSH_SUPERAGENT_DEFAULT_GLAB_CLI'))
    const feishuSaved = settings.sources.feishu !== undefined
    const feishuConfigured = feishuOn && (
      feishuSaved
        ? str(feishuCfg.cli)
        : (isExplicitCli(feishuCfg.cli, 'DSH_SUPERAGENT_DEFAULT_LARK_CLI') || hasReusableFeishuBotConfig(feishuCfg.cli))
    )
    const anyConfigured = githubConfigured || gitlabConfigured || feishuConfigured

    // If at least one enabled Source has credentials/config filled in, leave completely blank sibling Sources paused
    // instead of blocking the entire deployment. If nothing is configured yet, report the primary enabled Source error.
    const checkGithub = githubOn && (githubConfigured || !anyConfigured)
    const checkGitlab = gitlabOn && (gitlabConfigured || (!anyConfigured && !githubOn))

    const githubDeployment = checkGithub ? await resolveDeployment(machine, githubCfg, probe) : undefined
    const github = githubDeployment?.github
    const gitlab = checkGitlab ? await resolveGitlabDeployment(machine, gitlabCfg, probe) : undefined

    let feishu: Deployment['feishu']
    if (feishuOn && (feishuConfigured || (!github && !gitlab))) {
      if (!github && !gitlab) {
        // When Feishu is the only active Source, its bot CLI must be configured and valid.
        const resolvedBot = await resolveFeishuBot(machine, feishuCfg, probe)
        if (!resolvedBot) throw new SetupError('feishuCliFailed', { output: 'The bot lark-cli is not set.' })
        feishu = resolvedBot
      } else {
        feishu = await resolveFeishuBot(machine, feishuCfg, probe).catch((error: unknown) => {
          if (!(error instanceof SetupError)) throw error
          this.feishuProblem = error.problem
          context.logger.warn('dsh-superagent leaves Feishu out: %s', error.message)
          return undefined
        })
      }
    }

    const repository = githubDeployment?.repository ?? gitlab?.project ?? ''
    const resolved: Deployment = {
      ...machine,
      repository,
      ...(github ? { github } : {}),
      ...(gitlab ? { gitlab } : {}),
      ...(feishu ? { feishu } : {}),
    }
    const machineProblem = (error: unknown): never => {
      if (error instanceof SetupError) throw error
      throw new SetupError('environmentFailed', { output: error instanceof Error ? error.message : String(error) })
    }
    await writeEnvironment(resolved, settings.executor.blockedCommands).catch(machineProblem)
    this.restoreEnvironment = applyEnvironment(this.variables, machine.stateDir, this.path)
    await verifyEnvironment(resolved, context.subprocess, lifetime).catch((error: unknown) => {
      this.restore()
      machineProblem(error)
    })
    return resolved
  }
}
