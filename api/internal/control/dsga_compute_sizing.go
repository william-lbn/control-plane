package control

// The current DSGA creation protocol expresses both Guest CPU bounds as
// multiples of this many millicores. It is neither a product minimum nor a
// Runner reservation. Legacy VM profiles have their own CPU/memory pair rules.
const dsgaCPUStepMilli = 250

func (row dsgaProjectPolicy) containsCPU(low, high int) bool {
	return row.Bounds.MinCPU <= low && low <= high && high <= row.Bounds.MaxCPU &&
		low%dsgaCPUStepMilli == 0 && high%dsgaCPUStepMilli == 0
}

// The release, not the tenant, owns the measured Runner floor. Bounds is the
// qualified envelope. Defaults only apply to omitted inputs on new resources.
// A frozen operation contains the selected Pod requests, never this policy.
type dsgaComputeSizing struct {
	Defaults    createBounds           `json:"default_bounds"`
	RunnerFloor dsgaRunnerPodResources `json:"runner_floor"`
}

func (row dsgaProjectPolicy) initialBounds() createBounds {
	if row.ComputeSizing != nil {
		return row.ComputeSizing.Defaults
	}
	return row.Bounds
}

func (row dsgaProjectPolicy) containsCompute(b createBounds) bool {
	slot := row.Creation.MemorySlotBytes
	return slot != 0 && row.containsCPU(b.MinCPU, b.MaxCPU) && b.MinMem >= row.Bounds.MinMem && b.MinMem <= b.MaxMem &&
		b.MaxMem <= row.Bounds.MaxMem && (uint64(b.MinMem)<<20)%slot == 0 && (uint64(b.MaxMem)<<20)%slot == 0
}

// Each new project and endpoint passes the same selected values to admission
// and to the immutable payload. Defaults apply only to an absent selection.
func (row dsgaProjectPolicy) requestedCompute(input *createBounds) (createBounds, dsgaCreationPolicy, error) {
	b := row.initialBounds()
	if input != nil {
		b = *input
	}
	c, err := row.reserveComputeSelection(b)
	if err != nil {
		return createBounds{}, dsgaCreationPolicy{}, err
	}
	return b, c, nil
}

// Only qualified ordinary-page v5 runtimes support proportional CPU burst.
// In particular, a compact or cache-only image cannot become elastic just
// because a catalog author supplied broader boundaries.
func (row dsgaProjectPolicy) validateComputeSizing() error {
	if row.ComputeSizing == nil {
		return nil
	}
	if row.selectableCompact() {
		return row.validateCompactSizing()
	}
	v := row.Creation.VM
	s := v.supply()
	b := row.Bounds
	if v.ProtocolVersion != 5 || !v.cacheAllocationZeroPools() || v.fixedMemoryProfile() || s == nil || s.ProtocolVersion != 1 ||
		s.QualifiedBirthVersion != 1 || !row.Creation.RetainedCatalog || b.MinCPU == b.MaxCPU || b.MinMem == b.MaxMem {
		return errDSGACreationPlan
	}
	// Check both envelope edges and the advertised default with the same
	// qualification, buffer and bootstrap validation used by public choices.
	low := createBounds{b.MinCPU, b.MinCPU, b.MinMem, b.MinMem}
	high := createBounds{b.MaxCPU, b.MaxCPU, b.MaxMem, b.MaxMem}
	for _, choice := range []createBounds{low, high, b, row.initialBounds()} {
		if !row.containsCompute(choice) || !row.supportsBirthMemory(choice.MinMem, choice.MaxMem) {
			return errDSGACreationPlan
		}
		if _, err := row.projectRunner(choice); err != nil {
			return errDSGACreationPlan
		}
	}
	return nil
}

// Reserve against both selected maxima, not the initial load. Preserve the
// full measured memory overhead and extra CPU request from the trusted
// ceiling. Never round a proportional burst down or exceed the release.
func (row dsgaProjectPolicy) projectRunner(b createBounds) (dsgaRunnerPodResources, error) {
	var empty dsgaRunnerPodResources
	top, pod := row.Bounds, row.Creation.VM.RunnerPodResources
	if row.ComputeSizing == nil || top.MinCPU <= 0 || top.MinMem <= 0 || top.MaxCPU > 1<<31-1 ||
		top.MaxMem > 1<<31-1 || !row.containsCompute(b) || pod.validateForBounds(top.MaxCPU, top.MaxMem) != nil {
		return empty, errDSGACreationPlan
	}
	floor := row.ComputeSizing.RunnerFloor
	if floor.validateForBounds(top.MinCPU, top.MinMem) != nil || floor.CPURequestMilli > pod.CPURequestMilli ||
		floor.CPULimitMilli > pod.CPULimitMilli || floor.MemoryRequestBytes > pod.MemoryRequestBytes {
		return empty, errDSGACreationPlan
	}
	// validateForBounds caps the ratio at four and both CPU inputs fit
	// signed 32 bits, so the rounded numerator fits uint64.
	burst := (uint64(pod.CPULimitMilli)*uint64(b.MaxCPU) + uint64(top.MaxCPU-1)) / uint64(top.MaxCPU)
	request := max(floor.CPURequestMilli, pod.CPURequestMilli-int64(top.MaxCPU-b.MaxCPU))
	memory := max(floor.MemoryRequestBytes, pod.MemoryRequestBytes-(int64(top.MaxMem-b.MaxMem)<<20))
	result := dsgaRunnerPodResources{
		CPURequestMilli:    request,
		CPULimitMilli:      max(request, floor.CPULimitMilli, int64(burst)),
		MemoryRequestBytes: memory,
		MemoryLimitBytes:   memory,
	}
	if result.validateForBounds(b.MaxCPU, b.MaxMem) != nil {
		return empty, errDSGACreationPlan
	}
	return result, nil
}

// The input is resolved after idempotency lookup and before any reservation.
// Never narrow the shared catalog in place or silently clamp a tenant input.
func (row dsgaProjectPolicy) creationForBounds(b createBounds) (dsgaCreationPolicy, error) {
	c := row.Creation
	if !row.containsCompute(b) {
		return dsgaCreationPolicy{}, errDSGAProjectBounds
	}
	if row.ComputeSizing == nil {
		return c, nil
	}
	if !row.supportsBirthMemory(b.MinMem, b.MaxMem) {
		return dsgaCreationPolicy{}, errDSGAProjectBounds
	}
	if row.selectableCompact() {
		if b.MinCPU != b.MaxCPU {
			return dsgaCreationPolicy{}, errDSGAProjectBounds
		}
		if err := row.validateCompactSizing(); err != nil {
			return dsgaCreationPolicy{}, err
		}
		return row.bindCompactSize(b)
	}
	resources, err := row.projectRunner(b)
	if err != nil {
		return dsgaCreationPolicy{}, err
	}
	c.VM = c.VM.clone()
	c.VM.RunnerPodResources = &resources
	return c, nil
}
