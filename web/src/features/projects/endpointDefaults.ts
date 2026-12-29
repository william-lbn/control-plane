import type { Project, PostgresRuntime, IdlePolicy } from '../../api';
import { matchesDefaultRuntime } from '../../api/projectDefaults.ts';
import type { ProjectComputeDefaults } from '../../api/projectDefaults';
import { idleIssue, idleLimits, idleRequest, idleTimeoutAllowed } from '../compute/idlePolicy.ts';
import { validVMChoice } from '../compute/vmSizing.ts';
import type { Bounds } from '../compute/sizing';
import { computeRequest, validBirthSizing, validSizing } from '../compute/sizing.ts';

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

// An older server may omit the whole group. A partial or inconsistent
// response is never permission to enable automatic suspension.
export function creationIdleIssue(
  value: ProjectComputeDefaults,
  runtime: PostgresRuntime,
  requested: IdlePolicy | null,
  inheritSizing: boolean,
) {
  // A stale saved flavor may be unavailable even though a different
  // selected flavor offers automatic suspension. Check the actual choice.
  const cap = runtime.lifecycle_capability;
  const other = value.lifecycle_capability;
  if (
    value.lifecycle === undefined &&
    value.lifecycle_inherited === undefined &&
    !cap &&
    !other &&
    requested === null
  )
    return '';
  if (
    !value.lifecycle ||
    typeof value.lifecycle_inherited !== 'boolean' ||
    typeof value.lifecycle.scale_to_zero !== 'boolean' ||
    !Number.isSafeInteger(value.lifecycle.idle_timeout_seconds) ||
    value.lifecycle.idle_timeout_seconds <= 0 ||
    !idleLimits(cap) ||
    !idleLimits(other) ||
    ((inheritSizing || (runtime.flavor_id === '' && !value.stale)) &&
      (cap.enabled !== other.enabled ||
        cap.can_disable !== other.can_disable ||
        cap.reason !== other.reason ||
        cap.min_idle_timeout_seconds !== other.min_idle_timeout_seconds ||
        cap.max_idle_timeout_seconds !== other.max_idle_timeout_seconds ||
        cap.step_seconds !== other.step_seconds ||
        cap.default_idle_timeout_seconds !== other.default_idle_timeout_seconds ||
        cap.default_scale_to_zero !== other.default_scale_to_zero))
  ) {
    return '项目与规格的空闲策略信息不完整或不一致，请重新读取。';
  }
  if (
    requested === null &&
    !value.lifecycle.scale_to_zero &&
    idleTimeoutAllowed(value.lifecycle.idle_timeout_seconds, cap)
  )
    return '';
  return idleIssue(requested ?? value.lifecycle, cap);
}

// The absence of a draft means inheritance. An invalid override must never
// fall back to inheritance, even if the default still resolves.
export function endpointComputeFields(
  project: EndpointProject,
  value: ProjectComputeDefaults | undefined,
  runtime: PostgresRuntime | undefined,
  draft: Bounds | null,
  idle: IdlePolicy | null = null,
) {
  if (
    !value ||
    !canCreateEndpoint(project, value.project_id) ||
    !matchesEndpointProject(project, value) ||
    !runtime ||
    !matchesDefaultRuntime(value, runtime) ||
    !!creationIdleIssue(value, runtime, idle, draft === null)
  )
    return undefined;
  const catalog_version = value.catalog_version;
  const override = idle ? { lifecycle: idleRequest(idle) } : {};
  if (draft === null) {
    if (
      value.stale ||
      value.flavor_id !== runtime.flavor_id ||
      !validBirthSizing(value.autoscaling, runtime)
    )
      return undefined;
    return { compute_defaults_revision: value.revision, catalog_version, ...override };
  }
  if (!validBirthSizing(draft, runtime)) return undefined;
  return {
    // Autoscaling alone is an explicit override for an unnamed release.
    ...(runtime.flavor_id ? { flavor_id: runtime.flavor_id } : {}),
    autoscaling: computeRequest(draft),
    catalog_version,
    ...(idle === null && value.lifecycle ? { lifecycle_revision: value.revision } : override),
  };
}

export function validLegacyBounds(value: Bounds, runtime?: PostgresRuntime) {
  const { min_cpu_milli, max_cpu_milli, min_memory_mib, max_memory_mib } = value;
  if (runtime?.memory_scaling === 'vm') return validVMChoice(value, runtime);
  if (runtime) return validSizing(value, runtime.bounds, runtime.memory_slot_mib);
  return (
    Object.values(computeRequest(value)).every((n) => Number.isSafeInteger(n) && n > 0) &&
    min_cpu_milli <= max_cpu_milli &&
    min_memory_mib <= max_memory_mib
  );
}
