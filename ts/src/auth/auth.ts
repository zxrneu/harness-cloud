import crypto, { type KeyObject } from 'node:crypto';
import type { IncomingMessage, ServerResponse } from 'node:http';

export const SESSION_COOKIE_NAME = 'dsh_cloud_session';
export const ADMIN_COOKIE_NAME = 'dsh_cloud_admin_session';

const TENANT_ID_PATTERN = /^[a-z0-9][a-z0-9_-]{0,62}$/;

export interface Principal {
  tenantId: string;
  subject: string;
  expires: Date | null;
}

export interface AuthenticatorOptions {
  signingSecret: string;
  adminUsername?: string;
  adminPassword?: string;
  adminToken?: string;
  oidcIssuer?: string;
  oidcJwksUrl?: string;
  secureCookie?: boolean;
  allowDevLogin?: boolean;
  sessionTtlMs?: number;
}

interface JwtHeader {
  alg?: string;
  typ?: string;
  kid?: string;
}

interface JwtClaims {
  sub?: string;
  tenant_id?: string;
  role?: string;
  iss?: string;
  exp?: number;
  iat?: number;
}

export function validateTenantId(id: string): void {
  if (!TENANT_ID_PATTERN.test(id)) {
    throw new Error(`invalid tenant id ${JSON.stringify(id)}: must match ${TENANT_ID_PATTERN.source}`);
  }
}

export function parseCookieHeader(cookieHeader: string | string[] | undefined): Map<string, string> {
  const cookies = new Map<string, string>();
  if (!cookieHeader) return cookies;
  const rawList = Array.isArray(cookieHeader) ? cookieHeader : [cookieHeader];
  for (const headerVal of rawList) {
    for (const part of headerVal.split(';')) {
      const trimmed = part.trim();
      if (!trimmed) continue;
      const eq = trimmed.indexOf('=');
      if (eq <= 0) continue;
      const name = trimmed.slice(0, eq).trim();
      const value = trimmed.slice(eq + 1).trim();
      if (!cookies.has(name)) {
        cookies.set(name, value);
      }
    }
  }
  return cookies;
}

function appendSetCookie(res: ServerResponse, cookie: string): void {
  const existing = res.getHeader('Set-Cookie');
  if (!existing) {
    res.setHeader('Set-Cookie', cookie);
  } else if (Array.isArray(existing)) {
    res.setHeader('Set-Cookie', [...existing.map(String), cookie]);
  } else {
    res.setHeader('Set-Cookie', [String(existing), cookie]);
  }
}

function formatCookie(opts: {
  name: string;
  value: string;
  path?: string;
  expires?: Date;
  maxAge?: number;
  httpOnly?: boolean;
  secure?: boolean;
  sameSite?: 'Lax' | 'Strict' | 'None';
}): string {
  const parts = [`${opts.name}=${opts.value}`];
  if (opts.path) parts.push(`Path=${opts.path}`);
  if (opts.expires) parts.push(`Expires=${opts.expires.toUTCString()}`);
  if (opts.maxAge !== undefined) parts.push(`Max-Age=${opts.maxAge}`);
  if (opts.httpOnly) parts.push('HttpOnly');
  if (opts.secure) parts.push('Secure');
  if (opts.sameSite) parts.push(`SameSite=${opts.sameSite}`);
  return parts.join('; ');
}

function sha256Buf(input: string): Buffer {
  return crypto.createHash('sha256').update(input, 'utf8').digest();
}

function headerFirst(req: IncomingMessage, name: string): string {
  const val = req.headers[name.toLowerCase()];
  if (Array.isArray(val)) return val[0] ?? '';
  return val ?? '';
}

/**
 * Reports whether a browser marked the request as cross-site via Fetch Metadata
 * or sent a cross-origin Origin header.
 */
