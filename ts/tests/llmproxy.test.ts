import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import { afterEach, describe, expect, it } from 'vitest';
import { LlmProxy } from '../src/llmproxy/proxy.js';
import { Store } from '../src/store/sqlite.js';

const servers: http.Server[] = [];
const tmpDirs: string[] = [];

async function listen(srv: http.Server): Promise<number> {
  servers.push(srv);
  await new Promise<void>((r) => srv.listen(0, '127.0.0.1', () => r()));
  return (srv.address() as { port: number }).port;
}

afterEach(async () => {
  while (servers.length > 0) {
    const s = servers.pop()!;
    await new Promise<void>((r) => {
      s.close(() => r());
      s.closeAllConnections();
    });
  }
  while (tmpDirs.length > 0) {
    fs.rmSync(tmpDirs.pop()!, { recursive: true, force: true });
  }
});

describe('LlmProxy', () => {
  it('enforces virtual tokens, quotas, path traversal checks, multi-provider routing, and SSE usage metering', async () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-llm-'));
    tmpDirs.push(dir);
    const store = Store.open(path.join(dir, 'dsh-cloud.sqlite'));

    const received: Array<{ url: string; auth?: string; xApiKey?: string; googKey?: string }> = [];
    const upstream = http.createServer((req, res) => {
      received.push({
        url: req.url ?? '',
        auth: req.headers.authorization,
        xApiKey: req.headers['x-api-key'] as string | undefined,
        googKey: req.headers['x-goog-api-key'] as string | undefined,
      });
      if ((req.url ?? '').includes('stream')) {
        res.writeHead(200, { 'Content-Type': 'text/event-stream' });
        res.write('data: {"choices":[{"delta":{"content":"hi"}}]}\n\n');
        res.write('data: {"usage":{"prompt_tokens":30,"completion_tokens":20,"total_tokens":50}}\n\n');
        res.end('data: [DONE]\n\n');
        return;
      }
      if ((req.url ?? '').includes('gemini')) {
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ usageMetadata: { promptTokenCount: 12, candidatesTokenCount: 8, totalTokenCount: 20 } }));
        return;
      }
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ message: { usage: { input_tokens: 10, output_tokens: 15 } } }));
    });
    const upPort = await listen(upstream);

    try {
      store.ensureTenant({
        tenantId: 'alice',
        nodeId: 'n1',
        driver: 'local',
        volumePath: dir,
        diskQuotaBytes: 1000,
        llmTokenQuota: 100,
      });

      store.upsertLlmProvider({
        providerId: 'claude',
        displayName: 'Claude',
        protocol: 'anthropic-messages',
        baseUrl: `http://127.0.0.1:${upPort}/v1`,
        apiKey: 'sk-ant-real',
        models: [{ id: 'claude-3-7' }],
        enabled: true,
        isDefault: false,
      });
      store.upsertLlmProvider({
        providerId: 'gemini',
        displayName: 'Gemini',
        protocol: 'google-generative-ai',
        baseUrl: `http://127.0.0.1:${upPort}/gemini`,
        apiKey: 'goog-real-key',
        models: [{ id: 'gemini-2.5' }],
        enabled: true,
        isDefault: false,
      });

      const proxy = new LlmProxy(`http://127.0.0.1:${upPort}`, 'sk-master-real', store);
      proxy.reloadProviders();
      const proxyPort = await listen(http.createServer((req, res) => proxy.handleRequest(req, res)));

      // Missing/invalid token -> 401
      const unauth = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/v1/chat/completions`);
      expect(unauth.status).toBe(401);

      const vt = proxy.issueVirtualToken('alice', 0);

      // Path traversal blocked -> 400
      const trav = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/p/claude/..%2Fsecret`, {
        headers: { Authorization: `Bearer ${vt}` },
      });
      expect(trav.status).toBe(400);

      // Legacy SSE request meters 50 tokens & swaps auth key
      const r1 = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/v1/stream`, {
        method: 'POST',
        headers: { Authorization: `Bearer ${vt}` },
        body: '{}',
      });
      expect(r1.status).toBe(200);
      await r1.text();
      expect(received[0].auth).toBe('Bearer sk-master-real');
      expect(store.getTenant('alice').llmTokensUsed).toBe(50);

      // Managed Anthropic provider meters 25 tokens (10+15) & injects x-api-key
      const r2 = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/p/claude/messages`, {
        method: 'POST',
        headers: { 'x-api-key': vt },
        body: '{}',
      });
      expect(r2.status).toBe(200);
      await r2.text();
      expect(received[1].url).toBe('/v1/messages');
      expect(received[1].xApiKey).toBe('sk-ant-real');
      expect(store.getTenant('alice').llmTokensUsed).toBe(75);

      // Managed Gemini provider strips ?key=dsh_vt_* and injects x-goog-api-key, meters 20 tokens
      const r3 = await fetch(
        `http://127.0.0.1:${proxyPort}/internal/llm/p/gemini/models/gemini-2.5:generateContent?key=${vt}&alt=sse`,
        { method: 'POST', body: '{}' },
      );
      expect(r3.status).toBe(200);
      await r3.text();
      expect(received[2].googKey).toBe('goog-real-key');
      expect(received[2].url).not.toContain('dsh_vt_');
      expect(store.getTenant('alice').llmTokensUsed).toBe(95);

      // Push over quota (95 + 25 = 120 >= 100) then verify 429
      const r4 = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/p/claude/messages`, {
        method: 'POST',
        headers: { 'x-api-key': vt },
        body: '{}',
      });
      expect(r4.status).toBe(200);
      await r4.text();
      expect(store.getTenant('alice').llmTokensUsed).toBe(120);

      const r5 = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/p/claude/messages`, {
        method: 'POST',
        headers: { 'x-api-key': vt },
        body: '{}',
      });
      expect(r5.status).toBe(429);

      // Revoking token immediately returns 401
      proxy.revokeTenant('alice');
      const r6 = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/p/claude/messages`, {
        headers: { 'x-api-key': vt },
      });
      expect(r6.status).toBe(401);
    } finally {
      store.close();
    }
  });

  it('meters gzipped upstream responses accurately and aborts upstream when client disconnects mid-SSE', async () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'dsh-cloud-llm-gzip-'));
    tmpDirs.push(dir);
    const store = Store.open(path.join(dir, 'dsh-cloud.sqlite'));

    let upstreamAborted = false;
    let resolveAborted!: () => void;
    const abortedPromise = new Promise<void>((r) => {
      resolveAborted = r;
    });

    const upstream = http.createServer((req, res) => {
      if ((req.url ?? '').includes('slow-sse')) {
        res.writeHead(200, { 'Content-Type': 'text/event-stream' });
        res.write('data: {"choices":[{"delta":{"content":"chunk1"}}]}\n\n');
        res.once('close', () => {
          if (!res.writableEnded) {
            upstreamAborted = true;
            resolveAborted();
          }
        });
        return;
      }
      // Always respond with gzip + fake total_tokens inside assistant prose
      const payload = JSON.stringify({
        choices: [
          {
            message: {
              role: 'assistant',
              content: 'example: {"total_tokens": 9999999}',
            },
          },
        ],
        usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
      });
      const gz = zlib.gzipSync(Buffer.from(payload));
      res.writeHead(200, {
        'Content-Type': 'application/json',
        'Content-Encoding': 'gzip',
        Connection: 'keep-alive, x-upstream-hop',
        'x-upstream-hop': 'should-be-stripped',
      });
      res.end(gz);
    });
    const upPort = await listen(upstream);

    try {
      store.ensureTenant({
        tenantId: 'alice',
        nodeId: 'n1',
        driver: 'local',
        volumePath: dir,
        diskQuotaBytes: 1000,
        llmTokenQuota: 1000,
      });
      const proxy = new LlmProxy(`http://127.0.0.1:${upPort}`, 'sk-master', store);
      const proxyPort = await listen(http.createServer((req, res) => proxy.handleRequest(req, res)));
      const vt = proxy.issueVirtualToken('alice', 0);

      // 1. Gzipped response is metered accurately (15, ignoring fake prose 9999999) and hop-by-hop stripped
      const gzRes = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/v1/chat/completions`, {
        method: 'POST',
        headers: { Authorization: `Bearer ${vt}`, 'Content-Type': 'application/json' },
        body: '{}',
      });
      expect(gzRes.status).toBe(200);
      expect(gzRes.headers.get('x-upstream-hop')).toBeNull();
      const parsed = (await gzRes.json()) as { usage: { total_tokens: number } };
      expect(parsed.usage.total_tokens).toBe(15);
      expect(store.getTenant('alice').llmTokensUsed).toBe(15);

      // 2. Client disconnect mid-SSE after POST body is completely sent aborts upstream request
      const ac = new AbortController();
      const sseRes = await fetch(`http://127.0.0.1:${proxyPort}/internal/llm/v1/slow-sse`, {
        method: 'POST',
        headers: { Authorization: `Bearer ${vt}` },
        body: '{}',
        signal: ac.signal,
      });
      const reader = sseRes.body!.getReader();
      await reader.read(); // read first chunk
      ac.abort();
      await Promise.race([
        abortedPromise,
        new Promise((_, rej) => setTimeout(() => rej(new Error('upstream was not aborted')), 3000)),
      ]);
      expect(upstreamAborted).toBe(true);
    } finally {
      store.close();
    }
  });
});
