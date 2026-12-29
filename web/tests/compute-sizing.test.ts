import assert from 'node:assert/strict';
import test from 'node:test';
import {
  availabilityLabel,
  birthChoices,
  canCreateRuntime,
  defaultBirthBounds,
  memoryChoicesForMode,
  validBirthSizing,
  computeChoiceLabel,
  fixedBounds,
  publishedComputeChoices,
  sizingIssue,
  sizingModes,
  sizingSummary,
  usesPublishedBounds,
  validSizing,
} from '../src/features/compute/sizing.ts';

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

test('project and branch endpoint creation resolve the same published versions, regions and sizes', () => {
  const row = {
    postgres_version: 17,
    region_id: 'a',
    create_enabled: true,
    memory_scaling: 'vm_and_postgres' as const,
    bounds: envelope,
    memory_slot_mib: 1024,
  };
  const named = { ...row, flavor_id: 'balanced' };
  const elsewhere = { ...named, region_id: 'b' };
  const newer = { ...named, postgres_version: 18 };
  const caps = { compute_flavors: [named, elsewhere, newer], postgres_runtimes: [row] };
  assert.deepEqual(publishedComputeChoices(caps), [named, elsewhere, newer]);
  assert.deepEqual(publishedComputeChoices(caps, row), [named]);
  assert.deepEqual(
    publishedComputeChoices({ compute_flavors: [], postgres_runtimes: [row] }, row),
    [row],
  );
  assert.deepEqual(publishedComputeChoices(caps, { ...row, region_id: 'absent' }), []);
  assert.deepEqual(publishedComputeChoices(null, row), []);
  assert.deepEqual(publishedComputeChoices({}, row), []);
  assert.match(computeChoiceLabel(named), /0\.5–4 vCPU \/ 1–8 GiB/);
  assert.match(
    computeChoiceLabel({
      ...row,
      bounds: {
        min_cpu_milli: 4000,
        max_cpu_milli: 4000,
        min_memory_mib: 8192,
        max_memory_mib: 8192,
      },
    }),
    /4 vCPU \/ 8 GiB$/,
  );
});

test('birth uses exact published pairs and the host budget for maximum CPU', () => {
  const full = { min_memory_mib: 1024, max_memory_mib: 8192 };
  const low = { min_memory_mib: 1024, max_memory_mib: 1024 };
  const high = { min_memory_mib: 8192, max_memory_mib: 8192 };
  const runtime = {
    region_id: 'test',
    postgres_version: 17,
    memory_scaling: 'vm_and_postgres' as const,
    create_enabled: true,
    bounds: envelope,
    memory_slot_mib: 1024,
    min_selectable_max_cpu_milli: 1000,
    memory_birth_ranges: [low, high, full],
  };
  const fixed = { ...envelope, min_cpu_milli: 1000, max_cpu_milli: 1000, ...high };
  assert.ok(validBirthSizing(fixed, runtime));
  assert.equal(
    validBirthSizing({ ...fixed, min_cpu_milli: 500, max_cpu_milli: 500 }, runtime),
    false,
  );
  assert.equal(validBirthSizing({ ...fixed, min_memory_mib: 2048 }, runtime), false);
  assert.equal(validBirthSizing({ ...fixed, max_cpu_milli: 1001 }, runtime), false);
  assert.ok(validBirthSizing(envelope, runtime));
  assert.deepEqual(memoryChoicesForMode(runtime.memory_birth_ranges, true, envelope), [low, high]);
  assert.deepEqual(
    memoryChoicesForMode(runtime.memory_birth_ranges, false, { ...envelope, min_cpu_milli: 4000 }),
    [full],
  );
  assert.deepEqual(defaultBirthBounds({ ...runtime, memory_birth_ranges: [high] }), {
    ...envelope,
    ...high,
  });
  const legacy = {
    ...runtime,
    memory_birth_ranges: undefined,
    min_selectable_max_cpu_milli: undefined,
  };
  assert.deepEqual(birthChoices(legacy), { ranges: [full], maxCPUFloor: 4000 });
  assert.equal(validBirthSizing(fixed, legacy), false);
  assert.equal(canCreateRuntime({ ...runtime, memory_birth_ranges: [] }), false);
  assert.equal(canCreateRuntime({ ...runtime, min_selectable_max_cpu_milli: 125 }), false);
  assert.equal(
    canCreateRuntime({
      ...runtime,
      memory_birth_ranges: [{ min_memory_mib: 1, max_memory_mib: 2 }],
    }),
    false,
  );
});

