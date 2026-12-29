package control

import (
	"context"
	"errors"
	"os"

	"github.com/jackc/pgx/v5"
)

// Only a synthetic Fetch Request URL. The existing InstanceClient calls the
// admitted manager IP via TLS/HMAC and never resolves this hostname.
const privateObjectOrigin = "https://object-trigger.invalid"

func privateObjectMode() bool {
	return os.Getenv("NEON_FUNCTION_OBJECT_EVENTS_PRIVATE_ONLY") == "true"
}

func objectOriginAllowed(private bool, publicOrigin string) bool {
	return private == (publicOrigin == "")
}

func matchesObjectMode(private bool, deployment string, policy int64) bool {
	if private {
		return policy > 0 && functionDeploymentID.MatchString(deployment)
	}
	return deployment == "" && policy == 0
}

// The original HTTP reader stays public-only. A delivery never obtains
// authority from a missing policy, a schedule, or an earlier public event.
// Accept both a transaction and a pool to avoid nested pool acquisitions.
func readTriggerIdentity(ctx context.Context, db functionIdentityReader, branch, slug, kind, deployment string, policy int64) (functionHTTPIdentity, error) {
	var out functionHTTPIdentity
	if kind != "storage_object_created" {
		if privateObjectMode() || policy != 0 || deployment != "" || (kind != "" && kind != "schedule") {
			return out, errFunctionsPlatform
		}
		return readFunctionHTTPIdentity(ctx, db, branch, slug)
	}
	if !objectOriginAllowed(privateObjectMode(), functionPublicOrigin()) || !matchesObjectMode(privateObjectMode(), deployment, policy) {
		return out, errFunctionsPlatform
	}
	if deployment == "" {
		return readFunctionHTTPIdentity(ctx, db, branch, slug)
	}
	var member, grant string
	err := db.QueryRow(ctx, `SELECT f.id,f.project_id,f.branch_id,f.slug,f.state,f.version,h.actor_id,m.role,COALESCE(g.role,'')
 FROM function_definitions f JOIN function_http_policies h ON h.function_id=f.id
 JOIN projects p ON p.id=f.project_id AND p.org_id=f.org_id
 JOIN branches b ON b.id=f.branch_id AND b.project_id=p.id
 JOIN organizations o ON o.id=f.org_id JOIN users u ON u.id=h.actor_id
 JOIN organization_members m ON m.org_id=f.org_id AND m.user_id=h.actor_id
 LEFT JOIN project_grants g ON g.project_id=f.project_id AND g.user_id=h.actor_id
 JOIN function_deployments d ON d.id=f.active_deployment_id AND d.function_id=f.id
 WHERE f.branch_id=$1 AND f.slug=$2 AND f.active_deployment_id=$3 AND h.object_revision=$4
 AND NOT h.public_enabled AND NOT h.idle_enabled AND NOT h.idle_suspended
 AND f.state='active' AND f.target_deployment_id IS NULL AND d.state='completed'
 AND p.state='ready' AND p.deleted_at IS NULL AND b.state='ready' AND b.deleted_at IS NULL
 AND o.state='active' AND NOT u.disabled`, branch, slug, deployment, policy).Scan(
		&out.ID, &out.Project, &out.Branch, &out.Slug, &out.State, &out.Version, &out.Actor, &member, &grant)
	if err == nil && effectivePermission(member, grant) < 2 {
		return functionHTTPIdentity{}, errBackendCredentialInvalid
	}
	return out, err
}

// The established controller leader owns mode transitions. Every capture holds
// the shared transaction lock through the dirty-marker commit, even in a
// restricted Storage gateway. A later native rollback is handled by the usual
// marker sweep. No change of mode may erase an outbox or strand a queued retry.
var errObjectModeDrain = errors.New("object delivery mode change requires original mode: pause subscriptions and drain dirty outboxes and pending invocations")

func (s *server) activateObjectMode(ctx context.Context) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(794210119)`); err != nil {
		return err
	}
	var current bool
	if err = tx.QueryRow(ctx, `SELECT private_only FROM function_object_event_mode WHERE singleton FOR UPDATE`).Scan(&current); err != nil {
		return err
	}
	private := privateObjectMode()
	if current == private {
		return tx.Commit(ctx)
	}
	// Keep a live lease untouched. An expired dispatch never authorizes replay.
	if err = expireTriggerLeases(ctx, tx); err != nil {
		return err
	}
	var blocked bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM storage_event_branches WHERE dirty)
 OR EXISTS(SELECT 1 FROM function_triggers WHERE enabled AND state='ready' AND (type='storage_object_created' OR $1))
 OR EXISTS(SELECT 1 FROM function_trigger_invocations WHERE state IN ('queued','dispatching') AND (object_event_id IS NOT NULL OR $1))`, private).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		if err = tx.Commit(ctx); err != nil {
			return err
		}
		return errObjectModeDrain
	}
	if _, err = tx.Exec(ctx, `UPDATE function_object_event_mode SET private_only=$1 WHERE singleton`, private); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func lockObjectMode(ctx context.Context, tx pgx.Tx, gateway bool) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(794210119)`); err != nil {
		return false, err
	}
	var private bool
	if err := tx.QueryRow(ctx, `SELECT private_only FROM function_object_event_mode WHERE singleton`).Scan(&private); err != nil {
		return false, err
	}
	if !gateway && private != privateObjectMode() {
		return false, errObjectModeDrain
	}
	return private, nil
}

func (s *server) objectDispatchAvailable(ctx context.Context) bool {
	if !s.functionObjectEventsEnabled() {
		return false
	}
	var private bool
	return s.db.QueryRow(ctx, `SELECT private_only FROM function_object_event_mode WHERE singleton`).Scan(&private) == nil && private == privateObjectMode()
}
