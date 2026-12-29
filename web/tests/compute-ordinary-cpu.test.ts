import assert from 'node:assert/strict';
import test from 'node:test';
import type { PostgresRuntime } from '../src/api.ts';
import {
  availabilityLabel,
  birthChoices,
  canCreateRuntime,
  computeChoiceLabel,
  computeInputHints,
  computeRequest,
  cpuTracks,
  defaultBirthBounds,
  editingEqualRange,
  editSizingField,
  memoryChoicesForMode,
  rememberedSizing,
  sizingIssue,
  sizingModes,
  sizingSummary,
  sizingTransition,
  smallerStart,
  validBirthSizing,
} from '../src/features/compute/sizing.ts';

const cpu = (n: number) => ({ min_cpu_milli: n, max_cpu_milli: n });
const ram = (min: number, max = min) => ({ min_memory_mib: min, max_memory_mib: max });
const limits = { ...cpu(500), max_cpu_milli: 3000, ...ram(1024, 8192) };
const fixedPairs = [ram(1024), ram(2048), ram(4096)];
const elasticPairs = [ram(1024, 2048), ram(1024, 4096), ram(2048, 4096)];
const fixed = { ...cpu(1500), ...ram(2048) };
const elastic = { ...cpu(1500), ...ram(2048, 4096) };
const runtime: PostgresRuntime = {
  postgres_version: 17,
  region_id: 'test',
  flavor_id: 'ordinary',
  create_enabled: true,
  fixed_cpu_only: true,
  memory_scaling: 'vm_and_postgres',
  cpu_step_milli: 500,
  min_selectable_max_cpu_milli: 1000,
  bounds: limits,
  default_bounds: elastic,
  memory_slot_mib: 512,
  memory_birth_ranges: [...fixedPairs, ...elasticPairs],
};
const birth = birthChoices(runtime);
const policy = { limits, memoryStep: runtime.memory_slot_mib, cpuLocked: false, birth };

test('a single CPU offer requires a real default, CPU quantum, floor and memory pairs', () => {
  assert.ok(birth.memoryOnly);
  assert.ok(canCreateRuntime(runtime));
  assert.deepEqual(defaultBirthBounds(runtime), elastic);
  assert.deepEqual(defaultBirthBounds(runtime, fixed), fixed);
  assert.match(availabilityLabel(runtime), /自选固定 CPU，内存可自动伸缩/);
  assert.match(computeChoiceLabel(runtime), /1–3 vCPU/);
  for (const unavailable of [
    { default_bounds: undefined },
    { default_bounds: { ...elastic, max_cpu_milli: 2000 } },
    { default_bounds: { ...elastic, ...ram(2048, 8192) } },
    { cpu_step_milli: undefined },
    { min_selectable_max_cpu_milli: undefined },
    { memory_birth_ranges: undefined },
    { memory_birth_ranges: [] },
    { create_enabled: false },
  ])
    assert.equal(canCreateRuntime({ ...runtime, ...unavailable }), false);
});

test('both memory modes use one CPU track and mirror exact input without rounding', () => {
  for (const pin of [false, true]) {
    const start = pin ? fixed : elastic;
    assert.deepEqual(cpuTracks(start, limits, pin, birth), [
      { key: 'min_cpu_milli', label: '固定算力', min: 1000, max: 3000, step: 500 },
    ]);
    for (const n of [1000, 2000, 3000]) {
      const next = editSizingField(start, 'min_cpu_milli', n, pin, birth);
      assert.deepEqual(next, { ...start, ...cpu(n) });
      assert.deepEqual(computeRequest(next), next);
      assert.ok(validBirthSizing(next, runtime));
    }
    for (const n of [NaN, 0, 500, 1250, 3500]) {
      const invalid = editSizingField(start, 'min_cpu_milli', n, pin, birth);
      assert.deepEqual(invalid, { ...start, ...cpu(n) });
      assert.equal(validBirthSizing(invalid, runtime), false);
      assert.deepEqual(cpuTracks(invalid, limits, pin, birth), []);
    }
  }
  const unequal = { ...elastic, max_cpu_milli: 2000 };
  assert.equal(validBirthSizing(unequal, runtime), false);
  assert.deepEqual(cpuTracks(unequal, limits, false, birth), []);
  assert.deepEqual(editSizingField(fixed, 'min_memory_mib', 4096, true, birth), {
    ...fixed,
    ...ram(4096),
  });
  assert.equal(sizingSummary(elastic), '自动伸缩（仅内存） · 1.5 vCPU / 2–4 GiB');
});

