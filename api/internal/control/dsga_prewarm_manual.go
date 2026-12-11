package control

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

func (s *server) manualDSGAPrewarm(w http.ResponseWriter, r *http.Request) {
	s.handleManualDSGAPrewarm(w, r, false)
}

func (s *server) cancelManualDSGAPrewarm(w http.ResponseWriter, r *http.Request) {
	s.handleManualDSGAPrewarm(w, r, true)
}

func (s *server) handleManualDSGAPrewarm(w http.ResponseWriter, r *http.Request, cancel bool) {
	ctx, err := dsgaCreationRequestContext(r)
	if err != nil {
		fail(w, r, 403, "permission_denied", "Current project write access required")
		return
	}
	project, endpoint, resume := r.PathValue("project"), r.PathValue("endpoint"), r.PathValue("operation")
	actor := userFrom(r).ID
	id, err := s.authorizeManualDSGAPrewarm(ctx, project, endpoint, resume, actor, requestID(r), cancel)
	switch {
	case errors.Is(err, errDSGACreationAuthority):
		fail(w, r, 403, "permission_denied", "Current project write access required")
	case errors.Is(err, pgx.ErrNoRows):
		fail(w, r, 409, "operation_conflict", "No matching original Resume prewarm operation is available")
	case err != nil:
		fail(w, r, 503, "metadata_unavailable", "Could not record the prewarm request")
	default:
		action := dsgaPrewarmOperationAction
		if cancel {
			action = "cancel_" + action
		}
		s.audit(ctx, actor, action, "endpoint", endpoint, "accepted", requestID(r))
		s.acceptCreate(w, r, project, endpoint, id, "endpoint")
	}
}

func (s *server) authorizeManualDSGAPrewarm(ctx context.Context, project, endpoint, resume, actor, request string, cancel bool) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var org, branch string
	err = tx.QueryRow(ctx, `SELECT p.org_id,e.branch_id FROM projects p JOIN endpoints e ON e.project_id=p.id WHERE p.id=$1 AND e.id=$2`, project, endpoint).Scan(&org, &branch)
	if err != nil {
		return "", err
	}
	if _, _, _, err = lockDSGAEndpointAuthority(ctx, tx, org, project, actor); err != nil {
		return "", err
	}
	if !cancel {
		if err = lockDSGAProjectParents(ctx, tx, createPayload{ProjectID: project, EndpointID: endpoint, BranchID: branch}); err != nil {
			return "", err
		}
		if _, err = tx.Exec(ctx, queueDSGAPrewarmResumeSQL, dsgaResumeAction, dsgaPrewarmOperationAction, resume, project, endpoint, actor, request); err != nil {
			return "", err
		}
	}
	var id string
	err = tx.QueryRow(ctx, `SELECT id FROM operations WHERE project_id=$1 AND resource_id=$2 AND action=$3 AND resource_type='endpoint_prewarm'
 AND id='op_' || left(encode(sha256(convert_to('neon-dsga-optional-resume-prewarm-v1:' || $4::text,'UTF8')),'hex'),24)
 AND payload->'intent'->>'runtime_operation_id'=$4 AND payload->'manual_authorization'='true'::jsonb FOR UPDATE`, project, endpoint, dsgaPrewarmOperationAction, resume).Scan(&id)
	if err != nil {
		return "", err
	}
	if cancel {
		_, err = tx.Exec(ctx, `UPDATE operations SET payload=payload || '{"cancel_requested":true}'::jsonb WHERE id=$1 AND state='retry_wait'`, id)
		if err != nil {
			return "", err
		}
	}
	return id, tx.Commit(ctx)
}
