package control

import (
	"context"
	"crypto/ed25519"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// Start only after the original Owner wrote the exact scheduler-backed request
// in its journal. An ambiguous HTTP response retains the same operation and
// Pageserver grants. Every replay assembles the identical signed request.
func (s *server) startDSGAPrewarmWorker(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	settings dsgaPrewarmWorkerSettings, key ed25519.PrivateKey,
) error {
	if !fact.validate() || fact.Stage != "dispatch_frozen" || len(key) != ed25519.PrivateKeySize {
		return errDSGAPrewarmOperationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	now := time.Now()
	if fact.ProviderPlan.Budget.ExpiresAt <= uint64(now.Unix()) {
		next := fact
		next.Stage = "stopping"
		return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
	}
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, fact)
	if err != nil {
		return err
	}
	checkpoint, err := current.snapshot.Prewarm()
	if err != nil || !matchDSGAPrewarmDispatchCheckpoint(fact, checkpoint) ||
		current.snapshot.State().Owner.Epoch != fact.OriginalKey.IssuerEpoch {
		return errDSGAPrewarmOwnerPending
	}
	raw := current.snapshot.VirtualMachine().Annotations[dsgapi.PrewarmCommandAnnotation]
	issuer := key.Public().(ed25519.PublicKey)
	command, _, verified := dsgapi.VerifyPrewarmOwnerCommand([]byte(raw), issuer, now)
	if verified != nil {
		// Refresh only the original expired freeze. A prior status or cancel is
		// not authority to restart, even when it has the same operation key.
		var envelope dsgapi.SignedPrewarmOwnerCommand
		if dsgapi.UnmarshalObject([]byte(raw), &envelope) != nil {
			return errDSGAPrewarmOwnerPending
		}
		previous, _, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(raw), issuer, time.Unix(int64(envelope.Body.IssuedAt), 0))
		if err != nil || !originalDSGAPrewarmStartCommand(fact, previous) {
			return errDSGAPrewarmOwnerPending
		}
		authorization := checkpoint.ProviderAuthorization()
		expires := min(uint64(now.Add(time.Minute).Unix()), fact.ProviderPlan.Budget.ExpiresAt)
		command = dsgapi.PrewarmOwnerCommand{
			Operation: fact.Intent.Operation, Incarnation: fact.Intent.Incarnation, OriginalOrigin: fact.OriginalOrigin,
			IssuedAt: dsgapi.Uint64(now.Unix()), ExpiresAt: dsgapi.Uint64(expires),
			Command: dsgapi.CoordinationCommand{ProtocolVersion: 1, Instance: dsgapi.CoordinationBinding(fact.OriginalKey.Instance),
				ExpectedOwnerEpoch: fact.OriginalKey.IssuerEpoch, Action: dsgapi.CoordinationFreezeScopedPrewarm,
				Key: fact.OriginalKey, PrewarmProvider: &authorization},
		}
		_, err = publishDSGAPrewarmOwnerCommand(ctx, current.client, current.binding, func(ctx context.Context) error {
			return s.renewDSGAPrewarmLease(ctx, fact.Intent.Operation, worker)
		}, raw, command, key, now)
		if err != nil {
			return err
		}
		return errDSGAPrewarmOwnerPending
	}
	if !originalDSGAPrewarmStartCommand(fact, command) {
		return errDSGAPrewarmOwnerPending
	}
	sources, err := runDSGAPrewarmProviderAction(ctx, s.kube, settings, *fact.ProviderPlan, dsgaPrewarmProviderObserve)
	if err != nil {
		return err
	}
	body, authorization, err := fact.ProviderPlan.scopedStart(sources, time.Now())
	if err != nil || authorization != checkpoint.ProviderAuthorization() {
		return errDSGAPrewarmOwnerPending
	}
	receipt, err := submitDSGAPrewarmToGateway(ctx, s.kube, settings, fact.ProviderPlan.Intent,
		current.binding.Name, raw, body, issuer, func(ctx context.Context) error {
			return s.renewDSGAPrewarmLease(ctx, fact.Intent.Operation, worker)
		})
	if err != nil {
		return err
	}
	next := fact
	next.Stage = "watching"
	next.StartReceipt = &receipt
	return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
}

func originalDSGAPrewarmStartCommand(fact dsgaPrewarmOperationFact, command dsgapi.PrewarmOwnerCommand) bool {
	return fact.ProviderPlan != nil && command.Operation == fact.Intent.Operation && command.Incarnation == fact.Intent.Incarnation &&
		command.OriginalOrigin == fact.OriginalOrigin && command.Command.Action == dsgapi.CoordinationFreezeScopedPrewarm &&
		command.Command.Key != nil && *command.Command.Key == fact.ProviderPlan.Intent.Key && command.Command.PrewarmProvider != nil &&
		command.Command.PrewarmProvider.PlanSHA256 == fact.ProviderPlan.Compute.OperationDigest &&
		command.Command.PrewarmProvider.RequestSHA256 == fact.FrozenRequestSHA256
}
