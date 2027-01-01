import type { Endpoint } from '../api';

type Writer = Pick<
  Endpoint,
  'project_id' | 'branch_id' | 'endpoint_type' | 'state' | 'database_name' | 'connection_defaults'
>;

// The service's first binding is immutable, including when it is disabled.
// undefined means untouched. Clearing the field is an explicit edit.
export function serviceDatabase(
  endpoints: readonly Writer[],
  project: string,
  branch: string,
  bound?: string,
  draft?: string,
): string {
  if (bound !== undefined) return bound;
  if (draft !== undefined) return draft;
  if (!project || !branch) return '';
  const writers = endpoints.filter(
    (e) =>
      e.project_id === project &&
      e.branch_id === branch &&
      e.endpoint_type === 'read_write' &&
      e.state === 'active',
  );
  if (writers.length !== 1) return '';
  const [writer] = writers;
  return writer.connection_defaults?.database ?? writer.database_name ?? '';
}
