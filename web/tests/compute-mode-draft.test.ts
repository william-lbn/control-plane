import assert from 'node:assert/strict';
import test from 'node:test';
import { rememberedSizing, sizingTransition } from '../src/features/compute/sizing.ts';

const limits = {
  min_cpu_milli: 500,
  max_cpu_milli: 4000,
  min_memory_mib: 1024,
  max_memory_mib: 8192,
};
const pair = { min_memory_mib: 1024, max_memory_mib: 2048 };
const small = { min_memory_mib: 1024, max_memory_mib: 1024 };
const draft = { ...limits, ...pair, max_cpu_milli: 1000 };
const fixed = { ...draft, ...small, max_cpu_milli: 500 };
const policy = { limits, memoryStep: 1024, cpuLocked: false };
const birth = { maxCPUFloor: 500, ranges: [pair, small] };
const creation = { ...policy, birth };

test('restoring an elastic draft keeps both ceilings and returns a detached value', () => {
  const value = rememberedSizing(draft, false, creation);
  assert.deepEqual(value, draft);
  assert.notEqual(value, draft);
  assert.equal(rememberedSizing(draft, true, policy), undefined);
});

test('restoring a fixed draft checks the current CPU floor and published pair', () => {
  const restore = (maxCPUFloor: number) =>
    rememberedSizing(fixed, true, { ...policy, birth: { ...birth, maxCPUFloor } });
  assert.deepEqual(restore(500), fixed);
  assert.equal(restore(1000), undefined);
  const withdrawn = { ...policy, birth: { ...birth, ranges: [pair] } };
  assert.equal(rememberedSizing(fixed, true, withdrawn), undefined);
  assert.equal(sizingTransition(draft, false, {}, withdrawn), undefined);
});

test('narrower quotas or a withdrawn target invalidate an earlier selection', () => {
  const narrower = { ...policy, limits: { ...limits, max_cpu_milli: 750 } };
  const withdrawn = { ...policy, memoryTargets: [4096] };
  assert.equal(rememberedSizing(draft, false, narrower), undefined);
  assert.equal(rememberedSizing(draft, false, withdrawn), undefined);
  assert.equal(rememberedSizing(undefined, false, policy), undefined);
  const fresh = sizingTransition(fixed, true, { auto: draft }, narrower);
  assert.deepEqual(fresh?.value, fixed);
  assert.equal(fresh?.increase, false);
});

test('equal automatic bounds replace an older larger draft across a round trip', () => {
  const toFixed = sizingTransition(fixed, false, { auto: draft }, creation);
  assert.ok(toFixed);
  assert.equal(toFixed.increase, false);
  const back = sizingTransition(toFixed.value, true, toFixed.drafts, creation);
  assert.deepEqual(back?.value, fixed);
  assert.equal(back?.increase, false);
  assert.notEqual(back?.value, fixed);
  assert.deepEqual(sizingTransition(fixed, true, {}, creation)?.value, fixed);
});

test('both modes retain their own ceilings and increases need explicit review', () => {
  const saved = { ...fixed, min_cpu_milli: 750, max_cpu_milli: 750 };
  const toFixed = sizingTransition(draft, false, { fixed: saved }, creation);
  assert.ok(toFixed);
  assert.equal(toFixed.increase, false);
  assert.deepEqual(toFixed.value, saved);
  const back = sizingTransition(saved, true, toFixed.drafts, creation);
  assert.deepEqual(back?.value, draft);
  assert.equal(back?.increase, true);
});

test('read-only CPU boundaries and disabled modes cannot be bypassed', () => {
  const locked = { ...policy, cpuLocked: true };
  assert.equal(rememberedSizing(draft, false, locked), undefined);
  assert.equal(sizingTransition(limits, false, { fixed }, locked), undefined);
  assert.equal(sizingTransition(fixed, true, {}, { ...policy, limits: fixed }), undefined);
  const endpoint = { ...locked, limits: { ...limits, max_cpu_milli: 500 } };
  const memory = { ...fixed, ...pair };
  const result = sizingTransition(memory, false, {}, { ...endpoint, memoryTargets: [2048] });
  assert.deepEqual(result?.value, { ...fixed, min_memory_mib: 2048, max_memory_mib: 2048 });
  assert.equal(result?.increase, false);
});

test('a memory-only switch cannot hide an increase or select an invisible pair', () => {
  const memory = { ...creation, limits: { ...limits, max_cpu_milli: 500 } };
  const alternative = sizingTransition(fixed, true, { auto: fixed }, memory);
  assert.deepEqual(alternative?.value, { ...fixed, ...pair });
  assert.equal(alternative?.increase, true);
  const stale = { ...creation, birth: { ...birth, ranges: [small] } };
  const refreshed = sizingTransition(fixed, true, { auto: draft }, stale);
  assert.deepEqual(refreshed?.value, fixed);
  assert.equal(refreshed?.increase, false);
});
