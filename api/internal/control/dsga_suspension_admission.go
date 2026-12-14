package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errDSGASuspensionVersion = errors.New("suspension endpoint version changed")
var errDSGAIdleSuspensionIneligible = errors.New("DSGA idle suspension is no longer eligible")

const dsgaIdleActor = "system:idle-controller"

func dsgaAutoSuspensionEnabled() bool {
	return os.Getenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED") == "true" && creationEnabled()
}

func (s *server) suspendDSGAEndpoint(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("NEON_DSGA_SUSPENSION_ENABLED") != "true" || !creationEnabled() || len(s.idempotencyKey) < 32 {
		fail(w, r, 409, "dsga_lifecycle_not_available", "This Compute requires the DSGA suspension driver")
		return
	}
	version, ok := lifecycleVersion(w, r)
	if !ok {
		return
	}
	key, ok := creationKey(w, r)
	if !ok {
		return
	}
	project, endpoint := r.PathValue("project"), r.PathValue("endpoint")
	hash := s.createRequestHash(dsgaSuspendAction+":"+project+":"+endpoint, version)
	if s.replayCreate(w, r, key, hash, "", "endpoint") {
		return
	}
	ctx, err := dsgaCreationRequestContext(r)
	if err != nil {
		fail(w, r, 403, "permission_denied", "Current project write access required")
		return
	}
	actor := userFrom(r).ID
	id, err := s.queueDSGASuspension(ctx, project, endpoint, version, actor, requestID(r), keyHash(key), hash, nil)
	if err != nil {
		// The concurrent winner may have advanced the endpoint version before
		// this request acquired the parent locks. Check its key after rollback.
		if s.replayCreate(w, r, key, hash, "", "endpoint") {
			return
		}
		switch {
		case errors.Is(err, errDSGASuspensionVersion):
			fail(w, r, 412, "version_mismatch", "Refresh the endpoint before suspending")
		case errors.Is(err, pgx.ErrNoRows):
			fail(w, r, 404, "not_found", "Endpoint not found")
		case errors.Is(err, errDSGACreationAuthority):
			fail(w, r, 403, "permission_denied", "Current project write access required")
		case errors.Is(err, errDSGACreationIdentity), errors.Is(err, errDSGACreationConflict), dsgaSuspensionAdmissionConflict(err):
			fail(w, r, 409, "operation_conflict", "The Compute cannot start a new suspension. Retry its original suspension if one exists")
		default:
			fail(w, r, 503, "metadata_unavailable", "Could not queue the Compute suspension")
		}
		return
	}
	s.audit(ctx, actor, dsgaSuspendAction, "endpoint", endpoint, "accepted", requestID(r))
	s.acceptCreate(w, r, project, endpoint, id, "endpoint")
}