export function isCrossSiteRequest(req: IncomingMessage): boolean {
  const secFetchSite = headerFirst(req, 'sec-fetch-site').trim().toLowerCase();
  if (secFetchSite === 'cross-site') {
    return true;
  }
  const origin = headerFirst(req, 'origin').trim();
  if (origin === '') {
    return false;
  }
  if (origin.toLowerCase() === 'null') {
    return true;
  }
  let parsed: URL;
  try {
    parsed = new URL(origin);
  } catch {
    return true;
  }
  if (!parsed.host || (parsed.protocol !== 'http:' && parsed.protocol !== 'https:')) {
    return true;
  }
  const reqHost = headerFirst(req, 'host').trim();
  return parsed.host.toLowerCase() !== reqHost.toLowerCase();
}

export class Authenticator {
  private readonly hmacSecret: Buffer;
  private readonly adminUserName: string;
  private readonly adminUserHash: Buffer;
  private readonly adminPassHash: Buffer;
  private readonly hasAdminPass: boolean;
  private readonly adminTokenHash: Buffer;
  private readonly hasAdminToken: boolean;
  private oidcIssuer: string;
  private jwksUrl: string;
  private readonly secureCookie: boolean;
  private allowDevLogin: boolean;
  private readonly sessionTtlMs: number;

  private rsaKeys = new Map<string, KeyObject>();
  private jwksFetchedAt = 0;
  private readonly jwksTtlMs = 10 * 60_000;
  private readonly jwksMinRefreshMs = 30_000;

  constructor(opts: AuthenticatorOptions) {
    this.hmacSecret = Buffer.from(opts.signingSecret, 'utf8');
    const adminUser = (opts.adminUsername ?? '').trim() || 'admin';
    const adminPass = (opts.adminPassword ?? '').trim();
    const adminTok = (opts.adminToken ?? '').trim();

    this.adminUserName = adminUser;
    this.adminUserHash = sha256Buf(adminUser);
    this.adminPassHash = sha256Buf(adminPass);
    this.hasAdminPass = adminPass !== '';
    this.adminTokenHash = sha256Buf(adminTok);
    this.hasAdminToken = adminTok !== '';
    this.oidcIssuer = (opts.oidcIssuer ?? '').trim();
    this.jwksUrl = (opts.oidcJwksUrl ?? '').trim();
    this.secureCookie = Boolean(opts.secureCookie);
    this.allowDevLogin = Boolean(opts.allowDevLogin);
    this.sessionTtlMs = opts.sessionTtlMs && opts.sessionTtlMs > 0 ? opts.sessionTtlMs : 24 * 3_600_000;
  }

  updateDynamicAuth(allowDevLogin: boolean, oidcIssuer: string, oidcJwksUrl: string): void {
    const nextIssuer = oidcIssuer.trim();
    const nextJwks = oidcJwksUrl.trim();
    const jwksChanged = this.jwksUrl !== nextJwks;
    this.allowDevLogin = allowDevLogin;
    this.oidcIssuer = nextIssuer;
    this.jwksUrl = nextJwks;
    if (jwksChanged) {
      this.rsaKeys.clear();
      this.jwksFetchedAt = 0;
    }
  }

  issueSessionToken(tenantId: string, subject: string): { token: string; expires: Date } {
    validateTenantId(tenantId);
    const nowMs = Date.now();
    const expDate = new Date(nowMs + this.sessionTtlMs);
    const headerB64 = Buffer.from(JSON.stringify({ alg: 'HS256', typ: 'JWT' })).toString('base64url');
    const claimsB64 = Buffer.from(
      JSON.stringify({
        sub: subject,
        tenant_id: tenantId,
        iss: 'dsh-cloud',
        iat: Math.floor(nowMs / 1000),
        exp: Math.floor(expDate.getTime() / 1000),
      }),
    ).toString('base64url');
    const signingInput = `${headerB64}.${claimsB64}`;
    const sig = crypto.createHmac('sha256', this.hmacSecret).update(signingInput).digest('base64url');
    return { token: `${signingInput}.${sig}`, expires: expDate };
  }

  setSessionCookie(res: ServerResponse, token: string, expires: Date): void {
    appendSetCookie(
      res,
      formatCookie({
        name: SESSION_COOKIE_NAME,
        value: token,
        path: '/',
        expires,
        httpOnly: true,
        secure: this.secureCookie,
        sameSite: 'Lax',
      }),
    );
  }

