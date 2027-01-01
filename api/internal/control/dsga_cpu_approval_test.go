package control

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/neondatabase/autoscaling/pkg/api/runnercpu"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func cpuGridRelease(t *testing.T) (computePilot, dsgaProjectPolicy) {
	t.Helper()
	pilot, _, next := committedOrdinaryFixture(t)
	row := next.Releases[0]
	row.ComputeSizing.AutomaticCPU = &dsgaCPUGrid{Step: 500, Targets: []uint32{500, 1000, 1500, 2000}, ValidFor: 3600}
	if err := row.validateComputeSizing(); err != nil || row.singleCPUAtBirth() {
		t.Fatalf("qualified grid: %v", err)
	}
	return pilot, row
}

func TestCPUGridNarrowsToUserIntent(t *testing.T) {
	_, row := cpuGridRelease(t)
	b := createBounds{1000, 1500, 1024, 4096}
	got, c, err := row.requestedCompute(&b)
	if err != nil || got != b || c.automaticCPU == nil || !slices.Equal(c.automaticCPU.Targets, []uint32{1000, 1500}) ||
		c.VM.RunnerPodResources.CPURequestMilli != 1500 || c.VM.RunnerPodResources.CPULimitMilli != 1500 {
		t.Fatalf("range: %+v %v", got, err)
	}
	c.automaticCPU.Targets[0] = 500
	if row.ComputeSizing.AutomaticCPU.Targets[1] != 1000 {
		t.Fatal("modified shared grid")
	}
	b.MaxCPU = b.MinCPU
	_, fixed, err := row.requestedCompute(&b)
	if err != nil || fixed.automaticCPU != nil {
		t.Fatal("automatic memory granted CPU")
	}
	_, defaults, err := row.requestedCompute(nil)
	if err != nil || defaults.automaticCPU != nil {
		t.Fatal("fixed default granted CPU")
	}
	row.ComputeSizing.AutomaticCPU = nil
	b.MaxCPU = 1500
	if _, err = row.creationForBounds(b); err == nil {
		t.Fatal("legacy catalog granted CPU")
	}
}

func TestCPUGridRejectsIncompleteRelease(t *testing.T) {
	_, row := cpuGridRelease(t)
	for _, b := range []createBounds{{750, 1500, 1024, 4096}, {1000, 1750, 1024, 4096}, {500, 2500, 1024, 4096}} {
		if _, err := row.creationForBounds(b); err == nil {
			t.Fatalf("unqualified %+v", b)
		}
	}
	good := row.ComputeSizing.AutomaticCPU
	for _, mutate := range []func(*dsgaCPUGrid){
		func(g *dsgaCPUGrid) { g.ValidFor = 0 }, func(g *dsgaCPUGrid) { g.ValidFor = ^uint64(0) },
		func(g *dsgaCPUGrid) { g.Step = 0 }, func(g *dsgaCPUGrid) { g.Step = 250 },
		func(g *dsgaCPUGrid) { g.Targets[1] = g.Targets[2] }, func(g *dsgaCPUGrid) { g.Targets = g.Targets[:3] },
		func(g *dsgaCPUGrid) { g.Targets = []uint32{500, 1500, 2000} }, func(g *dsgaCPUGrid) { g.Targets = nil },
	} {
		g := good.clone()
		mutate(g)
		row.ComputeSizing.AutomaticCPU = g
		if row.validateComputeSizing() == nil || !row.singleCPUAtBirth() {
			t.Fatalf("invalid grid %+v", g)
		}
	}
	row.ComputeSizing.AutomaticCPU = good
	row.Creation.VM.supply().QualifiedBirthVersion = 0
	if row.validateComputeSizing() == nil {
		t.Fatal("missing birth qualification")
	}
}

func cpuBirthFixture(t *testing.T) (*dsgaEndpointRuntime, runtimeselection.Selection, *runnercpu.Observation, time.Time) {
	t.Helper()
	pilot, row := cpuGridRelease(t)
	pilot.Bounds = createBounds{500, 1500, 1024, 4096}
	p := pilot.ordinaryInput()
	choice, err := row.reserveComputeSelection(pilot.Bounds)
	if err != nil {
		t.Fatal(err)
	}
	accepted := time.Unix(1900000000, 0)
	plan, err := makeDSGACreationPlan(p, choice, accepted, bytes.NewReader(bytes.Repeat([]byte{0x43}, 48)))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.AutomaticCPU == nil {
		t.Fatal("lost range")
	}
	choice.automaticCPU.Targets[0] = 1000
	body := ordinaryBytes(t, plan)
	var stored dsgaCreationPlan
	if json.Unmarshal(body, &stored) != nil || stored.validate(p) != nil || !reflect.DeepEqual(stored.AutomaticCPU, plan.AutomaticCPU) {
		t.Fatal("frozen choice")
	}
	_, fixture := supplyFixture(t, 17)
	stored.Credentials = fixture.Credentials
	vm, err := renderDSGAVM(p, stored)
	if err != nil {
		t.Fatalf("VM: %v", err)
	}
	vm.UID = "original-vm"
	vm.Generation = 1
	f := dsgaCPUObservationFixture(vm)
	if f.Validate() != nil || f.TargetMillicores != 500 || f.MaximumMillicores != 1500 || f.CommittedMillicores != 1500 {
		t.Fatal("entitlement or Pod reservation")
	}
	s := selectionFixture(t)
	s.Instance.ComputeInstanceID = stored.ComputeInstanceID
	s.Namespace, s.Name, s.Incarnation = stored.Namespace, kubeName(p.EndpointID), stored.Incarnation
	s.Automatic = &stored.VM.supply().clone().Automatic
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	return &dsgaEndpointRuntime{Payload: p, Plan: stored, VMUID: string(vm.UID), Operation: "op_original"}, s, f, accepted
}

