package control

import (
	"context"
	"encoding/json"
	"strings"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
	"github.com/william-lbn/control-plane/api/internal/adapter"
	"github.com/william-lbn/control-plane/api/internal/functionsql"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// This value crosses the ticket and transaction boundaries. Never put a
// verifier, credential snapshot or Secret in it. The two registry fields
// are obtained outside SQL and are compared again after authentication.
type dsgaSQLWakeObservation struct {
	ProjectID, BranchID, EndpointID, TenantID, TimelineID  string
	SuspensionID, CreationID, VMUID, ConfigUID, ServiceUID string
	Incarnation, ComputeInstanceID, Role, Selector         string
	RouteSHA256, RegistryUID                               string
	Version                                                int64
	PGBootID                                               uint64
}

type dsgaSQLWakeReader interface {
	connectionDefaultReader
	dsgaRuntimeQueryer
}

// The immutable credential Secret belongs to the first creation even after
// one or more resumes. Its provenance differs from the current VM's.
type dsgaSQLWakeSource struct {
	dsgaSQLWakeObservation
	namespace, origin, originIncarnation string
	credentials                          dsgaCredentialReference
}

func readDSGASQLWakeObservation(ctx context.Context, db dsgaSQLWakeReader, project, endpoint string) (dsgaSQLWakeObservation, error) {
	source, err := readDSGASQLWakeSource(ctx, db, project, endpoint)
	return source.dsgaSQLWakeObservation, err
}

// Pool or the admission transaction. An in-flight resume does not change
// the predecessor until commitDSGAResume publishes the next generation.
func readDSGASQLWakeSource(ctx context.Context, db dsgaSQLWakeReader, project, endpoint string) (dsgaSQLWakeSource, error) {
	var empty, source dsgaSQLWakeSource
	runtime, err := readDSGAEndpointRuntime(ctx, db, project, endpoint)
	if err != nil {
		return empty, err
	}
	if runtime == nil || runtime.Payload.EndpointType != "read_write" || runtime.Plan.Credentials.validate() != nil {
		return empty, errDSGACreationIdentity
	}
	p, plan := runtime.Payload, runtime.Plan
	// A failed automatic selection can be adopted manually. That inserts
	// an idempotency key without changing actor_id. Neither such a takeover
	// nor the pre-DELETE retirement permit alone proves an idle suspension.
	var automatic bool
	var payload, intent, selection []byte
	err = db.QueryRow(ctx, `SELECT e.version,e.role_name,e.selector,o.id,o.payload,i.intent,f.value,
 origin.id,origin.payload#>>'{dsga_creation,incarnation}',
 count(*) OVER ()=1 AND o.actor_id=$9 AND NOT EXISTS(SELECT 1 FROM idempotency_keys k WHERE k.operation_id=o.id)
 FROM endpoints e
 JOIN projects p ON p.id=e.project_id AND p.tenant_id=$4 AND p.source='managed' AND p.state='ready' AND p.deleted_at IS NULL
 JOIN organizations org ON org.id=p.org_id AND org.state='active'
 JOIN branches br ON br.project_id=p.id AND br.id=e.branch_id AND br.timeline_id=$5
  AND br.state='ready' AND br.deleted_at IS NULL AND br.expires_at IS NULL
 JOIN branch_service_instances srv ON srv.branch_id=br.id AND srv.service_kind='postgres' AND srv.driver_version='dsga-v1'
 JOIN operations c ON c.id=$6 AND c.project_id=p.id AND c.state='succeeded' AND c.finished_at IS NOT NULL
 JOIN dsga_creation_supply_facts f ON f.operation_id=c.id AND f.kind='runtime_selection'
 JOIN dsga_creation_credential_sources cred ON cred.operation_id=c.id
  AND cred.credentials_uid=$10 AND encode(cred.content_digest,'hex')=$11
 JOIN operations origin ON origin.project_id=p.id AND origin.state='succeeded'
  AND origin.action IN ('create_project_dsga_v1','create_endpoint_dsga_v1')
  AND origin.payload->>'endpoint_id'=e.id AND origin.payload->>'branch_id'=br.id
  AND origin.payload#>>'{dsga_creation,compute_instance_id}'=$12
 JOIN dsga_creation_credential_sources first_cred ON first_cred.operation_id=origin.id
  AND first_cred.credentials_uid=cred.credentials_uid AND first_cred.content_digest=cred.content_digest
 JOIN operations o ON o.project_id=p.id AND o.resource_type='endpoint' AND o.resource_id=e.id
  AND o.action='suspend_endpoint_dsga_v1' AND o.state='succeeded' AND o.payload->>'creation_operation_id'=c.id
 JOIN dsga_suspension_intents i ON i.operation_id=o.id
 JOIN dsga_suspension_retirements r ON r.operation_id=o.id AND r.drain_resource_version<>'' AND r.vm_uid=o.payload->>'vm_uid'
 WHERE e.project_id=$1 AND e.id=$2 AND e.branch_id=$3 AND e.state='suspended' AND e.deleted_at IS NULL
 AND e.scale_to_zero AND e.endpoint_type='read_write' AND e.workload_kind='neonvm' AND e.workload_name=$7 AND e.service_name=$7
 AND ((e.dsga_runtime_operation_id IS NULL AND c.id=origin.id) OR
      (e.dsga_runtime_operation_id=c.id AND c.action='resume_endpoint_dsga_v1'))
 AND EXISTS(SELECT 1 FROM operation_steps st WHERE st.operation_id=o.id AND st.ordinal=0 AND st.name=$8 AND st.state='succeeded')`,
		project, endpoint, p.BranchID, p.TenantID, p.TimelineID, runtime.Operation, kubeName(endpoint),
		dsgaSuspensionSteps[0], dsgaIdleActor, plan.Credentials.UID, plan.Credentials.ContentSHA256, plan.ComputeInstanceID).
		Scan(&source.Version, &source.Role, &source.Selector, &source.SuspensionID, &payload, &intent, &selection,
			&source.origin, &source.originIncarnation, &automatic)
	if err != nil {
		return empty, err
	}
	var suspended dsgaSuspensionPayload
	var frozen dsgaSuspensionIntent
	var ref dsgaRuntimeReceipt
	if !automatic || source.Version < 1 || source.Role != dsgaApplicationRole || source.Selector != selector(endpoint) ||
		source.origin == "" || dsgapi.ValidateIncarnation(source.originIncarnation) != nil ||
		decodeDSGAObject(payload, &suspended) != nil || !suspended.matches(runtime) ||
		decodeDSGAObject(intent, &frozen) != nil || frozen.validate(source.SuspensionID, runtime.binding()) != nil ||
		decodeDSGAObject(selection, &ref) != nil || ref.UID != frozen.Selection.SelectionUID || ref.Name != runtimeselection.Name(runtime.VMUID) {
		return empty, errDSGACreationIdentity
	}
	// Reuse the explicit resume driver's checks for a completed drain,
	// released lease, original Service and VM/config bindings and PG boot.
	prior, err := readDSGAResumeSource(ctx, db, p, source.SuspensionID)
	if err != nil {
		return empty, err
	}
	instance := frozen.Selection.Next.Instance
	if prior.Creation != runtime.Operation || prior.VMUID != runtime.VMUID || prior.ConfigUID != runtime.ConfigUID ||
		prior.ServiceUID == "" || prior.Incarnation != plan.Incarnation || prior.ComputeInstanceID != plan.ComputeInstanceID ||
		instance.ComputeInstanceID != prior.ComputeInstanceID || instance.PGBootID != prior.PGBootID {
		return empty, errDSGACreationIdentity
	}
	source.ProjectID, source.BranchID, source.EndpointID = project, p.BranchID, endpoint
	source.TenantID, source.TimelineID = p.TenantID, p.TimelineID
	source.CreationID, source.VMUID, source.ConfigUID, source.ServiceUID = prior.Creation, prior.VMUID, prior.ConfigUID, prior.ServiceUID
	source.Incarnation, source.ComputeInstanceID, source.PGBootID = prior.Incarnation, prior.ComputeInstanceID, uint64(prior.PGBootID)
	source.namespace, source.credentials = plan.Namespace, plan.Credentials
	return source, nil
}

func (source dsgaSQLWakeSource) matches(b adapter.ManagedSQLBinding) bool {
	return b.Validate() == nil && b.Namespace == source.namespace && b.ProjectID == source.ProjectID &&
		b.EndpointID == source.EndpointID && b.BranchID == source.BranchID && b.TenantID == source.TenantID &&
		b.TimelineID == source.TimelineID && b.VMUID == source.VMUID && b.Incarnation == source.Incarnation &&
		b.ComputeInstanceID == source.ComputeInstanceID && b.ConfigSecretUID == source.ConfigUID &&
		b.ServiceUID == source.ServiceUID && b.CredentialSecretUID == source.credentials.UID
}

// Read the selected route with the publisher's duplicate-key and policy
// checks. Unknown policy fields are preserved by hashing this entire entry.
// Do not accept case aliases that encoding/json could merge into an ACL.
func validDSGASQLWakeRoute(raw []byte, b adapter.ManagedSQLBinding, roles dsgaRenderCredentials, accessSHA256 string) bool {
	fields, err := managedSQLRouteMap(raw)
	if err != nil || !validManagedSQLPolicy(fields) {
		return false
	}
	for key := range fields {
		for _, canonical := range []string{"project_id", "branch_id", "tenant_id", "kind", "workload", "address", "role", "verifier", "roles", "allowed_ips", "state", "vm_template", "managed_binding"} {
			if key != canonical && strings.EqualFold(key, canonical) {
				return false
			}
		}
	}
	name := kubeName(b.EndpointID)
	for key, want := range map[string]string{
		"project_id": b.ProjectID, "branch_id": b.BranchID, "tenant_id": b.TenantID,
		"kind": "neonvm", "workload": name, "address": name + "." + b.Namespace + ".svc.cluster.local:55432",
		"role": dsgaApplicationRole, "verifier": roles.ApplicationVerifier,
	} {
		var got string
		if json.Unmarshal(fields[key], &got) != nil || got != want {
			return false
		}
	}
	var selected adapter.ManagedSQLBinding
	var verifiers map[string]string
	// ManagedSQLBindingEqual allows the native digest to change during
	// publication. Here the original binding must still match in full.
	if fields["vm_template"] != nil || dsgapi.UnmarshalObject(fields["managed_binding"], &selected) != nil || selected != b ||
		json.Unmarshal(fields["roles"], &verifiers) != nil || len(verifiers) > 128 ||
		verifiers[dsgaApplicationRole] != roles.ApplicationVerifier || verifiers["control_probe"] != roles.ProbeVerifier {
		return false
	}
	for role, verifier := range verifiers {
		if len(role) == 0 || len(role) > 63 || !functionsql.ValidVerifier(verifier) {
			return false
		}
	}
	if state, ok := fields["state"]; ok {
		var value string
		if json.Unmarshal(state, &value) != nil || (value != "active" && value != "ready" && value != "suspended") {
			return false
		}
	}
	var allowed []string
	if policy, present := fields["allowed_ips"]; present {
		// [] denies all clients. Explicit null cannot silently become
		// the inherited ACL. Only a missing field yields nil.
		if json.Unmarshal(policy, &allowed) != nil || len(allowed) == 0 {
			return false
		}
	}
	return adapter.SQLWakeAccessSHA256(roles.ApplicationVerifier, allowed) == accessSHA256
}

func (source dsgaSQLWakeSource) verify(b adapter.ManagedSQLBinding, accessSHA256 string, credentials, registry *core.Secret) (dsgaSQLWakeObservation, error) {
	var empty dsgaSQLWakeObservation
	if !source.matches(b) || registry == nil || registry.Namespace != source.namespace || registry.Name != routesSecret ||
		dsgapi.ValidateID(string(registry.UID), "route registry") != nil || registry.ResourceVersion == "" || registry.DeletionTimestamp != nil {
		return empty, errDSGACreationIdentity
	}
	original := dsgaCreationPlan{dsgaCreationIdentity: dsgaCreationIdentity{Incarnation: source.originIncarnation, ComputeInstanceID: source.ComputeInstanceID}}
	snap, err := snapshotDSGACredentials(credentials, source.namespace, kubeName(source.EndpointID)+"-credentials", source.ProjectID, source.EndpointID)
	if err != nil || len(credentials.Data) != 4 || !dsgaCredentialProvenance(credentials, source.origin, original) ||
		snap.reference() != source.credentials || managedSQLDataDigest(credentials.Data) != b.CredentialDataSHA256 {
		return empty, errDSGACredentialSource
	}
	routes, err := managedSQLRouteMap(registry.Data["routes.json"])
	if err != nil || !validDSGASQLWakeRoute(routes[source.Selector], b, snap.credentials, accessSHA256) {
		return empty, errDSGACreationIdentity
	}
	observed := source.dsgaSQLWakeObservation
	observed.RegistryUID = string(registry.UID)
	observed.RouteSHA256 = managedSQLDigest(routes[source.Selector])
	return observed, nil
}

// Both challenge and authenticated submission obtain independent evidence.
// No transaction is held across Kubernetes requests. In addition to the
// retirement record, require VM absence, old Lease absence and a complete
// Pod snapshot with no old Owner, as in suspended auth revocation.
func (s *server) proveDSGASQLWake(ctx context.Context, binding adapter.ManagedSQLBinding, accessSHA256 string) (dsgaSQLWakeObservation, error) {
	var empty dsgaSQLWakeObservation
	if s == nil || s.db == nil || s.kube == nil || binding.Validate() != nil || binding.Namespace != s.kube.namespace {
		return empty, errDSGACreationIdentity
	}
	source, err := readDSGASQLWakeSource(ctx, s.db, binding.ProjectID, binding.EndpointID)
	if err != nil || !source.matches(binding) {
		return empty, errDSGACreationIdentity
	}
	name := kubeName(source.EndpointID)
	_, vms, err := newDSGAKubeClients(s.kube)
	if err != nil {
		return empty, errDSGACreationIdentity
	}
	if _, err = vms.NeonvmV1().VirtualMachines(source.namespace).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		return empty, errDSGACreationIdentity
	}
	if managedSQLReplacementRetired(ctx, s.kube, binding) != nil {
		return empty, errDSGACreationIdentity
	}
	var credentials, registry core.Secret
	if managedSQLRead(s.kube, ctx, "secret", name+"-credentials", &credentials) != nil ||
		managedSQLRead(s.kube, ctx, "secret", routesSecret, &registry) != nil {
		return empty, errDSGACreationIdentity
	}
	observed, err := source.verify(binding, accessSHA256, &credentials, &registry)
	if err != nil {
		return empty, err
	}
	current, err := readDSGASQLWakeSource(ctx, s.db, binding.ProjectID, binding.EndpointID)
	if err != nil || current != source {
		return empty, errDSGACreationIdentity
	}
	return observed, nil
}
