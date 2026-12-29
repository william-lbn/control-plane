import { validVMChoice } from './vmSizing.ts';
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
  memoryOnly?: boolean;
};

// A user can briefly type equal endpoints while editing a range. Keep both
// inputs visible and block saving until they form a range or fixed is chosen.
// This draft flag never enters computeRequest or a catalog selection.
export function editingEqualRange(value: Bounds) {
  return (
    'editingEqualRange' in value &&
    value.editingEqualRange === true &&
    value.min_memory_mib === value.max_memory_mib
  );
}

export function editSizingField(
  value: Bounds,
  key: keyof Bounds,
  amount: number,
  fixed: boolean,
  birth?: BirthChoices,
): Bounds & { editingEqualRange?: true } {
  const next = { ...computeRequest(value), [key]: amount };
  if (!birth?.memoryOnly) return fixed ? fixedBounds(next) : next;
  if (key === 'min_cpu_milli' || key === 'max_cpu_milli')
    next.min_cpu_milli = next.max_cpu_milli = amount;
  if (fixed && key === 'min_memory_mib') next.max_memory_mib = amount;
  if (!fixed && next.min_memory_mib === next.max_memory_mib)
    return { ...next, editingEqualRange: true };
  return next;
}

// Never let a native range control silently round a typed or stale value.
// Dragging one end keeps the other end and the selected memory pair intact.
export function cpuTracks(value: Bounds, limits: Bounds, fixed: boolean, birth: BirthChoices) {
  const step = creationCpuStep(birth.cpuStepMilli);
  const single = fixed || birth.fixedCPUOnly;
  if (!step || !birth.ranges.length || (birth.fixedCPUOnly && !fixed && !birth.memoryOnly))
    return [];
  const floor = birth.maxCPUFloor;
  const lo = value.min_cpu_milli;
  const hi = value.max_cpu_milli;
  const min = limits.min_cpu_milli;
  const max = limits.max_cpu_milli;
  if (
    ![lo, hi, min, max, floor].every((v) => Number.isSafeInteger(v) && v > 0 && v % step === 0) ||
    !(min <= lo && lo <= hi && min <= floor && floor <= hi && hi <= max) ||
    (single && lo !== hi)
  )
    return [];
  if (single)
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
    if (birth.memoryOnly)
      return { field: 'cpu', message: '原 CPU 上下限不一致，请重新填写固定 CPU。' };
    return { field: 'cpu', message: '当前规格支持自选固定 CPU，请将上下限设为相同值。' };
  }
  if (birth && highCPU < birth.maxCPUFloor) {
    if (birth.memoryOnly)
      return { field: 'cpu', message: `CPU 至少为 ${birth.maxCPUFloor / 1000} vCPU。` };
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
  if (editingEqualRange(value))
    return {
      field: 'memory',
      message: '自动伸缩需要不同的内存上下限。请调整范围或切换到固定规格。',
    };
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

// Describe the selected bounds only. They carry no runtime permission or evidence of scaling.
export function sizingSummary(value: Bounds) {
  const cpu = value.min_cpu_milli !== value.max_cpu_milli;
  const memory = value.min_memory_mib !== value.max_memory_mib;
  let label = '固定规格';
  if (cpu && memory) label = '自动伸缩';
  else if (cpu) label = '自动伸缩（仅 CPU）';
  else if (memory) label = '自动伸缩（仅内存）';
  return [label, resourceRange(value)].join(' · ');
}

export function computeChoiceLabel(runtime: PostgresRuntime): string {
  const floor = runtime.min_selectable_max_cpu_milli;
  const selectable =
    runtime.fixed_cpu_only && runtime.memory_scaling === 'vm_and_postgres' && floor !== undefined
      ? { ...runtime.bounds, min_cpu_milli: floor }
      : runtime.bounds;
  return [
    'PostgreSQL ' + runtime.postgres_version,
    runtime.region_id,
    (runtime.memory_scaling === 'vm' ? '初始选择 ' : '') + resourceRange(selectable),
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
  const memoryOnly =
    runtime.fixed_cpu_only === true && runtime.memory_scaling === 'vm_and_postgres';
  const { min_memory_mib, max_memory_mib } = limits;
  const step = creationCpuStep(runtime.cpu_step_milli);
  const maxCPUFloor = runtime.min_selectable_max_cpu_milli ?? limits.max_cpu_milli;
  const candidates = Array.isArray(runtime.memory_birth_ranges)
    ? runtime.memory_birth_ranges
    : memoryOnly
      ? []
      : [{ min_memory_mib, max_memory_mib }];
  const ranges = candidates.filter(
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
  // This mode has no legacy catalog. Require the published pairs, step and
  // floor even on an existing draft after a capability refresh.
  const published =
    !memoryOnly ||
    (runtime.cpu_step_milli !== undefined && runtime.min_selectable_max_cpu_milli !== undefined);
  const validFloor =
    Number.isSafeInteger(maxCPUFloor) &&
    step !== undefined &&
    maxCPUFloor % step === 0 &&
    maxCPUFloor >= limits.min_cpu_milli &&
    maxCPUFloor <= limits.max_cpu_milli;
  return {
    ranges: validFloor && published ? ranges : [],
    maxCPUFloor,
    ...(runtime.cpu_step_milli !== undefined ? { cpuStepMilli: runtime.cpu_step_milli } : {}),
    ...(runtime.fixed_cpu_only ? { fixedCPUOnly: true } : {}),
    ...(memoryOnly ? { memoryOnly: true } : {}),
  };
}

export function matchesBirthRange(value: Bounds, choices: MemoryBirthRange[]) {
  return choices.some(
    (p) => value.min_memory_mib === p.min_memory_mib && value.max_memory_mib === p.max_memory_mib,
  );
}

export function canCreateRuntime(runtime: PostgresRuntime) {
  if (!runtime.create_enabled) return false;
  if (!usesPublishedBounds(runtime)) return validVMChoice(runtime.bounds, runtime);
  const { ranges } = birthChoices(runtime);
  if (!ranges.length) return false;
  // Never turn an envelope into an order on a fixed-CPU runtime.
  if (runtime.fixed_cpu_only && !runtime.default_bounds) return false;
  return !runtime.default_bounds || validBirthSizing(runtime.default_bounds, runtime);
}

export function availabilityLabel(runtime: PostgresRuntime) {
  if (!runtime.create_enabled) return ' · 暂不可创建';
  if (!canCreateRuntime(runtime)) return ' · 无可用资源组合';
  if (!usesPublishedBounds(runtime)) return '';
  const { ranges } = birthChoices(runtime);
  const variable = ranges.some((pair) => pair.min_memory_mib !== pair.max_memory_mib);
  if (runtime.fixed_cpu_only)
    return variable ? ' · 自选固定 CPU，内存可自动伸缩' : ' · 自选固定 CPU';
  return variable ? ' · PG 内存自动伸缩' : ' · 固定内存';
}

export function defaultBirthBounds(runtime: PostgresRuntime, draft?: Bounds): Bounds {
  if (!usesPublishedBounds(runtime))
    return draft && validVMChoice(draft, runtime) ? draft : runtime.bounds;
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

export function memoryChoicesForMode(
  ranges: MemoryBirthRange[],
  fixed: boolean,
  limits: Bounds,
  fixedCPUOnly = false,
) {
  const cpuCanScale = !fixedCPUOnly && limits.min_cpu_milli < limits.max_cpu_milli;
  return ranges.filter((p) =>
    fixed
      ? p.min_memory_mib === p.max_memory_mib
      : cpuCanScale || p.min_memory_mib !== p.max_memory_mib,
  );
}

export function sizingModes(limits: Bounds, cpuLocked: boolean, birth?: BirthChoices) {
  const locked = cpuLocked && limits.min_cpu_milli !== limits.max_cpu_milli;
  const available = (fixed: boolean) =>
    !birth || memoryChoicesForMode(birth.ranges, fixed, limits, birth.fixedCPUOnly).length > 0;
  return {
    fixed: !locked && available(true),
    auto: (!birth?.fixedCPUOnly || !!birth.memoryOnly) && !isFixedSize(limits) && available(false),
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
      cpu.add(fixed || birth.fixedCPUOnly ? birth.maxCPUFloor : row.bounds.min_cpu_milli);
      cpu.add(row.bounds.max_cpu_milli);
      ranges.push(...memoryChoicesForMode(birth.ranges, fixed, row.bounds, birth.fixedCPUOnly));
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
  // Older CPU scaling editors allow equal bounds. For memory-only scaling
  // the mode's published pairs below exclude equal automatic bounds.
  if (!draft || (fixed && !isFixedSize(draft))) return;
  const modes = sizingModes(limits, cpuLocked, birth);
  if (!(fixed ? modes.fixed : modes.auto)) return;
  if (
    birth &&
    !matchesBirthRange(draft, memoryChoicesForMode(birth.ranges, fixed, limits, birth.fixedCPUOnly))
  )
    return;
  if (sizingIssue(draft, limits, memoryStep, memoryTargets, cpuLocked, birth)) return;
  return { ...draft };
}

// Only offer a smaller start for a valid creation draft. Automatic mode keeps
// both ceilings. The low and high ends of a memory pair qualify together.
export function smallerStart(value: Bounds, fixed: boolean, policy: SizingPolicy) {
  const { birth, limits, cpuLocked, memoryTargets } = policy;
  if (!birth || cpuLocked || memoryTargets || !rememberedSizing(value, fixed, policy)) return;
  const cpu = birth.memoryOnly
    ? value.min_cpu_milli
    : fixed
      ? birth.maxCPUFloor
      : limits.min_cpu_milli;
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
  const { birth, limits, memoryTargets } = policy;
  // Typing an equal pair in automatic mode is not permission to pin it.
  // The explicit switch to fixed may keep exactly that published value.
  if (!fixed && birth?.memoryOnly && editingEqualRange(value)) {
    const chosen = rememberedSizing(computeRequest(value), true, policy);
    if (!chosen) return;
    return { value: chosen, drafts: { ...drafts, fixed: chosen }, increase: false };
  }
  const current = rememberedSizing(value, fixed, policy);
  if (!current) return;
  const restore = (candidate?: Bounds) => rememberedSizing(candidate, !fixed, policy);
  const prior = fixed ? drafts.auto : drafts.fixed;
  // CPU is one selection shared by both memory modes. Restore only memory.
  const saved = restore(
    prior && birth?.memoryOnly
      ? { ...prior, min_cpu_milli: current.min_cpu_milli, max_cpu_milli: current.max_cpu_milli }
      : prior,
  );
  const base = fixed
    ? current
    : fixedBounds({
        ...current,
        min_cpu_milli: Math.max(current.min_cpu_milli, birth?.maxCPUFloor ?? limits.min_cpu_milli),
      });
  let next = saved ?? restore(base);
  if (!next) {
    const pairs = birth
      ? memoryChoicesForMode(birth.ranges, !fixed, limits, birth.fixedCPUOnly)
      : memoryTargets?.map((mib) => ({ min_memory_mib: mib, max_memory_mib: mib }));
    for (const pair of pairs ?? []) {
      const choice = restore({
        ...base,
        min_memory_mib: pair.min_memory_mib,
        max_memory_mib: pair.max_memory_mib,
      });
      if (!choice) continue;
      if (birth?.memoryOnly && fixed && next) {
        const keepsStart = choice.min_memory_mib === current.min_memory_mib;
        if (keepsStart !== (next.min_memory_mib === current.min_memory_mib)) {
          if (keepsStart) next = choice;
          continue;
        }
      }
      if (!next || choice.max_memory_mib < next.max_memory_mib) next = choice;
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