  clearSessionCookie(res: ServerResponse): void {
    appendSetCookie(
      res,
      formatCookie({
        name: SESSION_COOKIE_NAME,
        value: '',
        path: '/',
        maxAge: -1,
        httpOnly: true,
        secure: this.secureCookie,
        sameSite: 'Lax',
      }),
    );
  }

  verifyAdminCredentials(username: string, password: string): boolean {
    if (!this.hasAdminPass) {
      return false;
    }
    const uHash = sha256Buf(username.trim());
    const pHash = sha256Buf(password);
    const uOk = crypto.timingSafeEqual(uHash, this.adminUserHash);
    const pOk = crypto.timingSafeEqual(pHash, this.adminPassHash);
    return uOk && pOk;
  }

  issueAdminToken(username: string): { token: string; expires: Date } {
    const nowMs = Date.now();
    const expDate = new Date(nowMs + this.sessionTtlMs);
    const headerB64 = Buffer.from(JSON.stringify({ alg: 'HS256', typ: 'JWT' })).toString('base64url');
    const claimsB64 = Buffer.from(
      JSON.stringify({
        sub: username,
        role: 'admin',
        iss: 'dsh-cloud-admin',
        iat: Math.floor(nowMs / 1000),
        exp: Math.floor(expDate.getTime() / 1000),
      }),
    ).toString('base64url');
    const signingInput = `${headerB64}.${claimsB64}`;
    const sig = crypto.createHmac('sha256', this.hmacSecret).update(signingInput).digest('base64url');
    return { token: `${signingInput}.${sig}`, expires: expDate };
  }

  setAdminCookie(res: ServerResponse, token: string, expires: Date): void {
    appendSetCookie(
      res,
      formatCookie({
        name: ADMIN_COOKIE_NAME,
        value: token,
        path: '/',
        expires,
        httpOnly: true,
        secure: this.secureCookie,
        sameSite: 'Lax',
      }),
    );
  }

  clearAdminCookie(res: ServerResponse): void {
    appendSetCookie(
      res,
      formatCookie({
        name: ADMIN_COOKIE_NAME,
        value: '',
        path: '/',
        maxAge: -1,
        httpOnly: true,
        secure: this.secureCookie,
        sameSite: 'Lax',
      }),
    );
  }

  authenticateAdmin(req: IncomingMessage): { principal?: Principal; status: number; error?: string } {
    if (this.hasAdminToken) {
      const authz = headerFirst(req, 'authorization').trim();
      if (authz.toLowerCase().startsWith('bearer ')) {
        const candHash = sha256Buf(authz.slice('bearer '.length).trim());
        if (crypto.timingSafeEqual(candHash, this.adminTokenHash)) {
          return {
            principal: { tenantId: 'admin', subject: this.adminUserName, expires: null },
            status: 200,
          };
        }
      }
    }

    const cookies = parseCookieHeader(req.headers.cookie);
    const adminCookie = cookies.get(ADMIN_COOKIE_NAME)?.trim();
    if (!adminCookie) {
      return { status: 401, error: 'admin authentication required' };
    }
    try {
      const claims = this.verifyHs256Claims(adminCookie);
      if (claims.role !== 'admin' || claims.iss !== 'dsh-cloud-admin') {
        return { status: 401, error: 'invalid or expired admin session' };
      }
      return {
        principal: {
          tenantId: 'admin',
          subject: claims.sub ?? this.adminUserName,
          expires: claims.exp ? new Date(claims.exp * 1000) : null,
        },
        status: 200,
      };
    } catch {
      return { status: 401, error: 'invalid or expired admin session' };
    }
  }

