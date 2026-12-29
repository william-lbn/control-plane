import type { PostgresRuntime } from '../../api';
import type { Bounds } from './sizing';

// Unlike managed catalogs, the original VM API publishes an initial selection
// in bounds. Whole CPU profiles and fractional profiles have different memory
// rules, so independently validating four intervals would admit invalid pairs.
export function vmChoiceKey(b: Bounds) {
  return [b.min_cpu_milli, b.max_cpu_milli, b.min_memory_mib, b.max_memory_mib].join('/');
}

function ordered(b: Bounds, slot: number) {
  const { min_cpu_milli: low, max_cpu_milli: high, min_memory_mib: start, max_memory_mib: end } = b;
  return (
    [low, high, start, end, slot].every((n) => Number.isSafeInteger(n) && n > 0) &&
    low <= high &&
    start <= end &&
    start % slot === 0 &&
    end % slot === 0
  );
}

// Missing means an older API that validates the request at submission.
// An empty or corrupt published list must never select that fallback.
export function vmChoices(runtime: PostgresRuntime): Bounds[] | undefined {
  if (runtime.memory_scaling !== 'vm') return [];
  const list = runtime.vm_size_options;
  if (list === undefined) return undefined;
  if (!Array.isArray(list) || !runtime.bounds) return [];
  const keys = new Set<string>();
  for (const option of list) {
    if (!option || !ordered(option, runtime.memory_slot_mib)) return [];
    const key = vmChoiceKey(option);
    if (keys.has(key)) return [];
    keys.add(key);
  }
  return ordered(runtime.bounds, runtime.memory_slot_mib) && keys.has(vmChoiceKey(runtime.bounds))
    ? list
    : [];
}

export function validVMChoice(value: Bounds, runtime: PostgresRuntime) {
  if (!runtime.create_enabled || !ordered(value, runtime.memory_slot_mib)) return false;
  const choices = vmChoices(runtime);
  return (
    choices === undefined || choices.some((option) => vmChoiceKey(option) === vmChoiceKey(value))
  );
}
