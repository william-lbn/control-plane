package control

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const dsgaSuspendAction = "suspend_endpoint_dsga_v1"

type dsgaSuspensionPayload struct {
	ProjectID         string `json:"project_id"`
	BranchID          string `json:"branch_id"`
	EndpointID        string `json:"endpoint_id"`
	CreationOperation string `json:"creation_operation_id"`
	VMUID             string `json:"vm_uid"`
}

type dsgaSuspensionIntent struct {
	Selection  dsgaPolicyIntent  `json:"selection"`
	RunnerName string            `json:"runner_name"`
	RunnerUID  types.UID         `json:"runner_uid"`
	Host       dsgaSuspendedHost `json:"host"`
}

func (p dsgaSuspensionPayload) matches(e *dsgaEndpointRuntime) bool {
	return e != nil && p.CreationOperation != "" && p.VMUID != "" && e.ConfigUID != "" &&
		p.CreationOperation == e.Operation && p.VMUID == e.VMUID &&
		p.ProjectID == e.Payload.ProjectID && p.BranchID == e.Payload.BranchID && p.EndpointID == e.Payload.EndpointID
}

func (in dsgaSuspensionIntent) validate(id string, binding journal.Binding) error {
	next := in.Selection.Next
	previousSHA, err := hex.DecodeString(in.Selection.PreviousSHA256)
	if next.Validate() != nil || next.SuspensionOperation != id || next.Automatic != nil || next.Generation < 2 ||
		next.Namespace != binding.Namespace || next.Name != binding.Name || next.Incarnation != binding.Incarnation ||
		next.Instance.VMUID != string(binding.VMUID) || in.Selection.SelectionUID == "" || err != nil || len(previousSHA) != 32 ||
		dsgapi.ValidateID(in.RunnerName, "original Runner name") != nil || dsgapi.ValidateID(string(in.RunnerUID), "original Runner UID") != nil ||
		in.Host.Binding.Validate() != nil || in.Host.Origin == "" || in.Host.Sequence == 0 {
		return errDSGACreationIdentity
	}
	return nil
}

func newDSGASuspensionIntent(id string, vm *vmv1.VirtualMachine, cm *core.ConfigMap, current runtimeselection.Selection,
	pod *core.Pod, node *core.Node, binding journal.Binding, fixedCapacity bool) (dsgaSuspensionIntent, error) {
	var empty dsgaSuspensionIntent
	if (current.Automatic == nil) != fixedCapacity || current.SuspensionOperation != "" || current.Generation == ^dsgapi.Uint64(0) || cm == nil ||
		!isDSGASuspensionRunner(vm, pod) {
		return empty, errDSGACreationIdentity
	}
	host, ledger, err := readDSGASuspendedHost(node)
	if err != nil || host.Binding.NodeName != vm.Status.Node || ledger.Profile == nil || ledger.Profile.SchedulerName != pod.Spec.SchedulerName {
		return empty, errDSGACreationIdentity
	}
	for _, placement := range *ledger.Placements {
		if placement.Managed && placement.Namespace == vm.Namespace && placement.VMName == vm.Name &&
			placement.VMUID == string(vm.UID) && placement.Incarnation == binding.Incarnation &&
			placement.PodName == pod.Name && placement.PodUID == string(pod.UID) {
			next := current
			next.Generation++
			next.Automatic = nil
			next.SuspensionOperation = id
			intent := dsgaSuspensionIntent{
				Selection:  dsgaPolicyIntent{string(cm.UID), current.Digest(), next},
				RunnerName: pod.Name, RunnerUID: pod.UID, Host: host,
			}
			return intent, intent.validate(id, binding)
		}
	}
	return empty, errDSGAInitializationPending
}

func isDSGASuspensionRunner(vm *vmv1.VirtualMachine, pod *core.Pod) bool {
	if vm == nil || pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil || pod.Status.Phase != core.PodRunning ||
		pod.Namespace != vm.Namespace || pod.Name != vm.Status.PodName || pod.Spec.NodeName != vm.Status.Node {
		return false
	}
	ref := metav1.GetControllerOf(pod)
	return ref != nil && ref.APIVersion == vmv1.SchemeGroupVersion.String() && ref.Kind == "VirtualMachine" && ref.Name == vm.Name && ref.UID == vm.UID
}

