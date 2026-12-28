import assert from 'node:assert/strict';
import test from 'node:test';
import type { PostgresRuntime } from '../src/api.ts';
import {
  computeInputHints,
  computeRequest,
  matchingComputeChoices,
  validBirthSizing,
} from '../src/features/compute/sizing.ts';

function fixed(cpu: number, mib: number) {
  return { min_cpu_milli: cpu, max_cpu_milli: cpu, min_memory_mib: mib, max_memory_mib: mib };
}
function offer(id: string, cpu: number, mib: number): PostgresRuntime {
  return {
    postgres_version: 18,
    region_id: 'west',
    flavor_id: id,
    create_enabled: true,
    memory_scaling: 'fixed',
    fixed_cpu_only: true,
    memory_slot_mib: 16,
    bounds: fixed(cpu, mib),
    default_bounds: fixed(cpu, mib),
  };
}

test('input hints honor product version region and current availability', () => {
  const active = offer('start', 500, 1024);
  const peer = offer('medium', 750, 1536);
  const choices = [
    active,
    peer,
    { ...offer('other-pg', 1000, 1024), postgres_version: 17 },
    { ...offer('other-region', 1500, 4096), region_id: 'north' },
    { ...offer('disabled', 2000, 4096), create_enabled: false },
    { ...offer('no-evidence', 250, 512), memory_birth_ranges: [] },
  ];
  const hints = computeInputHints(choices, active);
  assert.deepEqual(hints.fixed.cpu, [750]);
  assert.deepEqual(hints.fixed.ranges, [{ min_memory_mib: 1536, max_memory_mib: 1536 }]);
  assert.deepEqual(hints.auto, { cpu: [], ranges: [] });
});

test('per field hints do not qualify a combined order', () => {
  const active = offer('start', 500, 1024);
  const rows = [offer('one', 750, 1536), offer('two', 1000, 2048)];
  const entered = fixed(750, 2048);
  assert.ok(!validBirthSizing(entered, active));
  assert.deepEqual(matchingComputeChoices(rows, active, entered), []);
  assert.deepEqual(matchingComputeChoices(rows, active, fixed(825, 1536)), []);
});

test('a withdrawn flavor can only be replaced with the exact typed request', () => {
  const old = { ...offer('prior', 500, 1024), create_enabled: false };
  const choices = [offer('precise', 500, 1024), offer('larger', 750, 1024)];
  const input = Object.freeze(fixed(500, 1024));
  assert.deepEqual(matchingComputeChoices(choices, old, input), [choices[0]]);
  assert.deepEqual(computeRequest(input), fixed(500, 1024));
});

test('elastic suggestions keep the requested ceilings and accepted pairs', () => {
  const active = offer('small', 500, 1024);
  const bounds = {
    min_cpu_milli: 500,
    max_cpu_milli: 4000,
    min_memory_mib: 1024,
    max_memory_mib: 8192,
  };
  const pair = { min_memory_mib: 1536, max_memory_mib: 4096 };
  const row: PostgresRuntime = {
    postgres_version: 18,
    region_id: active.region_id,
    flavor_id: 'elastic',
    create_enabled: true,
    memory_scaling: 'vm_and_postgres',
    bounds,
    memory_slot_mib: 512,
    min_selectable_max_cpu_milli: 1000,
    memory_birth_ranges: [pair],
  };
  const hints = computeInputHints([row], active);
  assert.deepEqual(hints.fixed.cpu, []);
  assert.deepEqual(hints.auto.ranges, [pair]);
  const input = { min_cpu_milli: 750, max_cpu_milli: 2250, ...pair };
  assert.deepEqual(matchingComputeChoices([row], active, input), [row]);
  assert.deepEqual(matchingComputeChoices([row], active, { ...input, max_memory_mib: 3584 }), []);
  assert.deepEqual(computeRequest(input), input);
});
