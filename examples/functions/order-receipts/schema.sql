\set ON_ERROR_STOP on
-- One-time application migration before provisioning the branch services.
-- The parent orders table and own_orders policy belong to this application.
BEGIN;
-- Stop before the first DDL if a restricted Function would inherit unsafe grants.
DO $check$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_database d
        CROSS JOIN LATERAL pg_catalog.aclexplode(
            COALESCE(d.datacl,pg_catalog.acldefault('d',d.datdba))
        ) a
        WHERE d.datname = current_database() AND a.grantee = 0
          AND a.privilege_type IN ('TEMPORARY','CREATE')
    ) THEN
        RAISE EXCEPTION 'Review PUBLIC TEMPORARY and CREATE privileges on the application database before provisioning Functions';
    END IF;
END;
$check$;
ALTER TABLE :"orders_schema".orders ADD UNIQUE (id, payload_sha256);
CREATE TABLE :"orders_schema".order_receipts (
    order_id text PRIMARY KEY CHECK (order_id ~ '^[A-Za-z0-9_-]{1,120}$'),
    payload_sha256 text NOT NULL CHECK (payload_sha256 ~ '^[0-9a-f]{64}$'),
    invocation_id text NOT NULL UNIQUE CHECK (invocation_id ~ '^fti_[0-9a-f]{64}$'),
    event_id text NOT NULL UNIQUE CHECK (event_id ~ '^soe_[0-9a-f]{32}$'),
    trigger_id text NOT NULL CHECK (trigger_id ~ '^ftr_[0-9a-f]{24}$'),
    bucket_name text NOT NULL CHECK (bucket_name ~ '^[a-z][a-z0-9-]{1,61}[a-z0-9]$'),
    object_key text NOT NULL CHECK (octet_length(object_key) BETWEEN 1 AND 1024),
    object_sha256 text NOT NULL CHECK (object_sha256 ~ '^[0-9a-f]{64}$'),
    object_size integer NOT NULL CHECK (object_size BETWEEN 1 AND 1024),
    FOREIGN KEY (order_id, payload_sha256) REFERENCES :"orders_schema".orders (id, payload_sha256)
);
REVOKE ALL ON :"orders_schema".order_receipts FROM PUBLIC;
ALTER TABLE :"orders_schema".order_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE :"orders_schema".order_receipts FORCE ROW LEVEL SECURITY;
GRANT SELECT, INSERT, UPDATE, DELETE ON :"orders_schema".order_receipts
    TO :"provisioner" WITH GRANT OPTION;
COMMIT;
