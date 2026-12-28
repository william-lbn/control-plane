package control

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// This operation owns the same active endpoint slot as suspension. It must
// never be picked up by the ordinary retrying worker. A lost response means
// inspect the original operation, even if the initiating process has exited.
const dsgaRecoveryAction = "recover_endpoint_service_dsga_v1"

var errRecoveryReserved = errors.New("inspect the original endpoint operation")

// Only store digests in operations. The caller archives the full, sensitive
// preimage separately before admission. No credential or raw journal is public.
type recoveryReservation struct {
	Generation                recoveryGeneration
	Operation, Actor, Request string
	Plan, Selector, Archive   string
}

func recoveryDigestValid(sum string) bool {
	b, err := hex.DecodeString(sum)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == sum && sum != "0000000000000000000000000000000000000000000000000000000000000000"
}

func (r recoveryReservation) payload() ([]byte, error) {
	g := r.Generation
	raw, err := json.Marshal(g)
	if err != nil {
		return nil, errRecoveryReserved
	}
	if checked, e := parseRecoveryGeneration(raw); e != nil || checked != g {
		return nil, errRecoveryReserved
	}
	for _, id := range []string{r.Operation, r.Actor, r.Request} {
		if dsgapi.ValidateID(id, "recovery reservation") != nil {
			return nil, errRecoveryReserved
		}
	}
	if r.Operation == g.Operation {
		return nil, errRecoveryReserved
	}
	for _, sum := range []string{r.Plan, r.Selector, r.Archive} {
		if !recoveryDigestValid(sum) {
			return nil, errRecoveryReserved
		}
	}
	return json.Marshal(map[string]string{
		"project_id": g.Project, "branch_id": g.Branch, "endpoint_id": g.Endpoint,
		"runtime_operation_id": g.Operation, "vm_uid": g.VM,
		"generation_sha256": g.report(recoveryConflicts{}).GenerationSHA256,
		"plan_sha256":       r.Plan, "selector_sha256": r.Selector, "archive_sha256": r.Archive,
	})
}

type recoveryPhase uint8

const (
	recoveryReserve recoveryPhase = iota
	recoveryDispatch
	recoveryVerify
)

// Lock in the same order as suspension. A read-only snapshot or a successful
// reservation does not authorize a later dispatch. Both transactions must
// establish that the actor still has access to this exact compute generation.
func lockRecoveryAdmission(ctx context.Context, tx pgx.Tx, r recoveryReservation, payload []byte, phase recoveryPhase) error {
	g := r.Generation
	var level, org string
	if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&level); err != nil || level != "read committed" {
		return errRecoveryReserved
	}
	if err := tx.QueryRow(ctx, "SELECT org_id FROM projects WHERE id=$1 AND deleted_at IS NULL", g.Project).Scan(&org); err != nil {
		return errRecoveryReserved
	}
	tenant, major, _, err := lockDSGAEndpointAuthority(ctx, tx, org, g.Project, r.Actor)
	if err != nil {
		return errRecoveryReserved
	}
	if err = lockDSGAProjectParents(ctx, tx, createPayload{ProjectID: g.Project, BranchID: g.Branch, EndpointID: g.Endpoint}); err != nil {
		return errRecoveryReserved
	}
	rt, err := readDSGAEndpointRuntime(ctx, tx, g.Project, g.Endpoint)
	if err != nil || !g.matches(rt) || rt.Payload.TenantID != tenant || rt.Plan.PostgresVersion != major {
		return errRecoveryReserved
	}
	query, args := recoveryConflictsSQL, g.conflictArgs()
	if phase != recoveryReserve {
		attempts := 0
		switch phase {
		case recoveryDispatch:
		case recoveryVerify:
			attempts = 1
		default:
			return errRecoveryReserved
		}
		// Exempt only the exact locked reservation from the original conflict
		// check. Changed credentials, plan, generation or archive must fail.
		var locked string
		if err = tx.QueryRow(ctx, `SELECT id FROM operations
 WHERE id=$1 AND project_id=$2 AND resource_type='endpoint' AND resource_id=$3
 AND action=$4 AND actor_id=$5 AND request_id=$6 AND payload=$7::jsonb AND state='running'
 AND NOT retryable AND lease_owner IS NULL AND lease_expires_at IS NULL
 AND started_at IS NOT NULL AND finished_at IS NULL AND error_code IS NULL AND error_message IS NULL
 AND attempts=$8 FOR UPDATE`,
			r.Operation, g.Project, g.Endpoint, dsgaRecoveryAction, r.Actor, r.Request, payload, attempts).Scan(&locked); err != nil || locked != r.Operation {
			return errRecoveryReserved
		}
		query, args = recoveryDispatchSQL, append(args, locked)
	}
	var conflicts recoveryConflicts
	if err = tx.QueryRow(ctx, query, args...).Scan(
		&conflicts.ActiveOperation, &conflicts.PriorSuspension, &conflicts.SuspensionIntent, &conflicts.Retirement); err != nil || conflicts != (recoveryConflicts{}) {
		return errRecoveryReserved
	}
	return nil
}

