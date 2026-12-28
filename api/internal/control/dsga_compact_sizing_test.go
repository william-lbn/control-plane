package control

import (
	"errors"
	"testing"
)

// Use the catalog and memory qualification already exercised by the Compact
// projection tests. No handler, database, worker, client or socket is started.
func compactSizeCatalog(t *testing.T, pg uint32) dsgaProjectPolicy {
	t.Helper()
	_, _, row := compactPilotInput(t, pg)
	top := &row.Creation.VM
	floor := *top.RunnerPodResources
	row.ComputeSizing = &dsgaComputeSizing{Defaults: row.Bounds, RunnerFloor: floor}
	row.Bounds.MaxCPU = 1000
	top.CompactBoot.CPUMillicores = uint32(row.Bounds.MaxCPU)
	top.RunnerPodResources.CPURequestMilli = int64(row.Bounds.MaxCPU)
	top.RunnerPodResources.CPULimitMilli = int64(row.Bounds.MaxCPU)
	return row
}

func TestSelectedCompactCPUAndPodAreIdentical(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		row := compactSizeCatalog(t, pg)
		if _, err := validateDSGAProjectPolicy(row.Creation.Namespace, row); err != nil {
			t.Fatalf("PG%d catalog: %v", pg, err)
		}
		top := row.Creation.VM
		for _, cpu := range []int{500, 750, 1000} {
			want := createBounds{cpu, cpu, row.Bounds.MinMem, row.Bounds.MinMem}
			got, c, err := row.requestedCompute(&want)
			if err != nil || got != want {
				t.Fatalf("PG%d: %+v, %v", pg, got, err)
			}
			vm := c.VM
			if vm.CompactBoot == top.CompactBoot || vm.RunnerPodResources == top.RunnerPodResources ||
				vm.CompactBoot.CPUMillicores != uint32(cpu) || vm.RunnerPodResources.CPURequestMilli != int64(cpu) ||
				vm.RunnerPodResources.CPULimitMilli != int64(cpu) || vm.RunnerPodResources.MemoryRequestBytes != top.RunnerPodResources.MemoryRequestBytes ||
				vm.CompactBoot.MemoryBytes != top.CompactBoot.MemoryBytes || vm.CompactBoot.KernelSHA256 != top.CompactBoot.KernelSHA256 ||
				top.CompactBoot.CPUMillicores != uint32(row.Bounds.MaxCPU) {
				t.Fatalf("PG%d changed ceiling or did not bind requested %d", pg, cpu)
			}
		}
		got, _, err := row.requestedCompute(nil)
		if err != nil || got != row.ComputeSizing.Defaults {
			t.Fatal("omitted request lost defaults")
		}
	}
}

func TestSelectedCompactRejectsSilentChanges(t *testing.T) {
	row := compactSizeCatalog(t, 17)
	for _, b := range []createBounds{{}, {250, 250, 1024, 1024}, {750, 1000, 1024, 1024},
		{1250, 1250, 1024, 1024}, {501, 501, 1024, 1024}, {750, 750, 2048, 2048}} {
		got, c, err := row.requestedCompute(&b)
		var hint *dsgaSizingHint
		if !errors.As(err, &hint) || got != (createBounds{}) || c.VM.CompactBoot != nil {
			t.Fatalf("bad selection became executable: %+v %v", b, err)
		}
		if b.MinCPU != b.MaxCPU && hint.Reason != "cpu_bounds" {
			t.Fatal("misclassified fixed CPU")
		}
	}
}

func TestSelectedCompactRequiresQualifiedEnvelope(t *testing.T) {
	for i, change := range []func(*dsgaProjectPolicy){
		func(row *dsgaProjectPolicy) { row.ComputeSizing = nil },
		func(row *dsgaProjectPolicy) { row.ComputeSizing.Defaults.MaxCPU = row.Bounds.MaxCPU },
		func(row *dsgaProjectPolicy) { row.ComputeSizing.RunnerFloor.MemoryRequestBytes-- },
		func(row *dsgaProjectPolicy) { row.ComputeSizing.RunnerFloor.CPULimitMilli++ },
		func(row *dsgaProjectPolicy) { row.Creation.VM.CompactBoot.CPUMillicores-- },
		func(row *dsgaProjectPolicy) { row.Creation.VM.ProtocolVersion = 5 },
		func(row *dsgaProjectPolicy) { row.Bounds.MaxMem += 1024 },
	} {
		row := compactSizeCatalog(t, 18)
		change(&row)
		if _, err := validateDSGAProjectPolicy(row.Creation.Namespace, row); err == nil {
			t.Fatalf("accepted invalid catalog %d", i)
		}
	}
}

func TestSelectedOrdinaryRetainsBothCeilings(t *testing.T) {
	row := sizingRelease(t)
	input := createBounds{750, 1750, 1024, 4096}
	got, c, err := row.requestedCompute(&input)
	if err != nil || got != input || c.VM.RunnerPodResources.CPURequestMilli != 1750 ||
		c.VM.RunnerPodResources.MemoryRequestBytes != 7<<30 || c.VM.CompactBoot != nil {
		t.Fatal("changed the requested bounds or charged the catalog maximum", err)
	}
}
