import type { IncomingMessage, ServerResponse } from 'node:http';
import { isCrossSiteRequest, type Authenticator } from '../auth/auth.js';
import type { RuntimeStore } from '../config/runtime-store.js';
import {
  headerFirst,
  readBodyBuffer,
  readJsonBody,
  requestAbortSignal,
  writeJson,
  writeRedirect,
  writeTextError,
} from '../http-utils.js';
import type { LlmProxy } from '../llmproxy/proxy.js';
import type { OrchestratorManager } from '../orchestrator/manager.js';
import {
  StoreNotFoundError,
  type LlmModelSpec,
  type LlmProviderRecord,
  type Store,
} from '../store/sqlite.js';
import { handleAdminConfigRoute, maskApiKey, sameUrlOrigin } from './config-api.js';
import { handleAdminInstancesRoute } from './instances-api.js';
import {
  handleAdminAsset,
  resolveAdminAssetsDir,
  serveAdminLoginPage,
  serveAdminPage,
} from './ui.js';

const PROVIDER_ID_PATTERN = /^[a-z0-9][a-z0-9_-]{0,62}$/;
const ALLOWED_PROTOCOLS = new Set([
  'openai-completions',
  'openai-responses',
  'anthropic-messages',
  'google-generative-ai',
]);
const ALLOWED_INPUTS = new Set(['text', 'image']);
const ALLOWED_REASONING_LEVELS = new Set(['off', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']);

export interface ProviderView {
  providerId: string;
  displayName: string;
  protocol: string;
  baseUrl: string;
  hasApiKey: boolean;
  apiKeyPreview?: string;
  models: LlmModelSpec[];
  enabled: boolean;
  isDefault: boolean;
  defaultModelId?: string;
  updatedAt: string;
}

export class AdminHandler {
  private readonly auth: Authenticator;
  private readonly store: Store;
  private readonly llmProxy: LlmProxy | null;
  private readonly manager: OrchestratorManager | null;
  private runtimeCfg: RuntimeStore | null = null;
  private readonly assetsDir: string;

  constructor(
    auth: Authenticator,
    store: Store,
    llmProxy: LlmProxy | null,
    manager: OrchestratorManager | null,
    assetsDir?: string,
  ) {
    this.auth = auth;
    this.store = store;
    this.llmProxy = llmProxy;
    this.manager = manager;
    this.assetsDir = resolveAdminAssetsDir(assetsDir);
  }

  setRuntimeConfig(rc: RuntimeStore): void {
    this.runtimeCfg = rc;
  }

  async handle(req: IncomingMessage, res: ServerResponse, pathname: string): Promise<boolean> {
    if (pathname === '/admin/login') {
      await this.handleAdminLogin(req, res);
      return true;
    }
    if (pathname === '/admin/logout') {
      this.handleAdminLogout(res);
      return true;
    }
    if (pathname.startsWith('/admin/assets/')) {
      handleAdminAsset(req, res, pathname, this.assetsDir);
      return true;
    }
    if (pathname === '/admin' || pathname === '/admin/') {
      this.handleAdminPage(req, res);
      return true;
    }

    if (
      await handleAdminConfigRoute(req, res, pathname, this.auth, this.runtimeCfg, this.manager)
    ) {
      return true;
    }

    if (await handleAdminInstancesRoute(req, res, pathname, this.auth, this.manager)) {
      return true;
    }

    if (pathname === '/cloud-api/v1/admin/llm/providers') {
      this.handleProvidersRoot(req, res);
      return true;
    }
    if (pathname.startsWith('/cloud-api/v1/admin/llm/providers/')) {
      await this.handleProviderItem(req, res, pathname);
      return true;
    }
    if (pathname === '/cloud-api/v1/admin/llm/discover-models') {
      await this.handleDiscoverModels(req, res);
      return true;
    }
    if (pathname === '/cloud-api/v1/admin/llm/refresh-instances') {
      await this.handleRefreshInstances(req, res);
      return true;
    }

    return false;
  }

  private async handleAdminLogin(req: IncomingMessage, res: ServerResponse): Promise<void> {
    if (req.method === 'GET') {
      const check = this.auth.authenticateAdmin(req);
      if (!check.error) {
        writeRedirect(res, '/admin', 302);
        return;
      }
      serveAdminLoginPage(res, 200, '', this.assetsDir);
      return;
    }

    if (req.method === 'POST') {
      const ct = headerFirst(req, 'content-type').toLowerCase();
      const isJson = ct.startsWith('application/json');
      let username = '';
      let password = '';

      if (isJson) {
        try {
          const parsed = await readJsonBody<{ username?: string; password?: string }>(req, 16 * 1024);
          username = parsed.data?.username ?? '';
          password = parsed.data?.password ?? '';
        } catch {
          writeTextError(res, 400, 'invalid json');
          return;
        }
      } else {
        try {
          const raw = (await readBodyBuffer(req, 16 * 1024)).toString('utf8');
          const params = new URLSearchParams(raw);
          username = params.get('username') ?? '';
          password = params.get('password') ?? '';
        } catch {
          serveAdminLoginPage(res, 400, '表单解析失败', this.assetsDir);
          return;
        }
      }

      if (!this.auth.verifyAdminCredentials(username, password)) {
        if (isJson) {
          writeTextError(res, 401, 'invalid admin username or password');
          return;
        }
        serveAdminLoginPage(res, 401, '管理员账号或密码错误', this.assetsDir);
        return;
      }

      const trimmedUser = username.trim();
      const { token, expires } = this.auth.issueAdminToken(trimmedUser);
      this.auth.setAdminCookie(res, token, expires);
      if (isJson) {
        writeJson(res, 200, { authenticated: true, username: trimmedUser });
        return;
      }
      writeRedirect(res, '/admin', 302);
      return;
    }

    writeTextError(res, 405, 'method not allowed');
  }

  private handleAdminLogout(res: ServerResponse): void {
    this.auth.clearAdminCookie(res);
    writeRedirect(res, '/admin/login', 302);
  }

  private handleAdminPage(req: IncomingMessage, res: ServerResponse): void {
    if (req.method !== 'GET' && req.method !== 'HEAD') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    const authRes = this.auth.authenticateAdmin(req);
    if (authRes.error || !authRes.principal) {
      writeRedirect(res, '/admin/login', 302);
      return;
    }
    serveAdminPage(res, authRes.principal.subject, this.assetsDir);
  }

  private handleProvidersRoot(req: IncomingMessage, res: ServerResponse): void {
    const authRes = this.auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return;
    }
    if (req.method !== 'GET') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    try {
      const list = this.store.listLlmProviders();
      writeJson(res, 200, { providers: list.map(toProviderView) });
    } catch (err) {
      writeTextError(res, 500, (err as Error).message);
    }
  }

  private async handleProviderItem(
    req: IncomingMessage,
    res: ServerResponse,
    pathname: string,
  ): Promise<void> {
    const authRes = this.auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return;
    }
    const rest = pathname.slice('/cloud-api/v1/admin/llm/providers/'.length);
    if (!rest) {
      writeTextError(res, 404, '404 page not found');
      return;
    }

    if (rest.endsWith('/test')) {
      const providerId = rest.slice(0, -'/test'.length);
      if (req.method !== 'POST') {
        writeTextError(res, 405, 'method not allowed');
        return;
      }
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return;
      }
      await this.handleTestProvider(req, res, providerId);
      return;
    }

    if (rest.includes('/') || !PROVIDER_ID_PATTERN.test(rest)) {
      writeTextError(res, 400, 'invalid provider id');
      return;
    }

    if (req.method === 'PUT') {
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return;
      }
      await this.handleUpsertProvider(req, res, rest);
      return;
    }
    if (req.method === 'DELETE') {
      if (isCrossSiteRequest(req)) {
        writeTextError(res, 403, 'cross-site request rejected');
        return;
      }
      this.handleDeleteProvider(res, rest);
      return;
    }

    writeTextError(res, 405, 'method not allowed');
  }

  private async handleUpsertProvider(
    req: IncomingMessage,
    res: ServerResponse,
    providerId: string,
  ): Promise<void> {
    let body: {
      displayName?: string;
      protocol?: string;
      baseUrl?: string;
      apiKey?: string;
      models?: LlmModelSpec[];
      enabled?: boolean;
      isDefault?: boolean;
      defaultModelId?: string;
    };
    try {
      const parsed = await readJsonBody<typeof body>(req, 1 << 20);
      body = parsed.data ?? {};
    } catch (err) {
      writeTextError(res, 400, `invalid json payload: ${(err as Error).message}`);
      return;
    }

    const protocol = body.protocol ?? '';
    if (!ALLOWED_PROTOCOLS.has(protocol)) {
      writeTextError(
        res,
        400,
        'unsupported protocol: must be openai-completions, openai-responses, anthropic-messages, or google-generative-ai',
      );
      return;
    }

    const rawBaseUrl = (body.baseUrl ?? '').trim();
    let parsedUrl: URL;
    try {
      parsedUrl = new URL(rawBaseUrl);
    } catch {
      writeTextError(res, 400, 'baseUrl must be a valid http:// or https:// URL');
      return;
    }
    if ((parsedUrl.protocol !== 'http:' && parsedUrl.protocol !== 'https:') || !parsedUrl.host) {
      writeTextError(res, 400, 'baseUrl must be a valid http:// or https:// URL');
      return;
    }

    const cleanModels: LlmModelSpec[] = [];
    const seen = new Set<string>();
    for (const m of body.models ?? []) {
      const id = (m.id ?? '').trim();
      if (!id) continue;
      if (seen.has(id)) {
        writeTextError(res, 400, `duplicate model id ${JSON.stringify(id)}`);
        return;
      }
      seen.add(id);

      const cleanInputs: string[] = [];
      const seenIn = new Set<string>();
      for (const inp of m.input ?? []) {
        const norm = inp.trim().toLowerCase();
        if (ALLOWED_INPUTS.has(norm) && !seenIn.has(norm)) {
          seenIn.add(norm);
          cleanInputs.push(norm);
        }
      }
      if (cleanInputs.length === 0) {
        cleanInputs.push('text');
      }

      let cleanReasoning: Record<string, string> | undefined;
      if (m.reasoningEfforts && Object.keys(m.reasoningEfforts).length > 0) {
        cleanReasoning = {};
        let hasNonOff = false;
        for (const [rawLvl, rawVal] of Object.entries(m.reasoningEfforts)) {
          const lvl = rawLvl.trim().toLowerCase();
          if (!ALLOWED_REASONING_LEVELS.has(lvl)) {
            writeTextError(
              res,
              400,
              `unsupported reasoning level ${JSON.stringify(rawLvl)} on model ${JSON.stringify(id)}`,
            );
            return;
          }
          let val = String(rawVal ?? '').trim();
          if (lvl !== 'off') {
            if (!val) val = lvl;
            hasNonOff = true;
          }
          cleanReasoning[lvl] = val;
        }
        if (!hasNonOff) {
          writeTextError(
            res,
            400,
            `model ${JSON.stringify(id)} reasoningEfforts must include at least one level besides off`,
          );
          return;
        }
      }

      const spec: LlmModelSpec = { id, input: cleanInputs };
      const cleanName = (m.name ?? '').trim();
      if (cleanName) spec.name = cleanName;
      if (m.contextWindow && m.contextWindow > 0) spec.contextWindow = m.contextWindow;
      if (m.maxTokens && m.maxTokens > 0) spec.maxTokens = m.maxTokens;
      if (cleanReasoning) spec.reasoningEfforts = cleanReasoning;
      cleanModels.push(spec);
    }

    if (cleanModels.length === 0) {
      writeTextError(res, 400, 'at least one model id is required');
      return;
    }

    const displayName = (body.displayName ?? '').trim() || providerId;
    const defaultModelId = (body.defaultModelId ?? '').trim();
    if (defaultModelId && !seen.has(defaultModelId)) {
      writeTextError(res, 400, `defaultModelId ${JSON.stringify(defaultModelId)} is not in models list`);
      return;
    }

    const cleanBaseUrl = rawBaseUrl.replace(/\/+$/, '');
    const cleanApiKey = (body.apiKey ?? '').trim();
    if (!cleanApiKey) {
      try {
        const existing = this.store.getLlmProvider(providerId);
        if (existing.apiKey && !sameUrlOrigin(cleanBaseUrl, existing.baseUrl)) {
          writeTextError(res, 400, 'changing baseUrl origin requires providing apiKey again');
          return;
        }
      } catch {
        // new provider
      }
    }

    try {
      const saved = this.store.upsertLlmProvider({
        providerId,
        displayName,
        protocol,
        baseUrl: cleanBaseUrl,
        apiKey: cleanApiKey,
        models: cleanModels,
        enabled: Boolean(body.enabled),
        isDefault: Boolean(body.isDefault),
        defaultModelId: defaultModelId || undefined,
      });
      this.llmProxy?.reloadProviders();
      writeJson(res, 200, { provider: toProviderView(saved) });
    } catch (err) {
      writeTextError(res, 500, (err as Error).message);
    }
  }

  private handleDeleteProvider(res: ServerResponse, providerId: string): void {
    try {
      this.store.deleteLlmProvider(providerId);
    } catch (err) {
      if (err instanceof StoreNotFoundError) {
        writeTextError(res, 404, 'provider not found');
        return;
      }
      writeTextError(res, 500, (err as Error).message);
      return;
    }
    this.llmProxy?.reloadProviders();
    writeJson(res, 200, { deleted: true, providerId });
  }

  private async handleTestProvider(
    req: IncomingMessage,
    res: ServerResponse,
    providerId: string,
  ): Promise<void> {
    let prov: LlmProviderRecord;
    try {
      prov = this.store.getLlmProvider(providerId);
    } catch (err) {
      if (err instanceof StoreNotFoundError) {
        writeTextError(res, 404, 'provider not found');
        return;
      }
      writeTextError(res, 500, (err as Error).message);
      return;
    }

    const { probeUrl, headers } = buildModelsProbeParams(prov.protocol, prov.baseUrl, prov.apiKey);
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 5_000);
    const reqSignal = requestAbortSignal(req, res);
    const onAbort = () => controller.abort();
    reqSignal.addEventListener('abort', onAbort, { once: true });

    try {
      const resp = await fetch(probeUrl, {
        method: 'GET',
        headers,
        redirect: 'manual',
        signal: controller.signal,
      });
      await resp.body?.cancel();
      const ok = resp.status >= 200 && resp.status < 500 && resp.status !== 401 && resp.status !== 403;
      writeJson(res, 200, {
        ok,
        status: resp.status,
        message: `GET ${probeUrl} -> HTTP ${resp.status}`,
      });
    } catch (err) {
      writeJson(res, 200, {
        ok: false,
        message: `connection failed: ${(err as Error).message}`,
      });
    } finally {
      clearTimeout(timer);
      reqSignal.removeEventListener('abort', onAbort);
    }
  }

  private async handleDiscoverModels(req: IncomingMessage, res: ServerResponse): Promise<void> {
    const authRes = this.auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return;
    }
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return;
    }

    let body: {
      providerId?: string;
      protocol?: string;
      baseUrl?: string;
      apiKey?: string;
    };
    try {
      const parsed = await readJsonBody<typeof body>(req, 256 * 1024);
      body = parsed.data ?? {};
    } catch (err) {
      writeTextError(res, 400, `invalid json: ${(err as Error).message}`);
      return;
    }

    const baseUrl = (body.baseUrl ?? '').trim();
    let parsedUrl: URL;
    try {
      parsedUrl = new URL(baseUrl);
    } catch {
      writeTextError(res, 400, 'baseUrl must be a valid http:// or https:// URL');
      return;
    }
    if ((parsedUrl.protocol !== 'http:' && parsedUrl.protocol !== 'https:') || !parsedUrl.host) {
      writeTextError(res, 400, 'baseUrl must be a valid http:// or https:// URL');
      return;
    }

    let apiKey = (body.apiKey ?? '').trim();
    const provId = (body.providerId ?? '').trim();
    if (!apiKey && provId) {
      try {
        const existing = this.store.getLlmProvider(provId);
        if (existing.apiKey) {
          if (!sameUrlOrigin(baseUrl, existing.baseUrl)) {
            writeTextError(res, 400, 'cannot reuse stored apiKey for a different baseUrl origin');
            return;
          }
          apiKey = existing.apiKey;
        }
      } catch {
        // ignore
      }
    }

    const { probeUrl, headers } = buildModelsProbeParams(body.protocol ?? '', baseUrl, apiKey);
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 6_000);
    const reqSignal = requestAbortSignal(req, res);
    const onAbort = () => controller.abort();
    reqSignal.addEventListener('abort', onAbort, { once: true });

    let resp: Response;
    try {
      resp = await fetch(probeUrl, {
        method: 'GET',
        headers,
        redirect: 'manual',
        signal: controller.signal,
      });
    } catch (err) {
      clearTimeout(timer);
      reqSignal.removeEventListener('abort', onAbort);
      writeTextError(res, 502, `upstream models fetch failed: ${(err as Error).message}`);
      return;
    }

    try {
      if (resp.status < 200 || resp.status >= 300) {
        await resp.body?.cancel();
        writeTextError(res, 502, `upstream ${probeUrl} returned HTTP ${resp.status}`);
        return;
      }

      const rawText = await readLimitedResponseText(resp, 4 << 20);
      let payload: {
        data?: Array<{ id?: string; display_name?: string; name?: string }>;
        models?: Array<{
          name?: string;
          displayName?: string;
          inputTokenLimit?: number;
          outputTokenLimit?: number;
        }>;
      };
      try {
        payload = JSON.parse(rawText) as typeof payload;
      } catch (err) {
        writeTextError(res, 502, `failed to parse upstream models JSON: ${(err as Error).message}`);
        return;
      }

      const seen = new Set<string>();
      const models: LlmModelSpec[] = [];
      for (const item of payload.data ?? []) {
        const id = (item.id ?? '').trim();
        if (!id || seen.has(id)) continue;
        seen.add(id);
        const name = (item.display_name ?? '').trim() || (item.name ?? '').trim();
        const spec: LlmModelSpec = { id, input: ['text'] };
        if (name) spec.name = name;
        models.push(spec);
      }
      for (const item of payload.models ?? []) {
        const rawName = (item.name ?? '').trim();
        const id = rawName.startsWith('models/') ? rawName.slice('models/'.length) : rawName;
        if (!id || seen.has(id)) continue;
        seen.add(id);
        const spec: LlmModelSpec = { id, input: ['text'] };
        const disp = (item.displayName ?? '').trim();
        if (disp) spec.name = disp;
        if (item.inputTokenLimit && item.inputTokenLimit > 0) spec.contextWindow = item.inputTokenLimit;
        if (item.outputTokenLimit && item.outputTokenLimit > 0) spec.maxTokens = item.outputTokenLimit;
        models.push(spec);
      }

      writeJson(res, 200, { models });
    } catch (err) {
      writeTextError(res, 502, `failed to parse upstream models JSON: ${(err as Error).message}`);
    } finally {
      clearTimeout(timer);
      reqSignal.removeEventListener('abort', onAbort);
    }
  }

  private async handleRefreshInstances(req: IncomingMessage, res: ServerResponse): Promise<void> {
    const authRes = this.auth.authenticateAdmin(req);
    if (authRes.error) {
      writeTextError(res, authRes.status, authRes.error);
      return;
    }
    if (req.method !== 'POST') {
      writeTextError(res, 405, 'method not allowed');
      return;
    }
    if (isCrossSiteRequest(req)) {
      writeTextError(res, 403, 'cross-site request rejected');
      return;
    }
    if (!this.manager) {
      writeTextError(res, 503, 'orchestrator manager unavailable');
      return;
    }
    const url = new URL(req.url ?? '/', 'http://localhost');
    const force = url.searchParams.get('force') === '1';
    const summary = await this.manager.refreshRunningInstances(force, requestAbortSignal(req, res));
    writeJson(res, 200, summary);
  }
}

