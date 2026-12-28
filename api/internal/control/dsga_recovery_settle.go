package control

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

// Only a trusted installation controller can supply the inspector's output.
// No public JSON endpoint or generic retry worker may settle Owner recovery.
// A successful result means the original Owner transition has been recorded.
// SQL traffic, latency, WAL and resource retirement require separate evidence.
func (s *server) settleDSGARecovery(ctx context.Context, r recoveryReservation, archived recoveryArchiveIndex, inspected []byte) error {
	report, err := originalRecoveryReceipt(inspected, r, archived)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	// Check current authorization and the exact dispatch before touching
	// Kubernetes. Repeat under the final lock after the independent reads.
	if err := s.checkRecoveryAttempt(ctx, r); err != nil {
		return err
	}
	snapshot, err := s.readRecoveryOwner(ctx, r.Generation)
	if err != nil || !snapshot.confirms(archived, report) {
		return errRecoveryReserved
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return errRecoveryReserved
	}
	defer tx.Rollback(ctx)
	if err := recordRecoveryResultTx(ctx, tx, r, report); err != nil || !snapshot.fresh(time.Now()) {
		return errRecoveryReserved
	}
	// On an ambiguous commit, reconciliation can only inspect this exact row.
	// Do not try to consume another dispatch or infer failure from a timeout.
	commitErr := tx.Commit(ctx)
	if commitErr != nil && ctx.Err() != nil {
		// The original caller is gone. A short, independent read is the
		// only operation allowed to outlive its deadline.
		lookup, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		return checkRecordedRecovery(lookup, s.db, r, report)
	}
	return checkRecordedRecovery(ctx, s.db, r, report)
}

func (s *server) checkRecoveryAttempt(ctx context.Context, r recoveryReservation) error {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return errRecoveryReserved
	}
	defer tx.Rollback(ctx)
	if err := lockRecoveryAttempt(ctx, tx, r); err != nil {
		return err
	}
	return nil
}

// Lock the complete ordered step set under the active parent. A queued,
// never-dispatched attempt is not eligible even if the endpoint looks healthy.
func lockRecoveryAttempt(ctx context.Context, tx pgx.Tx, r recoveryReservation) error {
	payload, err := r.payload()
	if err != nil || lockRecoveryAdmission(ctx, tx, r, payload, recoveryVerify) != nil {
		return errRecoveryReserved
	}
	rows, err := tx.Query(ctx, `SELECT ordinal,name,state,attempts FROM operation_steps
 WHERE operation_id=$1 ORDER BY ordinal FOR UPDATE`, r.Operation)
	if err != nil {
		return errRecoveryReserved
	}
	defer rows.Close()
	type step struct {
		ordinal     int
		name, state string
		attempts    int
	}
	want := [...]step{
		{0, "reserve_generation", "succeeded", 0},
		{1, "dispatch_once", "running", 1},
		{2, "verify_original_receipt", "queued", 0},
	}
	for _, expected := range want {
		var got step
		if !rows.Next() || rows.Scan(&got.ordinal, &got.name, &got.state, &got.attempts) != nil || got != expected {
			return errRecoveryReserved
		}
	}
	if rows.Next() || rows.Err() != nil {
		return errRecoveryReserved
	}
	return nil
}

func (v recoveryOriginalReceipt) resultPayload(r recoveryReservation) ([]byte, error) {
	original, err := r.payload()
	if err != nil || v.Status != "original_confirmed" || v.Plan != r.Plan ||
		v.Sequence == 0 || !recoveryDigestValid(v.Journal) {
		return nil, errRecoveryReserved
	}
	var fields map[string]string
	if json.Unmarshal(original, &fields) != nil {
		return nil, errRecoveryReserved
	}
	fields["verified_owner_receipt_sha256"] = v.digest()
	return json.Marshal(fields)
}

// Update steps and release the unique active endpoint slot in one transaction.
// The caller must roll back on any error, including loss of lease freshness.
func recordRecoveryResultTx(ctx context.Context, tx pgx.Tx, r recoveryReservation, v recoveryOriginalReceipt) error {
	result, err := v.resultPayload(r)
	if err != nil || lockRecoveryAttempt(ctx, tx, r) != nil {
		return errRecoveryReserved
	}
	tag, err := tx.Exec(ctx, `UPDATE operation_steps SET state='succeeded',attempts=1,updated_at=clock_timestamp()
 WHERE operation_id=$1 AND (
  (ordinal=1 AND name='dispatch_once' AND state='running' AND attempts=1)
  OR (ordinal=2 AND name='verify_original_receipt' AND state='queued' AND attempts=0))`, r.Operation)
	if err != nil || tag.RowsAffected() != 2 {
		return errRecoveryReserved
	}
	tag, err = tx.Exec(ctx, `UPDATE operations SET state='succeeded',finished_at=clock_timestamp(),payload=$2::jsonb
 WHERE id=$1 AND action=$3 AND state='running' AND finished_at IS NULL`, r.Operation, result, dsgaRecoveryAction)
	if err != nil || tag.RowsAffected() != 1 {
		return errRecoveryReserved
	}
	return nil
}

type recoveryResultReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Also usable after a lost commit response. This is a historical read, never
// authority to call the Owner again or evidence that SQL is currently healthy.
func checkRecordedRecovery(ctx context.Context, db recoveryResultReader, r recoveryReservation, v recoveryOriginalReceipt) error {
	result, err := v.resultPayload(r)
	if err != nil {
		return err
	}
	var verified bool
	err = db.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM operations o WHERE id=$1 AND project_id=$2 AND resource_type='endpoint' AND resource_id=$3
 AND action=$4 AND actor_id=$5 AND request_id=$6 AND payload=$7::jsonb
 AND state='succeeded' AND NOT retryable AND lease_owner IS NULL AND lease_expires_at IS NULL
 AND error_code IS NULL AND error_message IS NULL AND attempts=1 AND started_at IS NOT NULL
 AND finished_at IS NOT NULL AND finished_at>=started_at
 AND (SELECT count(*)=3 AND bool_and(state='succeeded' AND (
  (ordinal=0 AND name='reserve_generation' AND attempts=0)
  OR (ordinal=1 AND name='dispatch_once' AND attempts=1)
  OR (ordinal=2 AND name='verify_original_receipt' AND attempts=1)))
 FROM operation_steps WHERE operation_id=o.id))`,
		r.Operation, r.Generation.Project, r.Generation.Endpoint, dsgaRecoveryAction,
		r.Actor, r.Request, result).Scan(&verified)
	if err != nil || !verified {
		return errRecoveryReserved
	}
	return nil
}
