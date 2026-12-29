/**
 * Persistent, revocable Pairing Token store under $DSH_HOME/browser-bridge/auth.json (mode 0600).
 * Tokens survive tenant container sleep/restart so the user's Chrome extension auto-reconnects
 * without re-pairing, while allowing instant rotation or revocation.
 */
import { createHash, randomBytes, timingSafeEqual } from 'node:crypto';
import { chmodSync, existsSync, mkdirSync, readFileSync, renameSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { TOKEN_PREFIX, isValidBridgeTokenFormat } from './protocol.js';

function sha256Buffer(text) {
  return createHash('sha256').update(text, 'utf8').digest();
}

export function generateBridgeToken() {
  return TOKEN_PREFIX + randomBytes(32).toString('base64url');
}

export class PairingTokenStore {
  constructor(filePath, opts = {}) {
    this.filePath = filePath;
    this._record = null;
    if (opts.staticToken && isValidBridgeTokenFormat(opts.staticToken)) {
      this._record = {
        token: opts.staticToken,
        tokenHashHex: sha256Buffer(opts.staticToken).toString('hex'),
        createdAt: new Date().toISOString(),
        revoked: false,
        ephemeral: true,
      };
    } else {
      this._loadOrCreate();
    }
  }

  _loadOrCreate() {
    if (existsSync(this.filePath)) {
      try {
        const parsed = JSON.parse(readFileSync(this.filePath, 'utf8'));
        if (parsed && typeof parsed === 'object') {
          if (parsed.revoked === true) {
            this._record = {
              token: null,
              tokenHashHex: null,
              createdAt: parsed.createdAt || new Date().toISOString(),
              revoked: true,
            };
            return;
          }
          if (isValidBridgeTokenFormat(parsed.token)) {
            this._record = {
              token: parsed.token,
              tokenHashHex: sha256Buffer(parsed.token).toString('hex'),
              createdAt: parsed.createdAt || new Date().toISOString(),
              revoked: false,
            };
            return;
          }
        }
      } catch {
        // Corrupt file; regenerate cleanly.
      }
    }
    this.rotate();
  }

  _persist() {
    if (this._record?.ephemeral) return;
    mkdirSync(dirname(this.filePath), { recursive: true, mode: 0o700 });
    const tmp = `${this.filePath}.tmp.${process.pid}`;
    writeFileSync(
      tmp,
      JSON.stringify(
        {
          version: 1,
          token: this._record.token,
          tokenHashHex: this._record.tokenHashHex,
          createdAt: this._record.createdAt,
          revoked: Boolean(this._record.revoked),
        },
        null,
        2,
      ) + '\n',
      { mode: 0o600 },
    );
    try {
      chmodSync(tmp, 0o600);
    } catch {
      // Best-effort on non-POSIX filesystems.
    }
    renameSync(tmp, this.filePath);
    try {
      chmodSync(this.filePath, 0o600);
    } catch {
      // Best-effort.
    }
  }

  getActiveToken() {
    if (!this._record || this._record.revoked || !this._record.token) return null;
    return this._record.token;
  }

  getMetadata() {
    return {
      active: Boolean(this._record && !this._record.revoked && this._record.token),
      revoked: Boolean(this._record?.revoked),
      createdAt: this._record?.createdAt || null,
      fingerprint: this._record?.tokenHashHex ? this._record.tokenHashHex.slice(0, 12) : null,
    };
  }

  /** Constant-time SHA-256 verification of a candidate bearer token. */
  verify(candidate) {
    if (!this._record || this._record.revoked || !this._record.tokenHashHex) return false;
    if (!isValidBridgeTokenFormat(candidate)) return false;
    const expected = Buffer.from(this._record.tokenHashHex, 'hex');
    const actual = sha256Buffer(candidate);
    return actual.length === expected.length && timingSafeEqual(actual, expected);
  }

  rotate() {
    const token = generateBridgeToken();
    this._record = {
      token,
      tokenHashHex: sha256Buffer(token).toString('hex'),
      createdAt: new Date().toISOString(),
      revoked: false,
    };
    this._persist();
    return token;
  }

  revoke() {
    this._record = {
      token: null,
      tokenHashHex: null,
      createdAt: new Date().toISOString(),
      revoked: true,
    };
    this._persist();
  }
}

export function defaultTokenFilePath(stateDir) {
  if (stateDir) return join(stateDir, 'auth.json');
  const dshHome = process.env.DSH_HOME || join(process.env.HOME || '/tmp', '.dsh');
  return join(dshHome, 'browser-bridge', 'auth.json');
}
