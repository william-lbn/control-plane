package control

type publicComputeFeature struct {
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason"`
}

type publicComputeFeatures struct {
	creation, branch, scaling, idle publicComputeFeature
}

// These are entry points offered to new requests. Neither the catalog nor a
// successful read is a live capacity check, a startup receipt or an SLO.
func catalogFeatures(driver bool, runtimes, flavors []postgresRuntimeOption) publicComputeFeatures {
	features := publicComputeFeatures{
		creation: publicComputeFeature{false, "compute_catalog_unavailable"},
		branch:   publicComputeFeature{driver, "branch_creation_available"},
		scaling:  publicComputeFeature{false, "no_elastic_memory_range"},
		idle:     publicComputeFeature{false, "no_suspend_policy"},
	}
	if !driver {
		closed := publicComputeFeature{false, "creation_driver_disabled"}
		return publicComputeFeatures{closed, closed, closed, closed}
	}
	// A separate branch has no implicit VM. Lack of compute supply must
	// not hide the branch-only path. Authorization remains project-specific.
	options := flavors
	if len(options) == 0 {
		options = runtimes
	}
	for _, row := range options {
		if !row.CreateEnabled || !row.hasBirthSelection() {
			continue
		}
		features.creation = publicComputeFeature{true, "compute_catalog_available"}
		if row.LifecycleCapability.Enabled && row.LifecycleCapability.Reason == "available" {
			features.idle = publicComputeFeature{true, "idle_policy_available"}
		}
		switch row.MemoryScaling {
		case "vm":
			for _, b := range row.VMSizeOptions {
				if b.MinMem < b.MaxMem && b.valid() {
					features.scaling = publicComputeFeature{true, "vm_memory_range_available"}
					break
				}
			}
		case "vm_and_postgres":
			if row.MemoryBirthRanges == nil {
				continue
			}
			for _, pair := range *row.MemoryBirthRanges {
				if pair.MinMiB < pair.MaxMiB {
					features.scaling = publicComputeFeature{true, "postgres_memory_range_available"}
					break
				}
			}
		}
	}
	return features
}

func (r postgresRuntimeOption) hasBirthSelection() bool {
	switch r.MemoryScaling {
	case "vm":
		return len(r.VMSizeOptions) > 0
	case "fixed", "vm_and_postgres":
		return r.MemoryBirthRanges == nil || len(*r.MemoryBirthRanges) > 0
	}
	return false
}
