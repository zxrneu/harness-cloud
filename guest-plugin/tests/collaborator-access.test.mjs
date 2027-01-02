import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { Readable } from 'node:stream';
import { apply } from '../lib/index.js';
import {
    CLOUD_COLLABORATOR_PRINCIPAL_KIND,
    DEFAULT_ACTOR_HEADER,
    DEFAULT_PEER_REVOKE_PATH,
    DEFAULT_ROLE_HEADER,
} from '../lib/collaborator-access.js';

function createMockHost() {
    const verifiers = [];
    const routes = new Map();
    const policies = new Map();
    const listeners = new Map();
    const invalidations = [];
    const peers = [];

    const ctx = {
        on(event, fn) {
            listeners.set(event, fn);
        },
        connection: {
            createPeer({ principal }) {
                const peer = {
                    principal,
                    disposed: false,
                    dispose() { this.disposed = true; },
                };
                peers.push(peer);
                return peer;
            },
            authentication: {
                register(v) { verifiers.push(v); },
            },
        },
        webServer: {
            register(route) { routes.set(route.path, route); },
        },
        remoteAccess: {
            registerPolicy(kind, policy) { policies.set(kind, policy); },
            invalidate(principal) { invalidations.push(principal ?? null); },
        },
        get(name) {
            if (name === 'remoteAccess') return ctx.remoteAccess;
            if (name === 'sessions') return { list: () => [{ id: 'sess-1' }] };
            if (name === 'workspaces') return { list: () => [{ id: 'ws-1' }] };
            if (name === 'typert') {
                return {
                    listRemotes: () => [
                        { namespace: 'superagent', methods: ['getState', 'listTickets', 'approveTicket', 'cancelTicket'] },
                        { namespace: 'terminal', methods: ['create', 'write'] },
                        { namespace: 'pluginManager', methods: ['install'] },
                    ],
                };
            }
            return undefined;
        },
    };
    return { ctx, verifiers, routes, policies, listeners, invalidations, peers };
}

