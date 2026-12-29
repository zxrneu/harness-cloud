export declare const PROTOCOL_VERSION: '1';
export declare const WS_SUBPROTOCOL: 'dsh-browser-bridge.v1';
export declare const WS_AUTH_SUBPROTOCOL_PREFIX: 'dsh-bridge-auth.';
export declare const TOKEN_PREFIX: 'dshbb_v1_';
export declare const PAIR_CODE_PREFIX: 'dsh-bridge-pair:';

export declare const DEFAULT_WS_PATH: '/_browser_bridge/ws';
export declare const DEFAULT_TRANSFER_PREFIX: '/_browser_bridge/transfer/';
export declare const TRANSFER_TOKEN_HEADER: 'x-dsh-bridge-token';
export declare const TRANSFER_TICKET_HEADER: 'x-dsh-bridge-ticket';

export declare const MANAGED_TAB_GROUP_TITLE: 'DSH';
export declare const MANAGED_TAB_GROUP_COLOR: 'blue';

export declare const WSS_INLINE_MAX_BYTES: number;
export declare const WSS_CHUNK_BYTES: number;
export declare const DEFAULT_MAX_FILE_BYTES: number;
export declare const HARD_MAX_FILE_BYTES: number;
export declare const TICKET_TTL_MS: number;

export type BridgeErrorCodeValue =
  | 'UNAUTHORIZED'
  | 'FORBIDDEN'
  | 'TAB_NOT_AUTHORIZED'
  | 'TAB_NOT_FOUND'
  | 'CAPABILITY_DISABLED'
  | 'APPROVAL_DENIED'
  | 'APPROVAL_UNAVAILABLE'
  | 'EXTENSION_DISCONNECTED'
  | 'CDP_ERROR'
  | 'FILE_TOO_LARGE'
  | 'FILE_INTEGRITY_MISMATCH'
  | 'PATH_OUTSIDE_WORKSPACE'
  | 'TICKET_INVALID'
  | 'TIMEOUT'
  | 'INVALID_PARAMS'
  | 'INTERNAL_ERROR';

export declare const BridgeErrorCode: Readonly<Record<BridgeErrorCodeValue, BridgeErrorCodeValue>>;

export interface ExtensionCapabilities {
  readonly allowNavigation: boolean;
  readonly allowInteraction: boolean;
  readonly allowDebugRead: boolean;
  readonly allowEval: boolean;
  readonly allowCookies: boolean;
  readonly allowFileTransfer: boolean;
  readonly blockedOriginPatterns: readonly string[];
}

export interface ManagedTabInfo {
  readonly tabId: number;
  readonly windowId?: number;
  readonly title: string;
  readonly url: string;
  readonly active: boolean;
  readonly attached: boolean;
  readonly groupId?: number;
}

export interface PairingPayload {
  readonly v?: string;
  readonly wsUrl: string;
  readonly token: string;
  readonly label?: string;
}

export declare const DEFAULT_EXTENSION_CAPABILITIES: ExtensionCapabilities;

export declare function normalizeCapabilities(raw: unknown): ExtensionCapabilities;
export declare function isValidBridgeTokenFormat(token: unknown): token is string;
export declare function isValidTicketId(value: unknown): value is string;
export declare function parseBridgeSubprotocols(headerValue: string | string[] | undefined): {
  hasVersionProtocol: boolean;
  token: string | null;
  duplicateAuth: boolean;
};
export declare function isAllowedBridgeOrigin(
  originHeader: string | undefined,
  expectedHost: string | undefined,
  opts?: { allowMissingOrigin?: boolean },
): boolean;
export declare function isOriginBlocked(url: URL, blockedPatterns: readonly string[]): boolean;
export declare function isAllowedTabUrl(
  rawUrl: string | undefined,
  blockedPatterns?: readonly string[],
): { allowed: true; url: URL } | { allowed: false; reason: string };
export declare function isCdpMethodEval(method: string): boolean;
export declare function isCdpMethodCookie(method: string): boolean;
export declare function isCdpMethodAlwaysBlocked(method: string): boolean;
export declare function checkCdpMethodAllowed(
  method: string,
  capabilities: ExtensionCapabilities,
  opts?: { params?: Record<string, unknown> },
): { allowed: true } | { allowed: false; code: BridgeErrorCodeValue; reason: string };
export declare function sanitizeDownloadFilename(rawName: string | undefined): string;
export declare function encodePairingCode(payload: PairingPayload): string;
export declare function decodePairingCode(raw: string): Required<Pick<PairingPayload, 'v' | 'wsUrl' | 'token'>> & {
  label?: string;
};
export declare function createRpcRequest(id: string, method: string, params?: unknown): Record<string, unknown>;
export declare function createRpcResult(id: string, result: unknown): Record<string, unknown>;
export declare function createRpcError(id: string, code: string, message: string, data?: unknown): Record<string, unknown>;
export declare function createRpcNotification(method: string, params?: unknown): Record<string, unknown>;
export declare function parseRpcFrame(text: string):
  | { kind: 'request'; id: string; method: string; params: unknown }
  | { kind: 'notification'; method: string; params: unknown }
  | { kind: 'result'; id: string; result: unknown }
  | { kind: 'error'; id: string; error: { code: string; message: string; data?: unknown } }
  | null;
export declare function deriveTransferBaseUrl(wsUrl: string, wsPathSuffix?: string, transferSuffix?: string): string;
