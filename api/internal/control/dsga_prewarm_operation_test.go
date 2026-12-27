package control

import (
	"strings"
	"testing"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

func TestDSGAPrewarmOperationKeepsOriginalIntentAcrossWorkerRestart(t *testing.T) {
	intent := dsgaPrewarmOperationIntent{
		ProtocolVersion: 1, Operation: "op_prewarm", Project: "proj_original", Endpoint: "ep_original",
		Runtime: "op_original_resume", VMUID: "original-vm", ConfigUID: "original-config", Incarnation: strings.Repeat("ab", 16),
	}
	original := dsgaPrewarmOperationFact{Intent: intent, Stage: "queued"}
	id, err := dsgapi.PrewarmOperationID(intent.Operation)
	if err != nil {
		t.Fatal(err)
	}
	key := dsgapi.Key{
		Instance:    dsgapi.Instance{VMUID: intent.VMUID, ComputeInstanceID: "compute-original", PGBootID: 5},
		IssuerEpoch: 3, Revision: 1, OperationID: id,
	}
	owner := dsgaPrewarmOperationFact{Intent: intent, Stage: "owner_selected", OriginalKey: &key}
	if !nextDSGAPrewarmOperationFact(original, owner) {
		t.Fatal("original Owner selection was refused")
	}
	planning := owner
	planning.Stage = "provider_planning"
	planning.OriginalOrigin = "a4548b83-9c31-43e8-97de-74d1c8bb2312"
	if !nextDSGAPrewarmOperationFact(owner, planning) || nextDSGAPrewarmOperationFact(original, planning) {
		t.Fatal("Worker could not confirm the original plan in sequence")
	}
	replacement := key
	replacement.Instance.PGBootID++
	replacementPlan := planning
	replacementPlan.OriginalKey = &replacement
	if nextDSGAPrewarmOperationFact(owner, replacementPlan) {
		t.Fatal("another PG boot replaced the original Owner intent")
	}
	replacementPlan = planning
	replacementPlan.Intent.ConfigUID = "another-config"
	if nextDSGAPrewarmOperationFact(owner, replacementPlan) {
		t.Fatal("another immutable configuration replaced the original operation")
	}
	replacementPlan = planning
	replacementPlan.Stage = "providers_drained"
	replacementPlan.ProviderDrainSHA256 = strings.Repeat("3a", 32)
	if nextDSGAPrewarmOperationFact(owner, replacementPlan) {
		t.Fatal("Worker skipped the exact provider plan and authorization")
	}
}
