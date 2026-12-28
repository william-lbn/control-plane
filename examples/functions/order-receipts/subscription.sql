\set ON_ERROR_STOP on
-- Application-owned server-side query only. Realtime has its own generated
-- login and never inherits an end user's claims from the Data API.
BEGIN;
CREATE TEMP TABLE receipt_query_guard (allowed boolean NOT NULL CHECK (allowed)) ON COMMIT DROP;
INSERT INTO receipt_query_guard
SELECT :'query_id' ~ '^rtq_[0-9a-f]{24}$'
    AND :'query_role' = 'rtr_' || substr(:'query_id',5)
    AND EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = :'query_role'
                AND NOT rolsuper AND NOT rolbypassrls)
    AND :'trigger_id' ~ '^ftr_[0-9a-f]{24}$'
    AND :'bucket' ~ '^[a-z][a-z0-9-]{1,61}[a-z0-9]$'
    AND (:'prefix' = '' OR (:'prefix' ~ '^([^/]+/)+$'
        AND :'prefix' !~ '(^|/)\.{1,2}/|[[:cntrl:]]'));
CREATE POLICY stream_order_receipts ON :"orders_schema".order_receipts
    FOR SELECT TO :"query_role"
    USING (trigger_id = :'trigger_id' AND bucket_name = :'bucket'
      AND object_key = :'prefix' || order_id || '/' || payload_sha256 || '.json');
COMMIT;
