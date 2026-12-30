/**
 * Multi-Principal collaborator Peer registry and DSH-native RemoteAccessPolicy for dsh-cloud.
 * Mirrors the security boundaries of @deepseek-ai/dsh-experimental-liveshare directly inside
 * the cloud guest without requiring an external Relay server.
 * @module @deepseek-ai/dsh-cloud-guest/collaborator-access
 */

export const CLOUD_COLLABORATOR_PRINCIPAL_KIND = 'cloud-collaborator';
export const DEFAULT_ACTOR_HEADER = 'x-dsh-cloud-actor';
export const DEFAULT_ROLE_HEADER = 'x-dsh-cloud-role';
export const DEFAULT_PEER_REVOKE_PATH = '/_dsh_cloud/peers/revoke';

/** Core namespaces that must never be exposed via dynamic plugin-method discovery. */
export const EXCLUDED_CORE_NAMESPACES = new Set([
    'session', 'workspace', 'workspaceFiles', 'terminal', 'settings', 'credentials', 'account',
    'job', 'goals', 'schedule', 'subagents', 'userQuestions', 'messageFeedback', 'llm',
    'pluginManager', 'pluginMarket', 'pluginRegistryProbe', 'directoryPicker', 'fileUploads',
    'skills', 'toolResults', 'remoteAccess', 'sessionFeedback', 'sessionReferenceResolver',
    'agentPresets', 'liveshareShares', 'models', 'commands', 'desktopFiles', 'openInApp',
]);

export const CORE_GLOBAL_READ_ACTIONS = [
    'models/catalog',
    'llm/listProviders',
    'llm/listConfigurableProviders',
    'pluginEvents/follow',
    'productAnalytics/enabled',
    'productAnalytics/report',
    'productAnalytics/watchPolicy',
    'session/list',
    'session/control',
    'workspace/follow',
    'commands/list',
];

export const CORE_SESSION_READ_ACTIONS = [
    'session/follow',
    'session/control',
    'session/list',
    'session/events',
    'session/observeEvent',
    'session/observeProjections',
    'session/observeState',
    'session/projections',
    'session/state',
    'session/wait',
    'job/list',
    'job/follow',
    'goals/get',
    'skills/list',
    'commands/list',
    'agentPresets/label',
    'toolResults/watch',
];

export const CORE_SESSION_WRITE_ACTIONS = [
    'userQuestions/answer',
    'userQuestions/attachWait',
    'goals/create',
    'goals/edit',
    'goals/pause',
    'goals/resume',
    'goals/complete',
    'goals/clear',
];

export const CORE_WORKSPACE_READ_ACTIONS = [
    'workspace/follow',
];

const READ_METHOD_PREFIX_RE = /^(get|list|watch|follow|status|read|inspect|summary|snapshot|health|describe|count|check|query|search|observe)/i;
const MAX_COLLABORATOR_PEERS = 128;

export function isValidCollaboratorRole(raw) {
    return raw === 'collaborator-view' || raw === 'collaborator-write';
}

export function isValidActorName(raw) {
    return typeof raw === 'string' && /^[a-z0-9][a-z0-9_-]{0,62}$/i.test(raw);
}

/**
 * Inspect the Host's Typert registry (when present) to enumerate Remote endpoints owned by
 * Super-agent plugin namespaces (never core/dangerous namespaces).
 */
export function discoverSuperAgentPluginActions(ctx, role) {
    const typert = typeof ctx?.get === 'function' ? ctx.get('typert') : ctx?.typert;
    if (!typert)
        return [];
    const actions = [];
    const collectNamespace = (ns, methodsObj) => {
        if (!ns || EXCLUDED_CORE_NAMESPACES.has(ns))
            return;
        if (!/superagent/i.test(ns))
            return;
        if (!methodsObj)
            return;
        const methodNames = typeof methodsObj[Symbol.iterator] === 'function'
            ? Array.from(methodsObj)
            : Object.keys(methodsObj);
        for (const method of methodNames) {
            if (typeof method !== 'string' || !method)
                continue;
            if (role === 'collaborator-view' && !READ_METHOD_PREFIX_RE.test(method)) {
                continue;
            }
            actions.push(`${ns}/${method}`);
        }
    };
    try {
        if (typeof typert.listRemotes === 'function') {
            for (const entry of typert.listRemotes()) {
                const ns = entry?.namespace ?? entry?.name ?? '';
                collectNamespace(ns, entry?.methods);
            }
        }
        else if (typert.remotes instanceof Map) {
            for (const [ns, entry] of typert.remotes.entries()) {
                collectNamespace(ns, entry?.methods);
            }
        }
    }
    catch {
        return [];
    }
    return actions;
}

/**
 * Create a default-deny RemoteAccessPolicy for cloud collaborators.
 * Never grants terminal/*, workspaceFiles/*, pluginManager/*, settings/*, credentials/*, account/*, or job/kill.
 */