// An unconfirmed commit never authorizes dispatch. The durable operation
// carries the reference to the archived preimage, never its private bytes.
func reserveRecoveryTx(ctx context.Context, tx pgx.Tx, r recoveryReservation) error {
	payload, err := r.payload()
	if err != nil {
		return err
	}
	if err = lockRecoveryAdmission(ctx, tx, r, payload, recoveryReserve); err != nil {
		return err
	}
	g := r.Generation
	// The parent locks serialize admission. Check even terminal rows: neither
	// a new request ID nor a new actor may replay the same Owner selector.
	// The unique active endpoint index also covers conflicting direct writers.
	tag, err := tx.Exec(ctx, `INSERT INTO operations
 (id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload,started_at,retryable,lease_owner,lease_expires_at)
 SELECT $1,$2,'endpoint',$3,$4,'running',$5,$6,$7::jsonb,clock_timestamp(),false,NULL,NULL
 WHERE NOT EXISTS(SELECT 1 FROM operations
  WHERE project_id=$2 AND resource_type='endpoint' AND resource_id=$3 AND action=$4
  AND (request_id=$6 OR payload->>'selector_sha256'=$8 OR payload->>'plan_sha256'=$9))
 ON CONFLICT DO NOTHING`, r.Operation, g.Project, g.Endpoint, dsgaRecoveryAction, r.Actor, r.Request, payload, r.Selector, r.Plan)
	if err != nil || tag.RowsAffected() != 1 {
		return errRecoveryReserved
	}
	tag, err = tx.Exec(ctx, `INSERT INTO operation_steps(operation_id,ordinal,name,state)
 VALUES($1,0,'reserve_generation','succeeded'),($1,1,'dispatch_once','queued'),($1,2,'verify_original_receipt','queued')`, r.Operation)
	if err != nil || tag.RowsAffected() != 3 {
		return errRecoveryReserved
	}
	return nil
}

// consumeRecoveryDispatchTx records one non-renewable attempt. Only the
// transaction that changes the queued step and receives an unambiguous commit
// may proceed to the Owner gate. Querying a running step confers no rights.
func consumeRecoveryDispatchTx(ctx context.Context, tx pgx.Tx, r recoveryReservation) error {
	payload, err := r.payload()
	if err != nil {
		return err
	}
	if err = lockRecoveryAdmission(ctx, tx, r, payload, recoveryDispatch); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `WITH dispatched AS (
 UPDATE operation_steps s SET state='running',attempts=1,updated_at=clock_timestamp()
 FROM operations o
 WHERE o.id=$1 AND o.project_id=$2 AND o.resource_type='endpoint' AND o.resource_id=$3
 AND o.action=$4 AND o.actor_id=$5 AND o.request_id=$6 AND o.payload=$7::jsonb
 AND o.state='running' AND NOT o.retryable AND o.lease_owner IS NULL AND o.lease_expires_at IS NULL
 AND s.operation_id=o.id AND s.ordinal=1 AND s.name='dispatch_once' AND s.state='queued' AND s.attempts=0
 AND (SELECT count(*) FROM operation_steps WHERE operation_id=o.id)=3
 AND EXISTS(SELECT 1 FROM operation_steps WHERE operation_id=o.id AND ordinal=0 AND name='reserve_generation' AND state='succeeded')
 AND EXISTS(SELECT 1 FROM operation_steps WHERE operation_id=o.id AND ordinal=2 AND name='verify_original_receipt' AND state='queued' AND attempts=0)
 RETURNING s.operation_id)
 UPDATE operations SET attempts=1 FROM dispatched
 WHERE id=dispatched.operation_id AND attempts=0 AND state='running'`,
		r.Operation, r.Generation.Project, r.Generation.Endpoint, dsgaRecoveryAction, r.Actor, r.Request, payload)
	if err != nil || tag.RowsAffected() != 1 {
		return errRecoveryReserved
	}
	return nil
}
