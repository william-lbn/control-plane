import type { Project, PostgresRuntime } from '../../api';
import type { ProjectComputeDefaults } from '../../api/projectDefaults';
import type { Bounds } from '../compute/sizing';
import {
  canCreateRuntime,
  computeRequest,
  usesPublishedBounds,
  validBirthSizing,
  validSizing,
} from '../compute/sizing.ts';

type ProjectScope = Pick<
  Project,
  'id' | 'source' | 'postgres_version' | 'region_id' | 'branch_compute_mode' | 'state'
>;
export type EndpointProject = ProjectScope & Pick<Project, 'effective_permission'>;

export function usesProjectDefaults(project: ProjectScope | undefined) {
  return (
    project?.source === 'managed' &&
    project.state === 'ready' &&
    project.branch_compute_mode === 'separate'
  );
}

export function canCreateEndpoint(project: EndpointProject | undefined, projectId?: string) {
  return (
    !!project &&
    project.id === projectId &&
    project.source === 'managed' &&
    project.state === 'ready' &&
    (project.effective_permission === 'admin' || project.effective_permission === 'editor') &&
    (project.branch_compute_mode === 'inline_optional' || usesProjectDefaults(project))
  );
}

export function matchesEndpointProject(project: ProjectScope, value: ProjectComputeDefaults) {
  return (
    usesProjectDefaults(project) &&
    value.project_id === project.id &&
    value.postgres_version === project.postgres_version &&
    value.region_id === project.region_id &&
    !!value.catalog_version &&
    Number.isSafeInteger(value.revision) &&
    value.revision >= 0
  );
}

// The absence of a draft means inheritance. An invalid override must never
// fall back to inheritance, even if the default still resolves.
export function endpointComputeFields(
  project: EndpointProject,
  value: ProjectComputeDefaults | undefined,
  runtime: PostgresRuntime | undefined,
  draft: Bounds | null,
) {
  if (
    !value ||
    !canCreateEndpoint(project, value.project_id) ||
    !matchesEndpointProject(project, value) ||
    !runtime?.flavor_id ||
    runtime.catalog_version !== value.catalog_version ||
    runtime.postgres_version !== project.postgres_version ||
    runtime.region_id !== project.region_id ||
    !usesPublishedBounds(runtime) ||
    !canCreateRuntime(runtime)
  )
    return undefined;
  const catalog_version = value.catalog_version;
  if (draft === null) {
    if (
      value.stale ||
      value.flavor_id !== runtime.flavor_id ||
      !validBirthSizing(value.autoscaling, runtime)
    )
      return undefined;
    return { compute_defaults_revision: value.revision, catalog_version };
  }
  if (!validBirthSizing(draft, runtime)) return undefined;
  return { flavor_id: runtime.flavor_id, autoscaling: computeRequest(draft), catalog_version };
}

export function validLegacyBounds(value: Bounds, runtime?: PostgresRuntime) {
  const { min_cpu_milli, max_cpu_milli, min_memory_mib, max_memory_mib } = value;
  if (runtime) return validSizing(value, runtime.bounds, runtime.memory_slot_mib);
  return (
    Object.values(computeRequest(value)).every((n) => Number.isSafeInteger(n) && n > 0) &&
    min_cpu_milli <= max_cpu_milli &&
    min_memory_mib <= max_memory_mib
  );
}
