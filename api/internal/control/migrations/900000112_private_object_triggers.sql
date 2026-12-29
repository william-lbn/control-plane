-- Previous releases supported public targets only. One leader switches the
-- database after drain. An operator pause is independent of the capture mode.
CREATE TABLE function_object_event_mode (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 private_only boolean NOT NULL
);
INSERT INTO function_object_event_mode(private_only) VALUES(false);

-- Only an explicit policy write binds the policy to a new Function version.
-- A deploy/resume changes the Function version but cannot mint an approval.
ALTER TABLE function_http_policies ADD COLUMN object_revision bigint CHECK(object_revision>0);
-- A legacy writer changing the policy without issuing a fresh revision
-- cannot transfer the former owner's authorizations.
CREATE FUNCTION guard_private_object_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.object_revision IS NOT NULL AND OLD.object_revision IS NOT NULL
    AND NEW.object_revision<=OLD.object_revision THEN
  NEW.object_revision := NULL;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_private_object_revision BEFORE UPDATE OF public_enabled,idle_enabled,actor_id,object_revision
 ON function_http_policies FOR EACH ROW EXECUTE FUNCTION guard_private_object_revision();

ALTER TABLE function_triggers ADD COLUMN private_deployment_id text,
 ADD COLUMN private_policy_revision bigint CHECK(private_policy_revision>0),
 ADD CONSTRAINT private_object_deployment_scope
 FOREIGN KEY(private_deployment_id,function_id,project_id,branch_id)
 REFERENCES function_deployments(id,function_id,project_id,branch_id),
 ADD CONSTRAINT private_object_trigger_type CHECK (
 (private_deployment_id IS NULL)=(private_policy_revision IS NULL)
 AND (private_deployment_id IS NULL OR type='storage_object_created'));

-- The restricted Storage gateway needs only current authorization, never
-- Function credentials or a grant on the HTTP policy or deployment tables.
CREATE VIEW function_private_object_targets AS
 SELECT t.id AS trigger_id,t.function_id,t.private_deployment_id AS deployment_id,t.private_policy_revision AS policy_revision
 FROM function_triggers t JOIN function_definitions f ON f.id=t.function_id
 JOIN function_http_policies h ON h.function_id=f.id AND h.object_revision=t.private_policy_revision
 JOIN users a ON a.id=t.actor_id AND NOT a.disabled
 JOIN organization_members am ON am.user_id=t.actor_id AND am.org_id=t.org_id
 LEFT JOIN project_grants ag ON ag.user_id=t.actor_id AND ag.project_id=t.project_id
 JOIN projects p ON p.id=f.project_id AND p.org_id=f.org_id
 JOIN branches b ON b.id=f.branch_id AND b.project_id=p.id
 JOIN organizations o ON o.id=f.org_id JOIN users u ON u.id=h.actor_id
 JOIN organization_members m ON m.org_id=f.org_id AND m.user_id=h.actor_id
 LEFT JOIN project_grants g ON g.project_id=f.project_id AND g.user_id=h.actor_id
 JOIN function_deployments d ON d.id=f.active_deployment_id AND d.function_id=f.id
 WHERE t.state='ready' AND t.enabled AND t.type='storage_object_created' AND t.private_deployment_id=f.active_deployment_id
 AND (am.role IN ('admin','owner','editor','developer') OR ag.role IN ('admin','editor'))
 AND h.object_revision IS NOT NULL AND NOT h.public_enabled AND NOT h.idle_enabled AND NOT h.idle_suspended
 AND f.state='active' AND f.target_deployment_id IS NULL AND d.state='completed'
 AND p.state='ready' AND p.deleted_at IS NULL AND b.state='ready' AND b.deleted_at IS NULL
 AND o.state='active' AND NOT u.disabled
 AND (m.role IN ('admin','owner','editor','developer') OR g.role IN ('admin','editor'));
