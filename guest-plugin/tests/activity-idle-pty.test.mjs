import test from 'node:test';
import assert from 'node:assert/strict';
import { inspectCloudGuestStatus } from '../lib/activity.js';

function makeCtx(services) {
  return {
    get(key) {
      return services[key];
    },
  };
}

test('idle shell terminal does NOT block scale-to-zero when inspectActivity returns idle', async () => {
  const agent = { id: 'sess-1', status: 'idle', inbox: { nextTurn: [], nextStep: [] } };
  const ctx = makeCtx({
    agents: { list: () => [agent] },
    jobs: { list: () => [] },
    sessions: { list: () => [{ id: 'sess-1' }] },
    terminalController: {
      list: () => [
        { id: 'term-idle', state: 'running' },
        { id: 'term-exited', state: 'exited' },
      ],
      inspectActivity: async (_a, id) => (id === 'term-idle' ? 'idle' : 'unknown'),
    },
  });

  const snap = await inspectCloudGuestStatus(ctx);
  assert.equal(snap.ready, true);
  assert.equal(snap.activeTasks, false);
  assert.equal(snap.activity.runningTerminals, 0);
  assert.equal(snap.activity.idleTerminals, 1);
});

test('busy terminal or unknown/error terminal inspection STILL blocks scale-to-zero safely', async () => {
  const agent = { id: 'sess-1', status: 'idle', inbox: { nextTurn: [], nextStep: [] } };
  const ctx = makeCtx({
    agents: { list: () => [agent] },
    terminalController: {
      list: () => [
        { id: 'term-idle', state: 'running' },
        { id: 'term-busy', state: 'running' },
      ],
      inspectActivity: async (_a, id) => (id === 'term-busy' ? 'busy' : 'idle'),
    },
  });

  const snap = await inspectCloudGuestStatus(ctx);
  assert.equal(snap.activeTasks, true);
  assert.equal(snap.activity.runningTerminals, 1);
  assert.equal(snap.activity.idleTerminals, 1);
});

test('legacy terminalController without inspectActivity falls back conservatively to blocking sleep', async () => {
  const agent = { id: 'sess-1', status: 'idle', inbox: { nextTurn: [], nextStep: [] } };
  const ctx = makeCtx({
    agents: { list: () => [agent] },
    terminalController: {
      list: () => [{ id: 'term-legacy', state: 'running' }],
    },
  });

  const snap = await inspectCloudGuestStatus(ctx);
  assert.equal(snap.activeTasks, true);
  assert.equal(snap.activity.runningTerminals, 1);
});
