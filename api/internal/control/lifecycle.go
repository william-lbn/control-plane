package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

type suspendPayload struct {
	ProjectID     string `json:"project_id"`
	EndpointID    string `json:"endpoint_id"`
	WorkloadName  string `json:"workload_name"`
	ExpectedVMUID string `json:"expected_vm_uid,omitempty"`
}

var errDSGALifecycleDriverRequired = errors.New("DSGA endpoint requires a versioned suspension driver")

const dsgaEndpointLifecycleQuery = `SELECT EXISTS(SELECT 1 FROM operations WHERE project_id=$1 AND payload->>'endpoint_id'=$2
 AND action IN ('create_project_dsga_v1','create_branch_dsga_v1','create_endpoint_dsga_v1','resume_endpoint_dsga_v1'))`

const dsgaEndpointLifecycleExists = `EXISTS(SELECT 1 FROM operations o WHERE o.project_id=e.project_id
 AND o.payload->>'endpoint_id'=e.id AND o.action IN
 ('create_project_dsga_v1','create_branch_dsga_v1','create_endpoint_dsga_v1','resume_endpoint_dsga_v1'))`

const idleGuardSQL = `SELECT
 (SELECT count(*) FROM pg_stat_activity WHERE pid<>pg_backend_pid()
  AND backend_type='client backend' AND usename<>'control_probe' AND client_addr IS NOT NULL
  AND NOT (client_addr <<= '127.0.0.0/8'::inet) AND NOT (client_addr <<= '::1/128'::inet)),
 (SELECT count(*) FROM pg_stat_replication),
 (SELECT count(*) FROM pg_stat_subscription WHERE pid IS NOT NULL),
 (SELECT count(*) FROM pg_stat_activity WHERE backend_type='autovacuum worker')`

type computeBusyError struct{}

func (computeBusyError) Error() string { return "compute has client sessions or background work" }

// Await normal connection closure, without terminating a session or excluding
// a service login from the SQL guard. The caller holds the exclusive internal
// probe gate; external admission fencing remains a separate production gate.
func awaitComputeIdle(ctx context.Context, window, interval time.Duration, read func(context.Context) (sqlResult, error)) error {
	guardCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := read(guardCtx)
		if err != nil {
			return fmt.Errorf("idle guard query: %w", err)
		}
		if len(result.Rows) != 1 || len(result.Rows[0]) != 4 {
			return errors.New("idle guard result invalid")
		}
		idle := true
		for _, count := range result.Rows[0] {
			if fmt.Sprint(count) != "0" {
				idle = false
			}
		}
		if idle {
			return nil
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-guardCtx.Done():
			timer.Stop()
			if err := ctx.Err(); err != nil {
				return err
			}
			return computeBusyError{}
		case <-timer.C:
		}
	}
}

