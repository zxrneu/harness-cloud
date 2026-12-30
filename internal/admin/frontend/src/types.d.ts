export type ThemePreference = 'dark' | 'light' | 'system';
export type ViewId = 'instances' | 'users' | 'config' | 'llm' | 'overview';
export type AgentType = 'dsh' | 'pi' | 'superagent';
export type InstanceState = 'stopped' | 'starting' | 'running' | 'stopping';
export type InstanceFilter = 'all' | 'running' | 'stopped' | 'transitioning';
export type DrawerTab = 'overview' | 'logs';
export type ConfigGroupId = 'lifecycle' | 'quotas' | 'network' | 'auth';
export type CategoryFilter = 'essential' | 'lifecycle' | 'resources' | 'auth' | 'all';
export type EffectTiming = 'immediate' | 'nextboot' | 'newtenant';
export type SecretAction = 'keep' | 'set' | 'clear' | 'reset';
export type DurationUnit = 's' | 'm' | 'h';
export type ByteUnit = 'MiB' | 'GiB';
export type ReasoningLevel = 'off' | 'minimal' | 'low' | 'medium' | 'high' | 'xhigh' | 'max';

export type DynamicFieldKey =
  | 'idleTimeout'
  | 'idleCheckInterval'
  | 'scheduleWakeLead'
  | 'scheduleMinAwake'
  | 'bootTimeout'
  | 'wakeHoldTimeout'
  | 'stopGracePeriod'
  | 'defaultCpuMilli'
  | 'defaultMemoryBytes'
  | 'nodeMaxOldSpacePercent'
  | 'defaultDiskQuotaBytes'
  | 'defaultLlmTokenQuota'
  | 'maxRunningInstances'
  | 'maxImportArchiveBytes'
  | 'maxWorkspaceUploadBytes'
  | 'outboundHttpProxy'
  | 'containerImage'
  | 'piEnabled'
  | 'piRoamSharingEnabled'
  | 'piContainerImage'
  | 'superAgentEnabled'
  | 'superAgentContainerImage'
  | 'superAgentCpuMilli'
  | 'superAgentMemoryBytes'
  | 'superAgentMaxKeepAlive'
  | 'superAgentWebhookMinAwake'
  | 'defaultWorkspace'
  | 'cubeSandboxTemplateId'
  | 'llmProxyContainerHost'
  | 'llmProxyAllowAllPaths'
  | 'allowSelfRegistration'
  | 'workspaceShellEnabled'
  | 'allowUserLogs'
  | 'previewBaseDomain'
  | 'previewPathFallbackEnabled'
  | 'previewSharingEnabled'
  | 'sessionTtl'
  | 'rememberSessionTtl'
  | 'oidcIssuer'
  | 'oidcJwksUrl'
  | 'oidcAudience'
  | 'upstreamLlmBaseUrl'
  | 'masterDeepSeekApiKey';

export type NonSecretFieldKey = Exclude<DynamicFieldKey, 'masterDeepSeekApiKey'>;

export interface StaticConfigView {
  nodeId: string;
  driver: string;
  listenAddr: string;
  llmProxyListenAddr: string;
  publicBaseUrl: string;
  isPublicHttps: boolean;
  dataDir: string;
  podmanBinary: string;
  cloudRoot: string;
  devRepoMount: string;
  firecrackerKernelPath: string;
  firecrackerRootfsPath: string;
  firecrackerJailerPath: string;
  firecrackerEnableSnap: boolean;
  cubeSandboxApiUrl: string;
  cubeSandboxProxyUrl: string;
  cubeSandboxDomain: string;
  cubeSandboxCaCertPath: string;
  cubeSandboxTimeout: string;
  hasCubeSandboxApiKey: boolean;
  adminUsername: string;
  hasAdminPassword: boolean;
  hasAdminToken: boolean;
  hasAuthSigningSecret: boolean;
}

export interface DynamicConfigView {
  idleTimeout: string;
  idleCheckInterval: string;
  scheduleWakeLead: string;
  scheduleMinAwake: string;
  bootTimeout: string;
  wakeHoldTimeout: string;
  stopGracePeriod: string;
  defaultCpuMilli: number;
  defaultMemoryBytes: number;
  nodeMaxOldSpacePercent: number;
  defaultDiskQuotaBytes: number;
  defaultLlmTokenQuota: number;
  maxRunningInstances: number;
  maxImportArchiveBytes: number;
  maxWorkspaceUploadBytes: number;
  outboundHttpProxy: string;
  containerImage: string;
  piEnabled: boolean;
  piRoamSharingEnabled: boolean;
  piContainerImage: string;
  superAgentEnabled: boolean;
  superAgentContainerImage: string;
  superAgentCpuMilli: number;
  superAgentMemoryBytes: number;
  superAgentMaxKeepAlive: number;
  superAgentWebhookMinAwake: string;
  defaultWorkspace: string;
  cubeSandboxTemplateId: string;
  llmProxyContainerHost: string;
  llmProxyAllowAllPaths: boolean;
  allowSelfRegistration: boolean;
  workspaceShellEnabled: boolean;
  allowUserLogs: boolean;
  previewBaseDomain: string;
  previewPathFallbackEnabled: boolean;
  previewSharingEnabled: boolean;
  sessionTtl: string;
  rememberSessionTtl: string;
  oidcIssuer: string;
  oidcJwksUrl: string;
  oidcAudience: string;
  upstreamLlmBaseUrl: string;
  hasMasterDeepSeekApiKey: boolean;
  masterDeepSeekApiKeyPreview?: string;
}