  private verifyHs256Claims(token: string): JwtClaims {
    const parts = token.split('.');
    if (parts.length !== 3) {
      throw new Error('malformed jwt');
    }
    const hdr = JSON.parse(Buffer.from(parts[0], 'base64url').toString('utf8')) as JwtHeader;
    if (hdr.alg !== 'HS256') {
      throw new Error('invalid admin jwt alg');
    }
    const signingInput = `${parts[0]}.${parts[1]}`;
    const sigBytes = Buffer.from(parts[2], 'base64url');
    const expected = crypto.createHmac('sha256', this.hmacSecret).update(signingInput).digest();
    if (sigBytes.length !== expected.length || !crypto.timingSafeEqual(sigBytes, expected)) {
      throw new Error('invalid signature');
    }
    const claims = JSON.parse(Buffer.from(parts[1], 'base64url').toString('utf8')) as JwtClaims;
    if (!claims.exp || claims.exp <= Math.floor(Date.now() / 1000)) {
      throw new Error('token expired');
    }
    return claims;
  }

  async authenticateRequest(req: IncomingMessage): Promise<Principal> {
    const authz = headerFirst(req, 'authorization').trim();
    if (authz.toLowerCase().startsWith('bearer ')) {
      const token = authz.slice('bearer '.length).trim();
      return this.verifyToken(token);
    }
    const cookies = parseCookieHeader(req.headers.cookie);
    const cookieVal = cookies.get(SESSION_COOKIE_NAME)?.trim();
    if (!cookieVal) {
      throw new Error('missing authentication credentials');
    }
    return this.verifyToken(cookieVal);
  }

  async verifyToken(token: string): Promise<Principal> {
    const parts = token.split('.');
    if (parts.length !== 3) {
      throw new Error('malformed jwt');
    }
    let hdr: JwtHeader;
    try {
      hdr = JSON.parse(Buffer.from(parts[0], 'base64url').toString('utf8')) as JwtHeader;
    } catch {
      throw new Error('invalid jwt header json');
    }
    const signingInput = `${parts[0]}.${parts[1]}`;
    const sigBytes = Buffer.from(parts[2], 'base64url');

    if (hdr.alg === 'HS256') {
      const expected = crypto.createHmac('sha256', this.hmacSecret).update(signingInput).digest();
      if (sigBytes.length !== expected.length || !crypto.timingSafeEqual(sigBytes, expected)) {
        throw new Error('invalid hs256 signature');
      }
    } else if (hdr.alg === 'RS256') {
      if (this.jwksUrl === '') {
        throw new Error('rs256 rejected: oidc jwks not configured');
      }
      const pubKey = await this.lookupRsaKey(hdr.kid ?? '');
      const valid = crypto.verify('RSA-SHA256', Buffer.from(signingInput, 'utf8'), pubKey, sigBytes);
      if (!valid) {
        throw new Error('invalid rs256 signature');
      }
    } else {
      throw new Error(`unsupported jwt alg ${JSON.stringify(hdr.alg ?? '')}`);
    }

    let claims: JwtClaims;
    try {
      claims = JSON.parse(Buffer.from(parts[1], 'base64url').toString('utf8')) as JwtClaims;
    } catch {
      throw new Error('invalid jwt claims json');
    }
    if (!claims.exp || claims.exp <= Math.floor(Date.now() / 1000)) {
      throw new Error('token expired');
    }
    if (hdr.alg === 'HS256') {
      if (claims.iss !== 'dsh-cloud' || (claims.role && claims.role !== '')) {
        throw new Error('invalid session token scope');
      }
    }
    if (hdr.alg === 'RS256' && this.oidcIssuer !== '' && claims.iss !== this.oidcIssuer) {
      throw new Error('unexpected oidc issuer');
    }

    const tenantId = claims.tenant_id || claims.sub || '';
    validateTenantId(tenantId);
    return {
      tenantId,
      subject: claims.sub ?? tenantId,
      expires: new Date(claims.exp * 1000),
    };
  }

  private async lookupRsaKey(kid: string): Promise<KeyObject> {
    const jwksUrl = this.jwksUrl;
    const now = Date.now();
    const sinceFetch = now - this.jwksFetchedAt;

    if (this.jwksFetchedAt > 0 && sinceFetch < this.jwksTtlMs) {
      const cached = this.rsaKeys.get(kid);
      if (cached) return cached;
      if (sinceFetch < this.jwksMinRefreshMs) {
        throw new Error(`jwks key ${JSON.stringify(kid)} not found`);
      }
    }

    if (jwksUrl === '') {
      throw new Error('rs256 rejected: oidc jwks not configured');
    }

    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 5_000);
    let resp: Response;
    try {
      resp = await fetch(jwksUrl, { signal: controller.signal });
    } catch (err) {
      throw new Error(`fetch jwks: ${(err as Error).message}`);
    } finally {
      clearTimeout(timer);
    }

