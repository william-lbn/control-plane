package control

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// Every storage credential and layout comes from the exact already resumed
// runtime. Site policy supplies access and limits, not a replacement tenant.
func (s *server) readDSGAPrewarmResumeStorage(ctx context.Context, fact dsgaPrewarmOperationFact,
	compute dsgapi.PrewarmProviderPlan,
) (dsgaStorageProfile, error) {
	var profile dsgaStorageProfile
	var raw []byte
	intent := fact.Intent
	err := s.db.QueryRow(ctx, `SELECT r.payload FROM operations r
 JOIN dsga_creation_bindings b ON b.operation_id=r.id
 JOIN endpoints e ON e.id=r.resource_id AND e.project_id=r.project_id
 WHERE r.id=$1 AND r.action=$2 AND r.resource_type='endpoint' AND r.state='succeeded'
 AND r.project_id=$3 AND r.resource_id=$4 AND b.vm_uid=$5 AND b.config_uid=$6
 AND e.state='active' AND e.deleted_at IS NULL AND e.dsga_runtime_operation_id=r.id`,
		intent.Runtime, dsgaResumeAction, intent.Project, intent.Endpoint, intent.VMUID, intent.ConfigUID).Scan(&raw)
	if err != nil {
		return profile, err
	}
	var envelope dsgaCreationEnvelope
	if len(raw) > 1<<20 || json.Unmarshal(raw, &envelope) != nil || envelope.ProjectID != intent.Project ||
		envelope.EndpointID != intent.Endpoint || envelope.Creation.Incarnation != intent.Incarnation ||
		envelope.Creation.ComputeInstanceID != compute.Key.Instance.ComputeInstanceID ||
		envelope.TenantID != compute.TenantID || envelope.TimelineID != compute.TimelineID {
		return profile, errDSGAPrewarmOperationChanged
	}
	binding := dsgaCreationBinding{server: s, operationID: intent.Runtime, action: dsgaResumeAction,
		intent: envelope, digest: sha256.Sum256(raw)}
	plan, err := binding.creationPlan(ctx)
	if err != nil {
		return profile, err
	}
	return plan.Storage, nil
}

// Freeze the complete ordered placement and any absolute limits in one
// Worker CAS. Registration is a later phase and reuses these exact grants.
func (s *server) planDSGAPrewarmWorkerProviders(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	settings dsgaPrewarmWorkerSettings, key ed25519.PrivateKey,
) error {
	if !fact.validate() || fact.Stage != "provider_planning" || len(key) != ed25519.PrivateKeySize ||
		s.kube == nil || settings.validate(s.kube.namespace) != nil {
		return errDSGAPrewarmOperationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, fact)
	if err != nil {
		return err
	}
	original := dsgapi.PrewarmIntent{ProtocolVersion: 1, Origin: fact.OriginalOrigin, Key: *fact.OriginalKey}
	record, err := current.snapshot.Prewarm()
	if err != nil || record == nil || record.Intent != original || record.Phase != dsgapi.PrewarmProviderPlanning ||
		current.snapshot.State().Owner.Epoch != fact.OriginalKey.IssuerEpoch {
		return errDSGAPrewarmOwnerPending
	}
	now := time.Now()
	saved := current.snapshot.VirtualMachine().Annotations[dsgapi.PrewarmCommandAnnotation]
	if saved != "" {
		issuer := key.Public().(ed25519.PublicKey)
		previous, _, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(saved), issuer, now)
		if err == nil && previous.Command.Action == dsgapi.CoordinationPrewarmProviderPlan {
			reply, err := readDSGAPrewarmOwnerResult(ctx, current.client, current.binding, saved, issuer, now)
			if err != nil || reply.ProviderPlan == nil || reply.ProviderPlan.Validate(original) != nil {
				return errDSGAPrewarmOwnerPending
			}
			return s.freezeDSGAPrewarmWorkerProviders(ctx, worker, fact, original, *reply.ProviderPlan, settings)
		}
	}
	command := dsgapi.PrewarmOwnerCommand{
		Operation: fact.Intent.Operation, Incarnation: fact.Intent.Incarnation, OriginalOrigin: fact.OriginalOrigin,
		IssuedAt: dsgapi.Uint64(now.Unix()), ExpiresAt: dsgapi.Uint64(now.Add(time.Minute).Unix()),
		Command: dsgapi.CoordinationCommand{ProtocolVersion: 1, Instance: dsgapi.CoordinationBinding(fact.OriginalKey.Instance),
			ExpectedOwnerEpoch: fact.OriginalKey.IssuerEpoch, Action: dsgapi.CoordinationPrewarmProviderPlan, Key: fact.OriginalKey},
	}
	_, err = publishDSGAPrewarmOwnerCommand(ctx, current.client, current.binding, func(ctx context.Context) error {
		return s.renewDSGAPrewarmLease(ctx, fact.Intent.Operation, worker)
	}, saved, command, key, now)
	if err != nil {
		return err
	}
	return errDSGAPrewarmOwnerPending
}

func (s *server) freezeDSGAPrewarmWorkerProviders(ctx context.Context, worker string, fact dsgaPrewarmOperationFact,
	original dsgapi.PrewarmIntent, compute dsgapi.PrewarmProviderPlan, settings dsgaPrewarmWorkerSettings,
) error {
	profile, err := s.readDSGAPrewarmResumeStorage(ctx, fact, compute)
	if err != nil {
		return err
	}
	storage, err := newDSGAStorageClientAccess(ctx, s.kube, profile, false)
	if err != nil {
		return err
	}
	defer storage.CloseIdleConnections()
	placements, err := storage.prewarmPlacedShards(ctx, s.kube, settings.Profiles, compute.TenantID, compute.TimelineID,
		compute.ShardCount, compute.StripeSize)
	if err != nil {
		return err
	}
	budget := dsgaPrewarmWorkerBudget{Workers: settings.WorkerCount, MaxRequests: settings.RequestLimit,
		RequestsPerSec: settings.IOPSLimit, MaxLayerBytes: settings.LayerByteLimit,
		ExpiresAt: uint64(time.Now().Add(time.Duration(settings.WorkSeconds) * time.Second).Unix())}
	plan, err := buildDSGAPrewarmWorkerPlan(compute, original, placements, budget)
	if err != nil {
		return err
	}
	next := fact
	next.Stage = "provider_planned"
	next.ProviderPlan = &plan
	return s.freezeDSGAPrewarmOperation(ctx, worker, fact, next)
}
