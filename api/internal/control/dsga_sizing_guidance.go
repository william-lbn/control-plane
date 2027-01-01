package control

// Keep all machine-readable correction data on the same catalog snapshot as
// admission. Never include a VM profile, host identity or tenant input here.
type dsgaSizingHint struct {
	cpuStep             int
	Reason              string              `json:"reason"`
	Bounds              createBounds        `json:"bounds"`
	CPUStepMilli        int                 `json:"cpu_step_milli,omitempty"`
	MemorySlotMiB       uint64              `json:"memory_slot_mib"`
	MinSelectableMaxCPU int                 `json:"min_selectable_max_cpu_milli"`
	MemoryBirthRanges   *[]birthMemoryRange `json:"memory_birth_ranges,omitempty"`
}

func (h *dsgaSizingHint) Unwrap() error { return errDSGAProjectBounds }
func (h *dsgaSizingHint) Error() string { return errDSGAProjectBounds.Error() }

type dsgaSizingResponse struct {
	apiError
	Sizing *dsgaSizingHint `json:"sizing"`
}

func (h *dsgaSizingHint) response(id string) dsgaSizingResponse {
	message := "Choose a published memory pair for this PostgreSQL version and region."
	switch h.Reason {
	case "cpu_bounds":
		message = "Choose ordered CPU bounds in the published range, including the minimum selectable CPU ceiling."
	case "memory_bounds":
		message = "Choose ordered memory bounds aligned to this runtime's memory slots."
	}
	return dsgaSizingResponse{apiError{"invalid_dsga_bounds", message, id, false}, h}
}

// Resolve only after the original idempotency and tenant checks. Check later
// credential, storage, authorization and quota failures on their own paths.
func (row dsgaProjectPolicy) reserveComputeSelection(b createBounds) (dsgaCreationPolicy, error) {
	c, err := row.creationForBounds(b)
	if err != nil && err != errDSGAProjectBounds {
		return dsgaCreationPolicy{}, err
	}
	h := dsgaSizingHint{cpuStep: row.cpuStep(), Bounds: row.Bounds, MemorySlotMiB: row.Creation.MemorySlotBytes >> 20,
		MinSelectableMaxCPU: row.minSelectableMaxCPU()}
	switch {
	case !row.containsCPU(b.MinCPU, b.MaxCPU) || b.MaxCPU < h.MinSelectableMaxCPU ||
		(row.singleCPUAtBirth() && b.MinCPU != b.MaxCPU):
		h.Reason = "cpu_bounds"
	case !row.containsCompute(b):
		h.Reason = "memory_bounds"
	case err == errDSGAProjectBounds:
		h.Reason = "memory_pair"
	case row.ComputeSizing == nil && c.VM.supply() != nil && !row.supportsBirthMemory(b.MinMem, b.MaxMem):
		// An older catalog may advertise only the full pair. Slot alignment
		// alone does not confer qualification.
		h.Reason = "memory_pair"
	default:
		return c, nil
	}
	if h.Reason == "memory_pair" {
		h.MemoryBirthRanges = row.memoryBirthRanges()
	}
	return dsgaCreationPolicy{}, &h
}
