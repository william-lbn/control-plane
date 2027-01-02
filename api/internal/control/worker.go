package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type boundsPayload struct {
	ProjectID    string `json:"project_id"`
	EndpointID   string `json:"endpoint_id"`
	WorkloadName string `json:"workload_name"`
	MinCPU       int    `json:"min_cpu_milli"`
	MaxCPU       int    `json:"max_cpu_milli"`
	MinMem       int    `json:"min_memory_mib"`
	MaxMem       int    `json:"max_memory_mib"`
}

var errDriverPanic = errors.New("worker driver panic")

func (s *server) runWorker(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	workerID := newID("worker_")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.workOnce(ctx, workerID); err != nil {
				s.logger.Error("worker cycle", "error", err)
			}
		}
	}
}

const nextWorkerOperationSQL = `SELECT o.id,o.project_id,o.resource_id,o.action,o.payload FROM operations o
        WHERE (o.state='queued' OR (o.state='running' AND o.lease_expires_at < now()))
        AND (o.action<>'deploy_function' OR NOT EXISTS (
          SELECT 1 FROM operations w JOIN function_definitions f ON f.id=o.resource_id AND f.project_id=o.project_id
          WHERE w.id=o.payload->>'writer_resume_operation_id' AND w.project_id=o.project_id AND w.resource_id=f.endpoint_id
          AND w.resource_type='endpoint' AND w.action='resume_endpoint_dsga_v1'
          AND w.payload->>'branch_id'=f.branch_id AND w.state IN ('queued','running','retry_wait')))
        ORDER BY o.created_at FOR UPDATE OF o SKIP LOCKED LIMIT 1`