test('the summary reports the selected CPU and memory ranges independently', () => {
  assert.equal(sizingSummary(fixedBounds(envelope)), '固定规格 · 0.5 vCPU / 1 GiB');
  assert.equal(sizingSummary(envelope), '自动伸缩 · 0.5–4 vCPU / 1–8 GiB');
  const cpuOnly = { ...envelope, min_memory_mib: 8192 };
  const memoryOnly = { ...envelope, max_cpu_milli: 500 };
  assert.equal(sizingSummary(cpuOnly), '自动伸缩（仅 CPU） · 0.5–4 vCPU / 8 GiB');
  assert.equal(sizingSummary(memoryOnly), '自动伸缩（仅内存） · 0.5 vCPU / 1–8 GiB');
});

test('a fixed memory catalog can expose a fixed machine or an adjustable CPU', () => {
  const bounds = fixedBounds(envelope);
  const fixed = {
    region_id: 'test',
    postgres_version: 17,
    memory_scaling: 'fixed' as const,
    create_enabled: true,
    bounds,
    memory_slot_mib: 1024,
    memory_birth_ranges: [{ min_memory_mib: 1024, max_memory_mib: 1024 }],
    min_selectable_max_cpu_milli: 500,
  };
  assert.equal(usesPublishedBounds(fixed), true);
  assert.equal(availabilityLabel(fixed), ' · 固定内存');
  assert.equal(canCreateRuntime(fixed), true);
  assert.deepEqual(sizingModes(bounds, false, birthChoices(fixed)), { fixed: true, auto: false });
  const cpu = { ...fixed, bounds: { ...bounds, max_cpu_milli: 4000 } };
  assert.deepEqual(sizingModes(cpu.bounds, false, birthChoices(cpu)), { fixed: true, auto: true });
  assert.equal(validBirthSizing(cpu.bounds, cpu), true);
  assert.equal(validBirthSizing({ ...cpu.bounds, max_memory_mib: 8192 }, cpu), false);
  assert.equal(canCreateRuntime({ ...fixed, bounds: envelope }), false);
  assert.equal(canCreateRuntime({ ...cpu, memory_birth_ranges: [] }), false);
  assert.equal(availabilityLabel({ ...cpu, create_enabled: false }), ' · 暂不可创建');
  assert.equal(usesPublishedBounds({ ...cpu, memory_scaling: 'vm' }), false);
});

test('creation explains a CPU floor and rejects unpublished memory combinations', () => {
  const birth = {
    ranges: [{ min_memory_mib: 1024, max_memory_mib: 8192 }],
    maxCPUFloor: 2000,
  };
  const issue = (patch: Partial<typeof envelope>) =>
    sizingIssue({ ...envelope, ...patch }, envelope, 1024, undefined, false, birth);
  assert.deepEqual(sizingModes(envelope, false, birth), { fixed: false, auto: true });
  const defaults = { ...envelope, min_cpu_milli: 1000, max_cpu_milli: 2000 };
  const runtime = {
    region_id: 'test',
    postgres_version: 17,
    create_enabled: true,
    memory_scaling: 'vm_and_postgres' as const,
    bounds: envelope,
    default_bounds: defaults,
    memory_slot_mib: 1024,
    memory_birth_ranges: birth.ranges,
    min_selectable_max_cpu_milli: birth.maxCPUFloor,
  };
  assert.ok(canCreateRuntime(runtime));
  assert.deepEqual(defaultBirthBounds(runtime), defaults);
  assert.deepEqual(defaultBirthBounds(runtime, envelope), envelope);
  const invalid = { ...defaults, max_memory_mib: 4096 };
  assert.deepEqual(defaultBirthBounds(runtime, invalid), defaults);
  assert.equal(canCreateRuntime({ ...runtime, default_bounds: invalid }), false);
  assert.equal(validBirthSizing({ ...envelope, max_cpu_milli: 3000 }, runtime), true);
  assert.deepEqual(issue({ max_cpu_milli: 1000 }), {
    field: 'cpu',
    message: 'CPU 上限至少为 2 vCPU。',
  });
  assert.equal(issue({ max_memory_mib: 4096 })?.field, 'memory');
  assert.equal(issue({}), undefined);
});

test('managed edits distinguish locked CPU, reversed bounds, steps and unreachable targets', () => {
  const targets = [1024, 8192];
  const issue = (patch: Partial<typeof envelope>) =>
    sizingIssue({ ...envelope, ...patch }, envelope, 1024, targets, true);
  assert.deepEqual(sizingModes(envelope, true), { fixed: false, auto: true });
  assert.equal(issue({ min_cpu_milli: 750 })?.field, 'cpu');
  assert.equal(issue({ min_memory_mib: 8192, max_memory_mib: 1024 })?.field, 'memory');
  assert.equal(issue({ min_memory_mib: 1536 })?.field, 'memory');
  assert.deepEqual(issue({ min_memory_mib: 2048, max_memory_mib: 4096 }), {
    field: 'memory',
    message: '范围内至少要包含一个可达内存档位。',
  });
  assert.equal(issue({ max_memory_mib: 1024 }), undefined);
});
