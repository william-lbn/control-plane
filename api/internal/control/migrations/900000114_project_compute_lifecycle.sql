-- No backfill. The null pair means follow the release default. Explicit
-- false still preserves the user's exact timeout independently of sizing.
ALTER TABLE project_compute_defaults
    ADD COLUMN scale_to_zero boolean,
    ADD COLUMN idle_timeout_seconds integer,
    ADD CONSTRAINT project_compute_lifecycle_pair CHECK (
        (scale_to_zero IS NULL AND idle_timeout_seconds IS NULL)
        OR (scale_to_zero IS NOT NULL AND idle_timeout_seconds IS NOT NULL
            AND idle_timeout_seconds BETWEEN 60 AND 3600)
    );

-- The immutable draft is separate from the operation payload. Enforce
-- agreement once, on acceptance. Later endpoint policy edits remain legal.
CREATE FUNCTION dsga_check_endpoint_lifecycle_birth() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    policy jsonb := NEW.draft->'lifecycle';
BEGIN
    IF policy IS NULL THEN
        RETURN NEW;
    END IF;
    IF NEW.base_action IS DISTINCT FROM 'create_endpoint'
       OR jsonb_typeof(policy) IS DISTINCT FROM 'object'
       OR jsonb_typeof(policy->'scale_to_zero') IS DISTINCT FROM 'boolean'
       OR jsonb_typeof(policy->'idle_timeout_seconds') IS DISTINCT FROM 'number'
       OR (policy->>'idle_timeout_seconds') !~ '^[0-9]{2,4}$'
       OR (policy->>'idle_timeout_seconds')::integer NOT BETWEEN 60 AND 3600
       OR policy - 'scale_to_zero' - 'idle_timeout_seconds' <> '{}'::jsonb THEN
        RAISE EXCEPTION 'invalid frozen endpoint lifecycle' USING ERRCODE='23514';
    END IF;
    IF NEW.accepted_id IS NOT NULL AND (TG_OP='INSERT' OR OLD.accepted_id IS NULL)
       AND NOT EXISTS (
           SELECT 1 FROM endpoints e
           WHERE e.id=NEW.draft#>>'{payload,endpoint_id}'
             AND e.project_id=NEW.draft#>>'{payload,project_id}'
             AND e.branch_id=NEW.draft#>>'{payload,branch_id}'
             AND e.state='provisioning' AND e.deleted_at IS NULL
             AND e.scale_to_zero=(policy->>'scale_to_zero')::boolean
             AND e.idle_timeout_seconds=(policy->>'idle_timeout_seconds')::integer
       ) THEN
        RAISE EXCEPTION 'endpoint differs from frozen lifecycle' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER dsga_endpoint_lifecycle_birth
BEFORE INSERT OR UPDATE OF draft, accepted_id ON dsga_creation_reservations
FOR EACH ROW EXECUTE FUNCTION dsga_check_endpoint_lifecycle_birth();