func (s *server) workOnce(ctx context.Context, workerID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id, projectID, resourceID, action string
	var payload []byte
	err = tx.QueryRow(ctx, nextWorkerOperationSQL).Scan(&id, &projectID, &resourceID, &action, &payload)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE operations SET state='running',started_at=COALESCE(started_at,now()),
		lease_owner=$2,lease_expires_at=now()+interval '45 seconds',attempts=attempts+1,
        error_code=NULL,error_message=NULL,finished_at=NULL WHERE id=$1`, id, workerID)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	runCtx, cancel := context.WithTimeout(ctx, s.operationBudget(action))
	defer cancel()
	leaseDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-leaseDone:
				return
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if leaseErr := s.renewOperationLease(runCtx, id, workerID); leaseErr != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer close(leaseDone)
	var stepErr error
	var createP createPayload
	var suspensionP dsgaSuspensionPayload
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				stepErr = errDriverPanic
				s.logger.Error("worker driver panic", "operation_id", id, "panic_type", fmt.Sprintf("%T", recovered))
			}
		}()
		switch action {
		case "delete_endpoint", "cleanup_failed_endpoint":
			var p endpointDeletionPayload
			stepErr = json.Unmarshal(payload, &p)
			if stepErr == nil && (p.ProjectID != projectID || p.EndpointID != resourceID || (p.FailedCreateOperationID != "") != (action == "cleanup_failed_endpoint")) {
				stepErr = errors.New("endpoint deletion operation scope mismatch")
			}
			if stepErr == nil {
				stepErr = s.reconcileEndpointDeletion(runCtx, id, workerID, p)
			}
		case "deploy_function":
			var p functionDeploymentOperation
			if json.Unmarshal(payload, &p) != nil || p.ProjectID != projectID || p.FunctionID != resourceID || !p.valid() {
				stepErr = errors.New("Function operation scope rejected")
			} else if stepErr = s.verifyFunctionWriterResume(runCtx, p); stepErr == nil {
				stepErr = s.reconcileFunctionDeployment(runCtx, id, workerID, p.functionInstanceTarget)
			}
		case "suspend_function", "delete_function":
			var p functionStopTarget
			if json.Unmarshal(payload, &p) != nil || p.ProjectID != projectID || p.FunctionID != resourceID || !functionDefinitionID.MatchString(p.FunctionID) || p.Generation < 1 || p.Delete != (action == "delete_function") {
				stepErr = errors.New("Function stop operation scope rejected")
			} else {
				stepErr = s.reconcileFunctionStop(runCtx, id, workerID, p)
			}
		case "enable_object_storage", "disable_object_storage":
			var p objectStoragePayload
			stepErr = json.Unmarshal(payload, &p)
			if stepErr == nil && (p.ProjectID != projectID || p.BranchID != resourceID) {
				stepErr = errors.New("Object Storage operation scope mismatch")
			}
			if stepErr == nil {
				stepErr = s.reconcileObjectStorage(runCtx, id, workerID, action, p)
			}
		case "delete_project", "delete_branch", "cleanup_failed_project", "cleanup_failed_branch", "expire_branch", "recover_project":
			var p deletionPayload
			stepErr = json.Unmarshal(payload, &p)
			if stepErr == nil && (p.ProjectID != projectID || ((action == "cleanup_failed_project" || action == "cleanup_failed_branch") != (p.FailedCreateOperationID != "")) || ((action == "expire_branch") != (p.ExpirationGeneration > 0)) || ((action == "delete_project" || action == "cleanup_failed_project" || action == "recover_project") && resourceID != projectID) || ((action == "delete_branch" || action == "cleanup_failed_branch" || action == "expire_branch") && (len(p.BranchIDs) != 1 || p.BranchIDs[0] != resourceID))) {
				stepErr = errors.New("deletion operation scope mismatch")
			}
			if stepErr == nil {
				stepErr = s.reconcileDeletion(runCtx, id, workerID, action, p)
			}
		case "enable_data_api", "disable_data_api":
			var p dataAPIPayload
			stepErr = json.Unmarshal(payload, &p)
			if stepErr == nil && (p.ProjectID != projectID || p.BranchID != resourceID) {
				stepErr = errors.New("Data API operation scope mismatch")
			}
			if stepErr == nil {
				stepErr = s.reconcileDataAPI(runCtx, id, workerID, action, p)
			}
		case "enable_managed_auth", "disable_managed_auth":
			var p managedAuthPayload
			stepErr = json.Unmarshal(payload, &p)
			if stepErr == nil && (p.ProjectID != projectID || p.BranchID != resourceID) {
				stepErr = errors.New("Managed Auth operation scope mismatch")
			}
			if stepErr == nil {
				stepErr = s.reconcileManagedAuth(runCtx, id, workerID, action, p)
			}
		case registerRealtimeSource, retireRealtimeSource:
			var p realtimeSourceOperation
			if json.Unmarshal(payload, &p) != nil || !p.valid() || p.ProjectID != projectID || p.ID != resourceID {
				stepErr = errors.New("Realtime source Operation scope rejected")
			} else {
				stepErr = s.reconcileRealtimeSource(runCtx, id, workerID, action, p)
			}
		case registerRealtimeQuery, retireRealtimeQuery:
			var p realtimeQueryOperation
			if json.Unmarshal(payload, &p) != nil || !p.valid() || p.ProjectID != projectID || p.ID != resourceID {
				stepErr = errors.New("Realtime query Operation scope rejected")
			} else {
				stepErr = s.reconcileRealtimeQuery(runCtx, id, workerID, action, p)
			}
		case "update_default_database_owner":
			var p defaultOwnerPayload
			if err := json.Unmarshal(payload, &p); err != nil {
				stepErr = err
			} else if p.ProjectID != projectID || p.BranchID != resourceID || !p.valid() {
				stepErr = errors.New("default database Owner Operation scope mismatch")
			} else {
				stepErr = s.reconcileDefaultDatabaseOwner(runCtx, id, workerID, p)
			}
		case "restore_catalog_identity":
			var p catalogIdentityRestorePayload
			if err := json.Unmarshal(payload, &p); err != nil {
				stepErr = err
			} else if p.ProjectID != projectID || p.BranchID != resourceID || !p.validRestore() {
				stepErr = errors.New("catalog identity restore Operation scope mismatch")
			} else {
				stepErr = s.reconcileCatalogIdentityRestore(runCtx, id, workerID, p)
			}
		case "rename_role", "rename_database":
			var p catalogRenamePayload
			if err := json.Unmarshal(payload, &p); err != nil {
				stepErr = err
			} else if p.ProjectID != projectID || p.BranchID != resourceID || action != "rename_"+p.Kind || !p.valid() || !p.bindingsValid() {
				stepErr = errors.New("catalog rename Operation scope mismatch")
			} else {
				stepErr = s.reconcileCatalogRename(runCtx, id, workerID, p)
			}
		case "create_role", "rotate_role_password", "delete_role", "create_database", "delete_database", "update_database_owner":
			var p catalogPayload
			if err := json.Unmarshal(payload, &p); err != nil {
				stepErr = err
			} else if p.ProjectID != projectID || (action == "update_database_owner" && (p.BranchID != resourceID || p.ExpectedVersion < 1 || p.DatabaseOID == 0)) {
				stepErr = errors.New("catalog operation project identity mismatch")
			} else {
				stepErr = s.reconcileCatalog(runCtx, id, workerID, action, p)
			}
		case "create_project_dsga_v1", "create_branch_dsga_v1", "create_endpoint_dsga_v1", dsgaResumeAction:
			// 复用原Worker租约和步骤；只从不可变Operation重载计划，
			// 不把版本化创建送入legacy VM/凭据/固定PG版本路径。
			var binding *dsgaCreationBinding
			binding, stepErr = s.loadDSGACreationBinding(runCtx, id, workerID)
			if stepErr == nil {
				createP = binding.intent.createPayload
				switch action {
				case dsgaResumeAction:
					stepErr = s.reconcileDSGAResume(runCtx, binding)
				case "create_endpoint_dsga_v1":
					stepErr = s.reconcileDSGAEndpoint(runCtx, binding)
				case "create_branch_dsga_v1":
					stepErr = s.reconcileDSGAStorageBranch(runCtx, binding)
				default:
					stepErr = s.reconcileDSGAProject(runCtx, binding)
				}
			}
		case "create_project", "create_branch", "create_endpoint":
			if err := json.Unmarshal(payload, &createP); err != nil {
				stepErr = err
			} else {
				stepErr = s.reconcileCreate(runCtx, id, workerID, action, createP)
			}
		case "suspend_endpoint":
			var p suspendPayload
			if err := json.Unmarshal(payload, &p); err != nil {
				stepErr = err
			} else {
				stepErr = s.createStep(runCtx, id, workerID, 0, "verify_idle_and_delete_neonvm", func(ctx context.Context) error {
					return s.suspendCompute(ctx, p)
				})
			}
		case dsgaRetireResumeAction:
			var p dsgaFailedResumeRetirement
			if err := decodeDSGAObject(payload, &p); err != nil {
				stepErr = err
			} else if p.ProjectID != projectID || p.EndpointID != resourceID {
				stepErr = errDSGACreationIdentity
			} else {
				stepErr = s.reconcileFailedDSGAResumeRetirement(runCtx, id, workerID, p)
			}
		case dsgaSuspendAction:
			if err := decodeDSGAObject(payload, &suspensionP); err != nil {
				stepErr = err
			} else if suspensionP.ProjectID != projectID || suspensionP.EndpointID != resourceID {
				stepErr = errDSGACreationIdentity
			} else {
				stepErr = s.reconcileDSGASuspension(runCtx, id, workerID, suspensionP)
			}
		case "update_endpoint":
			var p boundsPayload
			if err := json.Unmarshal(payload, &p); err != nil {
				stepErr = err
			} else {
				// Operations queued before this release omitted project_id in payload.
				// The persisted Operation is authoritative for scope, including replay.
				if p.ProjectID == "" {
					p.ProjectID = projectID
				}
				if p.ProjectID != projectID {
					stepErr = errors.New("bounds operation project identity mismatch")
				}
				if stepErr == nil {
					stepErr = s.setCreateStep(runCtx, id, workerID, 0, "running", "")
				}
				if stepErr == nil {
					stepErr = s.reconcileEndpointBounds(runCtx, id, workerID, p)
				}
				if stepErr == nil {
					stepErr = s.setCreateStep(runCtx, id, workerID, 0, "succeeded", "")
				}
				if stepErr == nil {
					stepErr = s.setCreateStep(runCtx, id, workerID, 1, "running", "")
				}
				if stepErr == nil {
					var metadataTx pgx.Tx
					metadataTx, stepErr = s.db.Begin(runCtx)
					if stepErr == nil {
						stepErr = assertCreateLeaseTx(runCtx, metadataTx, id, workerID)
					}
					if stepErr == nil {
						_, stepErr = metadataTx.Exec(runCtx, `UPDATE endpoints SET min_cpu_milli=$2,max_cpu_milli=$3,
                    min_memory_mib=$4,max_memory_mib=$5,
                    version=version+CASE WHEN ROW(min_cpu_milli,max_cpu_milli,min_memory_mib,max_memory_mib)
                        IS DISTINCT FROM ROW($2::integer,$3::integer,$4::integer,$5::integer) THEN 1 ELSE 0 END,
                    updated_at=now() WHERE id=$1`,
							p.EndpointID, p.MinCPU, p.MaxCPU, p.MinMem, p.MaxMem)
					}
					if stepErr == nil {
						stepErr = metadataTx.Commit(runCtx)
					} else if metadataTx != nil {
						_ = metadataTx.Rollback(runCtx)
					}
					if stepErr == nil {
						stepErr = s.setCreateStep(runCtx, id, workerID, 1, "succeeded", "")
					} else {
						_ = s.setCreateStep(runCtx, id, workerID, 1, "failed", "metadata update failed")
					}
				} else {
					_ = s.setCreateStep(runCtx, id, workerID, 0, "failed", "Kubernetes patch failed")
				}
			}
		default:
			stepErr = fmt.Errorf("unsupported action %s", action)
		}
	}()
	state, code, message, retryable := "succeeded", "", "", false
	if stepErr != nil {
		state = "failed"
		code = "reconcile_failed"
		message = "External reconciliation failed; inspect structured service logs by operation ID"
		retryable = true
		s.logger.Error("operation failed", "operation_id", id, "error_type", fmt.Sprintf("%T", stepErr))
		var execution sqlExecutionError
		if errors.As(stepErr, &execution) {
			failure := classifySQLFailure(stepErr)
			s.logger.Error("operation SQL failure", "operation_id", id, "stage", failure.stage, "sqlstate", failure.sqlState, "error_class", failure.class)
		}
		var dependency kubeError
		if errors.As(stepErr, &dependency) {
			s.logger.Error("operation dependency failure", "operation_id", id, "http_status", dependency.Status)
		}
	}
	var waitErr vmWaitError
	var busy computeBusyError
	if errors.As(stepErr, &busy) {
		code, message = "compute_in_use", "Compute still has SQL sessions, replication, subscriptions or autovacuum work after the idle drain window; close connections and retry"
	}
	var prerequisite dataAPIPrerequisiteError
	if errors.As(stepErr, &prerequisite) {
		code, message = prerequisite.code, prerequisite.message
	}
	if errors.Is(stepErr, errDSGAQualificationJobFailed) {
		code, message = "qualification_job_failed", "Compute setup failed. Contact support with the operation ID."
	}
	if errors.Is(stepErr, errDSGAQualificationUnconfirmed) {
		code, message = "qualification_unconfirmed", "Compute setup could not be confirmed. Contact support with the operation ID."
	}
	if errors.Is(stepErr, errFunctionWriterResume) {
		code, message = "function_writer_resume_required", "Retry the original Writer resume successfully before retrying the Function Operation"
	}
	if errors.Is(stepErr, errFunctionRuntimeResource) {
		code, message = "function_runtime_identity_rejected", "Original Function VM/Service UID, complete specification or availability rejected; preserve its identity and inspect before recovery"
	}
	if errors.As(stepErr, &waitErr) {
		code = "compute_not_ready"
		s.logger.Warn("compute readiness failed", "operation_id", id, "vm_phase", startupPhase(waitErr.phase), "runner_reason", waitErr.runnerReason, "deadline", errors.Is(waitErr, context.DeadlineExceeded))
	}
	if runCtx.Err() != nil && ctx.Err() == nil {
		state, retryable = "failed", true
		if code != "compute_not_ready" {
			code, message = "reconcile_timeout", "Reconciliation timed out"
		}
	}
	if action == dsgaSuspendAction && errors.Is(stepErr, errDSGAIdleSuspensionIneligible) {
		state, code, message, retryable = "failed", "idle_evidence_changed", "Idle evidence changed before drain. The endpoint remains active. A new idle window or an explicit request is required.", true
	}
	if errors.Is(stepErr, errDriverPanic) {
		state, code, message, retryable = "failed", "driver_panic", "Worker driver failed internally; inspect operation ID and repair before retry", false
	}
	if errors.Is(stepErr, errFunctionGuestBootstrapUnavailable) {
		state, code, message, retryable = "failed", "function_guest_bootstrap_unavailable", "Original Function guest failed to become ready within 150 seconds of Running; inspect its fixed boot-stage log, then explicitly stop the original instance before resuming retained source", false
	}
	message, startupFailed := startupFailureMessage(stepErr, message)
	if startupFailed && code == "compute_not_ready" && waitErr.placementUnavailable() {
		code = "compute_placement_unavailable"
	}
	// Commit the result and any failure cleanup under the same locked lease.
	// A stale worker must not change resource state after a successor has claimed
	// the operation. The service context is used because runCtx may have timed out.
	finishTx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer finishTx.Rollback(ctx)
	if state == "succeeded" && action == dsgaSuspendAction {
		scope := createPayload{ProjectID: projectID, BranchID: suspensionP.BranchID, EndpointID: resourceID}
		if err = lockDSGAProjectParents(ctx, finishTx, scope); err != nil {
			return err
		}
	}
	if (state == "failed" && dsgaCreationBaseAction(action) != "" && createP.ProjectID != "") || (state == "succeeded" && action == dsgaResumeAction) {
		if err = lockDSGAProjectParents(ctx, finishTx, createP); err != nil {
			return err
		}
	}
	if err = assertCreateLeaseTx(ctx, finishTx, id, workerID); err != nil {
		return err
	}
	if state == "failed" {
		var qualifierFailure *qualificationFailureError
		if errors.As(stepErr, &qualifierFailure) {
			if err = appendQualificationFailure(ctx, finishTx, id, qualifierFailure.fact); err != nil {
				return err
			}
		}
		if action == "deploy_function" {
			if _, err = finishTx.Exec(ctx, `UPDATE function_definitions SET state='degraded',updated_at=now()
 WHERE id=$1 AND project_id=$2 AND generation=(SELECT (payload->>'generation')::bigint FROM operations WHERE id=$3)
 AND target_deployment_id=(SELECT payload->>'deployment_id' FROM operations WHERE id=$3)
 AND state NOT IN ('deleting','deleted')`, resourceID, projectID, id); err != nil {
				return err
			}
		}
		if action == "enable_object_storage" || action == "disable_object_storage" {
			if _, err = finishTx.Exec(ctx, `UPDATE object_storage_instances SET state='degraded',updated_at=now() WHERE branch_id=$1 AND project_id=$2 AND generation=(SELECT (payload->>'generation')::bigint FROM operations WHERE id=$3)`, resourceID, projectID, id); err != nil {
				return err
			}
		}
		if action == "enable_managed_auth" || action == "disable_managed_auth" {
			if _, err = finishTx.Exec(ctx, `UPDATE managed_auth_instances SET state='degraded',updated_at=now() WHERE branch_id=$1 AND project_id=$2 AND generation=(SELECT (payload->>'generation')::bigint FROM operations WHERE id=$3)`, resourceID, projectID, id); err != nil {
				return err
			}
		}
		if action == "enable_data_api" || action == "disable_data_api" {
			if _, err = finishTx.Exec(ctx, `UPDATE data_api_instances SET state='degraded',updated_at=now()
				WHERE branch_id=$1 AND project_id=$2 AND generation=(SELECT (payload->>'generation')::bigint FROM operations WHERE id=$3)`, resourceID, projectID, id); err != nil {
				return err
			}
			if _, err = finishTx.Exec(ctx, `UPDATE branch_service_instances SET observed_state='degraded',last_observed_at=now()
				WHERE branch_id=$1 AND service_kind='data_api'`, resourceID); err != nil {
				return err
			}
		}
		if _, err = finishTx.Exec(ctx, `UPDATE operation_steps SET state='failed',
			detail='Reconciliation interrupted',updated_at=now()
			WHERE operation_id=$1 AND state='running'`, id); err != nil {
			return err
		}
		createAction := action
		if base := dsgaCreationBaseAction(action); base != "" {
			createAction = base
		}
		// 失败只更新用户可见状态，不清理原租户、Timeline、凭据或VM；
		// 原Operation重试仍由持久绑定恢复，不能因超时再分配一套资源。
		if createAction == "create_project" {
			if _, err = finishTx.Exec(ctx, `UPDATE projects SET state='error',updated_at=now()
				WHERE id=$1 AND state<>'ready'`, createP.ProjectID); err != nil {
				return err
			}
		}
		if createAction == "create_project" || createAction == "create_branch" {
			if _, err = finishTx.Exec(ctx, `UPDATE branches SET state='error'
				WHERE id=$1 AND state<>'ready'`, createP.BranchID); err != nil {
				return err
			}
		}
		if (createAction == "create_project" || createAction == "create_branch" || createAction == "create_endpoint") && createP.EndpointID != "" {
			if _, err = finishTx.Exec(ctx, `UPDATE endpoints SET state='error',updated_at=now()
				WHERE id=$1 AND state<>'active'`, createP.EndpointID); err != nil {
				return err
			}
		}
	}
	tag, err := finishTx.Exec(ctx, `UPDATE operations SET state=$2,error_code=NULLIF($3,''),error_message=NULLIF($4,''),
        retryable=$5,finished_at=now(),lease_owner=NULL,lease_expires_at=NULL
		WHERE id=$1 AND lease_owner=$6 AND lease_expires_at>clock_timestamp() AND state='running'`,
		id, state, code, message, retryable, workerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errLeaseLost
	}
	if state == "succeeded" && action == dsgaSuspendAction {
		if err = commitDSGASuspension(ctx, finishTx, id, projectID, resourceID); err != nil {
			return err
		}
	}
	if state == "succeeded" && action == dsgaResumeAction {
		if err = commitDSGAResume(ctx, finishTx, id, projectID, resourceID); err != nil {
			return err
		}
	}
	err = finishTx.Commit(ctx)
	if startupFailed {
		// A commit error is ambiguous. Neither outcome implies a VM or quota release.
		if err != nil {
			s.logger.Warn("compute failure recording unconfirmed", "operation_id", id)
		} else {
			s.logger.Info("compute failure recorded", "operation_id", id, "state", state, "retryable", retryable)
		}
	}
	return err
}

func (s *server) retryFailed(ctx context.Context, id, project string) error {
	// The migration-owned trigger serializes admission with parent lifecycle
	// locks, including failed creation. A second readiness predicate here would
	// incorrectly forbid retrying the original create_project in state=error.
	tag, err := s.db.Exec(ctx, `UPDATE operations SET state='queued',finished_at=NULL,error_code=NULL,error_message=NULL,
		lease_owner=NULL,lease_expires_at=NULL WHERE id=$1 AND project_id=$2 AND state='failed' AND retryable`, id, project)
	if err != nil {
		var denied *pgconn.PgError
		if errors.As(err, &denied) && denied.Code == "23514" {
			return pgx.ErrNoRows // Lifecycle denial is a conflict, not a transient DB failure.
		}
		return err
	}
	if tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

// 复用原Operation租约，只约束管理执行器，绝不控制普通SQL生存。
// 等锁期间过期后不能续约自我复活；接管必须回到原workOnce认领流程。
func (s *server) renewOperationLease(ctx context.Context, operationID, workerID string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := assertCreateLeaseTx(ctx, tx, operationID, workerID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE operations SET lease_expires_at=clock_timestamp()+interval '45 seconds' WHERE id=$1`, operationID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