func (s *server) suspendCompute(ctx context.Context, p suspendPayload) error {
	name := kubeName(p.EndpointID)
	if p.WorkloadName != name {
		return errors.New("suspend workload identity mismatch")
	}
	var managed bool
	if err := s.db.QueryRow(ctx, dsgaEndpointLifecycleQuery, p.ProjectID, p.EndpointID).Scan(&managed); err != nil {
		return err
	}
	if managed {
		return errDSGALifecycleDriverRequired
	}
	release, err := s.acquireProbeGate(ctx, p.EndpointID, false)
	if err != nil {
		return err
	}
	defer release()
	secret, err := s.kube.request(ctx, http.MethodGet, s.kube.path("secret", routesSecret), nil)
	if err != nil {
		return err
	}
	raw, err := secretText(secret, "routes.json")
	if err != nil {
		return err
	}
	var routes map[string]map[string]any
	if err := json.Unmarshal([]byte(raw), &routes); err != nil {
		return err
	}
	route := routes[selector(p.EndpointID)]
	if route == nil || route["project_id"] != p.ProjectID || route["kind"] != "neonvm" || route["workload"] != name {
		return errors.New("suspend Proxy route ownership mismatch")
	}
	template, ok := route["vm_template"].(map[string]any)
	if !ok || nested(template, "metadata", "name") != name ||
		nested(template, "metadata", "labels", "neon-control/endpoint-id") != p.EndpointID {
		return errors.New("suspend Proxy recovery template missing or unowned")
	}
	vmPath := s.kube.path("vm", name)
	vm, err := s.kube.request(ctx, http.MethodGet, vmPath, nil)
	if err != nil {
		var ke kubeError
		if errors.As(err, &ke) && ke.Status == http.StatusNotFound {
			// The original deletion may have committed before its reply or the
			// Worker acknowledgement was lost. Do not cold-wake a VM just to run
			// the idle probe. Observe normal Runner retirement, then recheck VM
			// absence; any successor is preserved and makes this path fail.
			return s.kube.observeSuspendedComputeAbsence(ctx, p, 120*time.Second, 2*time.Second)
		}
		return err
	}
	if !owned(vm, p.ProjectID, p.EndpointID) || nested(vm, "status", "phase") != "Running" {
		return errors.New("suspend VM not running or unowned")
	}
	uid := stringVal(nested(vm, "metadata", "uid"))
	if uid == "" {
		return errors.New("suspend VM UID missing")
	}
	// Automatic idle evidence belongs to the VM observed by the controller.
	// A queued operation must not apply that evidence to a later cold wake.
	if p.ExpectedVMUID != "" && p.ExpectedVMUID != uid {
		return errors.New("automatic suspend VM generation changed")
	}
	config, err := s.kube.request(ctx, http.MethodGet, s.kube.path("secret", name+"-config"), nil)
	if err != nil || !owned(config, p.ProjectID, p.EndpointID) {
		return errors.New("suspend probe Secret unavailable or unowned")
	}
	password, err := secretText(config, "probePassword")
	if err != nil {
		return err
	}
	if err = awaitComputeIdle(ctx, 10*time.Second, time.Second, func(guardCtx context.Context) (sqlResult, error) {
		return runSQL(guardCtx, s.proxyHost, s.proxyPort, "control_probe", password, "postgres", selector(p.EndpointID), idleGuardSQL)
	}); err != nil {
		return err
	}
	// Verify the exact VM still exists immediately before deletion. Kubernetes
	// UID preconditions prevent a stale controller from deleting a newer wake.
	vm, err = s.kube.request(ctx, http.MethodGet, vmPath, nil)
	if err != nil {
		return err
	}
	if !owned(vm, p.ProjectID, p.EndpointID) || nested(vm, "metadata", "uid") != uid || nested(vm, "status", "phase") != "Running" {
		return errors.New("suspend VM changed after idle guard")
	}
	_, err = s.kube.request(ctx, http.MethodDelete, vmPath, map[string]any{"apiVersion": "v1", "kind": "DeleteOptions",
		"preconditions": map[string]string{"uid": uid}})
	if err != nil {
		return err
	}
	return s.kube.waitVMGenerationDeletion(ctx, p, uid, 120*time.Second, 2*time.Second)
}

