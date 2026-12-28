package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// Recovery observation belongs to the control plane. The local Owner cannot
// see a suspension that has been accepted but has not reached its ConfigMap.
// Bind both sides to the original generation, including a resumed endpoint.
type recoveryGeneration struct {
	Project     string `json:"project_id"`
	Branch      string `json:"branch_id"`
	Endpoint    string `json:"endpoint_id"`
	Operation   string `json:"runtime_operation_id"`
	Namespace   string `json:"namespace"`
	VM          string `json:"vm_uid"`
	Compute     string `json:"compute_instance_id"`
	Config      string `json:"config_uid"`
	Incarnation string `json:"incarnation"`
}

var errRecoveryObservation = errors.New("cannot verify current Compute generation")

// RecoveryObservationMaxBytes bounds the JSON input before any DB access.
const RecoveryObservationMaxBytes = 4096

func parseRecoveryGeneration(raw []byte) (recoveryGeneration, error) {
	var g recoveryGeneration
	if dsgapi.UnmarshalObjectBounded(raw, &g, RecoveryObservationMaxBytes, 32) != nil ||
		!dsgaPlanNamespace.MatchString(g.Namespace) || len(g.Namespace) > 63 ||
		len(g.Incarnation) != 32 || g.Incarnation == "00000000000000000000000000000000" {
		return recoveryGeneration{}, errRecoveryObservation
	}
	id, err := hex.DecodeString(g.Incarnation)
	if err != nil || hex.EncodeToString(id) != g.Incarnation {
		return recoveryGeneration{}, errRecoveryObservation
	}
	for _, s := range []string{g.Project, g.Branch, g.Endpoint, g.Operation, g.VM, g.Compute, g.Config} {
		if dsgapi.ValidateID(s, "recovery identity") != nil {
			return recoveryGeneration{}, errRecoveryObservation
		}
	}
	return g, nil
}

func (g recoveryGeneration) matches(rt *dsgaEndpointRuntime) bool {
	return rt != nil && g.Operation == rt.Operation && g.Project == rt.Payload.ProjectID &&
		g.Branch == rt.Payload.BranchID && g.Endpoint == rt.Payload.EndpointID &&
		g.VM == rt.VMUID && g.Config == rt.ConfigUID && g.Compute == rt.Plan.ComputeInstanceID &&
		g.Incarnation == rt.Plan.Incarnation && g.Namespace == rt.Plan.Namespace
}

// Keep pending admission, durable intent and retirement independent. In
// particular, a failed worker can leave an intent before publishing a selection.
type recoveryConflicts struct {
	ActiveOperation  bool `json:"active_operation"`
	PriorSuspension  bool `json:"prior_suspension"`
	SuspensionIntent bool `json:"suspension_intent"`
	Retirement       bool `json:"retirement"`
}

// RecoveryObservation is a statement about one snapshot only. It contains
// neither connection information nor a reusable authorization.
type RecoveryObservation struct {
	GenerationSHA256 string            `json:"generation_sha256"`
	State            string            `json:"state"`
	Conflicts        recoveryConflicts `json:"conflicts"`
}

func (g recoveryGeneration) report(c recoveryConflicts) RecoveryObservation {
	b, _ := json.Marshal(g) // Only validated strings enter the digest.
	h := sha256.Sum256(b)
	state := "no_conflict_observed"
	if c != (recoveryConflicts{}) {
		state = "inspect_original"
	}
	return RecoveryObservation{GenerationSHA256: hex.EncodeToString(h[:]), State: state, Conflicts: c}
}

// ObserveDSGARecovery uses one read-only snapshot, never a tenant connection.
// A snapshot cannot reserve an endpoint. The caller must NOT convert a clean
// observation into permission to open a gate or to issue an Owner command.
func ObserveDSGARecovery(ctx context.Context, metadataDSN string, raw []byte) (RecoveryObservation, error) {
	var zero RecoveryObservation
	g, err := parseRecoveryGeneration(raw)
	if err != nil || metadataDSN == "" {
		return zero, errRecoveryObservation
	}
	db, err := pgx.Connect(ctx, metadataDSN)
	if err != nil {
		return zero, errRecoveryObservation
	}
	defer db.Close(ctx)
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return zero, errRecoveryObservation
	}
	defer tx.Rollback(ctx)
	rt, err := readDSGAEndpointRuntime(ctx, tx, g.Project, g.Endpoint)
	if err != nil || !g.matches(rt) {
		return zero, errRecoveryObservation
	}

	// Require a committed, initialized runtime. A stale success from a
	// previous incarnation, or a reused endpoint name, is not sufficient.
	var c recoveryConflicts
	err = tx.QueryRow(ctx, recoveryConflictsSQL, g.conflictArgs()...).
		Scan(&c.ActiveOperation, &c.PriorSuspension, &c.SuspensionIntent, &c.Retirement)
	if err != nil || tx.Commit(ctx) != nil {
		return zero, errRecoveryObservation
	}
	return g.report(c), nil
}

