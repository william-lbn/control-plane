import assert from 'node:assert/strict';
import test from 'node:test';
import { smallerStart } from '../src/features/compute/sizing.ts';

const pair = (min: number, max = min) => ({ min_memory_mib: min, max_memory_mib: max });
const cpu = (min: number, max = min) => ({ min_cpu_milli: min, max_cpu_milli: max });
const policy = {
  limits: { ...cpu(500, 4000), ...pair(1024, 8192) },
  memoryStep: 512,
  cpuLocked: false,
  birth: {
    maxCPUFloor: 750,
    ranges: [pair(4096), pair(4096, 8192), pair(1024, 2048), pair(1024), pair(1536, 8192)],
  },
};

test('automatic start preserves both ceilings and chooses an actual published pair', () => {
  const draft = Object.freeze({ ...cpu(1500, 2750), ...pair(4096, 8192) });
  const small = { ...cpu(500, 2750), ...pair(1536, 8192) };
  assert.deepEqual(smallerStart(draft, false, policy), small);
  assert.equal(smallerStart(small, false, policy), undefined);
});

test('a fixed draft can shrink both caps but cannot cross the qualified CPU floor', () => {
  const draft = { ...cpu(2000), ...pair(4096) };
  const small = { ...cpu(750), ...pair(1024) };
  assert.deepEqual(smallerStart(draft, true, policy), small);
  assert.equal(smallerStart(small, true, policy), undefined);
});

test('new release limits replace the old floor without inheriting a site preset', () => {
  const limits = { ...cpu(250, 1500), ...pair(512, 3072) };
  const draft = { ...cpu(1500), ...pair(3072) };
  const birth = { maxCPUFloor: 250, ranges: [pair(512), pair(3072)] };
  assert.deepEqual(smallerStart(draft, true, { ...policy, limits, birth }), {
    ...cpu(250),
    ...pair(512),
  });
});

test('a stale selection, invalid pair or existing instance cannot be resized by a shortcut', () => {
  const draft = { ...cpu(1500), ...pair(4096) };
  const birth = { ...policy.birth, ranges: [pair(4096), pair(1025)] };
  assert.equal(smallerStart(draft, true, { ...policy, birth }), undefined);
  assert.equal(smallerStart(draft, true, { ...policy, birth: undefined }), undefined);
  assert.equal(smallerStart(draft, true, { ...policy, cpuLocked: true }), undefined);
  assert.equal(smallerStart(draft, true, { ...policy, memoryTargets: [4096] }), undefined);
  assert.equal(smallerStart({ ...draft, ...pair(2048) }, true, policy), undefined);
  assert.equal(smallerStart({ ...draft, ...cpu(500) }, true, policy), undefined);
});

test('a fixed memory release can still lower CPU without changing the memory commitment', () => {
  const limits = { ...cpu(500, 4000), ...pair(3072) };
  const birth = { maxCPUFloor: 1000, ranges: [pair(3072)] };
  const draft = { ...cpu(1250, 3000), ...pair(3072) };
  assert.deepEqual(smallerStart(draft, false, { ...policy, limits, birth }), {
    ...cpu(500, 3000),
    ...pair(3072),
  });
});
