import type { Capabilities, PostgresRuntime } from '../api';

type CatalogLabels = Pick<Capabilities, 'cluster_id' | 'cluster_id_source'> & {
  postgres_runtimes?: Pick<PostgresRuntime, 'postgres_version'>[];
  compute_flavors?: Pick<PostgresRuntime, 'postgres_version'>[];
};

// A catalog can span regions and versions. It does not describe a particular
// project, and older APIs never distinguished a site from a legacy placeholder.
export function runtimeLabels(caps: CatalogLabels | null) {
  const site =
    caps?.cluster_id_source === 'site_name' &&
    typeof caps.cluster_id === 'string' &&
    /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/.test(caps.cluster_id)
      ? caps.cluster_id
      : '';
  const majors = new Set<number>();
  for (const rows of [caps?.postgres_runtimes, caps?.compute_flavors]) {
    if (!Array.isArray(rows)) continue;
    for (const row of rows) {
      const major = row?.postgres_version;
      if (Number.isSafeInteger(major) && major > 0) majors.add(major);
    }
  }
  return {
    site,
    versions: Array.from(majors)
      .sort((a, b) => a - b)
      .join(' / '),
  };
}
