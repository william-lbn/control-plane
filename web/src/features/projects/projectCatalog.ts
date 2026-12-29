import type { PostgresRuntime } from '../../api';

type Guard = {
  catalog_version?: string;
  compute_defaults_revision?: number;
  lifecycle_revision?: number;
};

function sameScope(a: PostgresRuntime, b: PostgresRuntime) {
  return a.postgres_version === b.postgres_version && a.region_id === b.region_id;
}

// The original PostgreSQL 16 VM is the only unguarded project path in this
// console. Older managed APIs expose a token for endpoints only. Do not send
// them an unprotected project request during a rollout.
export function projectCatalogFields(
  runtime: PostgresRuntime,
  choices: PostgresRuntime[] = [runtime],
): Guard | undefined {
  if (runtime.postgres_version === 16)
    return runtime.memory_scaling === 'vm' &&
      runtime.project_catalog_guard === undefined &&
      runtime.catalog_version === undefined &&
      runtime.flavor_id === undefined
      ? {}
      : undefined;
  const token = runtime.catalog_version;
  if (
    runtime.project_catalog_guard !== true ||
    (runtime.memory_scaling !== 'vm_and_postgres' && runtime.memory_scaling !== 'fixed') ||
    typeof token !== 'string' ||
    !/^[0-9a-f]{64}$/.test(token) ||
    choices.some(
      (row) =>
        sameScope(row, runtime) &&
        (row.project_catalog_guard !== true || row.catalog_version !== token),
    )
  )
    return undefined;
  return { catalog_version: token };
}

export function projectCatalogRefresh(
  previous: PostgresRuntime,
  choices: PostgresRuntime[],
  conflict: boolean,
) {
  const current = choices.find((row) => sameScope(row, previous));
  // A withdrawn region may still leave the user with other choices. Never
  // select one implicitly. Its own guard will be checked on selection.
  if (!current) return 'confirm';
  const next = projectCatalogFields(current, choices);
  if (!next) return 'retry';
  const prior = projectCatalogFields(previous);
  if (!prior || next.catalog_version !== prior.catalog_version) return 'confirm';
  return conflict ? 'retry' : 'ready';
}

// Use the same selection object for the form, public token and creation body.
export function creationReview(
  kind: 'project' | 'endpoint' | 'branch',
  project: Guard | undefined,
  endpoint: Guard | undefined,
) {
  if (kind === 'project') return project;
  if (kind === 'endpoint') return endpoint;
}

export function replayScope(path: string, selection: Guard | undefined) {
  // Keep only public preconditions in memory. The password stays in the
  // locked input, and the server checks the HMAC of the full request.
  return JSON.stringify([
    path,
    selection?.catalog_version,
    selection?.compute_defaults_revision,
    selection?.lifecycle_revision,
  ]);
}