func TestCPUGrantBothMemoryProjectionsRequireQualifiedSource(t *testing.T) {
	for _, maxMemory := range []int{1024, 4096} {
		pilot, row := cpuGridRelease(t)
		pilot.Bounds = createBounds{500, 1500, 1024, maxMemory}
		p := pilot.ordinaryInput()
		choice, err := row.reserveComputeSelection(pilot.Bounds)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Unix(1900000000, 0)
		plan, err := newDSGACreationPlan(p, choice, at)
		if err != nil {
			t.Fatalf("birth projection %d: %v", maxMemory, err)
		}
		if !plan.validCPUChoice(p, at) || choice.VM.supply().QualifiedBirthVersion != 1 ||
			(plan.VM.supply().QualifiedBirthVersion == 0) != (maxMemory == row.Bounds.MaxMem) {
			t.Fatal("projected memory facts")
		}
		changed := plan
		changed.VM = plan.VM.clone()
		changed.VM.supply().Targets[0].NormalMemoryMaxBytes++
		if changed.validCPUChoice(p, at) {
			t.Fatal("invalid memory target")
		}
		changed = plan
		changed.VM = plan.VM.clone()
		changed.VM.supply().Automatic.Targets[0].Buffers++
		if changed.validCPUChoice(p, at) {
			t.Fatal("invalid memory buffers")
		}
		choice.VM.supply().QualifiedBirthVersion = 0
		if _, err := newDSGACreationPlan(p, choice, at); err == nil {
			t.Fatal("missing original qualification")
		}
	}
}

func TestCPUGrantRejectsStaleOrForeignObservation(t *testing.T) {
	e, selection, f, now := cpuBirthFixture(t)
	for _, mutate := range []func(*runnercpu.Observation){
		func(x *runnercpu.Observation) { x.Identity.VMUID = "other-vm" }, func(x *runnercpu.Observation) { x.Generation = 0 },
		func(x *runnercpu.Observation) { x.Pending = true }, func(x *runnercpu.Observation) { x.ObservationNonce = "" },
		func(x *runnercpu.Observation) { x.NodeCommitment.LedgerOrigin = "" }, func(x *runnercpu.Observation) { x.ObservedBootTimeNS = 0 },
		func(x *runnercpu.Observation) { x.CommittedMillicores++; x.NodeCommitment.CommittedMillicores++ },
	} {
		x := *f
		mutate(&x)
		if _, err := acceptedCPUApproval(e.Plan, e.Payload, e.Operation, 1, &x, &selection, now); err == nil || selection.CPU != nil {
			t.Fatal("invalid sample accepted")
		}
	}
	for _, at := range []time.Time{now.Add(-time.Second), now.Add(time.Hour)} {
		if _, err := acceptedCPUApproval(e.Plan, e.Payload, e.Operation, 1, f, &selection, at); err == nil {
			t.Fatal("moved approval window")
		}
	}
	if _, err := e.Plan.cpuIntent(e.Payload, "", 1); err == nil {
		t.Fatal("missing operation")
	}
	if _, err := e.Plan.cpuIntent(e.Payload, e.Operation, 0); err == nil {
		t.Fatal("missing endpoint revision")
	}
	p := e.Payload
	p.MaxCPU = 2000
	if _, err := e.Plan.cpuIntent(p, e.Operation, 1); err == nil {
		t.Fatal("widened range")
	}
}

