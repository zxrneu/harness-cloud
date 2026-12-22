import crypto from 'node:crypto';
import http from 'node:http';
import { afterEach, describe, expect, it } from 'vitest';
import {
  ADMIN_COOKIE_NAME,
  Authenticator,
  SESSION_COOKIE_NAME,
  isCrossSiteRequest,
  validateTenantId,
} from '../src/auth/auth.js';

const servers: http.Server[] = [];

afterEach(async () => {
  while (servers.length > 0) {
    const s = servers.pop()!;
    await new Promise<void>((r) => s.close(() => r()));
  }
});

describe('Authenticator', () => {
  it('validates tenant IDs strictly', () => {
    expect(() => validateTenantId('alice-01_dev')).not.toThrow();
    expect(() => validateTenantId('')).toThrow();
    expect(() => validateTenantId('../root')).toThrow();
    expect(() => validateTenantId('Alice')).toThrow();
  });

  it('issues and verifies HS256 tenant sessions and isolates admin tokens', async () => {
    const auth = new Authenticator({
      signingSecret: 'super-secret-signing-key-at-least-32-bytes',
      adminUsername: 'admin',
      adminPassword: 'strong-password',
      adminToken: 'static-bearer-token',
      allowDevLogin: true,
    });

    const { token: userTok } = auth.issueSessionToken('alice', 'alice');
    const principal = await auth.verifyToken(userTok);
    expect(principal.tenantId).toBe('alice');

    // Admin token cannot be used as tenant session token
    const { token: adminTok } = auth.issueAdminToken('admin');
    await expect(auth.verifyToken(adminTok)).rejects.toThrow(/invalid session token scope/);

    // Tenant token cannot pass AuthenticateAdmin
    const fakeReqAsUser = {
      headers: { cookie: `${ADMIN_COOKIE_NAME}=${userTok}` },
    } as http.IncomingMessage;
    expect(auth.authenticateAdmin(fakeReqAsUser).status).toBe(401);

    // Valid admin cookie passes AuthenticateAdmin
    const fakeReqAsAdmin = {
      headers: { cookie: `${ADMIN_COOKIE_NAME}=${adminTok}` },
    } as http.IncomingMessage;
    expect(auth.authenticateAdmin(fakeReqAsAdmin).status).toBe(200);

    // Static bearer admin token passes AuthenticateAdmin
    const fakeReqBearer = {
      headers: { authorization: 'Bearer static-bearer-token' },
    } as http.IncomingMessage;
    expect(auth.authenticateAdmin(fakeReqBearer).status).toBe(200);

    expect(auth.verifyAdminCredentials('admin', 'strong-password')).toBe(true);
    expect(auth.verifyAdminCredentials('admin', 'wrong')).toBe(false);
  });

  it('verifies RS256 OIDC JWTs against a JWKS endpoint and enforces issuer', async () => {
    const { publicKey, privateKey } = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 });
    const jwk = publicKey.export({ format: 'jwk' }) as { kty: string; n: string; e: string };

    let hits = 0;
    const jwksSrv = http.createServer((_req, res) => {
      hits++;
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          keys: [{ kty: jwk.kty, kid: 'key-1', n: jwk.n, e: jwk.e }],
        }),
      );
    });
    servers.push(jwksSrv);
    await new Promise<void>((r) => jwksSrv.listen(0, '127.0.0.1', () => r()));
    const port = (jwksSrv.address() as { port: number }).port;

    const auth = new Authenticator({
      signingSecret: 'secret',
      oidcIssuer: 'https://idp.example.com',
      oidcJwksUrl: `http://127.0.0.1:${port}/jwks.json`,
    });

    const signRs256 = (claims: Record<string, unknown>, kid = 'key-1') => {
      const hdr = Buffer.from(JSON.stringify({ alg: 'RS256', typ: 'JWT', kid })).toString('base64url');
      const body = Buffer.from(JSON.stringify(claims)).toString('base64url');
      const input = `${hdr}.${body}`;
      const sig = crypto.sign('RSA-SHA256', Buffer.from(input), privateKey).toString('base64url');
      return `${input}.${sig}`;
    };

    const validJwt = signRs256({
      sub: 'user-123',
      tenant_id: 'bob',
      iss: 'https://idp.example.com',
      exp: Math.floor(Date.now() / 1000) + 300,
    });

    const p1 = await auth.verifyToken(validJwt);
    expect(p1.tenantId).toBe('bob');
    const p2 = await auth.verifyToken(validJwt);
    expect(p2.tenantId).toBe('bob');
    expect(hits).toBe(1); // cached

    // Wrong issuer rejected
    const wrongIss = signRs256({
      sub: 'bob',
      iss: 'https://evil.example.com',
      exp: Math.floor(Date.now() / 1000) + 300,
    });
    await expect(auth.verifyToken(wrongIss)).rejects.toThrow(/unexpected oidc issuer/);

    // Updating JWKS URL clears cache
    auth.updateDynamicAuth(false, 'https://idp.example.com', `http://127.0.0.1:${port}/jwks.json?v=2`);
    await auth.verifyToken(validJwt);
    expect(hits).toBe(2);
  });

  it('detects cross-site and cross-origin browser requests', () => {
    expect(
      isCrossSiteRequest({
        headers: { 'sec-fetch-site': 'cross-site', host: 'cloud.example.com' },
      } as http.IncomingMessage),
    ).toBe(true);
    expect(
      isCrossSiteRequest({
        headers: { origin: 'https://evil.example.com', host: 'cloud.example.com' },
      } as http.IncomingMessage),
    ).toBe(true);
    expect(
      isCrossSiteRequest({
        headers: { origin: 'null', host: 'cloud.example.com' },
      } as http.IncomingMessage),
    ).toBe(true);
    expect(
      isCrossSiteRequest({
        headers: { origin: 'https://cloud.example.com', host: 'cloud.example.com' },
      } as http.IncomingMessage),
    ).toBe(false);
    expect(
      isCrossSiteRequest({
        headers: { host: 'cloud.example.com', cookie: `${SESSION_COOKIE_NAME}=abc` },
      } as http.IncomingMessage),
    ).toBe(false);
  });
});
