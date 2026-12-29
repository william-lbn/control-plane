package control

import (
	"context"
	"encoding/hex"
	"errors"
	"os"

	"github.com/jackc/pgx/v5"
)

// This principal owns only the idempotency key for a verified idle Writer.
// It is neither the policy editor nor an authenticated Console user.
const dsgaSQLWakeActor = "system:sql-wake"

func dsgaSQLWakeAdmissionKey(o dsgaSQLWakeObservation) (string, error) {
	raw, err := hex.DecodeString(o.RouteSHA256)
	if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != o.RouteSHA256 || o.RegistryUID == "" ||
		o.Role != dsgaApplicationRole || o.EndpointID == "" || o.Selector != selector(o.EndpointID) ||
		o.Version < 1 || o.ProjectID == "" || o.BranchID == "" || o.TenantID == "" || o.TimelineID == "" ||
		o.CreationID == "" || o.SuspensionID == "" || o.VMUID == "" || o.ConfigUID == "" ||
		o.ServiceUID == "" || o.ComputeInstanceID == "" || o.Incarnation == "" || o.PGBootID == 0 {
		return "", errDSGACreationIdentity
	}
	// Bind all attested fields, including the route and registry. The outer
	// ticket's session, expiry and nonce are deliberately not part of this key.
	return "sql-wake-" + requestHash("dsga-sql-wake-v1", o), nil
}

type dsgaSQLWakeAttempt struct {
	id, state, actor, hash string
}

func (a dsgaSQLWakeAttempt) promoted(owner, hash string, version, suspended int64) bool {
	return a.id != "" && a.id == owner && a.hash != "" && a.hash == hash &&
		a.state == "succeeded" && suspended > 0 && version-1 == suspended
}

// Only the first attempt can be observed by SQL wake. A failed attempt may
// subsequently be retired and explicitly replaced by an operator. It must
// never cause an automatic retry or make a stale ticket follow a successor.
func firstDSGASQLWakeAttempt(ctx context.Context, tx pgx.Tx, o dsgaSQLWakeObservation, key string) (dsgaSQLWakeAttempt, error) {
	var a dsgaSQLWakeAttempt
	var matches bool
	err := tx.QueryRow(ctx, `SELECT r.id,r.state,r.actor_id,COALESCE(k.request_hash,''),
 r.project_id=$4 AND r.resource_type='endpoint' AND r.resource_id=$5 AND r.payload->>'endpoint_id'=$5
 AND r.payload->>'branch_id'=$6 AND r.payload->>'endpoint_type'='read_write'
 AND r.payload->>'tenant_id'=$7 AND r.payload->>'timeline_id'=$8
 FROM operations r LEFT JOIN idempotency_keys k ON k.operation_id=r.id AND k.actor_id=$2 AND k.key_hash=$3
 WHERE r.action='resume_endpoint_dsga_v1' AND r.payload->>'resume_from'=$1
 AND NOT (r.payload ? 'resume_replaces')`,
		o.SuspensionID, dsgaSQLWakeActor, keyHash(key), o.ProjectID, o.EndpointID, o.BranchID, o.TenantID, o.TimelineID).
		Scan(&a.id, &a.state, &a.actor, &a.hash, &matches)
	if errors.Is(err, pgx.ErrNoRows) {
		return dsgaSQLWakeAttempt{}, nil
	}
	if err != nil {
		return dsgaSQLWakeAttempt{}, err
	}
	if !matches {
		return dsgaSQLWakeAttempt{}, errDSGACreationIdentity
	}
	return a, nil
}

