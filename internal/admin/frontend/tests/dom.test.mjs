import { describe, it } from 'node:test';
import assert from 'node:assert/strict';

import { fetchJSON, onAuthExpired } from '../../assets/dom.js';

describe('fetchJSON 401 auth-expiry notification', () => {
  it('notifies onAuthExpired listeners on HTTP 401 and supports unsubscribe', async () => {
    const origFetch = globalThis.fetch;
    let calls = 0;
    const unsub = onAuthExpired(() => {
      calls += 1;
    });
    try {
      globalThis.fetch = async () =>
        new Response(JSON.stringify({ error: 'unauthorized' }), {
          status: 401,
          headers: { 'Content-Type': 'application/json' },
        });

      await assert.rejects(
        () => fetchJSON('/cloud-api/v1/admin/instances'),
        (err) => err instanceof Error && err.status === 401 && err.message === 'unauthorized',
      );
      assert.equal(calls, 1);

      unsub();
      await assert.rejects(
        () => fetchJSON('/cloud-api/v1/admin/instances'),
        (err) => err instanceof Error && err.status === 401,
      );
      assert.equal(calls, 1);
    } finally {
      unsub();
      globalThis.fetch = origFetch;
    }
  });

  it('does not trigger onAuthExpired on non-401 HTTP errors', async () => {
    const origFetch = globalThis.fetch;
    let calls = 0;
    const unsub = onAuthExpired(() => {
      calls += 1;
    });
    try {
      globalThis.fetch = async () =>
        new Response(JSON.stringify({ code: 'FORBIDDEN', error: 'forbidden' }), {
          status: 403,
          headers: { 'Content-Type': 'application/json' },
        });

      await assert.rejects(
        () => fetchJSON('/cloud-api/v1/admin/instances'),
        (err) => err instanceof Error && err.status === 403 && err.code === 'FORBIDDEN' && err.message === 'forbidden',
      );
      assert.equal(calls, 0);
    } finally {
      unsub();
      globalThis.fetch = origFetch;
    }
  });
});
