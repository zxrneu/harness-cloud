/**
 * Cloud guest authentication provider and orchestrator status probe for dsh-cloud instances.
 * Reads a per-boot gateway secret once, unlinks its transport file, authenticates proxied owner
 * requests on ConnectionAuthentication, and serves a secret-authenticated activity snapshot.
 * @module @deepseek-ai/dsh-cloud-guest
 */
import type { Context } from '@deepseek-ai/cordis';
export type { CloudGuestActivityBreakdown, CloudGuestStatusSnapshot } from './activity.ts';
/** Stable Cordis plugin name. */
export declare const name = "cloud-guest";
/** Required Host services: Connection owns Peer creation and verifiers; WebServer hosts the status probe. */
export declare const inject: readonly ['connection', 'connection:authentication', 'webServer'];
/** Validated configuration for the cloud guest integration plugin. */
export interface Config {
    /** Absolute path of the ephemeral file carrying the per-boot gateway secret. */
    readonly secretFile: string;
    /** Remove {@link secretFile} immediately after reading it into memory; defaults to true. */
    readonly unlinkSecretFile?: boolean;
    /** Lowercase HTTP header name verified against the gateway secret. */
    readonly secretHeader?: string;
    /** Exact HTTP pathname for the orchestrator status probe. */
    readonly statusPath?: string;
}
/**
 * Mount the cloud gateway authentication provider and the orchestrator status probe on the Host.
 * @param ctx - Plugin scope owning the owner Peer, authentication provider, and status route.
 * @param config - Validated secret file path, header name, and status route pathname.
 */
export declare function apply(ctx: Context, config: Config): void;
//# sourceMappingURL=index.d.ts.map