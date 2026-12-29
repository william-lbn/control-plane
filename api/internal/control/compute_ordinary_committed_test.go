package control

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// No cluster clients or privileged operations. Actual cgroup entitlement
// and memory transitions must be measured independently on the live site.
func committedOrdinaryFixture(t *testing.T) (computePilot, dsgaRuntimeCatalog, dsgaRuntimeCatalog) {
	t.Helper()
	p, public, next := ordinaryPilotFixture(t)
	row := &next.Releases[0]
	v := &row.Creation.VM
	v.ProtocolVersion, v.RuntimeContractVersion = 6, 1
	v.RunnerPodResources.CPULimitMilli = v.RunnerPodResources.CPURequestMilli
	size := row.ComputeSizing
	size.RunnerFloor.CPULimitMilli = size.RunnerFloor.CPURequestMilli
	size.Defaults.MaxCPU = size.Defaults.MinCPU
	p.Version = ordinaryCommittedPilotVersion
	p.Bounds = row.initialBounds()
	return p, public, next
}

func TestCommittedOrdinaryProjection(t *testing.T) {
	p, public, next := committedOrdinaryFixture(t)
	base, candidate := ordinaryBytes(t, public), ordinaryBytes(t, next)
	for _, b := range []createBounds{
		{500, 500, 1024, 1024}, {750, 750, 1024, 4096}, {1250, 1250, 4096, 4096}, {2000, 2000, 1024, 4096},
	} {
		p.Bounds = b
		row, ok := p.ordinaryTrial(public, next)
		if !ok || !row.singleCPUAtBirth() {
			t.Fatalf("committed range rejected %+v", b)
		}
		request, actual, err := row.requestedCompute(&b)
		if err != nil || request != b || actual.VM.ProtocolVersion != 6 || actual.VM.RuntimeContractVersion != 1 {
			t.Fatalf("failed to preserve explicit choice %v: %v", b, err)
		}
		pod := actual.VM.RunnerPodResources
		capacity := row.Creation.VM.RunnerPodResources
		wantMemory := capacity.MemoryRequestBytes - int64(row.Bounds.MaxMem-b.MaxMem)<<20
		if pod == capacity || pod.CPURequestMilli != int64(b.MaxCPU) || pod.CPULimitMilli != pod.CPURequestMilli ||
			pod.MemoryRequestBytes != wantMemory || pod.MemoryLimitBytes != wantMemory {
			t.Fatalf("invalid pod request %+v for %+v", pod, b)
		}
	}
	if !bytes.Equal(base, ordinaryBytes(t, public)) || !bytes.Equal(candidate, ordinaryBytes(t, next)) {
		t.Fatal("selection changed a catalog")
	}
}

func TestCommittedOrdinaryPreservesRunnerReservation(t *testing.T) {
	_, _, next := committedOrdinaryFixture(t)
	row := next.Releases[0]
	top := row.Creation.VM.RunnerPodResources
	top.CPURequestMilli += 250
	top.CPULimitMilli = top.CPURequestMilli
	floor := &row.ComputeSizing.RunnerFloor
	floor.CPURequestMilli = 1000
	floor.CPULimitMilli = 1000
	for _, pair := range [][2]int{{500, 1000}, {1000, 1250}, {2000, 2250}} {
		b := createBounds{pair[0], pair[0], 1024, 1024}
		c, err := row.creationForBounds(b)
		if err != nil || c.VM.RunnerPodResources.CPURequestMilli != int64(pair[1]) ||
			c.VM.RunnerPodResources.CPULimitMilli != int64(pair[1]) {
			t.Fatalf("lost CPU overhead or applied a burst to %v: %v", pair, err)
		}
	}
}

func TestCommittedOrdinaryRejectsUnprovenCPU(t *testing.T) {
	_, _, noRoom := committedOrdinaryFixture(t)
	limits := noRoom.Releases[0].Creation.VM.ResourceLimits
	limits.OutsideUpperBytes = limits.SystemMemoryMaxBytes
	if noRoom.Releases[0].validateComputeSizing() == nil {
		t.Fatal("system cgroup consumed the entire outside allowance")
	}
	for label, change := range map[string]func(*dsgaProjectPolicy){
		"historical": func(r *dsgaProjectPolicy) {
			r.Creation.VM.ProtocolVersion = 5
			r.Creation.VM.RuntimeContractVersion = 0
		},
		"missing runtime":     func(r *dsgaProjectPolicy) { r.Creation.VM.RuntimeContractVersion = 0 },
		"burst":               func(r *dsgaProjectPolicy) { r.Creation.VM.RunnerPodResources.CPULimitMilli++ },
		"floor burst":         func(r *dsgaProjectPolicy) { r.ComputeSizing.RunnerFloor.CPULimitMilli++ },
		"short reservation":   func(r *dsgaProjectPolicy) { r.Creation.VM.RunnerPodResources.MemoryRequestBytes-- },
		"CPU actuator absent": func(r *dsgaProjectPolicy) { r.ComputeSizing.Defaults.MaxCPU += dsgaCPUStepMilli },
		"image drift":         func(r *dsgaProjectPolicy) { r.Creation.VM.RunnerImage = r.Creation.VM.KernelImage },
		"untrusted placement": func(r *dsgaProjectPolicy) { r.Creation.VM.Placement.AllowedNodeNames[0] = "outside" },
	} {
		p, public, next := committedOrdinaryFixture(t)
		change(&next.Releases[0])
		if _, ok := p.ordinaryTrial(public, next); ok {
			t.Fatalf("%s passed", label)
		}
	}
	p, public, next := committedOrdinaryFixture(t)
	row := next.Releases[0]
	p.Bounds.MaxCPU += dsgaCPUStepMilli
	if p.validPilotSelection() {
		t.Fatal("unsupported CPU range accepted")
	}
	var hint *dsgaSizingHint
	if _, err := row.reserveComputeSelection(p.Bounds); !errors.As(err, &hint) || hint.Reason != "cpu_bounds" {
		t.Fatalf("CPU correction missing: %v", err)
	}
	p.Version = ordinaryPilotVersion
	p.Bounds = row.initialBounds()
	if _, ok := p.ordinaryTrial(public, next); ok {
		t.Fatal("historical trial upgraded in place")
	}
	if _, err := p.pilotFrozen(row); err == nil {
		t.Fatal("historical receipt used as a VM6 proof")
	}
}

func TestCommittedOrdinaryRecordBindsCPUAndMemory(t *testing.T) {
	p, _, next := committedOrdinaryFixture(t)
	p.Bounds = createBounds{750, 750, 1024, 4096}
	row := next.Releases[0]
	creation, err := row.reserveComputeSelection(p.Bounds)
	if err != nil {
		t.Fatal(err)
	}
	input := p.ordinaryInput()
	plan, err := makeDSGACreationPlan(input, creation, time.Unix(1900000000, 0), bytes.NewReader(bytes.Repeat([]byte{0x43}, 48)))
	if err != nil {
		t.Fatal(err)
	}
	draft := dsgaCreationDraft{ProtocolVersion: 1, ResourceName: p.Name, Region: p.Region, DefaultBranch: "main", Payload: input, Plan: plan}
	if _, ok := p.matchesPilotRecord(ordinaryBytes(t, draft), row, false); !ok {
		t.Fatal("original reservation lost")
	}
	draft.Plan.VM.RunnerPodResources.CPURequestMilli++
	draft.Plan.VM.RunnerPodResources.CPULimitMilli++
	if _, ok := p.matchesPilotRecord(ordinaryBytes(t, draft), row, false); ok {
		t.Fatal("changed Pod entitlement accepted")
	}
}
