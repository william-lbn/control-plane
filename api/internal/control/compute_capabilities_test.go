package control

import "testing"

func TestCatalogFeaturesSeparateBranchAndComputeAvailability(t *testing.T) {
	ready := postgresRuntimeOption{CreateEnabled: true, MemoryScaling: "vm", VMSizeOptions: vmSizeOptions()}
	for _, driver := range []bool{false, true} {
		for _, named := range [][]postgresRuntimeOption{nil, {{MemoryScaling: "fixed", CreateEnabled: false}}, {{MemoryScaling: "fixed", CreateEnabled: true, MemoryBirthRanges: &[]birthMemoryRange{}}}} {
			var runtimes []postgresRuntimeOption
			if named != nil {
				runtimes = []postgresRuntimeOption{ready}
			}
			got := catalogFeatures(driver, runtimes, named)
			if got.branch.Enabled != driver || got.creation.Enabled || got.idle.Enabled || got.scaling.Enabled {
				t.Fatal("branch and compute gates were conflated", got)
			}
		}
	}
	if catalogFeatures(false, []postgresRuntimeOption{ready}, nil).creation.Enabled {
		t.Fatal("disabled driver ignored")
	}
}
func TestCatalogFeaturesUseRealPublishedPairs(t *testing.T) {
	option := postgresRuntimeOption{CreateEnabled: true, MemoryScaling: "vm_and_postgres", FixedCPUOnly: true, MemoryBirthRanges: &[]birthMemoryRange{{1024, 1024}, {4096, 4096}}}
	features := catalogFeatures(true, nil, []postgresRuntimeOption{option})
	if !features.creation.Enabled || features.scaling.Enabled || features.idle.Enabled {
		t.Fatal("two fixed choices are not an elastic interval")
	}
	option.LifecycleCapability = idleCapability("available", true)
	*option.MemoryBirthRanges = append(*option.MemoryBirthRanges, birthMemoryRange{1024, 4096})
	features = catalogFeatures(true, nil, []postgresRuntimeOption{option})
	if !features.creation.Enabled || !features.scaling.Enabled || !features.idle.Enabled {
		t.Fatal("independent memory or idle control lost")
	}
	option.CreateEnabled = false
	features = catalogFeatures(true, nil, []postgresRuntimeOption{option})
	if features.creation.Enabled || features.scaling.Enabled || features.idle.Enabled {
		t.Fatal("disabled entry advertised")
	}
}
