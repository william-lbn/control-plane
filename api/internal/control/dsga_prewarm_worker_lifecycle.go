package control

import (
	"context"
	"crypto/ed25519"
	"time"

	vmclient "github.com/neondatabase/autoscaling/neonvm/client/clientset/versioned/typed/neonvm/v1"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/dsga/owner"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type dsgaPrewarmWorkerOwnership struct {
	binding  journal.Binding
	snapshot *journal.Snapshot
	client   vmclient.VirtualMachineInterface
	leaseUID string
}

func (s *server) readDSGAPrewarmWorkerOwner(ctx context.Context, fact dsgaPrewarmOperationFact) (dsgaPrewarmWorkerOwnership, error) {
	var empty dsgaPrewarmWorkerOwnership
	if !fact.validate() || s.kube == nil {
		return empty, errDSGAPrewarmOperationChanged
	}
	k8s, typed, err := newDSGAKubeClients(s.kube)
	if err != nil {
		return empty, err
	}
	intent := fact.Intent
	binding := journal.Binding{Namespace: s.kube.namespace, Name: kubeName(intent.Endpoint),
		VMUID: types.UID(intent.VMUID), Incarnation: intent.Incarnation}
	client := typed.NeonvmV1().VirtualMachines(binding.Namespace)
	store, err := journal.NewStore(client, binding)
	if err != nil {
		return empty, err
	}
	snapshot, err := store.Load(ctx)
	if err != nil || !snapshot.Dispatchable() {
		return empty, errDSGAPrewarmOwnerPending
	}
	first := snapshot.State()
	coord := k8s.CoordinationV1()
	lease, err := coord.Leases(binding.Namespace).Get(ctx, owner.LeaseName(binding), metav1.GetOptions{})
	if err != nil || lease == nil {
		return empty, errDSGAPrewarmOwnerPending
	}
	proof := owner.Ownership{Namespace: binding.Namespace, VMName: binding.Name, VMUID: binding.VMUID,
		Incarnation: binding.Incarnation, LeaseUID: lease.UID, HolderID: first.Owner.HolderID, IssuerEpoch: first.Owner.Epoch}
	snapshot, lease, err = owner.VerifyCurrent(ctx, coord, store, proof)
	if err != nil || snapshot == nil || !snapshot.Dispatchable() || !dsgaOwnerLeaseFresh(lease, time.Now()) {
		return empty, errDSGAPrewarmOwnerPending
	}
	vm := snapshot.VirtualMachine()
	state := snapshot.State()
	if vm.Spec.DSGABootstrap == nil || vm.Spec.DSGABootstrap.ConfigSecretUID != intent.ConfigUID ||
		vm.Labels["neon-control/project-id"] != intent.Project || vm.Labels["neon-control/endpoint-id"] != intent.Endpoint ||
		state.PGInstance == nil || state.PGInstance.ComputeInstanceID != vm.Spec.DSGABootstrap.ComputeInstanceID {
		return empty, errDSGAPrewarmOperationChanged
	}
	if fact.OriginalKey != nil && fact.OriginalKey.Instance != *state.PGInstance {
		return empty, errDSGAPrewarmOperationChanged
	}
	return dsgaPrewarmWorkerOwnership{binding: binding, snapshot: snapshot, client: client, leaseUID: string(lease.UID)}, nil
}

// Select one PG boot on this original resumed endpoint. A separate operation
// or an existing unsettled checkpoint may not replace that selection.
func (s *server) selectDSGAPrewarmWorkerOwner(ctx context.Context, worker string, fact dsgaPrewarmOperationFact) error {
	if fact.Stage != "queued" {
		return errDSGAPrewarmOperationChanged
	}
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, fact)
	if err != nil {
		return err
	}
	state := current.snapshot.State()
	record, err := current.snapshot.Prewarm()
	if err != nil {
		return errDSGAPrewarmOwnerPending
	}
	next, err := selectDSGAPrewarmOwnerFact(fact, state, record)
	if err != nil {
		return err
	}
	return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
}

