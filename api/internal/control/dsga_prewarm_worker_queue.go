package control

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Scan only recently published original resumes. The same immutable Resume
// operation always produces the same candidate ID, including after a Worker
// restart or concurrent insertion. A duplicate is never made runnable again.
const queueDSGAPrewarmResumeSQL = `WITH candidates AS (
 SELECT r.id AS resume_id,r.project_id,r.resource_id,r.request_id,e.branch_id,b.vm_uid,b.config_uid,
 r.payload->'dsga_creation'->>'incarnation' AS incarnation,r.finished_at,
 'op_' || left(encode(sha256(convert_to('neon-dsga-optional-resume-prewarm-v1:' || r.id,'UTF8')),'hex'),24) AS id
 FROM operations r JOIN dsga_creation_bindings b ON b.operation_id=r.id
 JOIN endpoints e ON e.id=r.resource_id AND e.project_id=r.project_id AND e.dsga_runtime_operation_id=r.id
 JOIN branches br ON br.id=e.branch_id AND br.project_id=e.project_id
 JOIN projects p ON p.id=e.project_id
 WHERE r.action=$1 AND r.resource_type='endpoint' AND r.state='succeeded'
 AND r.finished_at>=clock_timestamp()-($3::integer * interval '1 second')
 AND e.state='active' AND e.endpoint_type='read_write' AND e.deleted_at IS NULL
 AND br.state='ready' AND br.deleted_at IS NULL AND br.expires_at IS NULL
 AND p.state='ready' AND p.source='managed' AND p.deleted_at IS NULL
 AND e.branch_id=r.payload->>'branch_id' AND b.vm_uid<>'' AND b.config_uid<>''
 AND r.payload->'dsga_creation'->>'incarnation'~'^[0-9a-f]{32}$'
 )
 INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload)
 SELECT c.id,c.project_id,'endpoint_prewarm',c.resource_id,$2,'retry_wait','system',c.request_id,
 jsonb_build_object('stage','queued','branch_id',c.branch_id,'intent',jsonb_build_object(
  'protocol_version',1,'operation_id',c.id,'project_id',c.project_id,'endpoint_id',c.resource_id,
  'runtime_operation_id',c.resume_id,'vm_uid',c.vm_uid,'config_uid',c.config_uid,'incarnation',c.incarnation))
 FROM candidates c WHERE NOT EXISTS(SELECT 1 FROM operations old WHERE old.id=c.id)
 ORDER BY c.finished_at,c.id LIMIT 1 ON CONFLICT(id) DO NOTHING`

func (s *server) queueDSGAPrewarmResume(ctx context.Context, windowSeconds uint32) error {
	if windowSeconds == 0 || windowSeconds > 600 {
		return errDSGAPrewarmOperationChanged
	}
	_, err := s.db.Exec(ctx, queueDSGAPrewarmResumeSQL, dsgaResumeAction, dsgaPrewarmOperationAction, windowSeconds)
	return err
}

// The ordinary Worker ignores retry_wait. This optional lane keeps that
// state while claimed so a rolling deployment or rollback cannot dispatch
// the operation through a worker that does not support the protocol.
const claimDSGAPrewarmOperationSQL = `WITH original AS (
 SELECT id FROM operations
 WHERE action=$1 AND resource_type='endpoint_prewarm' AND state='retry_wait'
 AND (lease_expires_at IS NULL OR lease_expires_at<=clock_timestamp())
 ORDER BY COALESCE(lease_expires_at,created_at),created_at,id
 FOR UPDATE SKIP LOCKED LIMIT 1
 )
 UPDATE operations o SET started_at=COALESCE(o.started_at,now()),attempts=o.attempts+1,
 lease_owner=$2,lease_expires_at=clock_timestamp()+interval '45 seconds'
 FROM original WHERE o.id=original.id
 RETURNING o.id,o.project_id,o.resource_id,o.payload`

func (s *server) claimDSGAPrewarmOperation(ctx context.Context, worker string) (dsgaPrewarmOperationFact, error) {
	var fact dsgaPrewarmOperationFact
	var id, project, endpoint string
	var raw []byte
	err := s.db.QueryRow(ctx, claimDSGAPrewarmOperationSQL, dsgaPrewarmOperationAction, worker).Scan(&id, &project, &endpoint, &raw)
	if err != nil {
		return fact, err
	}
	if decodeDSGAObject(raw, &fact) != nil || !fact.validate() || fact.BranchID == "" || fact.Intent.Operation != id || fact.Intent.Project != project ||
		fact.Intent.Endpoint != endpoint {
		return dsgaPrewarmOperationFact{}, errDSGAPrewarmOperationChanged
	}
	return fact, nil
}

func assertDSGAPrewarmLease(ctx context.Context, tx pgx.Tx, operation, worker string) error {
	var locked string
	if err := tx.QueryRow(ctx, `SELECT id FROM operations WHERE id=$1 FOR UPDATE`, operation).Scan(&locked); err != nil {
		return err
	}
	var valid bool
	err := tx.QueryRow(ctx, `SELECT action=$2 AND resource_type='endpoint_prewarm' AND state='retry_wait'
 AND lease_owner=$3 AND lease_expires_at>clock_timestamp() FROM operations WHERE id=$1`,
		operation, dsgaPrewarmOperationAction, worker).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return errLeaseLost
	}
	return nil
}

func (s *server) renewDSGAPrewarmLease(ctx context.Context, operation, worker string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = assertDSGAPrewarmLease(ctx, tx, operation, worker); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE operations SET lease_expires_at=clock_timestamp()+interval '45 seconds' WHERE id=$1`, operation); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// A bounded pause lets independent work take its turn. Failure to confirm a
// remote effect stays recoverable; this step cannot mark a budget reusable.
func (s *server) deferDSGAPrewarmOperation(ctx context.Context, operation, worker string, stepErr error) error {
	backoff := 2 * time.Second
	if stepErr != nil && !errors.Is(stepErr, errDSGAPrewarmOwnerPending) {
		backoff = 10 * time.Second
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = assertDSGAPrewarmLease(ctx, tx, operation, worker); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE operations SET lease_owner=NULL,
 lease_expires_at=clock_timestamp()+($2::bigint * interval '1 millisecond') WHERE id=$1`, operation, backoff.Milliseconds()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
