import type { Capabilities, MemoryBirthRange, PostgresRuntime } from '../../api';

export type Bounds = PostgresRuntime['bounds'];
export type EndpointSizing =
  | { kind: 'legacy' | 'unavailable' }
  | { kind: 'managed'; bounds: Bounds; memory_slot_mib: number; memory_targets_mib: number[] };

export function fixedBounds(value: Bounds): Bounds {
  return { ...value, max_cpu_milli: value.min_cpu_milli, max_memory_mib: value.min_memory_mib };
}

// Older catalogs advertise no quantum. The original wire protocol permits quarter cores.
const legacyCpuStepMilli = 250;

export function creationCpuStep(step?: number) {
  if (step === undefined) return legacyCpuStepMilli;
  if (!Number.isSafeInteger(step) || step <= 0) return undefined;
  return step;
}

export type BirthChoices = {
  cpuStepMilli?: number;
  ranges: MemoryBirthRange[];
  maxCPUFloor: number;
  fixedCPUOnly?: boolean;
};

// Never let a native range control silently round a typed or stale value.
// Dragging one end keeps the other end and the selected memory pair intact.
export function cpuTracks(value: Bounds, limits: Bounds, fixed: boolean, birth: BirthChoices) {
  const step = creationCpuStep(birth.cpuStepMilli);
  if (!step || !birth.ranges.length || (birth.fixedCPUOnly && !fixed)) return [];
  const floor = birth.maxCPUFloor;
  const lo = value.min_cpu_milli;
  const hi = value.max_cpu_milli;
  const min = limits.min_cpu_milli;
  const max = limits.max_cpu_milli;
  if (
    ![lo, hi, min, max, floor].every((v) => Number.isSafeInteger(v) && v > 0 && v % step === 0) ||
    !(min <= lo && lo <= hi && min <= floor && floor <= hi && hi <= max) ||
    (fixed && lo !== hi)
  )
    return [];
  if (fixed)
    return floor < max
      ? [{ key: 'min_cpu_milli' as const, label: '固定算力', min: floor, max, step }]
      : [];
  return [
    { key: 'min_cpu_milli' as const, label: '起步算力', min, max: hi, step },
    { key: 'max_cpu_milli' as const, label: '算力上限', min: Math.max(floor, lo), max, step },
  ].filter((track) => track.min < track.max);
}

type SizingIssue = { field: 'cpu' | 'memory'; message: string };

export function sizingIssue(
  value: Bounds,
  limits: Bounds,
  memoryStep: number,
  memoryTargets?: number[],
  cpuLocked = false,
  birth?: BirthChoices,
  publishedStep?: number,
): SizingIssue | undefined {
  const {
    min_cpu_milli: lowCPU,
    max_cpu_milli: highCPU,
    min_memory_mib: lowMem,
    max_memory_mib: highMem,
  } = value;
  const positive = (v: number) => Number.isSafeInteger(v) && v > 0;
  const step = creationCpuStep(birth ? birth.cpuStepMilli : publishedStep);
  if (cpuLocked && (lowCPU !== limits.min_cpu_milli || highCPU !== limits.max_cpu_milli)) {
    return { field: 'cpu', message: 'CPU 边界与创建时不一致，请刷新实例信息。' };
  }
  if (!cpuLocked && !step)
    return { field: 'cpu', message: '当前预设缺少有效的 CPU 步长，请刷新规格目录。' };
  if (
    ![lowCPU, highCPU].every(positive) ||
    !(limits.min_cpu_milli <= lowCPU && highCPU <= limits.max_cpu_milli) ||
    (!cpuLocked && step !== undefined && (lowCPU % step !== 0 || highCPU % step !== 0))
  ) {
    return {
      field: 'cpu',
      message:
        !cpuLocked && step
          ? `请在允许范围内按 ${step / 1000} vCPU 的步长填写 CPU。`
          : '当前实例的 CPU 边界不可用。',
    };
  }
  if (lowCPU > highCPU) {
    return { field: 'cpu', message: '最小 CPU 不能超过最大 CPU。' };
  }
  if (birth?.fixedCPUOnly && lowCPU !== highCPU) {
    return { field: 'cpu', message: '当前规格支持自选固定 CPU，请将上下限设为相同值。' };
  }
  if (birth && highCPU < birth.maxCPUFloor) {
    return { field: 'cpu', message: `CPU 上限至少为 ${birth.maxCPUFloor / 1000} vCPU。` };
  }
  if (
    ![lowMem, highMem].every(positive) ||
    !(limits.min_memory_mib <= lowMem && highMem <= limits.max_memory_mib) ||
    lowMem % memoryStep !== 0 ||
    highMem % memoryStep !== 0
  ) {
    return { field: 'memory', message: '请输入允许范围内符合步长的内存值。' };
  }
  if (lowMem > highMem) {
    return { field: 'memory', message: '最小内存不能超过最大内存。' };
  }
  if (memoryTargets && !memoryTargets.some((v) => v >= lowMem && v <= highMem)) {
    return { field: 'memory', message: '范围内至少要包含一个可达内存档位。' };
  }
  if (birth && !matchesBirthRange(value, birth.ranges)) {
    return { field: 'memory', message: '请选择此规格支持的内存组合。' };
  }
}

