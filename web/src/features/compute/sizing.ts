import type { Capabilities, PostgresRuntime } from '../../api';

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