test('only published nonconstant memory pairs qualify for memory autoscaling', () => {
  assert.deepEqual(sizingModes(limits, false, birth), { fixed: true, auto: true });
  assert.deepEqual(
    memoryChoicesForMode(birth.ranges, false, limits, birth.fixedCPUOnly),
    elasticPairs,
  );
  assert.deepEqual(
    memoryChoicesForMode(birth.ranges, true, limits, birth.fixedCPUOnly),
    fixedPairs,
  );
  const pinned = { ...runtime, default_bounds: fixed, memory_birth_ranges: fixedPairs };
  assert.ok(canCreateRuntime(pinned));
  assert.deepEqual(sizingModes(limits, false, birthChoices(pinned)), { fixed: true, auto: false });
  assert.deepEqual(sizingModes(limits, false, { ...birth, ranges: elasticPairs }), {
    fixed: false,
    auto: true,
  });
  assert.equal(rememberedSizing(fixed, false, policy), undefined);
  assert.equal(validBirthSizing({ ...elastic, ...ram(1024, 8192) }, runtime), false);
  const hints = computeInputHints([runtime], { ...runtime, flavor_id: 'another' });
  assert.deepEqual(hints.auto, { cpu: [1000, 3000], ranges: elasticPairs });
  assert.deepEqual(hints.fixed, { cpu: [1000, 3000], ranges: fixedPairs });
});

test('mode changes preserve the latest CPU, restore each memory draft and flag increases', () => {
  const first = sizingTransition(fixed, true, {}, policy);
  assert.ok(first);
  assert.deepEqual(first.value, elastic);
  assert.equal(first.increase, true);
  const changed = editSizingField(first.value, 'min_cpu_milli', 2000, false, birth);
  const smaller = smallerStart(changed, false, policy);
  assert.deepEqual(smaller, { ...cpu(2000), ...ram(1024, 4096) });
  assert.ok(smaller);
  const pinned = sizingTransition(smaller, false, first.drafts, policy);
  assert.ok(pinned);
  assert.deepEqual(pinned.value, { ...fixed, ...cpu(2000) });
  assert.equal(pinned.increase, false);
  const revised = editSizingField(pinned.value, 'min_cpu_milli', 2500, true, birth);
  const back = sizingTransition(revised, true, pinned.drafts, policy);
  assert.deepEqual(back?.value, { ...cpu(2500), ...ram(1024, 4096) });
  assert.equal(back?.increase, true);
  assert.deepEqual(smallerStart(revised, true, policy), { ...cpu(2500), ...ram(1024) });
});

test('typing equal memory endpoints stays an invalid draft until corrected or explicitly pinned', () => {
  const equal = editSizingField(elastic, 'max_memory_mib', 2048, false, birth);
  assert.ok(editingEqualRange(equal));
  assert.deepEqual(computeRequest(equal), fixed);
  assert.equal(validBirthSizing(equal, runtime), false);
  assert.equal(sizingIssue(equal, limits, 512, undefined, false, birth)?.field, 'memory');
  assert.equal(validBirthSizing(fixed, runtime), true);
  const moved = editSizingField(equal, 'min_cpu_milli', 2500, false, birth);
  assert.ok(editingEqualRange(moved));
  assert.equal(validBirthSizing(moved, runtime), false);
  assert.deepEqual(sizingTransition(moved, false, {}, policy)?.value, { ...fixed, ...cpu(2500) });
  const corrected = editSizingField(moved, 'min_memory_mib', 1024, false, birth);
  assert.deepEqual(corrected, { ...cpu(2500), ...ram(1024, 2048) });
  assert.ok(validBirthSizing(corrected, runtime));
  const withdrawn = { ...policy, birth: { ...birth, ranges: [ram(1024), ...elasticPairs] } };
  assert.equal(sizingTransition(equal, false, {}, withdrawn), undefined);
});

test('compact remains fixed and a CPU scaling offer keeps both handles and independent edits', () => {
  const compact = {
    ...runtime,
    memory_scaling: 'fixed' as const,
    bounds: { ...limits, ...ram(2048) },
    memory_birth_ranges: [ram(2048)],
    default_bounds: fixed,
    cpu_step_milli: undefined,
  };
  assert.ok(canCreateRuntime(compact));
  assert.deepEqual(sizingModes(compact.bounds, false, birthChoices(compact)), {
    fixed: true,
    auto: false,
  });
  const dual = birthChoices({ ...runtime, fixed_cpu_only: false });
  const split = editSizingField(fixed, 'max_cpu_milli', 2500, false, dual);
  assert.deepEqual(split, { ...fixed, max_cpu_milli: 2500 });
  assert.equal(cpuTracks(split, limits, false, dual).length, 2);
  assert.deepEqual(rememberedSizing(fixed, false, { ...policy, birth: dual }), fixed);
});
