package control

// Choosing between fixed sizes never grants elasticity. A variable quota
// requires a separate, complete CPU grid for the same qualified boot image.
// Without compute_sizing the original geometry remains frozen.
func (row dsgaProjectPolicy) selectableCompact() bool {
	return row.Creation.VM.CompactBoot != nil && row.ComputeSizing != nil
}

func (row dsgaProjectPolicy) validateCatalogGeometry() error {
	c, b := row.Creation, row.Bounds
	if row.selectableCompact() {
		// The trusted template proves the ceiling. Do not use it as a
		// tenant request. Each new plan still checks the exact user value.
		b.MinCPU = b.MaxCPU
	}
	return c.VM.validateCompactGeometry(c.FlavorID, b.MinCPU, b.MaxCPU, b.MinMem, b.MaxMem)
}

func (row dsgaProjectPolicy) validateCompactSizing() error {
	c, b := row.Creation, row.Bounds
	v := c.VM
	if !row.selectableCompact() || !c.RetainedCatalog || v.validateCompactCatalogAdmission() != nil ||
		v.validateCompactProfile() != nil || row.validateCatalogGeometry() != nil ||
		b.MinCPU <= 0 || b.MinCPU > b.MaxCPU || b.MinMem != b.MaxMem ||
		!row.supportsBirthMemory(b.MinMem, b.MaxMem) || v.validatePodResourcesForBounds(b.MaxCPU, b.MaxMem) != nil {
		return errDSGACreationPlan
	}
	floor := row.ComputeSizing.RunnerFloor
	// A fractional CPU changes neither the kernel nor its proven memory,
	// process and host allowances. A different memory target needs its
	// own qualified image and supply, never an arithmetic approximation.
	if floor.CPURequestMilli != int64(b.MinCPU) || floor.CPULimitMilli != floor.CPURequestMilli ||
		floor.MemoryRequestBytes != v.RunnerPodResources.MemoryRequestBytes ||
		floor.MemoryLimitBytes != v.RunnerPodResources.MemoryLimitBytes {
		return errDSGACreationPlan
	}
	for _, choice := range []createBounds{
		{b.MinCPU, b.MinCPU, b.MinMem, b.MinMem},
		{b.MaxCPU, b.MaxCPU, b.MaxMem, b.MaxMem},
		row.initialBounds(),
	} {
		if _, err := row.bindCompactSize(choice); err != nil {
			return errDSGACreationPlan
		}
	}
	return nil
}

// Resolve after admission, before creating any reservation. Never mutate a
// shared runtime, its Pod template or another request's boot declaration.
func (row dsgaProjectPolicy) bindCompactSize(b createBounds) (dsgaCreationPolicy, error) {
	c := row.Creation
	if !row.selectableCompact() || !row.containsCompute(b) || b.MinMem != b.MaxMem ||
		b.MinCPU <= 0 || b.MaxCPU > 1<<31-1 || c.VM.RunnerPodResources == nil {
		return dsgaCreationPolicy{}, errDSGAProjectBounds
	}
	grid, err := row.selectedCPU(b)
	if err != nil || (b.MinCPU != b.MaxCPU && grid == nil) {
		return dsgaCreationPolicy{}, errDSGAProjectBounds
	}
	c.automaticCPU = grid
	c.VM = c.VM.clone()
	c.VM.CompactBoot.CPUMillicores = uint32(b.MinCPU)
	c.VM.RunnerPodResources.CPURequestMilli = int64(b.MaxCPU)
	c.VM.RunnerPodResources.CPULimitMilli = int64(b.MaxCPU)
	if c.VM.validateCompactProfile() != nil || c.VM.validateLaunchResources(b.MinCPU, b.MaxCPU, b.MaxMem) != nil ||
		c.VM.validateCompactGeometry(c.FlavorID, b.MinCPU, b.MaxCPU, b.MinMem, b.MaxMem) != nil {
		return dsgaCreationPolicy{}, errDSGACreationPlan
	}
	return c, nil
}