func (s *server) dsgaSuspensionIntent(ctx context.Context, id, worker string, p dsgaSuspensionPayload, binding journal.Binding, proposed *dsgaSuspensionIntent) (dsgaSuspensionIntent, error) {
	var intent dsgaSuspensionIntent
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return intent, err
	}
	defer tx.Rollback(ctx)
	if err = assertCreateLeaseTx(ctx, tx, id, worker); err != nil {
		return intent, err
	}
	var project, endpoint, action, resourceType string
	var payload []byte
	err = tx.QueryRow(ctx, "SELECT project_id,resource_id,action,resource_type,payload FROM operations WHERE id=$1", id).
		Scan(&project, &endpoint, &action, &resourceType, &payload)
	if err != nil {
		return intent, err
	}
	var durable dsgaSuspensionPayload
	if decodeDSGAObject(payload, &durable) != nil || durable != p || action != dsgaSuspendAction ||
		project != p.ProjectID || endpoint != p.EndpointID || resourceType != "endpoint" || string(binding.VMUID) != p.VMUID {
		return intent, errDSGACreationIdentity
	}
	var raw []byte
	err = tx.QueryRow(ctx, "SELECT intent FROM dsga_suspension_intents WHERE operation_id=$1", id).Scan(&raw)
	if proposed != nil && errors.Is(err, pgx.ErrNoRows) {
		intent = *proposed
		if err = intent.validate(id, binding); err != nil {
			return intent, err
		}
		raw, err = json.Marshal(intent)
		if err == nil {
			_, err = tx.Exec(ctx, "INSERT INTO dsga_suspension_intents(operation_id,intent) VALUES($1,$2)", id, raw)
		}
	} else if err == nil {
		err = decodeDSGAObject(raw, &intent)
	}
	if err != nil {
		return intent, err
	}
	if err = intent.validate(id, binding); err != nil {
		return intent, err
	}
	if err = assertCreateLeaseTx(ctx, tx, id, worker); err != nil {
		return intent, err
	}
	return intent, tx.Commit(ctx)
}

// Only an exact readback of the persisted target may skip SQL. A changed
// selection or a replacement ConfigMap cannot inherit an old decision.
func (in dsgaSuspensionIntent) published(cm *core.ConfigMap, current runtimeselection.Selection) (bool, error) {
	if cm == nil || cm.UID == "" || string(cm.UID) != in.Selection.SelectionUID || current.Instance != in.Selection.Next.Instance {
		return false, errDSGACreationIdentity
	}
	digest := current.Digest()
	if digest == in.Selection.Next.Digest() {
		return true, nil
	}
	if digest != in.Selection.PreviousSHA256 {
		return false, errDSGACreationIdentity
	}
	return false, nil
}

// A retry after a lost PUT reply reads the immutable intent first and uses the
// original selection generation. It cannot capture a subsequent PG boot.
func (s *server) selectDSGASuspension(ctx context.Context, id, worker string, p dsgaSuspensionPayload, e *dsgaEndpointRuntime) (dsgaSuspensionIntent, error) {
	var empty dsgaSuspensionIntent
	if !p.matches(e) {
		return empty, errDSGACreationIdentity
	}
	binding := e.binding()
	intent, err := s.dsgaSuspensionIntent(ctx, id, worker, p, binding, nil)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return empty, err
	}
	freeze := errors.Is(err, pgx.ErrNoRows)
	clients, vm, cm, current, err := s.readDSGABoundSelection(ctx, e)
	if err != nil {
		return empty, err
	}
	snapshot, err := journal.Inspect(vm, binding)
	if err != nil {
		return empty, err
	}
	state := snapshot.State()
	if state.PGInstance == nil || *state.PGInstance != current.Instance || vm.Status.Node == "" || vm.Status.PodName == "" {
		return empty, errDSGACreationIdentity
	}
	pod, err := clients.CoreV1().Pods(vm.Namespace).Get(ctx, vm.Status.PodName, metav1.GetOptions{})
	if err != nil {
		return empty, err
	}
	// A new automatic drain requires current SQL evidence. Once selection has
	// reached the Owner, retries must reconcile it even when admission is closed.
	published := false
	if !freeze {
		published, err = intent.published(cm, current)
		if err != nil {
			return empty, err
		}
	}
	if !published {
		release, err := s.recheckAutomaticSuspension(ctx, id, worker, p)
		if err != nil {
			return empty, err
		}
		defer release()
	}
	if freeze {
		node, err := clients.CoreV1().Nodes().Get(ctx, vm.Status.Node, metav1.GetOptions{})
		if err != nil {
			return empty, err
		}
		proposed, err := newDSGASuspensionIntent(id, vm, cm, current, pod, node, binding, e.Plan.VM.fixedMemoryProfile())
		if err != nil {
			return empty, err
		}
		intent, err = s.dsgaSuspensionIntent(ctx, id, worker, p, binding, &proposed)
		if err != nil {
			return empty, err
		}
	}
	if vm.Status.Node != intent.Host.Binding.NodeName || vm.Status.PodName != intent.RunnerName ||
		!isDSGASuspensionRunner(vm, pod) || pod.UID != intent.RunnerUID || current.Instance != intent.Selection.Next.Instance {
		return empty, errDSGACreationIdentity
	}
	if err = s.assertLease(ctx, id, worker); err != nil {
		return empty, err
	}
	return intent, writeDSGASelection(ctx, clients, cm, current, intent.Selection)
}

