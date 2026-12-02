import type { PostgresRuntime } from '../../api';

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
