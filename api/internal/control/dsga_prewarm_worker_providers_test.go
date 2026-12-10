package control

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

func TestDSGAPrewarmWorkerFreezesOriginalProviderPlanBeforeRegistration(t *testing.T) {
	fact := dsgaPrewarmOperationFact{Stage: "provider_planning", OriginalOrigin: "a4548b83-9c31-43e8-97de-74d1c8bb2312",
		Intent: dsgaPrewarmOperationIntent{ProtocolVersion: 1, Operation: "op_prewarm", Project: "proj_original", Endpoint: "ep_original",
			Runtime: "op_original_resume", VMUID: "original-vm", ConfigUID: "original-config", Incarnation: strings.Repeat("ab", 16)}}
	id, err := dsgapi.PrewarmOperationID(fact.Intent.Operation)
	if err != nil {
		t.Fatal(err)
	}
	fact.OriginalKey = &dsgapi.Key{Instance: dsgapi.Instance{VMUID: fact.Intent.VMUID, ComputeInstanceID: "original-compute", PGBootID: 742},
		IssuerEpoch: 3, Revision: 12, OperationID: id}
	intent := dsgapi.PrewarmIntent{ProtocolVersion: 1, Origin: fact.OriginalOrigin, Key: *fact.OriginalKey}
	stripe := uint32(64)
	compute := dsgapi.PrewarmProviderPlan{ProtocolVersion: 1, Scope: "compute_prewarm_provider_plan", Origin: intent.Origin, Key: intent.Key,
		OperationDigest: "e5cf570089d4047385b66c117c26a5f88558d6f95dffce232d46b63d1418ac3d", TenantID: strings.Repeat("11", 16),
		TimelineID: strings.Repeat("22", 16), ShardCount: 2, StripeSize: &stripe, Shards: []string{"0002", "0102"}}
	generation := uint32(7)
	var placements []dsgaPrewarmPlacedShard
	for idx, shard := range compute.Shards {
		placements = append(placements, dsgaPrewarmPlacedShard{Placement: dsgaPrewarmProviderPlacement{
			ProviderOrigin: uuid.New(), NodeID: uint64(idx + 1), TenantShard: compute.TenantID + "-" + shard,
			TimelineID: compute.TimelineID, Generation: &generation}, ServiceUID: "service-" + shard,
			WorkerPublicSHA: strings.Repeat("55", 32), PageStreamHost: "pageserver.compute.svc.site.internal", PageStreamPort: 5440})
	}
	budget := dsgaPrewarmWorkerBudget{Workers: 2, MaxRequests: 9, RequestsPerSec: 5, MaxLayerBytes: 21, ExpiresAt: 1732530600}
	plan, err := buildDSGAPrewarmWorkerPlan(compute, intent, placements, budget)
	if err != nil {
		t.Fatal(err)
	}
	frozen := fact
	frozen.Stage, frozen.ProviderPlan = "provider_planned", &plan
	registered := frozen
	registered.Stage = "provider_registered"
	if !nextDSGAPrewarmOperationFact(fact, frozen) || !nextDSGAPrewarmOperationFact(frozen, registered) ||
		nextDSGAPrewarmOperationFact(fact, registered) {
		t.Fatal("Worker could register grant before freezing its scope")
	}
	placements[0].ServiceUID = "replacement-pageserver-service"
	replacement, err := buildDSGAPrewarmWorkerPlan(compute, intent, placements, budget)
	if err != nil {
		t.Fatal(err)
	}
	registered.ProviderPlan = &replacement
	if nextDSGAPrewarmOperationFact(frozen, registered) {
		t.Fatal("Worker replaced a provider after reserving the original grant")
	}
}