// Only the transition before the durable selection may be declined. The
// exclusive gate excludes internal observations, not customer connections.
// Admission closure and native drain still have to be proven by the Owner.
func (s *server) recheckAutomaticSuspension(ctx context.Context, id, worker string, p dsgaSuspensionPayload) (func(), error) {
	var automatic bool
	err := s.db.QueryRow(ctx, `SELECT o.actor_id=$2 AND NOT EXISTS (
      SELECT 1 FROM idempotency_keys k WHERE k.operation_id=o.id)
      FROM operations o WHERE o.id=$1 AND o.project_id=$3 AND o.resource_id=$4
      AND o.action='suspend_endpoint_dsga_v1' AND o.payload->>'vm_uid'=$5`,
		id, dsgaIdleActor, p.ProjectID, p.EndpointID, p.VMUID).Scan(&automatic)
	if err != nil {
		return nil, err
	}
	if !automatic {
		return func() {}, nil
	}
	if !dsgaAutoSuspensionEnabled() {
		return nil, errDSGAIdleSuspensionIneligible
	}
	verify, cancel := context.WithTimeout(ctx, monitorSampleInterval)
	defer cancel()
	release, err := s.acquireProbeGate(verify, p.EndpointID, false)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	if err = s.assertLease(verify, id, worker); err != nil {
		return nil, err
	}
	stage := ""
	row, boot, sessions, err := s.sampleDSGAStats(verify, record{"id": p.EndpointID, "project_id": p.ProjectID, "selector": selector(p.EndpointID)}, &p.VMUID, &stage)
	if err != nil || len(row) == 0 {
		return nil, errDSGAIdleSuspensionIneligible
	}
	clients, ok := row[0].(int64)
	if !ok || clients != 0 {
		return nil, errDSGAIdleSuspensionIneligible
	}
	live := dsgaLiveIdleSample{boot: boot, sessions: sessions, clients: clients}
	tx, err := s.db.Begin(verify)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(verify)
	var since time.Time
	var seconds int
	err = tx.QueryRow(verify, `SELECT e.updated_at,e.idle_timeout_seconds FROM endpoints e
     WHERE e.id=$1 AND e.project_id=$2 AND e.branch_id=$3 AND e.state='active'
     AND e.deleted_at IS NULL AND e.scale_to_zero AND e.workload_kind='neonvm'
     AND e.idle_timeout_seconds BETWEEN 60 AND 3600`, p.EndpointID, p.ProjectID, p.BranchID).Scan(&since, &seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errDSGAIdleSuspensionIneligible
	}
	if err != nil {
		return nil, err
	}
	ok, err = dsgaIdleWindow(verify, tx, p.EndpointID, p.VMUID, since, seconds, &live)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errDSGAIdleSuspensionIneligible
	}
	if err = tx.Commit(verify); err != nil {
		return nil, err
	}
	keep = true
	return release, nil
}