// The internal broker authenticates the peer and ticket and verifies the
// route outside SQL. No Kubernetes calls, connection waits or probes happen
// under these locks. A returned ID identifies an operation, never readiness.
func (s *server) admitDSGASQLWake(ctx context.Context, observed dsgaSQLWakeObservation) (string, error) {
	key, err := dsgaSQLWakeAdmissionKey(observed)
	if err != nil {
		return "", err
	}
	if s == nil || s.db == nil || len(s.idempotencyKey) < 32 {
		return "", errDSGARuntimeUnavailable
	}
	p := createPayload{ProjectID: observed.ProjectID, BranchID: observed.BranchID, EndpointID: observed.EndpointID, TenantID: observed.TenantID}
	// Preserve the public resume request hash so a concurrent authorized
	// explicit caller can join the same operation with its own independent key.
	hash := s.createRequestHash(dsgaResumeAction+":"+p.ProjectID+":"+p.EndpointID, observed.Version)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var org string
	if err = tx.QueryRow(ctx, `SELECT o.id FROM organizations o JOIN projects p ON p.org_id=o.id
 WHERE p.id=$1 AND o.state='active' FOR NO KEY UPDATE OF o`, p.ProjectID).Scan(&org); err != nil {
		return "", err
	}
	if err = lockDSGAProjectParents(ctx, tx, p); err != nil {
		return "", err
	}

	// The idle controller can hand a failed selection to a human without
	// changing actor_id. Its manual key permanently excludes that suspension.
	var state, owner, region string
	var major uint32
	var version int64
	err = tx.QueryRow(ctx, `SELECT e.state,e.version,COALESCE(e.dsga_runtime_operation_id,''),p.postgres_version,p.region_id
 FROM endpoints e JOIN projects p ON p.id=e.project_id JOIN branches b ON b.project_id=p.id AND b.id=e.branch_id
 JOIN operations gone ON gone.project_id=p.id AND gone.resource_type='endpoint' AND gone.resource_id=e.id
 WHERE p.id=$1 AND b.id=$2 AND e.id=$3 AND p.org_id=$4 AND p.tenant_id=$5 AND b.timeline_id=$6
 AND p.source='managed' AND p.state='ready' AND b.state='ready' AND b.expires_at IS NULL
 AND e.endpoint_type='read_write' AND e.workload_kind='neonvm' AND e.workload_name=$7 AND e.selector=$8 AND e.scale_to_zero
 AND gone.id=$9 AND gone.action='suspend_endpoint_dsga_v1' AND gone.state='succeeded' AND gone.actor_id=$10
 AND gone.payload->>'creation_operation_id'=$11 AND gone.payload->>'vm_uid'=$12
 AND NOT EXISTS (SELECT 1 FROM idempotency_keys k WHERE k.operation_id=gone.id)
 FOR SHARE OF gone`, p.ProjectID, p.BranchID, p.EndpointID, org, p.TenantID, observed.TimelineID, kubeName(p.EndpointID),
		observed.Selector, observed.SuspensionID, dsgaIdleActor, observed.CreationID, observed.VMUID).
		Scan(&state, &version, &owner, &major, &region)
	if err != nil {
		return "", err
	}
	if !dsgaSupportedPostgresVersion(major) {
		return "", errDSGARuntimeUnavailable
	}
	attempt, err := firstDSGASQLWakeAttempt(ctx, tx, observed, key)
	if err != nil {
		return "", err
	}
	if attempt.hash != "" && attempt.hash != hash {
		return "", errDSGACreationIdentity
	}
	if state == "active" {
		// Only a receipt already bound to this exact ticket may read back the
		// newly promoted generation after the original commit response was lost.
		if attempt.promoted(owner, hash, version, observed.Version) {
			return attempt.id, nil
		}
		return "", errDSGASuspensionVersion
	}
	if state != "suspended" || version != observed.Version {
		return "", errDSGASuspensionVersion
	}
	// Re-resolve the current generation, sealed creation, suspension intent,
	// retirement, drain steps and original PostgreSQL boot after the lock wait.
	current, err := readDSGASQLWakeObservation(ctx, tx, p.ProjectID, p.EndpointID)
	if err != nil {
		return "", err
	}
	// Only the broker can authenticate these two Kubernetes facts. They
	// remain bound to the receipt, but are not metadata database columns.
	expected := observed
	expected.RegistryUID, expected.RouteSHA256 = "", ""
	if current != expected {
		return "", errDSGACreationIdentity
	}
	if attempt.hash == hash {
		switch attempt.state {
		case "queued", "running", "retry_wait", "failed", "cancelled":
			return attempt.id, nil
		default:
			return "", errDSGACreationConflict
		}
	}
	if s.kube == nil || !dsgaAutoSuspensionEnabled() || os.Getenv("NEON_DSGA_SUSPENSION_ENABLED") != "true" {
		return "", errDSGARuntimeUnavailable
	}
	var id string
	if attempt.id != "" {
		if attempt.actor == dsgaSQLWakeActor || (attempt.state != "queued" && attempt.state != "running" && attempt.state != "retry_wait") {
			return "", errDSGACreationConflict
		}
		id, err = joinCurrentDSGAResume(ctx, tx, p, version, dsgaSQLWakeActor, key, hash)
		if err == nil && id != attempt.id {
			return "", errDSGACreationConflict
		}
	} else {
		id, err = s.queueDSGAResumeTx(ctx, tx, p, major, region, version, dsgaSQLWakeActor, newID("req_"), key, hash)
	}
	if err != nil {
		return "", err
	}
	// Verify the exact predecessor and key written by the shared admission
	// path before committing. A replacement must never escape this transaction.
	bound, err := firstDSGASQLWakeAttempt(ctx, tx, observed, key)
	if err != nil {
		return "", err
	}
	if id == "" || bound.id != id || bound.hash != hash {
		return "", errDSGACreationIdentity
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return id, nil
}