export function validSizing(
  value: Bounds,
  limits: Bounds,
  memoryStep: number,
  memoryTargets?: number[],
  cpuLocked = false,
  cpuStepMilli?: number,
) {
  return !sizingIssue(value, limits, memoryStep, memoryTargets, cpuLocked, undefined, cpuStepMilli);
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

function range(low: number, high: number, unit: number) {
  return low === high ? String(low / unit) : [low / unit, high / unit].join('–');
}

export function resourceRange(bounds: Bounds) {
  const { min_cpu_milli, max_cpu_milli, min_memory_mib, max_memory_mib } = bounds;
  const cpu = range(min_cpu_milli, max_cpu_milli, 1000);
  const memory = range(min_memory_mib, max_memory_mib, 1024);
  return `${cpu} vCPU / ${memory} GiB`;
}

export function isFixedSize(value: Bounds) {
  const cpu = value.min_cpu_milli === value.max_cpu_milli;
  return cpu && value.min_memory_mib === value.max_memory_mib;
}

export function sizingSummary(value: Bounds) {
  return [isFixedSize(value) ? '固定规格' : '自动伸缩', resourceRange(value)].join(' · ');
}

export function computeChoiceLabel(runtime: PostgresRuntime): string {
  return [
    'PostgreSQL ' + runtime.postgres_version,
    runtime.region_id,
    resourceRange(runtime.bounds),
    runtime.flavor_id,
  ]
    .filter(Boolean)
    .join(' · ');
}

export function usesPublishedBounds(runtime: PostgresRuntime) {
  return runtime.memory_scaling === 'vm_and_postgres' || runtime.memory_scaling === 'fixed';
}

export function birthChoices(runtime: PostgresRuntime) {
  const limits = runtime.bounds;
  const { min_memory_mib, max_memory_mib } = limits;
  const step = creationCpuStep(runtime.cpu_step_milli);
  const maxCPUFloor = runtime.min_selectable_max_cpu_milli ?? limits.max_cpu_milli;
  const ranges = (runtime.memory_birth_ranges ?? [{ min_memory_mib, max_memory_mib }]).filter(
    (pair) =>
      (runtime.memory_scaling !== 'fixed' || min_memory_mib === max_memory_mib) &&
      validSizing(
        { ...limits, ...pair },
        limits,
        runtime.memory_slot_mib,
        undefined,
        false,
        runtime.cpu_step_milli,
      ),
  );
  const validFloor =
    Number.isSafeInteger(maxCPUFloor) &&
    step !== undefined &&
    maxCPUFloor % step === 0 &&
    maxCPUFloor >= limits.min_cpu_milli &&
    maxCPUFloor <= limits.max_cpu_milli;
  return {
    ranges: validFloor ? ranges : [],
    maxCPUFloor,
    ...(runtime.cpu_step_milli !== undefined ? { cpuStepMilli: runtime.cpu_step_milli } : {}),
    ...(runtime.fixed_cpu_only ? { fixedCPUOnly: true } : {}),
  };
}

export function matchesBirthRange(value: Bounds, choices: MemoryBirthRange[]) {
  return choices.some(
    (p) => value.min_memory_mib === p.min_memory_mib && value.max_memory_mib === p.max_memory_mib,
  );
}

export function canCreateRuntime(runtime: PostgresRuntime) {
  if (!runtime.create_enabled) return false;
  if (!usesPublishedBounds(runtime)) return true;
  const { ranges } = birthChoices(runtime);
  if (!ranges.length) return false;
  // Never turn an envelope into an order on a fixed-CPU runtime.
  if (runtime.fixed_cpu_only && (!runtime.default_bounds || runtime.memory_scaling !== 'fixed'))
    return false;
  return !runtime.default_bounds || validBirthSizing(runtime.default_bounds, runtime);
}

export function availabilityLabel(runtime: PostgresRuntime) {
  if (!runtime.create_enabled) return ' · 暂不可创建';
  if (!canCreateRuntime(runtime)) return ' · 无可用资源组合';
  if (!usesPublishedBounds(runtime)) return '';
  const { ranges } = birthChoices(runtime);
  if (runtime.fixed_cpu_only) return ' · 自选固定 CPU';
  const variable = ranges.some((pair) => pair.min_memory_mib !== pair.max_memory_mib);
  return variable ? ' · PG 内存自动伸缩' : ' · 固定内存';
}

export function defaultBirthBounds(runtime: PostgresRuntime, draft?: Bounds): Bounds {
  if (!usesPublishedBounds(runtime)) return runtime.bounds;
  if (draft && validBirthSizing(draft, runtime)) return draft;
  if (runtime.default_bounds && validBirthSizing(runtime.default_bounds, runtime)) {
    return runtime.default_bounds;
  }
  const { ranges } = birthChoices(runtime);
  if (!ranges.length || matchesBirthRange(runtime.bounds, ranges)) return runtime.bounds;
  return { ...runtime.bounds, ...ranges[0] };
}

export function validBirthSizing(value: Bounds, runtime: PostgresRuntime) {
  const birth = birthChoices(runtime);
  return !sizingIssue(value, runtime.bounds, runtime.memory_slot_mib, undefined, false, birth);
}

export function memoryChoicesForMode(ranges: MemoryBirthRange[], fixed: boolean, limits: Bounds) {
  const cpuCanScale = limits.min_cpu_milli < limits.max_cpu_milli;
  return ranges.filter((p) =>
    fixed
      ? p.min_memory_mib === p.max_memory_mib
      : cpuCanScale || p.min_memory_mib !== p.max_memory_mib,
  );
}

export function sizingModes(limits: Bounds, cpuLocked: boolean, birth?: BirthChoices) {
  const locked = cpuLocked && limits.min_cpu_milli !== limits.max_cpu_milli;
  const available = (fixed: boolean) =>
    !birth || memoryChoicesForMode(birth.ranges, fixed, limits).length > 0;
  return {
    fixed: !locked && available(true),
    auto: !birth?.fixedCPUOnly && !isFixedSize(limits) && available(false),
  };
}

function peerRuntimes(rows: PostgresRuntime[], active: PostgresRuntime) {
  return rows.filter(
    (row) =>
      row.postgres_version === active.postgres_version &&
      row.region_id === active.region_id &&
      row.flavor_id !== active.flavor_id &&
      usesPublishedBounds(row) &&
      canCreateRuntime(row),
  );
}

// Input hints can span flavors. Admission always uses ONE complete runtime.
// Never combine one flavor's CPU with another one's memory to form a new offer.
export function computeInputHints(rows: PostgresRuntime[], active: PostgresRuntime) {
  const peers = peerRuntimes(rows, active);
  function hints(fixed: boolean) {
    const cpu = new Set<number>();
    const ranges: MemoryBirthRange[] = [];
    for (const row of peers) {
      const birth = birthChoices(row);
      const modes = sizingModes(row.bounds, false, birth);
      if (!(fixed ? modes.fixed : modes.auto)) continue;
      cpu.add(fixed ? birth.maxCPUFloor : row.bounds.min_cpu_milli);
      cpu.add(row.bounds.max_cpu_milli);
      ranges.push(...memoryChoicesForMode(birth.ranges, fixed, row.bounds));
    }
    return { cpu: [...cpu].sort((a, b) => a - b), ranges };
  }
  return { fixed: hints(true), auto: hints(false) };
}

// A matching flavor is only a suggestion. The user must explicitly select it.
// Never switch PostgreSQL versions, sites or bounds to make a request fit.
export function matchingComputeChoices(
  rows: PostgresRuntime[],
  active: PostgresRuntime,
  value: Bounds,
) {
  return peerRuntimes(rows, active).filter((row) => validBirthSizing(value, row));
}

// Only the public request fields are serialized. Never spread a catalog
// record or a remembered draft including possible extra properties.
export function computeRequest(value: Bounds) {
  const { min_cpu_milli, max_cpu_milli, min_memory_mib, max_memory_mib } = value;
  return { min_cpu_milli, max_cpu_milli, min_memory_mib, max_memory_mib };
}

export type ModeDrafts = { fixed?: Bounds; auto?: Bounds };
type SizingPolicy = {
  limits: Bounds;
  memoryStep: number;
  memoryTargets?: number[];
  cpuLocked: boolean;
  birth?: BirthChoices;
};

export function rememberedSizing(draft: Bounds | undefined, fixed: boolean, policy: SizingPolicy) {
  const { limits, memoryStep, memoryTargets, cpuLocked, birth } = policy;
  // Equal bounds can be a deliberate choice in the automatic editor.
  if (!draft || (fixed && !isFixedSize(draft))) return;
  const modes = sizingModes(limits, cpuLocked, birth);
  if (!(fixed ? modes.fixed : modes.auto)) return;
  if (birth && !matchesBirthRange(draft, memoryChoicesForMode(birth.ranges, fixed, limits))) return;
  if (sizingIssue(draft, limits, memoryStep, memoryTargets, cpuLocked, birth)) return;
  return { ...draft };
}

// Only offer a smaller start for a valid creation draft. Automatic mode keeps
// both ceilings. The low and high ends of a memory pair qualify together.
export function smallerStart(value: Bounds, fixed: boolean, policy: SizingPolicy) {
  const { birth, limits, cpuLocked, memoryTargets } = policy;
  if (!birth || cpuLocked || memoryTargets || !rememberedSizing(value, fixed, policy)) return;
  const cpu = fixed ? birth.maxCPUFloor : limits.min_cpu_milli;
  if (cpu > value.min_cpu_milli) return;
  let memory = value.min_memory_mib;
  for (const pair of birth.ranges) {
    const high = fixed ? pair.min_memory_mib : value.max_memory_mib;
    if (pair.max_memory_mib === high && pair.min_memory_mib < memory) {
      memory = pair.min_memory_mib;
    }
  }
  if (cpu === value.min_cpu_milli && memory === value.min_memory_mib) return;
  const next = { ...value, min_cpu_milli: cpu, min_memory_mib: memory };
  return rememberedSizing(fixed ? fixedBounds(next) : next, fixed, policy);
}

export function sizingTransition(
  value: Bounds,
  fixed: boolean,
  drafts: ModeDrafts,
  policy: SizingPolicy,
) {
  const current = rememberedSizing(value, fixed, policy);
  if (!current) return;
  const { birth, limits, memoryTargets } = policy;
  const restore = (candidate?: Bounds) => rememberedSizing(candidate, !fixed, policy);
  const saved = restore(fixed ? drafts.auto : drafts.fixed);
  const base = fixed
    ? current
    : fixedBounds({
        ...current,
        min_cpu_milli: Math.max(current.min_cpu_milli, birth?.maxCPUFloor ?? limits.min_cpu_milli),
      });
  let next = saved ?? restore(base);
  if (!next) {
    const pairs = birth
      ? memoryChoicesForMode(birth.ranges, !fixed, limits)
      : memoryTargets?.map((mib) => ({ min_memory_mib: mib, max_memory_mib: mib }));
    for (const pair of pairs ?? []) {
      const choice = restore({ ...base, ...pair });
      if (choice && (!next || choice.max_memory_mib < next.max_memory_mib)) next = choice;
    }
  }
  if (!next) return;
  const increase =
    next.max_cpu_milli > current.max_cpu_milli || next.max_memory_mib > current.max_memory_mib;
  return {
    value: next,
    drafts: fixed ? { fixed: current, auto: next } : { fixed: next, auto: current },
    increase,
  };
}