export interface AdminConfigResponse {
  filePath: string;
  fileExists: boolean;
  updatedAt?: string;
  runningInstances: number;
  static: StaticConfigView;
  dynamic: DynamicConfigView;
  defaults: DynamicConfigView;
  overriddenFields: Partial<Record<DynamicFieldKey, boolean>>;
  requiresInstanceRefresh?: boolean;
  affectedContainerFields?: DynamicFieldKey[];
}

export type FieldKind =
  | 'duration'
  | 'cpu'
  | 'bytes'
  | 'percent'
  | 'tokens'
  | 'count'
  | 'bool'
  | 'select'
  | 'secret'
  | 'url_optional'
  | 'url_required'
  | 'text_required'
  | 'text_optional'
  | 'hostname';

export interface ConfigFieldDef {
  key: DynamicFieldKey;
  group: ConfigGroupId;
  essential?: boolean;
  type: FieldKind;
  label: string;
  env: string;
  effect: EffectTiming;
  desc: string;
  minSeconds?: number;
  minBytes?: number;
  defaultUnit?: ByteUnit;
  placeholder?: string;
  options?: ReadonlyArray<{ value: string; label: string }>;
}

export interface LLMModelSpec {
  id: string;
  name?: string;
  contextWindow?: number;
  maxTokens?: number;
  input?: string[];
  reasoningEfforts?: Partial<Record<ReasoningLevel, string>>;
}

export interface ProviderView {
  providerId: string;
  displayName: string;
  protocol: string;
  baseUrl: string;
  hasApiKey: boolean;
  apiKeyPreview?: string;
  models: LLMModelSpec[];
  enabled: boolean;
  isDefault: boolean;
  defaultModelId?: string;
  updatedAt: string;
}

export type LLMImportMode = 'merge' | 'replace';

export interface ImportValidationError {
  index: number;
  providerId?: string;
  message: string;
}

export interface LLMImportSummary {
  created: string[];
  updated: string[];
  deleted: string[];
  warnings: string[];
  runningInstances: number;
}

export interface LLMImportResponse {
  mode: LLMImportMode;
  dryRun: boolean;
  summary: LLMImportSummary;
  providers?: ProviderView[];
}

export interface LLMImportErrorResponse {
  error?: string;
  errors?: ImportValidationError[];
}

export interface ReasoningRow {
  level: ReasoningLevel;
  value: string;
}

export interface DraftModel {
  id: string;
  name: string;
  contextWindow: number | string;
  maxTokens: number | string;
  input: string[];
  reasoningEnabled: boolean;
  reasoningRows: ReasoningRow[];
}

export interface RefreshSummary {
  totalRunning: number;
  restarted: string[];
  skippedActive: string[];
  failed: string[];
}

export interface GuestActivity {
  runningAgents: number;
  queuedAgents: number;
  activeJobs: number;
  runningTerminals: number;
}

export interface AdminInstanceView {
  tenantId: string;
  agentType?: AgentType;
  state: InstanceState;
  driver: string;
  nodeId: string;
  runtimeId?: string;
  endpoint?: string;
  volumePath: string;
  diskQuotaBytes: number;
  llmTokenQuota: number;
  llmTokensUsed: number;
  startedAt?: string;
  lastTrafficAt: string;
  minAwakeUntil?: string;
  nextScheduledAt?: string;
  createdAt: string;
  updatedAt: string;
  activeTasks: boolean;
  activity?: GuestActivity;
  probeOk?: boolean;
  quiesced?: boolean;
  keepAlive?: boolean;
  webhookEnabled?: boolean;
  lastWebhookAt?: string;
  collaboratorCount?: number;
  lastError?: string;
}

export interface InstancesListResponse {
  instances: AdminInstanceView[];
  total: number;
  running: number;
  stopped: number;
  transitioning: number;
  activeTasksCount: number;
  totalTokensUsed: number;
  driver: string;
  nodeId: string;
  publicBaseUrl: string;
  defaultLlmTokenQuota: number;
  defaultDiskQuotaBytes: number;
  piAvailable?: boolean;
  superAgentAvailable?: boolean;
  keepAliveSuperAgents?: number;
}

export interface DiskUsageView {
  tenantId: string;
  volumePath: string;
  usedBytes: number;
  fileCount: number;
  quotaBytes: number;
  exists: boolean;
  computedAt: string;
}

export interface InstanceLogsView {
  tenantId: string;
  driver: string;
  state: InstanceState;
  supported: boolean;
  tail: number;
  logs: string;
  message?: string;
}

export interface ConfirmOptions {
  title?: string;
  message?: string;
  confirmText?: string;
  danger?: boolean;
  extraCheckboxLabel?: string;
  extraChecked?: boolean;
}

export interface ConfirmResult {
  confirmed: boolean;
  extraChecked: boolean;
}

export type UserStatus = 'active' | 'disabled';
export type UserFilter = 'all' | 'active' | 'disabled';

export interface AdminUserView {
  username: string;
  displayName: string;
  email: string;
  status: UserStatus;
  mustChangePassword: boolean;
  activeSessionCount: number;
  hasTenant: boolean;
  tenantState: InstanceState;
  llmTokenQuota: number;
  llmTokensUsed: number;
  diskQuotaBytes: number;
  lastLoginAt?: string;
  createdAt: string;
  updatedAt: string;
}

export interface UnboundTenantView {
  tenantId: string;
  state: InstanceState;
  llmTokensUsed: number;
  createdAt: string;
}

export interface AdminUsersListResponse {
  users: AdminUserView[];
  unboundTenants: UnboundTenantView[];
  total: number;
  active: number;
  disabled: number;
  totalSessions: number;
  selfRegistrationOn: boolean;
}
