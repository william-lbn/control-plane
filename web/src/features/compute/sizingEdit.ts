import type { Endpoint, Operation } from '../../api.ts';
import type { Bounds } from './sizing.ts';
import { computeRequest } from './sizing.ts';

export type EditScope = { actor: string; project: string; endpoint: string };
export type SizingEdit = {
  version: number;
  before: Bounds;
  after: Bounds;
  key: string;
  operation?: string;
};

function positive(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

// A partial record cannot supply a baseline for an edit or prove the result.
export function savedBounds(record: unknown): Bounds | undefined {
  if (!record || typeof record !== 'object') return;
  const value = computeRequest(record as Bounds);
  if (
    Object.values(value).every(positive) &&
    value.min_cpu_milli <= value.max_cpu_milli &&
    value.min_memory_mib <= value.max_memory_mib
  )
    return value;
}

export function sameBounds(a: Bounds, b: Bounds) {
  return (
    a.min_cpu_milli === b.min_cpu_milli &&
    a.max_cpu_milli === b.max_cpu_milli &&
    a.min_memory_mib === b.min_memory_mib &&
    a.max_memory_mib === b.max_memory_mib
  );
}

export function editStorageKey(scope: EditScope) {
  return 'neon-console.sizing:' + JSON.stringify([scope.actor, scope.project, scope.endpoint]);
}

// The browser may preserve only a pending, confirmed request. Do not accept
// a serialized URL, arbitrary headers or extra resource fields on reload.
export function readSizingEdit(raw: string, scope: EditScope): SizingEdit {
  const { actor, project, endpoint, version, key, operation, before, after } = JSON.parse(raw);
  const prior = savedBounds(before);
  const next = savedBounds(after);
  if (
    actor !== scope.actor ||
    project !== scope.project ||
    endpoint !== scope.endpoint ||
    !positive(version) ||
    !prior ||
    !next ||
    sameBounds(prior, next) ||
    typeof key !== 'string' ||
    !/^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/.test(key) ||
    (operation !== undefined &&
      (typeof operation !== 'string' || !/^op_[0-9a-f]{24}$/.test(operation)))
  )
    throw new Error('未能核实此实例的原调整请求。请先核对操作记录。');
  return { version, key, operation, before: prior, after: next };
}

export function checkedSizingOperation(reply: unknown, scope: EditScope, edit: SizingEdit) {
  const op = reply as Operation & { project_id: string; actor_id: string; resource_type: string };
  if (
    !op ||
    typeof op.id !== 'string' ||
    !/^op_[0-9a-f]{24}$/.test(op.id) ||
    (edit.operation && edit.operation !== op.id) ||
    op.project_id !== scope.project ||
    op.actor_id !== scope.actor ||
    op.resource_type !== 'endpoint' ||
    op.resource_id !== scope.endpoint ||
    op.action !== 'update_endpoint'
  )
    throw new Error('操作回执与本次计算调整不一致，请核对操作记录。');
  return op;
}

type Readback = Pick<Endpoint, 'project_id' | 'id' | 'version' | keyof Bounds>;

export function confirmedSizing(row: Readback, scope: EditScope, edit: SizingEdit) {
  const current = savedBounds(row);
  return (
    !!current &&
    row.project_id === scope.project &&
    row.id === scope.endpoint &&
    positive(row.version) &&
    row.version > edit.version &&
    sameBounds(current, edit.after)
  );
}
