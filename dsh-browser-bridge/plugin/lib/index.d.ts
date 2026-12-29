export * from './protocol.js';

export declare const name: 'browser-bridge';
export declare const inject: readonly ['webServer'];

export interface BrowserBridgeConfig {
  readonly mode?: 'native' | 'cdp-relay';
  readonly cdpProvider?: 'playwright-mcp' | 'chrome-devtools-mcp' | 'external';
  readonly wsPath?: string;
  readonly transferPathPrefix?: string;
  readonly stateDir?: string;
  readonly workspaceRoot?: string;
  readonly staticToken?: string;
  readonly approvalPolicy?: 'ask' | 'strict' | 'off';
  readonly maxFileBytes?: number;
  readonly toolTimeoutMs?: number;
  readonly allowMissingOrigin?: boolean;
}

export declare function createBrowserBridgeController(ctx: any, config?: BrowserBridgeConfig): {
  bridge: any;
  guard: any;
  tokenStore: any;
  fileTransfer: any;
  getFullStatus(): Record<string, unknown>;
  getPairingBundle(requestHostOverride?: string): {
    wsUrl: string;
    token: string;
    pairCode: string;
    tokenMeta: Record<string, unknown>;
  };
  activateMode(nextMode: 'native' | 'cdp-relay', nextProvider?: string): Promise<Record<string, unknown>>;
  getNativeTools(): readonly any[];
  getCdpRelay(): any;
  mount(): Promise<Record<string, unknown>>;
  dispose(): Promise<void>;
};

export declare function apply(ctx: any, config?: BrowserBridgeConfig): ReturnType<typeof createBrowserBridgeController>;
