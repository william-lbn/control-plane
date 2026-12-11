package control

import (
	"errors"
	"strings"
	"testing"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
)

func TestDSGAPrewarmWorkerSelectsOnlyOriginalQualifiedOwner(t *testing.T) {
	operation := dsgaPrewarmOperationFact{Stage: "queued", Intent: dsgaPrewarmOperationIntent{
		ProtocolVersion: 1, Operation: "op_prewarm", Project: "proj_original", Endpoint: "ep_original",
		Runtime: "op_original_resume", VMUID: "original-vm", ConfigUID: "original-config", Incarnation: strings.Repeat("ab", 16),
	}}
	instance := dsgapi.Instance{VMUID: operation.Intent.VMUID, ComputeInstanceID: "compute-original", PGBootID: 7}
	state := journal.Model{PGInstance: &instance, Owner: journal.Owner{Epoch: 3}}
	if _, err := selectDSGAPrewarmOwnerFact(operation, state, nil); !errors.Is(err, errDSGAPrewarmOwnerPending) {
		t.Fatalf("selected a PG without held backing: %v", err)
	}
	state.InitialHeld = &journal.HeldInitialBudget{}
	if _, err := selectDSGAPrewarmOwnerFact(operation, state, &dsgapi.PrewarmCheckpoint{}); !errors.Is(err, errDSGAPrewarmOwnerPending) {
		t.Fatalf("replaced an existing Owner checkpoint: %v", err)
	}
	selected, err := selectDSGAPrewarmOwnerFact(operation, state, nil)
	if err != nil || selected.OriginalKey.Instance != instance || selected.OriginalKey.IssuerEpoch != state.Owner.Epoch {
		t.Fatalf("original Owner qualification was lost: %+v %v", selected, err)
	}
	other := instance
	other.VMUID = "replacement-vm"
	state.PGInstance = &other
	if _, err := selectDSGAPrewarmOwnerFact(operation, state, nil); !errors.Is(err, errDSGAPrewarmOperationChanged) {
		t.Fatalf("accepted replacement VM: %v", err)
	}
	checkpoint := dsgapi.PrewarmCheckpoint{ProtocolVersion: 1, Incarnation: operation.Intent.Incarnation,
		Phase: dsgapi.PrewarmProviderPlanning, Intent: dsgapi.PrewarmIntent{
			ProtocolVersion: 1, Origin: "a4548b83-9c31-43e8-97de-74d1c8bb2312", Key: *selected.OriginalKey,
		}}
	next, ok := originalDSGAPrewarmPlanningFact(selected, &checkpoint)
	if !ok || next.OriginalOrigin != checkpoint.Intent.Origin || next.Stage != "provider_planning" {
		t.Fatalf("cannot recover the original journal after a lost response: %+v", next)
	}
	for name, replace := range map[string]func(*dsgapi.PrewarmCheckpoint){
		"replacement PG":      func(value *dsgapi.PrewarmCheckpoint) { value.Intent.Key.Instance.PGBootID++ },
		"replacement Owner":   func(value *dsgapi.PrewarmCheckpoint) { value.Intent.Key.IssuerEpoch++ },
		"replacement VM":      func(value *dsgapi.PrewarmCheckpoint) { value.Incarnation = strings.Repeat("cd", 16) },
		"wrong durable phase": func(value *dsgapi.PrewarmCheckpoint) { value.Phase = "dispatch_pending" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := checkpoint
			replace(&changed)
			if _, ok := originalDSGAPrewarmPlanningFact(selected, &changed); ok {
				t.Fatal("nonoriginal checkpoint advanced the operation")
			}
		})
	}
}