func selectDSGAPrewarmOwnerFact(fact dsgaPrewarmOperationFact, state journal.Model, record *dsgapi.PrewarmCheckpoint) (dsgaPrewarmOperationFact, error) {
	var empty dsgaPrewarmOperationFact
	if !fact.validate() || fact.Stage != "queued" || state.PGInstance == nil {
		return empty, errDSGAPrewarmOperationChanged
	}
	if record != nil || state.Active != nil || state.ServiceClosure != nil || state.MigrationBlocksResources() ||
		state.InitialHeld == nil && state.CapacityHeld == nil && state.BudgetHeld == nil {
		return empty, errDSGAPrewarmOwnerPending
	}
	id, err := dsgapi.PrewarmOperationID(fact.Intent.Operation)
	if err != nil {
		return empty, err
	}
	next := fact
	next.Stage = "owner_selected"
	next.BackingSHA256 = prewarmBackingDigest(state)
	next.OriginalKey = &dsgapi.Key{Instance: *state.PGInstance, IssuerEpoch: state.Owner.Epoch, Revision: 1, OperationID: id}
	if !nextDSGAPrewarmOperationFact(fact, next) {
		return empty, errDSGAPrewarmOperationChanged
	}
	return next, nil
}

func originalDSGAPrewarmPlanningFact(fact dsgaPrewarmOperationFact, checkpoint *dsgapi.PrewarmCheckpoint) (dsgaPrewarmOperationFact, bool) {
	if !fact.validate() || fact.Stage != "owner_selected" || checkpoint == nil ||
		checkpoint.Phase != dsgapi.PrewarmProviderPlanning || checkpoint.Incarnation != fact.Intent.Incarnation ||
		checkpoint.Intent.Key != *fact.OriginalKey || checkpoint.Validate() != nil {
		return dsgaPrewarmOperationFact{}, false
	}
	next := fact
	next.Stage = "provider_planning"
	next.OriginalOrigin = checkpoint.Intent.Origin
	return next, nextDSGAPrewarmOperationFact(fact, next)
}

// A Worker restart does not create another prepare command or Compute origin.
// It waits for the original selection, issuing an equivalent short assertion
// only when the previous Worker command expired.
func (s *server) prepareDSGAPrewarmWorkerOwner(ctx context.Context, worker string, fact dsgaPrewarmOperationFact, key ed25519.PrivateKey) error {
	if fact.Stage != "owner_selected" || fact.OriginalKey == nil || len(key) != ed25519.PrivateKeySize {
		return errDSGAPrewarmOperationChanged
	}
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, fact)
	if err != nil {
		return err
	}
	state := current.snapshot.State()
	record, err := current.snapshot.Prewarm()
	if err != nil {
		return errDSGAPrewarmOwnerPending
	}
	// The serial Owner commits this checkpoint before publishing its mailbox
	// response. The qualified VM journal can recover the same original proof
	// after a dropped response, without extending or replaying the command.
	if next, ok := originalDSGAPrewarmPlanningFact(fact, record); ok {
		return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
	}
	if record != nil {
		return errDSGAPrewarmOwnerPending
	}
	saved := current.snapshot.VirtualMachine().Annotations[dsgapi.PrewarmCommandAnnotation]
	now := time.Now()
	issuer := key.Public().(ed25519.PublicKey)
	if saved != "" {
		reply, err := readDSGAPrewarmOwnerResult(ctx, current.client, current.binding, saved, issuer, now)
		if err == nil {
			if next, ok := originalDSGAPrewarmPlanningFact(fact, reply.Checkpoint); ok {
				return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
			}
		}
		if _, _, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(saved), issuer, now); err == nil {
			return errDSGAPrewarmOwnerPending
		}
	}
	if state.Owner.Epoch != fact.OriginalKey.IssuerEpoch {
		return errDSGAPrewarmOwnerPending
	}
	command := dsgapi.PrewarmOwnerCommand{
		Operation: fact.Intent.Operation, Incarnation: fact.Intent.Incarnation,
		IssuedAt: dsgapi.Uint64(now.Unix()), ExpiresAt: dsgapi.Uint64(now.Add(time.Minute).Unix()),
		Command: dsgapi.CoordinationCommand{ProtocolVersion: 1, Instance: dsgapi.CoordinationBinding(fact.OriginalKey.Instance),
			ExpectedOwnerEpoch: state.Owner.Epoch, Action: dsgapi.CoordinationPrepareScopedPrewarm, Key: fact.OriginalKey},
	}
	_, err = publishDSGAPrewarmOwnerCommand(ctx, current.client, current.binding, func(ctx context.Context) error {
		return s.renewDSGAPrewarmLease(ctx, fact.Intent.Operation, worker)
	}, saved, command, key, now)
	if err != nil {
		return err
	}
	return errDSGAPrewarmOwnerPending
}
