package control

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// The original serial Owner writes this phase only after validating the
// original native Compute receipt. Record the owning journal observation,
// without reconstructing a Compute HTTP response in the Worker.
type dsgaPrewarmComputeExit struct {
	LeaseUID        string                   `json:"lease_uid"`
	OwnerEpoch      dsgapi.Uint64            `json:"owner_epoch"`
	JournalSequence dsgapi.Uint64            `json:"journal_sequence"`
	Checkpoint      dsgapi.PrewarmCheckpoint `json:"checkpoint"`
	Cancellation    bool                     `json:"cancellation"`
}

func (e dsgaPrewarmComputeExit) matches(fact dsgaPrewarmOperationFact) bool {
	if fact.ProviderPlan == nil || fact.OriginalKey == nil || !canonicalPrewarmDigest(fact.FrozenRequestSHA256) ||
		dsgapi.ValidateID(e.LeaseUID, "original Owner Lease UID") != nil || e.JournalSequence == 0 ||
		e.OwnerEpoch < fact.OriginalKey.IssuerEpoch || e.Checkpoint.Validate() != nil {
		return false
	}
	return e.Checkpoint.Phase == "local_exited" && e.Checkpoint.Incarnation == fact.Intent.Incarnation &&
		e.Checkpoint.Intent == fact.ProviderPlan.Intent && e.Checkpoint.ProviderPlanSHA256 == fact.ProviderPlan.Compute.OperationDigest &&
		e.Checkpoint.ProviderRequestSHA256 == fact.FrozenRequestSHA256
}

func prewarmProviderDrainDigest(exit dsgaPrewarmComputeExit, providers []dsgaPrewarmProviderReceipt) string {
	proof, _ := json.Marshal(struct {
		Compute   dsgaPrewarmComputeExit       `json:"compute"`
		Providers []dsgaPrewarmProviderReceipt `json:"providers"`
	}{exit, providers})
	sum := sha256.Sum256(proof)
	return hex.EncodeToString(sum[:])
}

func (fact dsgaPrewarmOperationFact) matchesProviderDrain() bool {
	if fact.ComputeExit == nil || fact.ProviderPlan == nil || len(fact.ProviderDrain) != len(fact.ProviderPlan.Shards) ||
		!canonicalPrewarmDigest(fact.ProviderDrainSHA256) {
		return false
	}
	for idx, receipt := range fact.ProviderDrain {
		if receipt.validate(fact.ProviderPlan.Shards[idx].Grant) != nil || receipt.Phase != "completed" && receipt.Phase != "cancelled" {
			return false
		}
	}
	return fact.ProviderDrainSHA256 == prewarmProviderDrainDigest(*fact.ComputeExit, fact.ProviderDrain)
}

func (s *server) terminateDSGAPrewarmWorker(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	settings dsgaPrewarmWorkerSettings, key ed25519.PrivateKey,
) error {
	if !fact.validate() || fact.Stage != "watching" && fact.Stage != "stopping" || len(key) != ed25519.PrivateKeySize {
		return errDSGAPrewarmOperationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if fact.ComputeExit != nil {
		return s.closeDSGAPrewarmOriginalProviders(ctx, worker, fact, settings)
	}
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, fact)
	if err != nil {
		return err
	}
	record, err := current.snapshot.Prewarm()
	state := current.snapshot.State()
	if err != nil || record == nil || record.Intent != fact.ProviderPlan.Intent ||
		record.ProviderPlanSHA256 != fact.ProviderPlan.Compute.OperationDigest || record.ProviderRequestSHA256 != fact.FrozenRequestSHA256 {
		return errDSGAPrewarmOwnerPending
	}
	deadlineReached := fact.ProviderPlan.Budget.ExpiresAt <= uint64(time.Now().Unix())
	observed := dsgaPrewarmComputeExit{LeaseUID: current.leaseUID, OwnerEpoch: state.Owner.Epoch,
		JournalSequence: state.Sequence, Checkpoint: *record, Cancellation: fact.Stage == "stopping" || deadlineReached}
	if observed.matches(fact) {
		next := fact
		next.Stage, next.ComputeExit = "stopping", &observed
		return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
	}
	if fact.Stage == "watching" && deadlineReached {
		next := fact
		next.Stage = "stopping"
		return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
	}
	return s.observeDSGAPrewarmOriginalCompute(ctx, worker, fact, current, key)
}

func (s *server) observeDSGAPrewarmOriginalCompute(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	current dsgaPrewarmWorkerOwnership, key ed25519.PrivateKey,
) error {
	action := dsgapi.CoordinationStatusPrewarm
	if fact.Stage == "stopping" {
		action = dsgapi.CoordinationCancelPrewarm
	}
	now := time.Now()
	epoch := current.snapshot.State().Owner.Epoch
	saved := current.snapshot.VirtualMachine().Annotations[dsgapi.PrewarmCommandAnnotation]
	if previous, _, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(saved), key.Public().(ed25519.PublicKey), now); err == nil &&
		previous.Operation == fact.Intent.Operation && previous.Command.ExpectedOwnerEpoch == epoch && previous.Command.Action == action {
		return errDSGAPrewarmOwnerPending
	}
	packageCommand := dsgapi.PrewarmOwnerCommand{
		Operation: fact.Intent.Operation, Incarnation: fact.Intent.Incarnation, OriginalOrigin: fact.OriginalOrigin,
		IssuedAt: dsgapi.Uint64(now.Unix()), ExpiresAt: dsgapi.Uint64(now.Add(time.Minute).Unix()),
		Command: dsgapi.CoordinationCommand{ProtocolVersion: 1, Instance: dsgapi.CoordinationBinding(fact.OriginalKey.Instance),
			ExpectedOwnerEpoch: epoch, Action: action, Key: fact.OriginalKey},
	}
	_, err := publishDSGAPrewarmOwnerCommand(ctx, current.client, current.binding, func(ctx context.Context) error {
		return s.renewDSGAPrewarmLease(ctx, fact.Intent.Operation, worker)
	}, saved, packageCommand, key, now)
	if err != nil {
		return err
	}
	return errDSGAPrewarmOwnerPending
}

func (s *server) closeDSGAPrewarmOriginalProviders(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	settings dsgaPrewarmWorkerSettings,
) error {
	if !fact.validate() || fact.Stage != "stopping" || fact.ComputeExit == nil {
		return errDSGAPrewarmOperationChanged
	}
	if err := s.renewDSGAPrewarmLease(ctx, fact.Intent.Operation, worker); err != nil {
		return err
	}
	action := dsgaPrewarmProviderFinish
	if fact.ComputeExit.Cancellation {
		action = dsgaPrewarmProviderCancel
	}
	sources, err := runDSGAPrewarmProviderAction(ctx, s.kube, settings, *fact.ProviderPlan, action)
	if err != nil {
		return err
	}
	closed, err := fact.ProviderPlan.confirmProviderDrain(sources)
	if err != nil {
		return err
	}
	next := fact
	next.Stage, next.ProviderDrain = "providers_drained", closed
	next.ProviderDrainSHA256 = prewarmProviderDrainDigest(*fact.ComputeExit, closed)
	return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
}
