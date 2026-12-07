import type { Capabilities, MemoryBirthRange, PostgresRuntime } from '../../api';

export type Bounds = PostgresRuntime['bounds'];
export type EndpointSizing =
  | { kind: 'legacy' | 'unavailable' }
  | { kind: 'managed'; bounds: Bounds; memory_slot_mib: number; memory_targets_mib: number[] };

export function fixedBounds(value: Bounds): Bounds {
  return { ...value, max_cpu_milli: value.min_cpu_milli, max_memory_mib: value.min_memory_mib };
}

export function validSizing(
  value: Bounds,
  limits: Bounds,
  memoryStep: number,
  memoryTargets?: number[],
  cpuLocked = false,
) {
  const {
    min_cpu_milli: lowCPU,
    max_cpu_milli: highCPU,
    min_memory_mib: lowMem,
    max_memory_mib: highMem,
  } = value;
  return (
    [lowCPU, highCPU, lowMem, highMem].every((v) => Number.isSafeInteger(v) && v > 0) &&
    limits.min_cpu_milli <= lowCPU &&
    lowCPU <= highCPU &&
    highCPU <= limits.max_cpu_milli &&
    lowCPU % 250 === 0 &&
    highCPU % 250 === 0 &&
    (!cpuLocked || (lowCPU === limits.min_cpu_milli && highCPU === limits.max_cpu_milli)) &&
    limits.min_memory_mib <= lowMem &&
    lowMem <= highMem &&
    highMem <= limits.max_memory_mib &&
    lowMem % memoryStep === 0 &&
    highMem % memoryStep === 0 &&
    (!memoryTargets || memoryTargets.some((v) => v >= lowMem && v <= highMem))
  );
}

export function publishedComputeChoices(
  capabilities: Pick<Capabilities, 'compute_flavors' | 'postgres_runtimes'> | null,
  project?: { postgres_version: number; region_id: string },
): PostgresRuntime[] {
  const choices = capabilities?.compute_flavors?.length
    ? capabilities.compute_flavors
    : (capabilities?.postgres_runtimes ?? []);
  return project
    ? choices.filter(
        (item) =>
          item.postgres_version === project.postgres_version &&
          item.region_id === project.region_id,
      )
    : choices;
}

export function computeChoiceLabel(runtime: PostgresRuntime): string {
  const { min_cpu_milli, max_cpu_milli, min_memory_mib, max_memory_mib } = runtime.bounds;
  const range = (low: number, high: number, unit: number) =>
    low === high ? String(low / unit) : [low / unit, high / unit].join('–');
  return [
    'PostgreSQL ' + runtime.postgres_version,
    runtime.region_id,
    range(min_cpu_milli, max_cpu_milli, 1000) +
      ' vCPU / ' +
      range(min_memory_mib, max_memory_mib, 1024) +
      ' GiB',
    runtime.flavor_id,
  ]
    .filter(Boolean)
    .join(' · ');
}

export function birthChoices(runtime: PostgresRuntime) {
  const limits = runtime.bounds;
  const { min_memory_mib, max_memory_mib } = limits;
  const maxCPUFloor = runtime.min_selectable_max_cpu_milli ?? limits.max_cpu_milli;
  const ranges = (runtime.memory_birth_ranges ?? [{ min_memory_mib, max_memory_mib }]).filter(
    (pair) => validSizing({ ...limits, ...pair }, limits, runtime.memory_slot_mib),
  );
  const validFloor =
    Number.isSafeInteger(maxCPUFloor) &&
    maxCPUFloor % 250 === 0 &&
    maxCPUFloor >= limits.min_cpu_milli &&
    maxCPUFloor <= limits.max_cpu_milli;
  return { ranges: validFloor ? ranges : [], maxCPUFloor };
}

export function matchesBirthRange(value: Bounds, choices: MemoryBirthRange[]) {
  return choices.some(
    (p) => value.min_memory_mib === p.min_memory_mib && value.max_memory_mib === p.max_memory_mib,
  );
}

export function canCreateRuntime(runtime: PostgresRuntime) {
  if (runtime.memory_scaling === 'fixed') {
    const bounds = runtime.bounds;
    return (
      runtime.create_enabled &&
      bounds.min_memory_mib === bounds.max_memory_mib &&
      validBirthSizing(bounds, runtime)
    );
  }
  return (
    runtime.create_enabled &&
    (runtime.memory_scaling !== 'vm_and_postgres' || birthChoices(runtime).ranges.length > 0)
  );
}

export function defaultBirthBounds(runtime: PostgresRuntime): Bounds {
  if (runtime.memory_scaling !== 'vm_and_postgres') return runtime.bounds;
  const { ranges } = birthChoices(runtime);
  if (!ranges.length || matchesBirthRange(runtime.bounds, ranges)) return runtime.bounds;
  return { ...runtime.bounds, ...ranges[0] };
}

export function validBirthSizing(value: Bounds, runtime: PostgresRuntime) {
  const { ranges, maxCPUFloor } = birthChoices(runtime);
  return (
    validSizing(value, runtime.bounds, runtime.memory_slot_mib) &&
    value.max_cpu_milli >= maxCPUFloor &&
    matchesBirthRange(value, ranges)
  );
}

export function memoryChoicesForMode(ranges: MemoryBirthRange[], fixed: boolean, limits: Bounds) {
  const cpuCanScale = limits.min_cpu_milli < limits.max_cpu_milli;
  return ranges.filter((p) =>
    fixed
      ? p.min_memory_mib === p.max_memory_mib
      : cpuCanScale || p.min_memory_mib !== p.max_memory_mib,
  );
}