func (s *server) queueDSGASuspension(ctx context.Context, project, endpoint string, version int64, actor, request, key, hash string, idle *dsgaIdleCandidate) (string, error) {
	if idle == nil && (actor == dsgaIdleActor || actor == "" || key == "" || hash == "") {
		return "", errDSGACreationAuthority
	}
	if idle != nil && (key != "" || hash != "" || !dsgaAutoSuspensionEnabled() || actor != dsgaIdleActor || idle.vmUID == "" || idle.window < 60 || idle.window > 3600) {
		return "", errDSGAIdleSuspensionIneligible
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	p := dsgaSuspensionPayload{ProjectID: project, EndpointID: endpoint}
	var org string
	if err = tx.QueryRow(ctx, `SELECT e.branch_id,p.org_id FROM endpoints e JOIN projects p ON p.id=e.project_id
 WHERE e.id=$1 AND p.id=$2 AND e.deleted_at IS NULL AND p.deleted_at IS NULL`,
		endpoint, project).Scan(&p.BranchID, &org); err != nil {
		return "", err
	}
	if idle == nil {
		if _, _, _, err = lockDSGAEndpointAuthority(ctx, tx, org, project, actor); err != nil {
			return "", err
		}
	} else {
		var active bool
		if err = tx.QueryRow(ctx, "SELECT state='active' FROM organizations WHERE id=$1 FOR NO KEY UPDATE", org).Scan(&active); err != nil {
			return "", err
		}
		if !active {
			return "", errDSGAIdleSuspensionIneligible
		}
	}
	scope := createPayload{ProjectID: project, BranchID: p.BranchID, EndpointID: endpoint}
	if err = lockDSGAProjectParents(ctx, tx, scope); err != nil {
		return "", err
	}
	var endpointReady bool
	var current int64
	var scaleToZero bool
	var idleSeconds int
	var updated time.Time
	err = tx.QueryRow(ctx, `SELECT e.workload_kind='neonvm' AND e.state='active' AND e.workload_name=$3
 AND p.state='ready' AND p.source='managed',e.version,e.scale_to_zero,e.idle_timeout_seconds,e.updated_at
 FROM endpoints e JOIN projects p ON p.id=e.project_id WHERE e.project_id=$1 AND e.id=$2`,
		project, endpoint, kubeName(endpoint)).Scan(&endpointReady, &current, &scaleToZero, &idleSeconds, &updated)
	if err != nil {
		return "", err
	}
	if current != version {
		return "", errDSGASuspensionVersion
	}
	if !endpointReady {
		return "", errDSGACreationIdentity
	}
	var pending bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE project_id=$2
 AND ((resource_type='endpoint' AND resource_id=$1) OR (resource_type IN ('managed_auth','data_api') AND payload->>'endpoint_id'=$1)
 OR (resource_type='function' AND action IN ('deploy_function','delete_function') AND EXISTS (
     SELECT 1 FROM function_definitions f WHERE f.id=operations.resource_id AND f.project_id=$2 AND f.endpoint_id=$1)))
 AND state IN ('queued','running','retry_wait'))`, endpoint, project).Scan(&pending); err != nil {
		return "", err
	}
	if pending {
		return "", errDSGACreationConflict
	}
	timeline, err := lockDSGARetainedBranch(ctx, tx, project, p.BranchID)
	if err != nil {
		return "", err
	}
	err = tx.QueryRow(ctx, `SELECT o.id,b.vm_uid FROM operations o
 JOIN endpoints e ON e.project_id=o.project_id AND e.id=o.payload->>'endpoint_id'
 JOIN dsga_creation_bindings b ON b.operation_id=o.id
 WHERE o.project_id=$1 AND o.payload->>'endpoint_id'=$2 AND o.payload->>'branch_id'=$3
 AND o.payload->>'timeline_id'=$4
 AND o.state='succeeded' AND o.finished_at IS NOT NULL AND b.config_uid IS NOT NULL
 AND ((e.dsga_runtime_operation_id=o.id AND o.action='resume_endpoint_dsga_v1')
 OR (e.dsga_runtime_operation_id IS NULL AND o.action IN ('create_project_dsga_v1','create_endpoint_dsga_v1')
 AND (SELECT count(*) FROM operations original WHERE original.project_id=$1 AND original.payload->>'endpoint_id'=$2
   AND original.action IN ('create_project_dsga_v1','create_endpoint_dsga_v1')
   AND EXISTS(SELECT 1 FROM dsga_creation_bindings previous WHERE previous.operation_id=original.id))=1))
 AND EXISTS(SELECT 1 FROM dsga_creation_supply_facts f WHERE f.operation_id=o.id AND f.kind='runtime_selection')`,
		project, endpoint, p.BranchID, timeline).Scan(&p.CreationOperation, &p.VMUID)
	if isNoRows(err) {
		return "", errDSGACreationIdentity
	}
	if err != nil {
		return "", err
	}
	// An immutable intent records a target, not proof of publication or
	// idleness. Only resume a failed automatic selection, never a drain.
	// A manual caller has already passed the authority and version checks.
	var recoveryID string
	var failedAt time.Time
	err = tx.QueryRow(ctx, `SELECT o.id,o.finished_at FROM operations o
      JOIN dsga_suspension_intents i ON i.operation_id=o.id
      JOIN operation_steps st ON st.operation_id=o.id AND st.ordinal=0
      WHERE o.project_id=$1 AND o.resource_type='endpoint' AND o.resource_id=$2
      AND o.action='suspend_endpoint_dsga_v1' AND o.actor_id=$3 AND o.state='failed'
      AND o.retryable AND o.error_code='idle_evidence_changed' AND o.finished_at IS NOT NULL
      AND o.payload->>'vm_uid'=$4 AND o.payload->>'creation_operation_id'=$5
      AND o.payload->>'branch_id'=$6 AND o.payload->>'project_id'=$1 AND o.payload->>'endpoint_id'=$2
      AND st.name=$7 AND st.state='failed'
      AND EXISTS(SELECT 1 FROM operation_steps d WHERE d.operation_id=o.id AND d.ordinal=1
        AND d.name=$8 AND d.state='queued' AND d.attempts=0)
      AND NOT EXISTS(SELECT 1 FROM dsga_suspension_retirements r WHERE r.operation_id=o.id)
      AND NOT EXISTS(SELECT 1 FROM idempotency_keys k WHERE k.operation_id=o.id)
      FOR UPDATE OF o`, project, endpoint, dsgaIdleActor, p.VMUID, p.CreationOperation, p.BranchID,
		dsgaSuspensionSteps[0], dsgaSuspensionSteps[1]).Scan(&recoveryID, &failedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if idle != nil {
		// A failed live check can itself consume a session. Do not subtract
		// it or count samples from the previous decision toward recovery.
		if failedAt.After(updated) {
			updated = failedAt
		}
		if !scaleToZero || idleSeconds != idle.window || p.VMUID != idle.vmUID {
			return "", errDSGAIdleSuspensionIneligible
		}
		ok, err := dsgaIdleEligible(ctx, tx, endpoint, p.VMUID, updated, idleSeconds)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errDSGAIdleSuspensionIneligible
		}
	}
	// A VM has a single suspension operation. A late client may have
	// invalidated a prior automatic decision before any selection existed.
	// A frozen target requires the locked recovery decision above.
	var existing string
	err = tx.QueryRow(ctx, `UPDATE operations o SET state='queued',finished_at=NULL,
        error_code=NULL,error_message=NULL,lease_owner=NULL,lease_expires_at=NULL
      WHERE o.project_id=$1 AND o.resource_type='endpoint' AND o.resource_id=$2
      AND o.action='suspend_endpoint_dsga_v1' AND o.actor_id=$3 AND o.state='failed'
      AND o.retryable AND o.error_code='idle_evidence_changed'
      AND o.payload->>'vm_uid'=$4 AND o.payload->>'creation_operation_id'=$5
      AND o.payload->>'branch_id'=$6
      AND (o.id=$7 OR NOT EXISTS(SELECT 1 FROM dsga_suspension_intents i WHERE i.operation_id=o.id))
      AND NOT EXISTS(SELECT 1 FROM idempotency_keys k WHERE k.operation_id=o.id)
      RETURNING o.id`, project, endpoint, dsgaIdleActor, p.VMUID, p.CreationOperation, p.BranchID, recoveryID).Scan(&existing)
	if err == nil {
		if idle == nil {
			// A deliberate manual request, checked under the same endpoint locks.
			if _, err = tx.Exec(ctx, `INSERT INTO idempotency_keys(actor_id,key_hash,request_hash,operation_id)
                VALUES($1,$2,$3,$4)`, actor, key, hash, existing); err != nil {
				return "", err
			}
		}
		return existing, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	id := newID("op_")
	payload, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload)
 VALUES($1,$2,'endpoint',$3,$4,'queued',$5,$6,$7)`, id, project, endpoint, dsgaSuspendAction, actor, request, payload); err != nil {
		return "", err
	}
	for i, name := range dsgaSuspensionSteps {
		if _, err = tx.Exec(ctx, `INSERT INTO operation_steps(operation_id,ordinal,name,state) VALUES($1,$2,$3,'queued')`, id, i, name); err != nil {
			return "", err
		}
	}
	if idle == nil {
		if _, err = tx.Exec(ctx, `INSERT INTO idempotency_keys(actor_id,key_hash,request_hash,operation_id) VALUES($1,$2,$3,$4)`,
			actor, key, hash, id); err != nil {
			return "", err
		}
	}
	return id, tx.Commit(ctx)
}

func dsgaSuspensionAdmissionConflict(err error) bool {
	var pgErr *pgconn.PgError
	var fault *catalogRenameFault
	return errors.As(err, &pgErr) && (pgErr.Code == "23505" || pgErr.Code == "23514") ||
		errors.As(err, &fault) && fault.Status == 409
}