// Match the Worker's ordered step definitions. A surviving final step alone
// cannot prove that the original initialization and proxy probes completed.
func (g recoveryGeneration) conflictArgs() []any {
	return []any{g.Project, g.Branch, g.Endpoint, g.Operation, kubeName(g.Endpoint),
		g.VM, g.Config, g.Compute, g.Namespace, g.Incarnation,
		dsgaProjectCreateSteps(), dsgaEndpointCreateSteps()}
}

// Both the number of rows and the number of matching ordinals must agree.
// operation_steps has a primary key on (operation_id, ordinal).
// Observation and admission always count every active operation. Dispatch
// and settlement exclude only their own already locked reservation.
const recoveryConflictsSQL = recoveryCheckPrefix + recoveryCheckBody
const recoveryDispatchSQL = recoveryCheckPrefix + "a.id <> $13::text AND " + recoveryCheckBody
const recoveryCheckPrefix = `SELECT
 EXISTS(SELECT 1 FROM operations a
   WHERE a.project_id=e.project_id AND `
const recoveryCheckBody = `a.state IN ('queued','running','retry_wait')
   AND (a.resource_id IN (e.project_id,e.branch_id,e.id)
        OR a.payload->>'endpoint_id'=e.id OR a.payload->>'vm_uid'=b.vm_uid
        OR (a.resource_type='function' AND EXISTS(SELECT 1 FROM function_definitions f
            WHERE f.project_id=e.project_id AND f.id=a.resource_id AND f.endpoint_id=e.id))))
 OR EXISTS(SELECT 1 FROM default_database_owners d WHERE d.project_id=e.project_id
            AND d.branch_id=e.branch_id AND d.state='updating'),
 coalesce(s.present,false), coalesce(s.intent,false), coalesce(s.retired,false)
 FROM endpoints e
 JOIN projects p ON p.id=e.project_id
 JOIN organizations org ON org.id=p.org_id
 JOIN branches br ON br.id=e.branch_id AND br.project_id=p.id
 JOIN operations o ON o.project_id=p.id AND o.id=$4
 JOIN dsga_creation_bindings b ON b.operation_id=o.id
 CROSS JOIN LATERAL (
   SELECT CASE
     WHEN o.action='create_project_dsga_v1' AND e.dsga_runtime_operation_id IS NULL THEN $11::text[]
     WHEN o.action='create_endpoint_dsga_v1' AND e.dsga_runtime_operation_id IS NULL THEN $12::text[]
     WHEN o.action='resume_endpoint_dsga_v1' AND e.dsga_runtime_operation_id=o.id THEN $12::text[]
   END AS steps
 ) expected
 CROSS JOIN LATERAL (
   SELECT count(*)>0 AS present,bool_or(i.operation_id IS NOT NULL) AS intent,
          bool_or(r.operation_id IS NOT NULL) retired
   FROM operations a
   LEFT JOIN dsga_suspension_intents i ON i.operation_id=a.id
   LEFT JOIN dsga_suspension_retirements r ON r.operation_id=i.operation_id
   WHERE a.project_id=e.project_id AND a.action='suspend_endpoint_dsga_v1'
     AND (a.payload->>'vm_uid'=b.vm_uid OR a.payload->>'creation_operation_id'=o.id)
 ) s
 WHERE p.id=$1 AND br.id=$2 AND e.id=$3 AND p.source='managed' AND p.state='ready'
 AND org.state='active' AND br.state='ready' AND br.expires_at IS NULL
 AND p.deleted_at IS NULL AND br.deleted_at IS NULL AND e.deleted_at IS NULL
 AND e.workload_kind='neonvm' AND e.state='active' AND e.workload_name=b.vm_name AND b.vm_name=$5
 AND b.vm_uid=$6 AND b.config_uid=$7 AND b.compute_instance_id=$8 AND b.namespace=$9 AND b.incarnation=$10
 AND o.state='succeeded' AND o.finished_at IS NOT NULL AND br.timeline_id=o.payload->>'timeline_id'
 AND b.intent_digest=pg_catalog.sha256(pg_catalog.convert_to(o.payload::text,'UTF8'))
 AND EXISTS(SELECT 1 FROM dsga_creation_supply_facts f WHERE f.operation_id=o.id AND f.kind='runtime_selection')
 AND cardinality(expected.steps)>0
 AND (SELECT count(*)=cardinality(expected.steps) AND count(want.pos)=count(*)
      FROM operation_steps st
      LEFT JOIN unnest(expected.steps) WITH ORDINALITY want(name,pos)
        ON st.ordinal=want.pos-1 AND st.name=want.name AND st.state='succeeded'
      WHERE st.operation_id=o.id)`
