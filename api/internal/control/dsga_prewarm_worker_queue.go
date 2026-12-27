package control

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Queue one explicitly authorized original Resume.
const queueDSGAPrewarmResumeSQL = `WITH candidates AS (
 SELECT r.id AS resume_id,r.project_id,r.resource_id,r.request_id,e.branch_id,b.vm_uid,b.config_uid,
 r.payload->'dsga_creation'->>'incarnation' AS incarnation,r.finished_at,
 'op_' || left(encode(sha256(convert_to('neon-dsga-optional-resume-prewarm-v1:' || r.id,'UTF8')),'hex'),24) AS id
 FROM operations r JOIN dsga_creation_bindings b ON b.operation_id=r.id
 JOIN endpoints e ON e.id=r.resource_id AND e.project_id=r.project_id AND e.dsga_runtime_operation_id=r.id
 JOIN branches br ON br.id=e.branch_id AND br.project_id=e.project_id
 JOIN projects p ON p.id=e.project_id
 WHERE r.action=$1 AND r.resource_type='endpoint' AND r.state='succeeded'
 AND r.finished_at IS NOT NULL AND b.incarnation=r.payload->'dsga_creation'->>'incarnation' AND r.id=$3 AND r.project_id=$4 AND r.resource_id=$5
 AND e.state='active' AND e.endpoint_type='read_write' AND e.deleted_at IS NULL
 AND br.state='ready' AND br.deleted_at IS NULL AND br.expires_at IS NULL
 AND p.state='ready' AND p.source='managed' AND p.deleted_at IS NULL
 AND e.branch_id=r.payload->>'branch_id' AND b.vm_uid<>'' AND b.config_uid<>''
 AND r.payload->'dsga_creation'->>'incarnation'~'^[0-9a-f]{32}$'
 )
 INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload)
 SELECT c.id,c.project_id,'endpoint_prewarm',c.resource_id,$2,'retry_wait',$6,$7,
 jsonb_build_object('manual_authorization',true,'stage','queued','branch_id',c.branch_id,'intent',jsonb_build_object(
  'protocol_version',1,'operation_id',c.id,'project_id',c.project_id,'endpoint_id',c.resource_id,
  'runtime_operation_id',c.resume_id,'vm_uid',c.vm_uid,'config_uid',c.config_uid,'incarnation',c.incarnation))
 FROM candidates c ON CONFLICT(id) DO NOTHING`

// The ordinary Worker ignores retry_wait. This optional lane keeps that
// state while claimed so a rolling deployment or rollback cannot dispatch
// the operation through a worker that does not support the protocol.
const claimDSGAPrewarmOperationSQL = `WITH original AS (
 SELECT id FROM operations
 WHERE action=$1 AND resource_type='endpoint_prewarm' AND state='retry_wait'
 AND payload->'manual_authorization'='true'::jsonb AND actor_id<>'system'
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

func (s *server) renewDSGAPrewarmLease(ctx context.Context, fact dsgaPrewarmOperationFact, worker string) error {
	// 领取后可能已有取消请求。沿用冻结阶段的完整 JSONB 比较，拒绝旧快照取得新的执行租约。
	if !fact.ManualAuthorization || !fact.validate() {
		return errDSGAPrewarmOperationChanged
	}
	operation := fact.Intent.Operation
	expected, err := json.Marshal(fact)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = assertDSGAPrewarmLease(ctx, tx, operation, worker); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE operations SET lease_expires_at=clock_timestamp()+interval '45 seconds'
 WHERE id=$1 AND payload=$2::jsonb AND lease_owner=$3 AND lease_expires_at>clock_timestamp()`, operation, string(expected), worker)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errDSGAPrewarmOperationChanged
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
