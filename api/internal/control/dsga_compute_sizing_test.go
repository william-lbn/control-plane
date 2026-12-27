package control

import "testing"

func sizingRelease(t *testing.T) dsgaProjectPolicy {
	t.Helper()
	row := dsgaFlavorCatalogFixture(t).Releases[0]
	for i := range row.Creation.VM.ResourceLimits.HugePools {
		row.Creation.VM.ResourceLimits.HugePools[i].Pages = 0
	}
	s := row.Creation.VM.supply()
	s.QualifiedBirthVersion = 1
	s.Targets[0].NormalMemoryMaxBytes = row.Creation.VM.ResourceLimits.MemoryMaxBytes
	s.Targets[1].NormalMemoryMaxBytes = s.Targets[0].NormalMemoryMaxBytes
	s.Automatic.Targets[1].Buffers = s.Automatic.Targets[0].Buffers + 64
	row.ComputeSizing = &dsgaComputeSizing{
		Defaults:    createBounds{500, 1000, 1024, 1024},
		RunnerFloor: dsgaRunnerPodResources{500, 750, 4 << 30, 4 << 30},
	}
	return row
}

func TestDSGAComputeSizingProjection(t *testing.T) {
	row := sizingRelease(t)
	if row.validateComputeSizing() != nil || row.minSelectableMaxCPU() != 500 {
		t.Fatal("qualified floor not selectable")
	}
	for _, pair := range []struct {
		input createBounds
		want  dsgaRunnerPodResources
	}{
		{createBounds{500, 500, 1024, 1024}, dsgaRunnerPodResources{500, 1000, 4 << 30, 4 << 30}},
		{createBounds{500, 2000, 1024, 1024}, dsgaRunnerPodResources{2000, 4000, 4 << 30, 4 << 30}},
		{createBounds{500, 500, 1024, 4096}, dsgaRunnerPodResources{500, 1000, 7 << 30, 7 << 30}},
		{row.Bounds, *row.Creation.VM.RunnerPodResources},
	} {
		got, err := row.creationForBounds(pair.input)
		if err != nil || *got.VM.RunnerPodResources != pair.want {
			t.Fatalf("projection for %+v got %+v (%v)", pair.input, got.VM.RunnerPodResources, err)
		}
	}
	// A measured floor and non-integral burst ratio must survive projection.
	row.Creation.VM.RunnerPodResources.CPULimitMilli++
	row.ComputeSizing.RunnerFloor.CPURequestMilli = 750
	row.ComputeSizing.RunnerFloor.MemoryRequestBytes = 5 << 30
	row.ComputeSizing.RunnerFloor.MemoryLimitBytes = 5 << 30
	got, err := row.projectRunner(createBounds{500, 500, 1024, 1024})
	if err != nil || got != (dsgaRunnerPodResources{750, 1001, 5 << 30, 5 << 30}) {
		t.Fatal("lost floor or rounded burst down", got, err)
	}
}

func TestDSGAComputeSizingAdmission(t *testing.T) {
	row := sizingRelease(t)
	for _, b := range []createBounds{
		{250, 500, 1024, 1024}, {500, 2250, 1024, 1024}, {500, 501, 1024, 1024},
		{1000, 500, 1024, 1024}, {500, 500, 2048, 2048}, {500, 500, 1024, 3072},
		{500, 500, 1024, 5120}, {500, 500, 1024, 1025}, {500, 500, 4096, 1024},
	} {
		if _, err := row.creationForBounds(b); err != errDSGAProjectBounds {
			t.Fatalf("bad input %+v accepted or misclassified: %v", b, err)
		}
	}
	row.ComputeSizing.RunnerFloor.MemoryLimitBytes++
	if row.validateComputeSizing() == nil {
		t.Fatal("accepted inconsistent floor")
	}
	row = sizingRelease(t)
	row.Creation.VM.supply().QualifiedBirthVersion = 0
	if row.validateComputeSizing() == nil {
		t.Fatal("unqualified release accepted")
	}
	row = sizingRelease(t)
	row.Creation.VM.ResourceLimits.HugePools[0].Pages = 1
	if row.validateComputeSizing() == nil {
		t.Fatal("ordinary sizing must not reserve a huge page pool")
	}
	row = sizingRelease(t)
	row.Creation.VM.ProtocolVersion = 6
	if row.validateComputeSizing() == nil {
		t.Fatal("elastic CPU advertised on a fixed CPU contract")
	}
}

func TestDSGAComputeSizingDefaults(t *testing.T) {
	row := sizingRelease(t)
	b := row.initialBounds()
	if b == row.Bounds || b != row.ComputeSizing.Defaults {
		t.Fatal("envelope used as a default")
	}
	c, err := row.creationForBounds(b)
	if err != nil || c.VM.RunnerPodResources.CPURequestMilli != 1000 {
		t.Fatal("default reservation", err)
	}
	row.ComputeSizing.Defaults.MaxMem = 2048
	if row.validateComputeSizing() == nil {
		t.Fatal("default fell in an unqualified gap")
	}
	row.ComputeSizing = nil
	if row.initialBounds() != row.Bounds || row.minSelectableMaxCPU() != 1000 {
		t.Fatal("legacy policy was rewritten")
	}
}

func TestDSGAComputeSizingIsolation(t *testing.T) {
	row := sizingRelease(t)
	selected, err := row.creationForBounds(row.initialBounds())
	if err != nil {
		t.Fatal(err)
	}
	frozen := *selected.VM.RunnerPodResources
	before := *row.Creation.VM.RunnerPodResources
	selected.VM.supply().Targets[0].NormalMemoryMaxBytes = 0
	row.Creation.VM.RunnerPodResources.CPURequestMilli--
	row.ComputeSizing.Defaults = row.Bounds
	if selected.VM.RunnerPodResources == row.Creation.VM.RunnerPodResources ||
		*selected.VM.RunnerPodResources != frozen || frozen == before ||
		row.Creation.VM.supply().Targets[0].NormalMemoryMaxBytes == 0 {
		t.Fatal("one request mutated the release or another reservation")
	}
}