function toProviderView(rec: LlmProviderRecord): ProviderView {
  const view: ProviderView = {
    providerId: rec.providerId,
    displayName: rec.displayName,
    protocol: rec.protocol,
    baseUrl: rec.baseUrl,
    hasApiKey: rec.apiKey !== '',
    models: rec.models,
    enabled: rec.enabled,
    isDefault: rec.isDefault,
    updatedAt: rec.updatedAt.toISOString(),
  };
  const preview = maskApiKey(rec.apiKey);
  if (preview) view.apiKeyPreview = preview;
  if (rec.defaultModelId) view.defaultModelId = rec.defaultModelId;
  return view;
}

function buildModelsProbeParams(
  protocol: string,
  baseUrl: string,
  apiKey: string,
): { probeUrl: string; headers: Record<string, string> } {
  const trimmed = baseUrl.trim().replace(/\/+$/, '');
  let probeUrl = `${trimmed}/models`;
  if (protocol === 'anthropic-messages' && !trimmed.endsWith('/v1')) {
    probeUrl = `${trimmed}/v1/models`;
  }
  const headers: Record<string, string> = {};
  if (protocol === 'anthropic-messages') {
    headers['anthropic-version'] = '2023-06-01';
  }
  if (apiKey) {
    if (protocol === 'anthropic-messages') {
      headers['x-api-key'] = apiKey;
      headers.Authorization = `Bearer ${apiKey}`;
    } else if (protocol === 'google-generative-ai') {
      headers['x-goog-api-key'] = apiKey;
    } else {
      headers.Authorization = `Bearer ${apiKey}`;
    }
  }
  return { probeUrl, headers };
}

async function readLimitedResponseText(resp: Response, maxBytes: number): Promise<string> {
  if (!resp.body) return '';
  const reader = resp.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    if (value) {
      total += value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        throw new Error('response body exceeds limit');
      }
      chunks.push(value);
    }
  }
  return Buffer.concat(chunks).toString('utf8');
}
