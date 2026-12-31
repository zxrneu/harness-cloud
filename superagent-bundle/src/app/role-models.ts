/** Resolves and seeds per-role default models on newly created sessions without mutating the global DSH default. */
import type { Context } from '@deepseek-ai/cordis'
import type { Agent, ModelSelection } from '@deepseek-ai/dsh-agent'
import type { ModelCatalog, ModelCatalogFailure, ModelCatalogModel, ModelProviderGroup } from '@deepseek-ai/dsh-api-session-controller/types'
import { ReasoningEffortId } from '@deepseek-ai/dsh-llm'
import type { RoleModel } from '../policy.ts'

/** Load the host model catalog, supporting both DSH 0.2 `sessionController.modelCatalog()` and DSH 0.4 `llm` + `agentDefaultModel`. */
export async function loadModelCatalog(ctx: Context): Promise<ModelCatalog> {
  const controller = ctx.sessionController as unknown as { modelCatalog?: () => Promise<ModelCatalog> } | undefined
  if (typeof controller?.modelCatalog === 'function') {
    return controller.modelCatalog()
  }

  const llm = ctx.llm as unknown as {
    listProviders?: () => ReadonlyArray<{ id: string; name: string }>
    listModels?: (provider: string) => Promise<ReadonlyArray<{
      id: string
      name: string
      description?: string
      reasoning?: ModelCatalogModel['reasoning']
    }>>
    resolveModelInfo?: (provider: string, model: string) => Promise<{ reasoning?: ModelCatalogModel['reasoning'] }>
  } | undefined

  const groups: ModelProviderGroup[] = []
  const failures: ModelCatalogFailure[] = []
  const providers = typeof llm?.listProviders === 'function' ? llm.listProviders() : []

  for (const provider of providers) {
    try {
      const rawModels = typeof llm?.listModels === 'function' ? await llm.listModels(provider.id) : []
      const models: ModelCatalogModel[] = await Promise.all(rawModels.map(async (entry) => {
        let reasoning = entry.reasoning
        if (!reasoning && typeof llm?.resolveModelInfo === 'function') {
          try {
            const info = await llm.resolveModelInfo(provider.id, entry.id)
            if (info?.reasoning) reasoning = info.reasoning
          } catch { /* Reasoning metadata is advisory for selector suggestions. */ }
        }
        return {
          id: entry.id,
          name: entry.name,
          ...(entry.description ? { description: entry.description } : {}),
          ...(reasoning ? { reasoning } : {}),
        }
      }))
      groups.push({ id: provider.id, name: provider.name, models })
    } catch (error) {
      failures.push({
        id: provider.id,
        name: provider.name,
        message: error instanceof Error ? error.message : String(error),
      })
    }
  }

  const defaultSvc = (typeof ctx.get === 'function' ? ctx.get('agentDefaultModel' as never) : undefined) as
    | { currentSelection?: () => ModelSelection }
    | undefined
    ?? (ctx as unknown as { agentDefaultModel?: { currentSelection?: () => ModelSelection } }).agentDefaultModel
  let defaultSelection: ModelSelection | undefined
  try {
    const sel = defaultSvc?.currentSelection?.()
    if (sel?.provider && sel?.model) defaultSelection = sel
  } catch { /* Default model may be unset on fresh profiles. */ }

  const routableProviders = groups.filter(group => group.models.length > 0).map(group => group.id)
  return {
    ...(defaultSelection ? { default: defaultSelection } : {}),
    routableProviders,
    groups,
    failures,
  } as ModelCatalog
}

/** Resolve a configured route through the live provider; catalog membership is not a restriction. */
export async function resolveRoleModel(ctx: Context, model: RoleModel): Promise<ModelSelection> {
  const value = await ctx.llm.resolveCallConfig({ provider: model.provider, model: model.model,
    ...(model.reasoningEffort ? { reasoningEffort: ReasoningEffortId(model.reasoningEffort) } : {}) })
  return { provider: value.provider, model: value.model, ...(value.reasoningEffort ? { reasoningEffort: value.reasoningEffort } : {}) }
}

/** Seed a role's configured model onto a brand-new session before its first request, leaving later manual or durable selections intact. */
export async function initializeRoleModel(ctx: Context, agent: Agent, model: RoleModel | null): Promise<void> {
  if (!model) return
  if (agent.session.requestHeader() || agent.session.snapshotEvents().some(event => event.type === 'model/selection')) return
  const selected = await resolveRoleModel(ctx, model)
  // Avoid selectModel because it mutates the global DSH default; inject the selection for the initial request only.
  agent.session.append('model/selection', selected)
  let initial = true
  let assembled: ModelSelection | undefined
  agent.ctx.effect(() => {
    const disposers = [
      agent.ctx.on('system-prompt/assemble', async (_assembly, _context, next) => {
        const selection = initial ? selected : undefined
        const result = await next()
        assembled = selection
        return selection ? { ...result, variables: { ...result.variables, provider: selection.provider, model: selection.model } } : result
      }, { prepend: true }),
      agent.ctx.on('agent/request', async (_payload, next) => {
        const result = await next()
        if (!assembled) return result
        const { reasoningEffort: _inherited, ...rest } = result
        return { ...rest, ...assembled }
      }, { prepend: true }),
      ctx.on('session/event', (session, event) => {
        if (session === agent.session && (event.type === 'request/header' || event.type === 'model/selection')) initial = false
      }),
    ]
    return () => disposers.forEach(dispose => dispose())
  })
  await ctx.sessionPersistence.flush()
}
