package control

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"golang.org/x/sync/errgroup"
)

func matchesOriginalDSGAPrewarmProvider(shard dsgaPrewarmWorkerShard, site dsgaPrewarmProviderSite,
	provider *dsgaManagedPrewarmProvider,
) bool {
	if provider == nil || len(provider.workerKey) != ed25519.PrivateKeySize || site.ServiceUID != shard.ServiceUID ||
		provider.pageStreamHost != shard.Endpoint.Host || provider.pageStreamPort != shard.Endpoint.Port {
		return false
	}
	fingerprint := sha256.Sum256(provider.workerKey.Public().(ed25519.PublicKey))
	return hex.EncodeToString(fingerprint[:]) == shard.WorkerKeySHA
}

// Use the same durable grant for registration, readback and drain. The caller
// can retry partial in-flight work without reacquiring quota or selecting a new
// Service, issuer or physical Pageserver generation.
func runDSGAPrewarmProviderAction(ctx context.Context, kube *kubeClient, settings dsgaPrewarmWorkerSettings,
	plan dsgaPrewarmWorkerPlan, action dsgaPrewarmProviderAction,
) ([]dsgaPrewarmWorkerSource, error) {
	if kube == nil || settings.validate(kube.namespace) != nil || plan.validate() != nil {
		return nil, errDSGAPrewarmProvider
	}
	results := make([]dsgaPrewarmWorkerSource, len(plan.Shards))
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for index, shard := range plan.Shards {
		group.Go(func() error {
			site, found := settings.Profiles[shard.NodeID]
			if !found || site.ServiceUID != shard.ServiceUID {
				return errDSGAPrewarmProvider
			}
			provider, err := newDSGAManagedPrewarmProvider(ctx, kube, site)
			if err != nil || !matchesOriginalDSGAPrewarmProvider(shard, site, provider) {
				return errDSGAPrewarmProvider
			}
			defer provider.CloseIdleConnections()
			receipt, err := provider.prewarmProvider(ctx, action, shard.Grant)
			if err != nil {
				return err
			}
			results[index] = dsgaPrewarmWorkerSource{Provider: provider, ServiceUID: site.ServiceUID, Receipt: receipt}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return results, nil
}

func (s *server) registerDSGAPrewarmWorkerProviders(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	settings dsgaPrewarmWorkerSettings,
) error {
	if !fact.validate() || fact.Stage != "provider_planned" {
		return errDSGAPrewarmOperationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, fact)
	if err != nil {
		return err
	}
	record, err := current.snapshot.Prewarm()
	if err != nil || record == nil || record.Intent != fact.ProviderPlan.Intent || record.Phase != dsgapi.PrewarmProviderPlanning ||
		current.snapshot.State().Owner.Epoch != fact.OriginalKey.IssuerEpoch || fact.ProviderPlan.Budget.ExpiresAt <= uint64(time.Now().Unix()) {
		return errDSGAPrewarmOwnerPending
	}
	if err := s.renewDSGAPrewarmLease(ctx, fact, worker); err != nil {
		return err
	}
	sources, err := runDSGAPrewarmProviderAction(ctx, s.kube, settings, *fact.ProviderPlan, dsgaPrewarmProviderRegister)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if source.Receipt.Phase != "open" {
			return errDSGAPrewarmOwnerPending
		}
	}
	next := fact
	next.Stage = "provider_registered"
	return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
}

// Persist the exact request digest before performing the Owner or Gateway
// dispatch. The signed credentials stay ephemeral and replay the same bytes.
func (s *server) requestDSGAPrewarmDispatch(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	settings dsgaPrewarmWorkerSettings,
) error {
	if !fact.validate() || fact.Stage != "provider_registered" {
		return errDSGAPrewarmOperationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	sources, err := runDSGAPrewarmProviderAction(ctx, s.kube, settings, *fact.ProviderPlan, dsgaPrewarmProviderObserve)
	if err != nil {
		return err
	}
	_, authorization, err := fact.ProviderPlan.scopedStart(sources, time.Now())
	if err != nil {
		return err
	}
	next := fact
	next.Stage = "dispatch_requested"
	next.FrozenRequestSHA256 = authorization.RequestSHA256
	return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
}

func matchDSGAPrewarmDispatchCheckpoint(fact dsgaPrewarmOperationFact, checkpoint *dsgapi.PrewarmCheckpoint) bool {
	if !fact.validate() || fact.Stage != "dispatch_requested" && fact.Stage != "dispatch_frozen" ||
		checkpoint == nil || checkpoint.Validate() != nil {
		return false
	}
	return checkpoint.Phase == dsgapi.PrewarmProviderDispatchPending && checkpoint.Incarnation == fact.Intent.Incarnation &&
		checkpoint.Intent == fact.ProviderPlan.Intent && checkpoint.ProviderPlanSHA256 == fact.ProviderPlan.Compute.OperationDigest &&
		checkpoint.ProviderRequestSHA256 == fact.FrozenRequestSHA256
}

type prewarmDispatchDecision uint8

const (
	waitForOriginalDispatch prewarmDispatchDecision = iota
	recordOriginalDispatch
	publishOriginalDispatch
)

// 只决定是否接收原 Owner 的既成记录，或沿用原预算发起冻结。
// 取消到达后，接管者可以确认已写入的原记录，但不得补发冻结或启动 Compute。
func decidePrewarmDispatch(fact dsgaPrewarmOperationFact, record *dsgapi.PrewarmCheckpoint, epoch, now uint64) prewarmDispatchDecision {
	if !fact.ManualAuthorization || fact.Stage != "dispatch_requested" || !fact.validate() ||
		record == nil || record.Validate() != nil || record.Intent != fact.ProviderPlan.Intent ||
		record.Incarnation != fact.Intent.Incarnation || epoch < uint64(fact.OriginalKey.IssuerEpoch) {
		return waitForOriginalDispatch
	}
	matched := matchDSGAPrewarmDispatchCheckpoint(fact, record)
	if fact.CancelRequested {
		if matched {
			return recordOriginalDispatch
		}
		return waitForOriginalDispatch
	}
	if epoch != uint64(fact.OriginalKey.IssuerEpoch) || fact.ProviderPlan.Budget.ExpiresAt <= now {
		return waitForOriginalDispatch
	}
	if matched {
		return recordOriginalDispatch
	}
	if record.Phase == dsgapi.PrewarmProviderPlanning {
		return publishOriginalDispatch
	}
	return waitForOriginalDispatch
}

func (s *server) confirmDSGAPrewarmDispatch(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	key ed25519.PrivateKey,
) error {
	if !fact.validate() || fact.Stage != "dispatch_requested" || len(key) != ed25519.PrivateKeySize {
		return errDSGAPrewarmOperationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, fact)
	if err != nil {
		return err
	}
	record, err := current.snapshot.Prewarm()
	if err != nil {
		return err
	}
	now := time.Now()
	switch decidePrewarmDispatch(fact, record, uint64(current.snapshot.State().Owner.Epoch), uint64(now.Unix())) {
	case recordOriginalDispatch:
		next := fact
		next.Stage = "dispatch_frozen"
		return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
	case publishOriginalDispatch:
		// 仅原 Owner 在预算有效、未取消且尚未冻结时可走到发布逻辑。
	default:
		return errDSGAPrewarmOwnerPending
	}
	authorization := dsgapi.PrewarmProviderAuthorization{PlanSHA256: fact.ProviderPlan.Compute.OperationDigest,
		RequestSHA256: fact.FrozenRequestSHA256}
	saved := current.snapshot.VirtualMachine().Annotations[dsgapi.PrewarmCommandAnnotation]
	if saved != "" {
		if command, _, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(saved), key.Public().(ed25519.PublicKey), now); err == nil &&
			command.Command.Action == dsgapi.CoordinationFreezeScopedPrewarm {
			return errDSGAPrewarmOwnerPending
		}
	}
	command := dsgapi.PrewarmOwnerCommand{
		Operation: fact.Intent.Operation, Incarnation: fact.Intent.Incarnation, OriginalOrigin: fact.OriginalOrigin,
		IssuedAt: dsgapi.Uint64(now.Unix()), ExpiresAt: dsgapi.Uint64(now.Add(time.Minute).Unix()),
		Command: dsgapi.CoordinationCommand{ProtocolVersion: 1, Instance: dsgapi.CoordinationBinding(fact.OriginalKey.Instance),
			ExpectedOwnerEpoch: fact.OriginalKey.IssuerEpoch, Action: dsgapi.CoordinationFreezeScopedPrewarm,
			Key: fact.OriginalKey, PrewarmProvider: &authorization},
	}
	_, err = publishDSGAPrewarmOwnerCommand(ctx, current.client, current.binding, func(ctx context.Context) error {
		return s.renewDSGAPrewarmLease(ctx, fact, worker)
	}, saved, command, key, now)
	if err != nil {
		return err
	}
	return errDSGAPrewarmOwnerPending
}