test('cloud-guest authenticates owner vs collaborator roles, enforces default-deny remoteAccess policy, and revokes peers', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'cloud-guest-test-'));
    try {
        const secret = 'abcdefghijklmnopqrstuvwxyz0123456789ABCD';
        const secretFile = join(dir, 'gateway-secret');
        writeFileSync(secretFile, secret + '\n', { mode: 0o600 });

        const host = createMockHost();
        apply(host.ctx, { secretFile, unlinkSecretFile: true });

        assert.equal(host.verifiers.length, 1);
        const auth = host.verifiers[0];

        // Wrong secret rejected.
        assert.equal(auth.authenticate({ headers: { 'x-dsh-cloud-gateway-secret': 'wrong' } }), undefined);

        // Default / owner role returns owner peer.
        const ownerPeer = auth.authenticate({ headers: { 'x-dsh-cloud-gateway-secret': secret } });
        assert.equal(ownerPeer?.principal?.kind, 'owner');

        // Unknown role fails closed.
        const badRole = auth.authenticate({
            headers: {
                'x-dsh-cloud-gateway-secret': secret,
                [DEFAULT_ROLE_HEADER]: 'admin-root',
                [DEFAULT_ACTOR_HEADER]: 'alice',
            },
        });
        assert.equal(badRole, undefined);

        // Valid collaborator-view and collaborator-write get dedicated non-owner peers.
        const viewPeer = auth.authenticate({
            headers: {
                'x-dsh-cloud-gateway-secret': secret,
                [DEFAULT_ROLE_HEADER]: 'collaborator-view',
                [DEFAULT_ACTOR_HEADER]: 'alice',
            },
        });
        assert.equal(viewPeer?.principal?.kind, CLOUD_COLLABORATOR_PRINCIPAL_KIND);
        assert.equal(viewPeer?.principal?.actor, 'alice');
        assert.equal(viewPeer?.principal?.role, 'collaborator-view');

        const writePeer = auth.authenticate({
            headers: {
                'x-dsh-cloud-gateway-secret': secret,
                [DEFAULT_ROLE_HEADER]: 'collaborator-write',
                [DEFAULT_ACTOR_HEADER]: 'bob',
            },
        });
        assert.equal(writePeer?.principal?.role, 'collaborator-write');

        // Verify remoteAccess policy rules.
        const policy = host.policies.get(CLOUD_COLLABORATOR_PRINCIPAL_KIND);
        assert.ok(policy, 'cloud-collaborator remoteAccess policy should be registered');

        const viewBindings = policy.bindings(viewPeer.principal);
        const viewActions = new Set(viewBindings.flatMap((b) => b.role.actions));
        assert.ok(viewActions.has('superagent/getState'));
        assert.ok(viewActions.has('superagent/listTickets'));
        assert.ok(!viewActions.has('superagent/approveTicket'), 'view role must not allow mutating superagent actions');
        assert.ok(!viewActions.has('terminal/create'), 'terminal/* must never be granted');
        assert.ok(!viewActions.has('pluginManager/install'), 'pluginManager/* must never be granted');
        assert.ok(!viewActions.has('job/kill'), 'job/kill must never be granted');

        const writeBindings = policy.bindings(writePeer.principal);
        const writeActions = new Set(writeBindings.flatMap((b) => b.role.actions));
        assert.ok(writeActions.has('superagent/approveTicket'), 'write role allows superagent approval');
        assert.ok(writeActions.has('userQuestions/answer'), 'write role allows answering questions');
        assert.ok(!writeActions.has('terminal/create'), 'write role must still never grant terminal/*');
        assert.ok(!writeActions.has('pluginManager/install'), 'write role must still never grant pluginManager/*');

        // Verify POST /_dsh_cloud/peers/revoke disposes alice's peer and invalidates remoteAccess.
        const revokeRoute = host.routes.get(DEFAULT_PEER_REVOKE_PATH);
        assert.ok(revokeRoute);
        const req = Readable.from([Buffer.from(JSON.stringify({ actor: 'alice' }))]);
        req.method = 'POST';
        req.headers = { 'x-dsh-cloud-gateway-secret': secret };
        let statusCode = 0;
        let responseBody = '';
        const res = {
            writeHead(code) { statusCode = code; },
            end(chunk) { if (chunk) responseBody += String(chunk); },
        };
        await revokeRoute.handler(req, res);
        assert.equal(statusCode, 200);
        assert.equal(JSON.parse(responseBody).revoked, 1);
        assert.equal(viewPeer.disposed, true);
        assert.equal(writePeer.disposed, false);
        assert.ok(host.invalidations.length >= 1);

        // Verify webserver/authorize authorizes /orchestrator/api/* with a live peer
        // (required by DSH webServer.authorize for auth='required' routes; omitting peer causes 503).
        assert.equal(host.listeners.has('webserver/authorize'), true);
        const authz = host.listeners.get('webserver/authorize');
        const ownerAuthz = authz({
            url: new URL('http://127.0.0.1:3080/orchestrator/api/state'),
            headers: { 'x-dsh-cloud-gateway-secret': secret },
        });
        assert.equal(ownerAuthz.kind, 'allow');
        assert.equal(ownerAuthz.peer, ownerPeer);

        const collabAuthz = authz({
            url: new URL('http://127.0.0.1:3080/orchestrator/api/state'),
            headers: {
                'x-dsh-cloud-gateway-secret': secret,
                [DEFAULT_ROLE_HEADER]: 'collaborator-write',
                [DEFAULT_ACTOR_HEADER]: 'bob',
            },
        });
        assert.equal(collabAuthz.kind, 'allow');
        assert.equal(collabAuthz.peer, writePeer);

        assert.deepEqual(
            authz({
                url: new URL('http://127.0.0.1:3080/orchestrator/api/state'),
                headers: {
                    'x-dsh-cloud-gateway-secret': secret,
                    [DEFAULT_ROLE_HEADER]: 'admin-root',
                    [DEFAULT_ACTOR_HEADER]: 'alice',
                },
            }),
            { kind: 'deny', status: 401 },
        );
        assert.deepEqual(
            authz({ url: new URL('http://127.0.0.1:3080/orchestrator/api/state'), headers: {} }),
            { kind: 'deny', status: 401 },
        );
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
});
