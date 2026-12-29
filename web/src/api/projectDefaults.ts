import { api, projectPath } from '../api.ts';
import type { IdlePolicy, LifecycleCapability, PostgresRuntime } from '../api';
import {
  canCreateRuntime,
  computeRequest,
  usesPublishedBounds,
  validBirthSizing,
} from '../features/compute/sizing.ts';
import {
  idleDefault,
  idleIssue,
  idleLimits,
  idleRequest,
  sameIdle,
} from '../features/compute/idlePolicy.ts';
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
  lifecycle?: IdlePolicy;
  lifecycle_inherited?: boolean;
  lifecycle_capability?: LifecycleCapability;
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
    saved.lifecycle_inherited === current.lifecycle_inherited &&
    sameIdle(saved.lifecycle, current.lifecycle) &&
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

// Both independent settings share the revision. Omit the untouched group
// so a size change cannot accidentally pin the current idle timeout.
export function projectIdleChange(current: ProjectComputeDefaults, selection: IdlePolicy | null) {
  if (
    !current.lifecycle ||
    typeof current.lifecycle_inherited !== 'boolean' ||
    !idleLimits(current.lifecycle_capability)
  )
    return undefined;
  const guard = { revision: current.revision, catalog_version: current.catalog_version };
  if (selection === null) return { ...guard, lifecycle_inherited: true };
  if (idleIssue(selection, current.lifecycle_capability)) return undefined;
  return { ...guard, lifecycle: idleRequest(selection) };
}

export function matchesSavedIdle(
  current: ProjectComputeDefaults,
  selection: IdlePolicy | null,
  saved: ProjectComputeDefaults,
) {
  const expected = selection ?? idleDefault(current.lifecycle_capability);
  return (
    !!expected &&
    !!saved.lifecycle &&
    saved.revision === current.revision + 1 &&
    saved.project_id === current.project_id &&
    saved.postgres_version === current.postgres_version &&
    saved.region_id === current.region_id &&
    saved.catalog_version === current.catalog_version &&
    saved.inherited === current.inherited &&
    saved.stale === current.stale &&
    sameSelection(current, saved) &&
    saved.lifecycle_inherited === (selection === null) &&
    sameIdle(expected, saved.lifecycle)
  );
}

export async function saveProjectIdle(
  current: ProjectComputeDefaults,
  selection: IdlePolicy | null,
) {
  const body = projectIdleChange(current, selection);
  if (!body) throw new Error('当前无法应用此空闲设置。');
  const saved = await api<ProjectComputeDefaults>(path(current.project_id), {
    method: 'PATCH',
    body: JSON.stringify(body),
  });
  const readback = await getProjectComputeDefaults(current.project_id);
  if (
    !matchesSavedIdle(current, selection, saved) ||
    !matchesSavedIdle(current, selection, readback)
  )
    throw new Error('空闲策略写入与回读结果不一致。');
  return readback;
}