func cpuLinkFixture(t *testing.T) (*dsgaEndpointRuntime, runtimeselection.Selection, *runnercpu.Observation, time.Time, *core.ConfigMap, dsgaRuntimeReceipt) {
	t.Helper()
	e, s, f, now := cpuBirthFixture(t)
	a, err := acceptedCPUApproval(e.Plan, e.Payload, e.Operation, 7, f, &s, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if a.Accepted.EndpointVersion != 7 || a.Accepted.OperationID != e.Operation || a.Accepted.EndpointID != e.Payload.EndpointID ||
		a.Accepted.MinimumMillicores != 500 || a.Accepted.MaximumMillicores != 1500 || int64(a.Accepted.IssuedAtUnix) != now.Unix() ||
		int64(a.Accepted.ExpiresAtUnix) != now.Add(time.Hour).Unix() {
		t.Fatal("lost order binding")
	}
	cm := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "control-platform", Name: runtimeselection.Name(s.Instance.VMUID),
		UID: "original-selection", ResourceVersion: "8", Annotations: map[string]string{runtimeselection.CPUApprovalUID: "approved-uid"}}}
	a.SelectionUID, a.SelectionGeneration, a.SelectionSHA256 = string(cm.UID), s.Generation, s.Digest()
	if err = a.Check(now, string(cm.UID), s); err != nil {
		t.Fatal(err)
	}
	ref := dsgaRuntimeReceipt{dsgaSupplyObject: dsgaSupplyObject{cm.Name, string(cm.UID), s.Digest()}, CPU: &dsgaCPULink{"7", "approved-uid", *a}}
	return e, s, f, now, cm, ref
}

func TestCPUApprovalRequiresImmutableOriginal(t *testing.T) {
	_, s, _, now, cm, ref := cpuLinkFixture(t)
	a := ref.CPU.Approval
	want, err := cpuApprovalObject(cm, s, a, now)
	if err != nil {
		t.Fatal(err)
	}
	got := want.DeepCopy()
	got.UID, got.ResourceVersion = "approved-uid", "9"
	if checkCPUObject(want, got, ref.CPU.ProofUID) != nil {
		t.Fatal("valid proof")
	}
	for _, mutate := range []func(*core.ConfigMap){
		func(x *core.ConfigMap) { x.UID = "replaced" }, func(x *core.ConfigMap) { x.OwnerReferences[0].UID = "foreign" },
		func(x *core.ConfigMap) { x.Namespace = s.Namespace }, func(x *core.ConfigMap) { x.Immutable = nil },
		func(x *core.ConfigMap) { x.Data[runtimeselection.CPUApprovalKey] += " " },
	} {
		bad := got.DeepCopy()
		mutate(bad)
		if checkCPUObject(want, bad, ref.CPU.ProofUID) == nil {
			t.Fatal("changed immutable proof")
		}
	}
	s.CPU.QualifiedMillicores[0] = 250
	if a.Accepted.QualifiedMillicores[0] != 500 || a.Check(now, ref.UID, s) == nil {
		t.Fatal("mutable consent")
	}
}

func TestCPUApprovalReplayCannotUndoRevocation(t *testing.T) {
	_, _, _, _, cm, ref := cpuLinkFixture(t)
	var stored dsgaRuntimeReceipt
	if decodeDSGAObject(ordinaryBytes(t, ref), &stored) != nil || !reflect.DeepEqual(stored, ref) {
		t.Fatal("stored CPU receipt")
	}
	if validateInitialLink(cm, stored.CPU, ref.CPU.Approval) != nil {
		t.Fatal("lost write response")
	}
	delete(cm.Annotations, runtimeselection.CPUApprovalUID)
	if validateInitialLink(cm, stored.CPU, ref.CPU.Approval) == nil {
		t.Fatal("revoked approval reattached")
	}
	cm.ResourceVersion = ref.CPU.UnlinkedVersion
	if validateInitialLink(cm, stored.CPU, ref.CPU.Approval) != nil {
		t.Fatal("original unlinked resource")
	}
	var legacy dsgaRuntimeReceipt
	if decodeDSGAObject(ordinaryBytes(t, ref.dsgaSupplyObject), &legacy) != nil || legacy.CPU != nil || legacy.dsgaSupplyObject != ref.dsgaSupplyObject {
		t.Fatal("legacy receipt")
	}
}

func TestCPUApprovalMemoryEditKeepsOriginalOrder(t *testing.T) {
	e, s, f, now, cm, ref := cpuLinkFixture(t)
	next := s
	next.Generation++
	intent := dsgaPolicyIntent{SelectionUID: ref.UID, PreviousSHA256: s.Digest(), Next: next}
	a, err := cpuNextLink(e, ref, cm, s, intent, f, now)
	if err != nil || a.SelectionGeneration != 2 || !reflect.DeepEqual(a.Accepted, ref.CPU.Approval.Accepted) {
		t.Fatalf("memory edit: %v", err)
	}
	if _, err = cpuNextLink(e, ref, cm, next, intent, f, now); err != nil {
		t.Fatal("already committed")
	}
	other := *f
	other.Identity.RunnerPodUID = "replaced"
	if _, err = cpuNextLink(e, ref, cm, s, intent, &other, now); err == nil {
		t.Fatal("foreign Runner")
	}
	intent.Next.SuspensionOperation = "op_pause"
	if _, err = cpuNextLink(e, ref, cm, s, intent, f, now); err == nil {
		t.Fatal("suspended")
	}
	intent.Next = next
	otherCPU := *s.CPU
	otherCPU.ExpiresAtUnix++
	intent.Next.CPU = &otherCPU
	if _, err = cpuNextLink(e, ref, cm, s, intent, f, now); err == nil {
		t.Fatal("extended authorization")
	}
}
