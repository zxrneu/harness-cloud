/**
 * Cloud guest authentication provider and orchestrator status probe for dsh-cloud instances.
 * Reads a per-boot gateway secret once, unlinks its transport file, authenticates proxied owner
 * requests on ConnectionAuthentication, and serves a secret-authenticated activity snapshot.
 * @module @deepseek-ai/dsh-cloud-guest
 */
import { timingSafeEqual } from 'node:crypto';
import { readFileSync, unlinkSync } from 'node:fs';
import { inspectCloudGuestStatus } from './activity.js';
/** Stable Cordis plugin name. */
export const name = 'cloud-guest';
/** Required Host services: Connection owns Peer creation and verifiers; WebServer hosts the status probe. */
export const inject = ['connection', 'connection.authentication', 'webServer'];
/** Default HTTP header carrying the per-boot gateway secret between dsh-cloud and the guest Host. */
const DEFAULT_SECRET_HEADER = 'x-dsh-cloud-gateway-secret';
/** Default exact pathname serving the orchestrator readiness, activity, and schedule snapshot. */
const DEFAULT_STATUS_PATH = '/_dsh_cloud/status';
/** Minimum accepted secret byte length so weak or empty credentials fail at plugin load. */
const MIN_SECRET_BYTES = 32;
/** Resolve and validate plugin configuration with explicit defaults. */
function resolveConfig(config) {
    if (typeof config.secretFile !== 'string' || config.secretFile.trim().length === 0) {
        throw new Error('cloud-guest: config.secretFile must be a non-empty string');
    }
    const secretHeader = (config.secretHeader ?? DEFAULT_SECRET_HEADER).trim().toLowerCase();
    if (secretHeader.length === 0) {
        throw new Error('cloud-guest: config.secretHeader must be non-empty');
    }
    const statusPath = config.statusPath ?? DEFAULT_STATUS_PATH;
    if (!/^\/[^\s?#]*$/u.test(statusPath)) {
        throw new Error(`cloud-guest: invalid statusPath "${statusPath}"`);
    }
    return {
        secretFile: config.secretFile,
        unlinkSecretFile: config.unlinkSecretFile ?? true,
        secretHeader,
        statusPath,
    };
}
/** Read and optionally unlink the one-time gateway secret file into a fixed ASCII buffer. */
function loadGatewaySecret(secretFile, unlinkSecretFile) {
    const raw = readFileSync(secretFile, 'utf8').trim();
    if (unlinkSecretFile) {
        try {
            unlinkSync(secretFile);
        }
        catch (error) {
            const code = error.code;
            if (code !== 'ENOENT')
                throw error;
        }
    }
    if (raw.length < MIN_SECRET_BYTES || !/^[A-Za-z0-9_-]+$/u.test(raw)) {
        throw new Error(`cloud-guest: gateway secret must be at least ${MIN_SECRET_BYTES} base64url characters`);
    }
    return Buffer.from(raw, 'ascii');
}
/** Extract a single non-duplicated header value from Fetch Headers or Node IncomingHttpHeaders. */
function readSingleHeader(headers, headerName) {
    if (headers instanceof Headers) {
        const value = headers.get(headerName);
        if (value === null || value.includes(','))
            return undefined;
        return value.trim();
    }
    const value = headers[headerName];
    if (typeof value !== 'string' || value.includes(','))
        return undefined;
    return value.trim();
}
/** Constant-time verification of the gateway secret header value. */
function matchesSecret(actualValue, expected) {
    if (actualValue === undefined || actualValue.length !== expected.length)
        return false;
    const actual = Buffer.from(actualValue, 'ascii');
    return actual.length === expected.length && timingSafeEqual(actual, expected);
}
/**
 * Mount the cloud gateway authentication provider and the orchestrator status probe on the Host.
 * @param ctx - Plugin scope owning the owner Peer, authentication provider, and status route.
 * @param config - Validated secret file path, header name, and status route pathname.
 */
export function apply(ctx, config) {
    const resolved = resolveConfig(config);
    const headerName = resolved.secretHeader;
    const expectedSecret = loadGatewaySecret(resolved.secretFile, resolved.unlinkSecretFile);
    const peer = ctx.connection.createPeer({ principal: { kind: 'owner' } });
    ctx.connection.authentication.register({
        authenticate(request) {
            const candidate = readSingleHeader(request.headers, headerName);
            return matchesSecret(candidate, expectedSecret) ? peer : undefined;
        },
    });
    ctx.webServer.register({
        kind: 'exact',
        path: resolved.statusPath,
        auth: 'anonymous',
        handler: async (req, res) => {
            if (req.method !== 'GET' && req.method !== 'HEAD') {
                res.writeHead(405, { allow: 'GET, HEAD', 'cache-control': 'no-store' });
                res.end();
                return;
            }
            const candidate = readSingleHeader(req.headers, headerName);
            if (!matchesSecret(candidate, expectedSecret)) {
                res.writeHead(401, { 'cache-control': 'no-store' });
                res.end();
                return;
            }
            let snapshot;
            try {
                snapshot = await inspectCloudGuestStatus(ctx);
            }
            catch (error) {
                const body = JSON.stringify({ error: 'status probe unavailable', detail: error instanceof Error ? error.message : String(error) });
                res.writeHead(503, {
                    'content-type': 'application/json; charset=utf-8',
                    'content-length': String(Buffer.byteLength(body)),
                    'cache-control': 'no-store',
                });
                if (req.method !== 'HEAD')
                    res.end(body);
                else
                    res.end();
                return;
            }
            const body = JSON.stringify(snapshot);
            res.writeHead(200, {
                'content-type': 'application/json; charset=utf-8',
                'content-length': String(Buffer.byteLength(body)),
                'cache-control': 'no-store',
            });
            if (req.method === 'HEAD') {
                res.end();
                return;
            }
            res.end(body);
        },
    });
}
//# sourceMappingURL=index.js.map