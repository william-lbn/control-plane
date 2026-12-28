package control

import (
	"context"
	"encoding/json"
	"time"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/dsga/owner"
	coordination "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A snapshot is transient. Only its index and the independently archived
// preimage may leave the trusted controller. Never publish raw Owner state.
type recoveryOwnerSnapshot struct {
	index    recoveryArchiveIndex
	state    journal.Model
	lease    *coordination.Lease
	observed time.Time
}

func (snapshot recoveryOwnerSnapshot) fresh(now time.Time) bool {
	age := now.Sub(snapshot.observed)
	return age >= -2*time.Second && age <= 15*time.Second && dsgaOwnerLeaseFresh(snapshot.lease, now)
}

func (snapshot recoveryOwnerSnapshot) confirms(a recoveryArchiveIndex, report recoveryOriginalReceipt) bool {
	m := &snapshot.state
	l := m.ServiceLifecycle
	return report.matchesOwner(a, snapshot.index) && m.Active == nil && m.ServiceClosure == nil &&
		l != nil && l.SafetyStage == "serving" && l.Origin == m.Owner &&
		l.RecordedSequence == report.Sequence && m.Sequence == report.Sequence
}

// Use the bound VM and selection, not a request-supplied node, address or Pod.
// The independent reader and the Owner inspector must see the same transition.
// No controller transaction holds database locks during cluster I/O.
func (s *server) readRecoveryOwner(ctx context.Context, g recoveryGeneration) (recoveryOwnerSnapshot, error) {
	var empty recoveryOwnerSnapshot
	rt, err := s.dsgaEndpointRuntime(ctx, g.Project, g.Endpoint)
	if err != nil || !g.matches(rt) {
		return empty, errRecoveryReserved
	}
	clients, vm, cm, selected, err := s.readDSGABoundSelection(ctx, rt)
	if err != nil || selected.SuspensionOperation != "" || vm.Status.PodName == "" || vm.Status.Node == "" ||
		cm.DeletionTimestamp != nil {
		return empty, errRecoveryReserved
	}
	pod, err := clients.CoreV1().Pods(vm.Namespace).Get(ctx, vm.Status.PodName, metav1.GetOptions{})
	if err != nil || !isDSGASuspensionRunner(vm, pod) {
		return empty, errRecoveryReserved
	}
	dump, agent, err := readDSGAOwnerPodDump(ctx, clients, vm, rt.Plan.VM.supply())
	if err != nil || agent == "" {
		return empty, errRecoveryReserved
	}
	view, err := decodeDSGAOwnerObservation(dump, vm.Namespace, pod.Name, selected, time.Now())
	if err != nil || view.RuntimeSelection == nil || view.SuspensionDrain != nil ||
		view.RuntimeSelection.AppliedGeneration != selected.Generation ||
		view.RuntimeSelection.AppliedSHA256 != selected.Digest() {
		return empty, errRecoveryReserved
	}
	b := rt.binding()
	_, vms, err := newDSGAKubeClients(s.kube)
	if err != nil {
		return empty, errRecoveryReserved
	}
	store, err := journal.NewStore(vms.NeonvmV1().VirtualMachines(b.Namespace), b)
	if err != nil {
		return empty, errRecoveryReserved
	}
	coord := clients.CoordinationV1()
	lease, err := coord.Leases(b.Namespace).Get(ctx, owner.LeaseName(b), metav1.GetOptions{})
	if err != nil || lease.Spec.HolderIdentity == nil {
		return empty, errRecoveryReserved
	}
	holder := *lease.Spec.HolderIdentity
	if uid, ok := owner.HolderPodUID(holder); !ok || uid != agent {
		return empty, errRecoveryReserved
	}
	proof := owner.Ownership{Namespace: b.Namespace, VMName: b.Name, VMUID: b.VMUID, Incarnation: b.Incarnation,
		LeaseUID: lease.UID, HolderID: holder, IssuerEpoch: view.IssuerEpoch}
	checked, lease, err := owner.VerifyCurrent(ctx, coord, store, proof)
	if err != nil || checked == nil || !checked.Dispatchable() || lease == nil || lease.UID != proof.LeaseUID {
		return empty, errRecoveryReserved
	}
	current := checked.VirtualMachine()
	m := checked.State()
	if current == nil || current.DeletionTimestamp != nil || current.Status.Phase != vmv1.VmRunning ||
		current.Status.Node != vm.Status.Node || current.Status.PodName != pod.Name ||
		current.Spec.DSGABootstrap == nil || !current.Spec.DSGABootstrap.Ready ||
		current.Spec.DSGABootstrap.ConfigSecretUID != g.Config || current.Spec.DSGABootstrap.ComputeInstanceID != g.Compute ||
		m.PGInstance == nil || *m.PGInstance != selected.Instance || m.Owner.Epoch != view.IssuerEpoch ||
		m.Owner.HolderID != holder || m.MigrationBlocksResources() || m.SourceRunnerExecutionForbidden(string(pod.UID)) ||
		m.Active != nil || m.ResourceIdentity == nil {
		return empty, errRecoveryReserved
	}
	j, err := json.Marshal(&m)
	if err != nil {
		return empty, errRecoveryReserved
	}
	h, _ := json.Marshal(holder)
	// The Owner binding hashes a JSON string followed by LF. The journal
	// digest instead covers the exact canonical JSON without a trailing LF.
	index := recoveryArchiveIndex{
		Generation: g.report(recoveryConflicts{}).GenerationSHA256,
		Original: recoveryOwnerBinding{VM: g.VM, Compute: g.Compute, Boot: m.PGInstance.PGBootID,
			Epoch: m.Owner.Epoch, Holder: digest(string(h) + "\n"), Journal: digest(string(j)), Sequence: m.Sequence},
		Lease: string(lease.UID), Agent: string(agent), Runner: string(pod.UID),
		Selection: string(cm.UID), Policy: selected.Digest(),
	}
	out := recoveryOwnerSnapshot{index: index, state: m, lease: lease, observed: view.ObservedAt}
	if !out.fresh(time.Now()) {
		return empty, errRecoveryReserved
	}
	return out, nil
}
