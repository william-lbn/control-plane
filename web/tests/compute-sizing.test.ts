import assert from 'node:assert/strict';
import test from 'node:test';
import { fixedBounds, validSizing } from '../src/features/compute/sizing.ts';

const envelope = {
  min_cpu_milli: 500,
  max_cpu_milli: 4000,
  min_memory_mib: 1024,
  max_memory_mib: 8192,
};

test('a fixed size preserves its independent CPU and RAM units within the admitted range', () => {
  for (const [cpu, memory] of [
    [500, 1024],
    [4000, 8192],
    [1000, 8192],
  ]) {
    const fixed = fixedBounds({ ...envelope, min_cpu_milli: cpu, min_memory_mib: memory });
    assert.deepEqual(fixed, {
      min_cpu_milli: cpu,
      max_cpu_milli: cpu,
      min_memory_mib: memory,
      max_memory_mib: memory,
    });
    assert.ok(validSizing(fixed, envelope, 1024));
  }
});

test('automatic ranges respect steps, bounds and reachable original targets', () => {
  assert.ok(validSizing(envelope, envelope, 1024, [1024, 8192], true));
  for (const patch of [
    { min_cpu_milli: 125 },
    { min_cpu_milli: 505 },
    { max_cpu_milli: 5000 },
    { max_memory_mib: 7372.8 },
    { min_memory_mib: 8192, max_memory_mib: 1024 },
  ]) {
    assert.equal(validSizing({ ...envelope, ...patch }, envelope, 1024), false);
  }
  assert.equal(
    validSizing(
      { ...envelope, min_memory_mib: 2048, max_memory_mib: 4096 },
      envelope,
      1024,
      [1024, 8192],
    ),
    false,
  );
  assert.equal(
    validSizing({ ...envelope, min_cpu_milli: 2000 }, envelope, 1024, [8192], true),
    false,
  );
});
