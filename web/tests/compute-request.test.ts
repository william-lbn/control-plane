import assert from 'node:assert/strict';
import test from 'node:test';
import type { PostgresRuntime } from '../src/api.ts';
import {
  birthChoices,
  canCreateRuntime,
  computeRequest,
  defaultBirthBounds,
  matchingComputeChoices,
  sizingModes,
  validBirthSizing,
} from '../src/features/compute/sizing.ts';

const cpu = (min: number, max = min) => ({ min_cpu_milli: min, max_cpu_milli: max });
const ram = (min: number, max = min) => ({ min_memory_mib: min, max_memory_mib: max });
const compact: PostgresRuntime = {
  postgres_version: 17,
  region_id: 'east',
  flavor_id: 'small',
  create_enabled: true,
  bounds: { ...cpu(500, 1000), ...ram(1024) },
  memory_slot_mib: 16,
  memory_scaling: 'fixed',
  fixed_cpu_only: true,
  min_selectable_max_cpu_milli: 500,
  memory_birth_ranges: [ram(1024)],
  default_bounds: { ...cpu(500), ...ram(1024) },
};
const elastic: PostgresRuntime = {
  ...compact,
  flavor_id: 'general',
  memory_scaling: 'vm_and_postgres',
  fixed_cpu_only: false,
  bounds: { ...cpu(500, 4000), ...ram(1024, 8192) },
  memory_slot_mib: 512,
  memory_birth_ranges: [ram(1024), ram(1536), ram(1536, 4096), ram(8192)],
};

test('compact offers several fixed CPU choices and no elastic CPU promise', () => {
  assert.ok(canCreateRuntime(compact));
  assert.deepEqual(sizingModes(compact.bounds, false, birthChoices(compact)), {
    fixed: true,
    auto: false,
  });
  for (const v of [500, 750, 1000]) {
    const draft = { ...cpu(v), ...ram(1024) };
    assert.ok(validBirthSizing(draft, compact));
    assert.deepEqual(defaultBirthBounds(compact, draft), draft);
  }
  assert.equal(validBirthSizing(compact.bounds, compact), false);
  assert.equal(canCreateRuntime({ ...compact, default_bounds: undefined }), false);
  assert.equal(canCreateRuntime({ ...compact, default_bounds: compact.bounds }), false);
});

test('fixed and elastic inputs serialize only the four selected values without defaults', () => {
  for (const wanted of [
    { ...cpu(750), ...ram(1536) },
    { ...cpu(750, 3250), ...ram(1536, 4096) },
    { ...cpu(4000), ...ram(8192) },
  ]) {
    assert.ok(validBirthSizing(wanted, elastic));
    const input = {
      ...wanted,
      region_id: 'unexpected',
      flavor_id: 'ignored',
      bounds: elastic.bounds,
    };
    const sent = computeRequest(input);
    assert.deepEqual(JSON.parse(JSON.stringify(sent)), wanted);
    input.max_cpu_milli = 0;
    assert.deepEqual(sent, wanted);
  }
});

test('manual memory requires a qualified pair with no rounding to the nearest option', () => {
  for (const memory of [ram(1025), ram(2048), ram(1024, 4096), ram(4096, 1536)]) {
    assert.equal(validBirthSizing({ ...cpu(750), ...memory }, elastic), false);
  }
  for (const value of [0, 499, 501, NaN, Infinity, 4250]) {
    assert.equal(validBirthSizing({ ...cpu(value), ...ram(1536) }, elastic), false);
  }
});

test('alternative choices preserve exact size and never change region or PG version', () => {
  const wanted = Object.freeze({ ...cpu(750, 1250), ...ram(1536, 4096) });
  const alternatives = matchingComputeChoices(
    [
      compact,
      elastic,
      { ...elastic, region_id: 'west' },
      { ...elastic, postgres_version: 18 },
      { ...elastic, create_enabled: false },
      { ...elastic, memory_birth_ranges: [] },
    ],
    compact,
    wanted,
  );
  assert.deepEqual(alternatives, [elastic]);
  assert.deepEqual(computeRequest(wanted), wanted);
  assert.deepEqual(
    matchingComputeChoices([compact, elastic], compact, { ...wanted, max_memory_mib: 8192 }),
    [],
  );
});
