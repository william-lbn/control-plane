\set ON_ERROR_STOP on
-- Bind the actual provisioned roles while the trigger is still disabled.
-- Stop the transaction on missing, shared or privileged identities.
BEGIN;
CREATE TEMP TABLE receipt_scope_guard (allowed boolean NOT NULL CHECK (allowed)) ON COMMIT DROP;
INSERT INTO receipt_scope_guard
SELECT :'data_role' <> :'function_role'
    AND :'function_id' ~ '^fnc_[0-9a-f]{16}$'
    AND :'function_role' = 'fn_' || substr(:'function_id',5)
    AND :'data_role' <> :'provisioner' AND :'function_role' <> :'provisioner'
    AND (SELECT count(*) = 2 FROM pg_catalog.pg_roles
         WHERE rolname IN (:'data_role', :'function_role') AND NOT rolsuper AND NOT rolbypassrls)
    AND NOT pg_catalog.pg_has_role(:'data_role', :'function_role', 'MEMBER')
    AND NOT pg_catalog.pg_has_role(:'function_role', :'data_role', 'MEMBER')
    AND :'trigger_id' ~ '^ftr_[0-9a-f]{24}$'
    AND :'bucket' ~ '^[a-z][a-z0-9-]{1,61}[a-z0-9]$'
    AND (:'prefix' = '' OR (:'prefix' ~ '^([^/]+/)+$'
        AND :'prefix' !~ '(^|/)\.{1,2}/|[[:cntrl:]]'))
    AND octet_length(:'prefix') <= 1024 - 120 - 1 - 64 - 5;
-- The Function cannot impersonate a Data API user by setting a claims GUC.
ALTER POLICY own_orders ON :"orders_schema".orders TO :"data_role";
-- Orders in this application are append-only, including before delivery.
CREATE POLICY immutable_order_update ON :"orders_schema".orders
    AS RESTRICTIVE FOR UPDATE TO :"data_role" USING (false);
CREATE POLICY immutable_order_delete ON :"orders_schema".orders
    AS RESTRICTIVE FOR DELETE TO :"data_role" USING (false);
CREATE POLICY read_owned_receipts ON :"orders_schema".order_receipts
    FOR SELECT TO :"data_role"
    USING (EXISTS (SELECT 1 FROM :"orders_schema".orders AS o
                   WHERE o.id = order_receipts.order_id
                     AND o.payload_sha256 = order_receipts.payload_sha256));
CREATE POLICY receive_trigger ON :"orders_schema".order_receipts
    FOR INSERT TO :"function_role"
    WITH CHECK (trigger_id = :'trigger_id' AND bucket_name = :'bucket'
      AND object_key = :'prefix' || order_id || '/' || payload_sha256 || '.json');
CREATE POLICY reconcile_trigger ON :"orders_schema".order_receipts
    FOR SELECT TO :"function_role"
    USING (trigger_id = :'trigger_id' AND bucket_name = :'bucket'
      AND object_key = :'prefix' || order_id || '/' || payload_sha256 || '.json');
COMMIT;