export function createCollaboratorAccessPolicy(ctx) {
    const listSessionIds = () => {
        const ids = new Set();
        try {
            const sessions = ctx?.get?.('sessions');
            if (sessions?.list) {
                for (const s of sessions.list()) {
                    if (typeof s?.id === 'string' && s.id)
                        ids.add(s.id);
                }
            }
            const agents = ctx?.get?.('agents');
            if (agents?.list) {
                for (const a of agents.list()) {
                    if (typeof a?.id === 'string' && a.id)
                        ids.add(a.id);
                }
            }
        }
        catch {
            // Ignore transient lookup errors.
        }
        return Array.from(ids);
    };
    const listWorkspaceIds = () => {
        const ids = new Set();
        try {
            const workspaces = ctx?.get?.('workspaces');
            if (workspaces?.list) {
                for (const w of workspaces.list()) {
                    if (typeof w?.id === 'string' && w.id)
                        ids.add(w.id);
                }
            }
        }
        catch {
            // Ignore transient lookup errors.
        }
        return Array.from(ids);
    };
    return {
        bindings(principal) {
            if (!principal || principal.kind !== CLOUD_COLLABORATOR_PRINCIPAL_KIND)
                return [];
            if (!isValidCollaboratorRole(principal.role) || !isValidActorName(principal.actor))
                return [];
            const pluginActions = discoverSuperAgentPluginActions(ctx, principal.role);
            const globalActions = [...CORE_GLOBAL_READ_ACTIONS, ...pluginActions];
            const sessionActions = principal.role === 'collaborator-write'
                ? [...CORE_SESSION_READ_ACTIONS, ...CORE_SESSION_WRITE_ACTIONS, ...pluginActions]
                : [...CORE_SESSION_READ_ACTIONS, ...pluginActions];
            const bindings = [
                {
                    role: {
                        name: `${principal.role}:global`,
                        resource: 'global',
                        actions: globalActions,
                    },
                    resource: { kind: 'global' },
                },
            ];
            for (const sessionId of listSessionIds()) {
                bindings.push({
                    role: {
                        name: `${principal.role}:session`,
                        resource: 'session',
                        actions: sessionActions,
                    },
                    resource: { kind: 'session', id: sessionId },
                });
            }
            for (const workspaceId of listWorkspaceIds()) {
                bindings.push({
                    role: {
                        name: `${principal.role}:workspace`,
                        resource: 'workspace',
                        actions: CORE_WORKSPACE_READ_ACTIONS,
                    },
                    resource: { kind: 'workspace', id: workspaceId },
                });
            }
            return bindings;
        },
        explain(request) {
            const action = request?.action ?? '';
            if (action.startsWith('terminal/') ||
                action.startsWith('workspaceFiles/') ||
                action.startsWith('pluginManager/') ||
                action.startsWith('settings/') ||
                action.startsWith('credentials/') ||
                action.startsWith('account/') ||
                action === 'job/kill') {
                return { kind: 'deny', reason: 'cloud-collaborator-owner-only' };
            }
            return { kind: 'deny', reason: 'cloud-collaborator-not-permitted' };
        },
    };
}

/**
 * Bounded per-(actor, role) PeerScope pool with immediate revocation and remoteAccess invalidation.
 */
export class CollaboratorPeerRegistry {
    constructor(connection, getRemoteAccess) {
        this.peers = new Map();
        this.connection = connection;
        this.getRemoteAccess = getRemoteAccess;
    }
    resolvePeer(actor, role) {
        const key = `${actor}\0${role}`;
        const existing = this.peers.get(key);
        if (existing) {
            existing.lastUsedAt = Date.now();
            return existing.peer;
        }
        if (this.peers.size >= MAX_COLLABORATOR_PEERS) {
            let oldestKey;
            let oldestTime = Infinity;
            for (const [k, entry] of this.peers.entries()) {
                if (entry.lastUsedAt < oldestTime) {
                    oldestTime = entry.lastUsedAt;
                    oldestKey = k;
                }
            }
            if (oldestKey !== undefined) {
                const evicted = this.peers.get(oldestKey);
                this.peers.delete(oldestKey);
                try {
                    evicted?.peer.dispose?.();
                }
                catch {
                    // Ignore disposal failure during eviction.
                }
            }
        }
        const principal = Object.freeze({
            kind: CLOUD_COLLABORATOR_PRINCIPAL_KIND,
            actor,
            role,
        });
        const peer = this.connection.createPeer({ principal });
        this.peers.set(key, { actor, role, peer, lastUsedAt: Date.now() });
        return peer;
    }
    revokeActor(actor) {
        let removed = 0;
        for (const [key, entry] of Array.from(this.peers.entries())) {
            if (entry.actor !== actor)
                continue;
            this.peers.delete(key);
            removed += 1;
            try {
                entry.peer.dispose?.();
            }
            catch {
                // Ignore disposal error.
            }
            try {
                this.getRemoteAccess()?.invalidate?.(entry.peer.principal);
            }
            catch {
                // Ignore invalidation error.
            }
        }
        if (removed === 0) {
            try {
                this.getRemoteAccess()?.invalidate?.();
            }
            catch {
                // Ignore invalidation error.
            }
        }
        return removed;
    }
    disposeAll() {
        for (const entry of this.peers.values()) {
            try {
                entry.peer.dispose?.();
            }
            catch {
                // Ignore disposal error.
            }
        }
        this.peers.clear();
    }
}
