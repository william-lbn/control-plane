import { api, projectPath } from '../api.ts';
import type { PostgresRuntime } from '../api';
import {
  canCreateRuntime,
  computeRequest,
  usesPublishedBounds,
  validBirthSizing,
} from '../features/compute/sizing.ts';
import type { Bounds } from '../features/compute/sizing';

export type ProjectComputeDefaults = {
  project_id: string;
  postgres_version: number;
  region_id: string;
  flavor_id: string;
  autoscaling: Bounds;
  revision: number;
  catalog_version: string;
  inherited: boolean;
  stale: boolean;
};

export type DefaultSelection = { flavor_id: string; autoscaling: Bounds };
const path = (projectId: string) => projectPath(projectId) + '/compute-defaults';

export async function getProjectComputeDefaults(projectId: string, signal?: AbortSignal) {
  const data = await api<ProjectComputeDefaults>(path(projectId), { signal, cache: 'no-store' });
  if (
    data.project_id !== projectId ||
    !Number.isSafeInteger(data.revision) ||
    data.revision < 0 ||
    !data.catalog_version ||
    typeof data.stale !== 'boolean' ||
    typeof data.inherited !== 'boolean'
  ) {
    throw new Error('项目默认值与当前项目或版本不符，请重新读取。');
  }
  return data;
}

// Only the current catalog can authorize an edit. Never substitute the first flavor.
export function selectableDefaults(value: ProjectComputeDefaults, runtimes: PostgresRuntime[]) {
  const items = runtimes.filter(
    (r) =>
      r.postgres_version === value.postgres_version &&
      r.region_id === value.region_id &&
      r.catalog_version === value.catalog_version &&
      !!r.flavor_id,
  );
  return items.filter(
    (r) =>
      items.filter((item) => item.flavor_id === r.flavor_id).length === 1 &&
      usesPublishedBounds(r) &&
      canCreateRuntime(r),
  );
}

export function resolveProjectDefault(value: ProjectComputeDefaults, runtimes: PostgresRuntime[]) {
  if (value.stale) return undefined;
  const match = selectableDefaults(value, runtimes).find(
    (item) => item.flavor_id === value.flavor_id,
  );
  return match && validBirthSizing(value.autoscaling, match) ? match : undefined;
}

export function sameSelection(a: DefaultSelection, b: DefaultSelection) {
  return (
    a.flavor_id === b.flavor_id &&
    a.autoscaling.min_cpu_milli === b.autoscaling.min_cpu_milli &&
    a.autoscaling.max_cpu_milli === b.autoscaling.max_cpu_milli &&
    a.autoscaling.min_memory_mib === b.autoscaling.min_memory_mib &&
    a.autoscaling.max_memory_mib === b.autoscaling.max_memory_mib
  );
}

export function defaultChange(current: ProjectComputeDefaults, selection: DefaultSelection | null) {
  const guard = { revision: current.revision, catalog_version: current.catalog_version };
  return selection
    ? {
        ...guard,
        flavor_id: selection.flavor_id,
        autoscaling: computeRequest(selection.autoscaling),
      }
    : { ...guard, inherited: true };
}

export function matchesSavedDefault(
  current: ProjectComputeDefaults,
  selection: DefaultSelection | null,
  saved: ProjectComputeDefaults,
) {
  return (
    !saved.stale &&
    saved.revision === current.revision + 1 &&
    saved.project_id === current.project_id &&
    saved.postgres_version === current.postgres_version &&
    saved.region_id === current.region_id &&
    saved.catalog_version === current.catalog_version &&
    (selection ? !saved.inherited && sameSelection(selection, saved) : saved.inherited)
  );
}

export async function saveProjectComputeDefaults(
  current: ProjectComputeDefaults,
  selection: DefaultSelection | null,
) {
  const saved = await api<ProjectComputeDefaults>(path(current.project_id), {
    method: 'PATCH',
    body: JSON.stringify(defaultChange(current, selection)),
  });
  const readback = await getProjectComputeDefaults(current.project_id);
  if (
    !matchesSavedDefault(current, selection, saved) ||
    !matchesSavedDefault(current, selection, readback) ||
    !sameSelection(saved, readback)
  )
    throw new Error('写入和回读结果不一致。');
  return readback;
}
