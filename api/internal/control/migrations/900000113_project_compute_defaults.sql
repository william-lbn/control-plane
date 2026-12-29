-- No backfill. Revision zero means the project has never saved defaults.
-- Reset keeps a revision to invalidate previews made before a save and reset.
CREATE TABLE project_compute_defaults (
    project_id text PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision BETWEEN 1 AND 9007199254740991),
    catalog_version text NOT NULL,
    flavor_id text NOT NULL,
    min_cpu_milli integer NOT NULL,
    max_cpu_milli integer NOT NULL,
    min_memory_mib integer NOT NULL,
    max_memory_mib integer NOT NULL,
    CHECK (
        (catalog_version = '' AND flavor_id = '' AND min_cpu_milli = 0 AND max_cpu_milli = 0
            AND min_memory_mib = 0 AND max_memory_mib = 0)
        OR
        (catalog_version ~ '^[0-9a-f]{64}$'
            AND (flavor_id = '' OR (length(flavor_id) <= 48 AND flavor_id ~ '^[a-z0-9]+(-[a-z0-9]+)*$'))
            AND min_cpu_milli > 0 AND min_cpu_milli <= max_cpu_milli
            AND min_cpu_milli % 250 = 0 AND max_cpu_milli % 250 = 0
            AND min_memory_mib > 0 AND min_memory_mib <= max_memory_mib)
    )
);