    if (resp.status !== 200) {
      throw new Error(`fetch jwks: status ${resp.status}`);
    }

    const text = await readLimitedResponseText(resp, 1 << 20);
    let doc: { keys?: Array<{ kty?: string; kid?: string; n?: string; e?: string }> };
    try {
      doc = JSON.parse(text) as { keys?: Array<{ kty?: string; kid?: string; n?: string; e?: string }> };
    } catch (err) {
      throw new Error(`decode jwks: ${(err as Error).message}`);
    }

    const parsed = new Map<string, KeyObject>();
    for (const k of doc.keys ?? []) {
      if (k.kty !== 'RSA' || !k.n || !k.e) continue;
      try {
        const keyObj = crypto.createPublicKey({
          key: { kty: 'RSA', n: k.n, e: k.e },
          format: 'jwk',
        });
        parsed.set(k.kid ?? '', keyObj);
      } catch {
        continue;
      }
    }

    this.rsaKeys = parsed;
    this.jwksFetchedAt = Date.now();

    const found = parsed.get(kid);
    if (!found) {
      throw new Error(`jwks key ${JSON.stringify(kid)} not found`);
    }
    return found;
  }

  handleDevLogin(req: IncomingMessage, res: ServerResponse): void {
    if (!this.allowDevLogin) {
      res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
      res.end('dev login disabled\n');
      return;
    }
    const url = new URL(req.url ?? '/auth/login', 'http://localhost');
    const user = (url.searchParams.get('user') ?? '').trim();
    if (user === '') {
      res.writeHead(200, {
        'Content-Type': 'text/html; charset=utf-8',
        'Cache-Control': 'no-store',
      });
      res.end(DEV_LOGIN_HTML);
      return;
    }
    try {
      validateTenantId(user);
    } catch (err) {
      res.writeHead(400, { 'Content-Type': 'text/plain; charset=utf-8' });
      res.end(`${(err as Error).message}\n`);
      return;
    }
    const { token, expires } = this.issueSessionToken(user, user);
    this.setSessionCookie(res, token, expires);
    res.writeHead(302, { Location: `/u/${user}/` });
    res.end();
  }

  handleLogout(_req: IncomingMessage, res: ServerResponse): void {
    this.clearSessionCookie(res);
    res.writeHead(302, { Location: '/auth/login' });
    res.end();
  }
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

const DEV_LOGIN_HTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>dsh-cloud Sign In</title>
  <style>
    body { font-family: system-ui, -apple-system, sans-serif; display: grid; place-items: center; min-height: 100vh; margin: 0; background: #0f172a; color: #e2e8f0; }
    form { background: #1e293b; padding: 2rem; border-radius: 12px; width: min(360px, 90vw); box-shadow: 0 20px 40px rgba(0,0,0,.35); }
    h1 { margin: 0 0 .5rem; font-size: 1.25rem; }
    p { margin: 0 0 1.25rem; color: #94a3b8; font-size: .9rem; }
    input { width: 100%; box-sizing: border-box; padding: .65rem .75rem; border-radius: 8px; border: 1px solid #334155; background: #0f172a; color: #f8fafc; margin-bottom: 1rem; }
    button { width: 100%; padding: .7rem; border: 0; border-radius: 8px; background: #3b82f6; color: #fff; font-weight: 600; cursor: pointer; }
  </style>
</head>
<body>
  <form method="GET" action="/auth/login">
    <h1>DeepSeek Harness Cloud</h1>
    <p>Enter a tenant ID (lowercase letters, digits, hyphens) to launch your isolated DSH workspace.</p>
    <input name="user" placeholder="alice" pattern="[a-z0-9][a-z0-9_\\-]{0,62}" required autofocus />
    <button type="submit">Continue</button>
  </form>
</body>
</html>
`;