// This is bounded idempotent absence recovery, not distributed admission
// fencing. A late wake after the final observation still requires the separate
// Proxy/Worker epoch gate. No VM/Pod mutation is performed by this observer.
func (k *kubeClient) observeSuspendedComputeAbsence(ctx context.Context, p suspendPayload, window, interval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	path := k.path("pod", "") + "?labelSelector=" + url.QueryEscape("vm.neon.tech/name="+p.WorkloadName)
	for {
		list, err := k.request(ctx, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		items, ok := list["items"].([]any)
		if !ok {
			return errors.New("suspend runner observation invalid")
		}
		for _, item := range items {
			pod, ok := item.(map[string]any)
			if !ok || !owned(pod, p.ProjectID, p.EndpointID) || nested(pod, "metadata", "labels", "vm.neon.tech/name") != p.WorkloadName {
				return errors.New("suspend runner ownership mismatch")
			}
		}
		_, err = k.request(ctx, http.MethodGet, k.path("vm", p.WorkloadName), nil)
		var ke kubeError
		if !errors.As(err, &ke) || ke.Status != http.StatusNotFound {
			if err != nil {
				return err
			}
			return errors.New("suspend absence recovery observed a successor; it was preserved")
		}
		if len(items) == 0 {
			return nil
		}
		// Even Succeeded/Failed or Terminating Runner Pods must disappear.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// A Proxy cold wake can replace the named VM between observations. Seeing an
// owned successor UID proves the deleted generation is gone, even when the
// brief 404 was missed. Never delete or wait for the successor to disappear.
func (k *kubeClient) waitVMGenerationDeletion(ctx context.Context, p suspendPayload, uid string, window, interval time.Duration) error {
	vmPath := k.path("vm", p.WorkloadName)
	for deadline := time.Now().Add(window); time.Now().Before(deadline); {
		vm, err := k.request(ctx, http.MethodGet, vmPath, nil)
		var ke kubeError
		if errors.As(err, &ke) && ke.Status == http.StatusNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if !owned(vm, p.ProjectID, p.EndpointID) {
			return errors.New("VM deletion observation ownership mismatch")
		}
		observed := stringVal(nested(vm, "metadata", "uid"))
		if observed == "" {
			return errors.New("VM deletion observation UID missing")
		}
		if observed != uid {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
	return errors.New("VM deletion was not observed before timeout")
}

func (s *server) queueSuspend(ctx context.Context, p suspendPayload, actor, request string) (string, error) {
	return s.queueLegacySuspend(ctx, p, actor, request, nil)
}

func (s *server) queueLegacySuspend(ctx context.Context, p suspendPayload, actor, request string, observed *legacyIdleObservation) (string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var managed bool
	if err = tx.QueryRow(ctx, dsgaEndpointLifecycleQuery, p.ProjectID, p.EndpointID).Scan(&managed); err != nil {
		return "", err
	}
	if managed {
		return "", errDSGALifecycleDriverRequired
	}
	if actor == dsgaIdleActor || observed != nil {
		if observed == nil || actor != dsgaIdleActor {
			return "", errLegacyIdleChanged
		}
		if err := confirmLegacyIdle(ctx, tx, p, *observed); err != nil {
			return "", err
		}
	}
	var exists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operations WHERE resource_type='endpoint'
		AND resource_id=$1 AND state IN ('queued','running','retry_wait'))`, p.EndpointID).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return "", errors.New("endpoint operation already active")
	}
	opID := newID("op_")
	data, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload)
		VALUES($1,$2,'endpoint',$3,'suspend_endpoint','queued',$4,$5,$6)`, opID, p.ProjectID, p.EndpointID, actor, request, data)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO operation_steps(operation_id,ordinal,name,state) VALUES($1,0,'verify_idle_and_delete_neonvm','queued')`, opID)
	if err != nil {
		return "", err
	}
	return opID, tx.Commit(ctx)
}

func (s *server) suspendEndpoint(w http.ResponseWriter, r *http.Request) {
	var managed bool
	if err := s.db.QueryRow(r.Context(), dsgaEndpointLifecycleQuery, r.PathValue("project"), r.PathValue("endpoint")).Scan(&managed); err != nil {
		fail(w, r, 503, "metadata_unavailable", "Could not check the Compute lifecycle")
		return
	}
	if managed {
		s.suspendDSGAEndpoint(w, r)
		return
	}
	item, ok := s.requireEndpoint(w, r)
	if !ok {
		return
	}
	if item["workload_kind"] != "neonvm" || item["state"] != "active" {
		fail(w, r, 422, "unsupported_endpoint", "Only a ready managed NeonVM can suspend")
		return
	}
	p := suspendPayload{ProjectID: r.PathValue("project"), EndpointID: r.PathValue("endpoint"), WorkloadName: stringVal(item["workload_name"])}
	opID, err := s.queueSuspend(r.Context(), p, userFrom(r).ID, requestID(r))
	if err != nil {
		if errors.Is(err, errDSGALifecycleDriverRequired) {
			fail(w, r, 409, "dsga_lifecycle_not_available", "This Compute requires the DSGA suspension driver")
			return
		}
		fail(w, r, 409, "operation_conflict", "Could not queue suspend operation")
		return
	}
	s.audit(r.Context(), userFrom(r).ID, "suspend_endpoint", "endpoint", p.EndpointID, "accepted", requestID(r))
	op, _ := s.operationRecord(r.Context(), opID, p.ProjectID)
	jsonResponse(w, 202, map[string]any{"resource": item, "operation": op})
}

func (s *server) endpointLifecycle(w http.ResponseWriter, r *http.Request) {
	item, ok := s.requireEndpoint(w, r)
	if !ok {
		return
	}
	if item["workload_kind"] != "neonvm" || item["state"] != "active" {
		fail(w, r, 422, "unsupported_endpoint", "Only a ready managed NeonVM supports lifecycle settings")
		return
	}
	var body computeLifecycle
	if err := readJSON(r, &body); err != nil || !body.valid() {
		fail(w, r, 422, "invalid_lifecycle", "Supply scale_to_zero and the exact timeout in the published range")
		return
	}
	project, endpoint := r.PathValue("project"), r.PathValue("endpoint")
	var managed bool
	if err := s.db.QueryRow(r.Context(), dsgaEndpointLifecycleQuery, project, endpoint).Scan(&managed); err != nil {
		fail(w, r, 503, "metadata_unavailable", "Could not confirm endpoint lifecycle driver")
		return
	}
	if r.Header.Get("If-Match") != fmt.Sprintf("\"%v\"", item["version"]) {
		fail(w, r, 412, "version_mismatch", "Reload endpoint before editing")
		return
	}
	ctx := r.Context()
	u, org := userFrom(r), accessFrom(r).OrganizationID
	var err error
	if managed {
		ctx, err = dsgaCreationRequestContext(r)
		if err != nil || (u.APIKey && roleLevel(u.KeyRole) < 2) {
			fail(w, r, 403, "forbidden", "Current project write permission is required")
			return
		}
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		fail(w, r, 503, "metadata_unavailable", "Could not update lifecycle")
		return
	}
	defer tx.Rollback(ctx)
	if managed {
		if _, _, _, err = lockDSGAEndpointAuthority(ctx, tx, org, project, u.ID); err != nil {
			if errors.Is(err, errDSGACreationAuthority) {
				fail(w, r, 403, "forbidden", "Current project write permission is required")
			} else {
				fail(w, r, 503, "metadata_unavailable", "Could not confirm project authority")
			}
			return
		}
	} else if err := lockLegacyLifecycleAuthority(ctx, tx, org, project, u); err != nil {
		failLegacyLifecycleAuthorization(w, r, err)
		return
	}
	// Order the policy edit against manual and automatic suspension.
	var version int64
	if err = tx.QueryRow(ctx, "SELECT version FROM endpoints WHERE id=$1 AND project_id=$2 AND deleted_at IS NULL FOR UPDATE", endpoint, project).Scan(&version); err != nil {
		fail(w, r, 503, "metadata_unavailable", "Could not confirm current lifecycle policy")
		return
	}
	if r.Header.Get("If-Match") != fmt.Sprintf("\"%d\"", version) {
		fail(w, r, 412, "version_mismatch", "Reload endpoint before editing")
		return
	}
	statuses, err := s.readEndpointLifecycle(ctx, tx, []string{endpoint})
	status, ok := statuses[endpoint]
	if err != nil || !ok || status.version != version || status.managed != managed || status.project != project {
		fail(w, r, 503, "metadata_unavailable", "Could not confirm endpoint lifecycle driver")
		return
	}
	if !status.capability.CanDisable {
		fail(w, r, 409, "operation_conflict", "Reload the endpoint after its current operation finishes")
		return
	}
	if body.ScaleToZero && !status.capability.Enabled {
		code := "dsga_lifecycle_not_available"
		if !managed {
			code = "lifecycle_not_available"
		}
		fail(w, r, 409, code, "Automatic suspension is unavailable")
		return
	}
	// Return the row written by this transaction, even if a later writer
	// updates the policy between commit and decoration.
	rows, err := tx.Query(ctx, `UPDATE endpoints SET scale_to_zero=$3,idle_timeout_seconds=$4,
        version=version+1,updated_at=clock_timestamp() WHERE id=$1 AND project_id=$2 AND version=$5 AND state='active'
        AND workload_kind='neonvm' AND deleted_at IS NULL RETURNING *`,
		endpoint, project, body.ScaleToZero, body.IdleTimeoutSeconds, version)
	if err != nil {
		fail(w, r, 503, "metadata_unavailable", "Could not update lifecycle")
		return
	}
	updated, err := pgx.CollectOneRow(rows, pgx.RowToMap)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, 412, "version_mismatch", "Reload endpoint before editing")
		return
	}
	if err != nil || updated["version"] != version+1 || updated["scale_to_zero"] != body.ScaleToZero || updated["idle_timeout_seconds"] != int32(body.IdleTimeoutSeconds) {
		fail(w, r, 503, "metadata_unavailable", "Could not confirm updated lifecycle")
		return
	}
	if managed {
		if err = lockDSGARequestCredentialForProject(ctx, tx, org, u.ID, project); err != nil {
			fail(w, r, 403, "forbidden", "Current project write permission is required")
			return
		}
	} else if err := lockLegacyLifecycleCredential(r, tx, org, project, endpoint, u); err != nil {
		failLegacyLifecycleAuthorization(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail(w, r, 503, "metadata_unavailable", "Could not update lifecycle")
		return
	}
	s.audit(r.Context(), userFrom(r).ID, "update_lifecycle", "endpoint", r.PathValue("endpoint"), "succeeded", requestID(r))
	jsonResponse(w, 200, s.decorateEndpoint(r.Context(), updated))
}

func (s *server) runIdleController(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			items, err := s.many(ctx, `SELECT e.id,e.project_id,e.workload_name,e.idle_timeout_seconds,e.version,
				`+dsgaEndpointLifecycleExists+` AS dsga FROM endpoints e
				WHERE e.scale_to_zero AND e.state='active' AND e.workload_kind='neonvm' AND e.deleted_at IS NULL
				AND NOT EXISTS(SELECT 1 FROM operations o WHERE o.resource_type='endpoint' AND o.resource_id=e.id
				 AND o.state IN ('queued','running','retry_wait'))`)
			if err != nil {
				s.logger.Error("idle candidates", "error", err)
				continue
			}
			for _, item := range items {
				managed := item["dsga"] == true
				if managed && !dsgaAutoSuspensionEnabled() || !managed && os.Getenv("NEON_V2_SCALE_ZERO_ENABLED") != "true" {
					continue
				}
				endpointID := stringVal(item["id"])
				runtime := s.kube.runtime(ctx, "neonvm", stringVal(item["workload_name"]))
				if runtime["observed_state"] != "active" {
					continue
				}
				seconds, ok := item["idle_timeout_seconds"].(int32)
				if !ok {
					continue
				}
				if managed {
					version, ok := item["version"].(int64)
					if ok {
						s.queueIdleDSGA(ctx, stringVal(item["project_id"]), endpointID, version,
							dsgaIdleCandidate{vmUID: stringVal(runtime["workload_uid"]), window: int(seconds)})
					}
					continue
				}
				born, parseErr := time.Parse(time.RFC3339Nano, stringVal(runtime["workload_created_at"]))
				if parseErr != nil || stringVal(runtime["workload_uid"]) == "" {
					continue
				}
				samples, readErr := s.readIdleSamples(ctx, endpointID, born, int(seconds))
				if readErr != nil || !idleWindowEligible(samples, time.Now(), born, time.Duration(seconds)*time.Second) {
					continue
				}
				p := suspendPayload{ProjectID: stringVal(item["project_id"]), EndpointID: endpointID, WorkloadName: stringVal(item["workload_name"]), ExpectedVMUID: stringVal(runtime["workload_uid"])}
				version, ok := item["version"].(int64)
				if !ok {
					continue
				}
				observed := legacyIdleObservation{version: version, seconds: int(seconds), born: born}
				if _, err = s.queueLegacySuspend(ctx, p, dsgaIdleActor, newID("req_"), &observed); err != nil && !errors.Is(err, errLegacyIdleChanged) {
					s.logger.Warn("idle suspend enqueue", "endpoint_id", endpointID, "error_type", fmt.Sprintf("%T", err))
				}
			}
		}
	}
}

func (s *server) queueIdleDSGA(ctx context.Context, project, endpoint string, version int64, idle dsgaIdleCandidate) {
	op, err := s.queueDSGASuspension(ctx, project, endpoint, version, dsgaIdleActor, newID("req_"), "", "", &idle)
	if errors.Is(err, errDSGAIdleSuspensionIneligible) || errors.Is(err, errDSGASuspensionVersion) ||
		errors.Is(err, errDSGACreationConflict) || dsgaSuspensionAdmissionConflict(err) {
		return
	}
	if err != nil {
		s.logger.Warn("DSGA idle suspend enqueue", "endpoint_id", endpoint, "error_type", fmt.Sprintf("%T", err))
		return
	}
	s.logger.Info("DSGA idle suspension queued", "endpoint_id", endpoint, "operation", op)
}
