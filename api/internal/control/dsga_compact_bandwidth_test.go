package control

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
)

func compactGridRelease(t *testing.T, pg uint32) dsgaProjectPolicy {
	t.Helper()
	row := compactSizeCatalog(t, pg)
	row.ComputeSizing.AutomaticCPU = &dsgaCPUGrid{Step: 250, Targets: []uint32{500, 750, 1000}, ValidFor: 3600}
	return row
}

func TestCompactBandwidthNarrowing(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		row := compactGridRelease(t, pg)
		if _, err := validateDSGAProjectPolicy(row.Creation.Namespace, row); err != nil || row.singleCPUAtBirth() {
			t.Fatalf("PG%d compact grid: %v", pg, err)
		}
		want := row.Bounds
		want.MaxCPU = 750
		b, c, err := row.requestedCompute(&want)
		if err != nil || b != want || c.automaticCPU == nil || !slices.Equal(c.automaticCPU.Targets, []uint32{500, 750}) ||
			c.VM.CompactBoot.CPUMillicores != 500 || c.VM.RunnerPodResources.CPURequestMilli != 750 ||
			c.VM.RunnerPodResources.CPULimitMilli != 750 || c.VM.CompactBoot.MemoryBytes != row.Creation.VM.CompactBoot.MemoryBytes {
			t.Fatal("selected quota or commitment", err)
		}
		c.automaticCPU.Targets[0] = 250
		if row.ComputeSizing.AutomaticCPU.Targets[0] != 500 || row.Creation.VM.CompactBoot.CPUMillicores != 1000 {
			t.Fatal("modified shared grid")
		}
	}
}

func TestCompactBandwidthDefaultAndOverride(t *testing.T) {
	row := compactGridRelease(t, 18)
	row.ComputeSizing.Defaults = row.Bounds
	b, c, err := row.requestedCompute(nil)
	if b != row.Bounds || err != nil || c.automaticCPU == nil {
		t.Fatal("missing automatic default", err)
	}
	b.MinCPU = b.MaxCPU
	_, f, err := row.requestedCompute(&b)
	if err != nil || f.automaticCPU != nil || f.VM.CompactBoot.CPUMillicores != uint32(b.MinCPU) {
		t.Fatal("fixed override granted CPU", err)
	}
}

func TestCompactBandwidthRequiresCompleteRelease(t *testing.T) {
	for i, mutate := range []func(*dsgaProjectPolicy){
		func(r *dsgaProjectPolicy) { r.ComputeSizing.AutomaticCPU.Targets[1]++ },
		func(r *dsgaProjectPolicy) { r.ComputeSizing.AutomaticCPU.ValidFor = 0 },
		func(r *dsgaProjectPolicy) { r.Creation.VM.ProtocolVersion = 5 },
		func(r *dsgaProjectPolicy) { r.Creation.VM.supply().Automatic.MinimumVMMemoryBytes = 1 },
		func(r *dsgaProjectPolicy) { r.Creation.RetainedCatalog = false },
		func(r *dsgaProjectPolicy) { r.Creation.VM.RunnerPodResources.CPURequestMilli-- },
	} {
		row := compactGridRelease(t, 17)
		mutate(&row)
		if row.validateComputeSizing() == nil {
			t.Fatal("invalid compact release", i)
		}
	}
}

func TestCompactBandwidthFreezesOriginalIntent(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		row := compactGridRelease(t, pg)
		pilot, _, _ := compactPilotInput(t, pg)
		pilot.Bounds = row.Bounds
		p := pilot.ordinaryInput()
		c, err := row.reserveComputeSelection(row.Bounds)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := makeDSGACreationPlan(p, c, time.Unix(1900000000, 0), bytes.NewReader(bytes.Repeat([]byte{0x43}, 48)))
		if err != nil || plan.AutomaticCPU == nil {
			t.Fatal("compact plan", err)
		}
		c.automaticCPU.Targets[0] = 250
		if !plan.cpuBirthPolicy(&runtimeselection.Selection{}) || plan.validate(p) != nil || plan.AutomaticCPU.Targets[0] != 500 {
			t.Fatal("missing birth policy")
		}
		intent, err := plan.cpuIntent(p, "op_compact", 1)
		if err != nil || intent.MinimumMillicores != uint32(p.MinCPU) || intent.MaximumMillicores != uint32(p.MaxCPU) {
			t.Fatal("compact intent", err)
		}
		plan.AutomaticCPU = nil
		if plan.validate(p) == nil {
			t.Fatal("missing CPU authorization")
		}
	}
}

func TestCompactBandwidthRejectsGeometryDrift(t *testing.T) {
	row := compactGridRelease(t, 18)
	b := row.Bounds
	_, c, err := row.requestedCompute(&b)
	if err != nil {
		t.Fatal(err)
	}
	v := c.VM
	if v.validateCompactGeometry(c.FlavorID, b.MinCPU, b.MaxCPU, b.MinMem, b.MaxMem+1) == nil {
		t.Fatal("variable memory")
	}
	v.CompactBoot.CPUMillicores = uint32(b.MaxCPU)
	if v.validateCompactGeometry(c.FlavorID, b.MinCPU, b.MaxCPU, b.MinMem, b.MaxMem) == nil {
		t.Fatal("incorrect startup quota")
	}
}
