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

test('terminal activity checks run concurrently instead of serially', async () => {
  const agent = { id: 'sess-conc', status: 'idle', inbox: { nextTurn: [], nextStep: [] } };
  let inFlight = 0;
  let maxInFlight = 0;
  const terms = Array.from({ length: 6 }, (_, i) => ({ id: `term-${i}`, state: 'running' }));
  const ctx = makeCtx({
    agents: { list: () => [agent] },
    terminalController: {
      list: () => terms,
      inspectActivity: async () => {
        inFlight += 1;
        if (inFlight > maxInFlight) maxInFlight = inFlight;
        await new Promise(resolve => setTimeout(resolve, 25));
        inFlight -= 1;
        return 'idle';
      },
    },
  });

  const snap = await inspectCloudGuestStatus(ctx);
  assert.equal(snap.activeTasks, false);
  assert.equal(snap.activity.idleTerminals, 6);
  assert.ok(maxInFlight > 1, `expected concurrent inspectActivity calls, got maxInFlight=${maxInFlight}`);
});

test('orphaned session terminal without a live agent does NOT permanently block scale-to-zero', async () => {
  const ctx = makeCtx({
    agents: { list: () => [] },
    sessions: { list: () => [{ id: 'sess-orphan' }] },
    terminalController: {
      list: () => [{ id: 'term-orphan', state: 'running' }],
      inspectActivity: async (agent) => {
        if (!agent) throw new Error('no live agent');
        return 'busy';
      },
    },
  });

  const snap = await inspectCloudGuestStatus(ctx);
  assert.equal(snap.activeTasks, false);
  assert.equal(snap.activity.runningTerminals, 0);
  assert.equal(snap.activity.idleTerminals, 1);
});

