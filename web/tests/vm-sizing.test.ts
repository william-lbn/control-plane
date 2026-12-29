import assert from 'node:assert/strict';
import test from 'node:test';
import type { PostgresRuntime } from '../src/api';
import {
  canCreateRuntime,
  computeRequest,
  defaultBirthBounds,
} from '../src/features/compute/sizing.ts';
import { vmChoices, vmChoiceKey } from '../src/features/compute/vmSizing.ts';
import { validLegacyBounds } from '../src/features/projects/endpointDefaults.ts';

const initial = {
  min_cpu_milli: 1000,
  max_cpu_milli: 2000,
  min_memory_mib: 1024,
  max_memory_mib: 3072,
};
const small = {
  min_cpu_milli: 250,
  max_cpu_milli: 500,
  min_memory_mib: 1024,
  max_memory_mib: 2048,
};
const fixed = { ...small, max_cpu_milli: 250, max_memory_mib: 1024 };
const vm: PostgresRuntime = {
  memory_scaling: 'vm',
  create_enabled: true,
  bounds: initial,
  region_id: 'region',
  postgres_version: 16,
  memory_slot_mib: 1024,
  vm_size_options: [small, fixed, initial],
};
test('initial VM sizes never prevent a user from choosing smaller listed ranges or fixed sizes', () => {
  assert.equal(canCreateRuntime(vm), true);
  assert.deepEqual(defaultBirthBounds(vm), initial);
  for (const value of [small, fixed, initial]) {
    assert.equal(validLegacyBounds(value, vm), true);
    assert.deepEqual(defaultBirthBounds(vm, value), value);
    assert.equal(vmChoiceKey(value), vmChoiceKey({ ...value }));
    assert.deepEqual(computeRequest(Object.assign({ unrelated: 'ignore' }, value)), value);
  }
});
test('independently legal numbers cannot be rearranged across coupled profiles', () => {
  for (const value of [
    { ...small, max_memory_mib: fixed.max_memory_mib },
    { ...initial, min_cpu_milli: 1250 },
    { ...initial, min_cpu_milli: NaN },
  ])
    assert.equal(validLegacyBounds(value, vm), false);
  assert.equal(validLegacyBounds(small, { ...vm, vm_size_options: [initial] }), false);
});
test('a corrupt, ambiguous or withdrawn VM offer never falls back to free entry', () => {
  for (const list of [
    [],
    [initial, initial],
    [small],
    [initial, { ...small, min_memory_mib: 1 }],
    [initial, { ...small, min_cpu_milli: NaN }],
  ]) {
    const current = { ...vm, vm_size_options: list };
    assert.equal(canCreateRuntime(current), false);
    assert.equal(validLegacyBounds(initial, current), false);
  }
  assert.equal(validLegacyBounds(small, { ...vm, create_enabled: false }), false);
  assert.deepEqual(vmChoices({ ...vm, memory_scaling: 'vm_and_postgres' }), []);
});
test('older VM APIs without options leave paired admission to the server while checking order and memory slots', () => {
  const old = { ...vm, vm_size_options: undefined };
  assert.equal(validLegacyBounds(small, old), true);
  for (const bad of [
    { max_cpu_milli: 1 },
    { min_memory_mib: 1025 },
    { min_cpu_milli: 2.5 },
    { max_memory_mib: 0 },
  ]) {
    assert.equal(validLegacyBounds({ ...small, ...bad }, old), false);
  }
});
