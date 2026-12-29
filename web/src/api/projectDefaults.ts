import { api, projectPath } from '../api.ts';
import type { Capabilities, IdlePolicy, LifecycleCapability, PostgresRuntime } from '../api';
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
const catalogToken = /^[a-f0-9]{64}$/;
const namedFlavor = /^[a-z0-9]+(-[a-z0-9]+)*$/;
const singleRelease = Symbol('unnamed project release');

export async function getProjectComputeDefaults(projectId: string, signal?: AbortSignal) {
  const data = await api<ProjectComputeDefaults>(path(projectId), { signal, cache: 'no-store' });
  if (
    data.project_id !== projectId ||
    !Number.isSafeInteger(data.revision) ||
    data.revision < 0 ||
    !catalogToken.test(data.catalog_version) ||
    typeof data.flavor_id !== 'string' ||
    data.flavor_id.length > 48 ||
    (data.flavor_id !== '' && !namedFlavor.test(data.flavor_id)) ||
    typeof data.stale !== 'boolean' ||
    typeof data.inherited !== 'boolean'
  ) {
    throw new Error('项目默认值与当前项目或版本不符，请重新读取。');
  }
  return data;
}

// v3 also projects its default flavor without an ID in postgres_runtimes.
// Only an explicitly empty named catalog and one same-scope release prove
// that the omitted ID means the legacy, unnamed release.
export function projectDefaultOptions(
  value: ProjectComputeDefaults,
  capabilities: Pick<Capabilities, 'compute_flavors' | 'postgres_runtimes'>,
): PostgresRuntime[] {
  const { compute_flavors: flavors, postgres_runtimes: releases } = capabilities;
  if (!Array.isArray(flavors) || !catalogToken.test(value.catalog_version)) return [];
  if (flavors.length) {
    if (!value.flavor_id && !value.stale) return [];
    return selectableDefaults(value, flavors);
  }
  if (value.flavor_id !== '' || !Array.isArray(releases)) return [];
  const scoped = releases.filter(
    (r) => r.postgres_version === value.postgres_version && r.region_id === value.region_id,
  );
  const row = scoped[0];
  if (
    scoped.length !== 1 ||
    row.flavor_id !== undefined ||
    row.default_flavor !== undefined ||
    !idleLimits(row.lifecycle_capability) ||
    row.lifecycle_capability.reason === 'runtime_unavailable' ||
    !idleLimits(value.lifecycle_capability)
  )
    return [];
  // Keep the provenance local. An unverified blank ID supplied in JSON
  // cannot qualify for an override or an inherited endpoint request.
  const option = { ...row, flavor_id: '', [singleRelease]: true };
  return selectableDefaults(value, [option]);
}

export function matchesDefaultRuntime(value: ProjectComputeDefaults, row: PostgresRuntime) {
  const id = row.flavor_id;
  return (
    row.postgres_version === value.postgres_version &&
    row.region_id === value.region_id &&
    row.catalog_version === value.catalog_version &&
    typeof id === 'string' &&
    (id === ''
      ? value.flavor_id === '' && singleRelease in row
      : id.length <= 48 && namedFlavor.test(id)) &&
    row.create_enabled === true &&
    usesPublishedBounds(row) &&
    canCreateRuntime(row)
  );
}

// Count duplicates before checking availability. A disabled or stale row
// in the same scope cannot disambiguate two copies of the same flavor.
export function selectableDefaults(value: ProjectComputeDefaults, runtimes: PostgresRuntime[]) {
  const items = runtimes.filter(
    (r) => r.postgres_version === value.postgres_version && r.region_id === value.region_id,
  );
  return items.filter(
    (r) =>
      (r.flavor_id === ''
        ? items.length === 1
        : items.filter((item) => item.flavor_id === r.flavor_id).length === 1) &&
      matchesDefaultRuntime(value, r),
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
