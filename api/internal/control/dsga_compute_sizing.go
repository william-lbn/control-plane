package control

import vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"

// The current DSGA creation protocol expresses both Guest CPU bounds as
// multiples of this many millicores. It is neither a product minimum nor a
// Runner reservation. Legacy VM profiles have their own CPU/memory pair rules.
const dsgaCPUStepMilli = 250

func (row dsgaProjectPolicy) containsCPU(low, high int) bool {
	step := row.cpuStep()
	return step > 0 && row.Bounds.MinCPU <= low && low <= high && high <= row.Bounds.MaxCPU &&
		low%step == 0 && high%step == 0
}

// The release, not the tenant, owns the measured Runner floor. Bounds is the
// qualified envelope. Defaults only apply to omitted inputs on new resources.
// A frozen operation contains the selected Pod requests, never this policy.
type dsgaComputeSizing struct {
	AutomaticCPU *dsgaCPUGrid           `json:"automatic_cpu,omitempty"`
	Defaults     createBounds           `json:"default_bounds"`
	RunnerFloor  dsgaRunnerPodResources `json:"runner_floor"`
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
	if row.ComputeSizing.AutomaticCPU != nil && !row.cpuAutomationReady() {
		return errDSGACreationPlan
	}
	if row.selectableCompact() {
		return row.validateCompactSizing()
	}
	v := row.Creation.VM
	s := v.supply()
	b := row.Bounds
	// The VM6 commitment covers the entire Pod, not a burst allowance.
	// Its Guest may have a single qualified CPU size and elastic memory.
	// Keep the historical VM5 validation and projection independent.
	if v.ProtocolVersion == 6 {
		if !row.ordinaryCommittedCPU() || row.initialBounds().MinCPU != row.initialBounds().MaxCPU {
			return errDSGACreationPlan
		}
	} else if v.ProtocolVersion != 5 || v.RuntimeContractVersion != 0 || b.MinCPU == b.MaxCPU {
		return errDSGACreationPlan
	}
	if !v.cacheAllocationZeroPools() || v.fixedMemoryProfile() || s == nil || s.ProtocolVersion != 1 ||
		s.QualifiedBirthVersion != 1 || !row.Creation.RetainedCatalog || b.MinMem == b.MaxMem {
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

// New ordinary-page catalogs must already carry the runtime contract and
// guaranteed CPU on both edges. Never upgrade a historical plan in place.
func (row dsgaProjectPolicy) ordinaryCommittedCPU() bool {
	v := row.Creation.VM
	if v.ProtocolVersion != 6 || v.RuntimeContractVersion != vmv1.RuntimeContractFixedCPU ||
		v.CompactBoot != nil || v.PrivatePrewarm != nil || v.RunnerEnvelope != nil ||
		v.RunnerPodResources == nil || row.ComputeSizing == nil || !row.DefaultFlavor ||
		row.Creation.FlavorID != "standard" || !row.Creation.RetainedCatalog || v.GenericGuest == nil ||
		v.GenericGuest.usesRuntime4() || v.supply() == nil || v.supply().CacheAllocation != nil ||
		v.supply().HugePoolCeiling != nil || v.ResourceLimits == nil || !v.cacheAllocationZeroPools() ||
		v.ResourceLimits.SystemMemoryMaxBytes == 0 ||
		v.ResourceLimits.OutsideUpperBytes <= v.ResourceLimits.SystemMemoryMaxBytes {
		return false
	}
	// The issuer also accounts for kernel and transition memory. The
	// outside allowance cannot be exhausted by the system cgroup alone.
	// This check is necessary but cannot replace the live MemTotal floor.
	floor, top := row.ComputeSizing.RunnerFloor, v.RunnerPodResources
	return floor.validateForBounds(row.Bounds.MinCPU, row.Bounds.MinMem) == nil &&
		top.validateForBounds(row.Bounds.MaxCPU, row.Bounds.MaxMem) == nil &&
		floor.CPURequestMilli == floor.CPULimitMilli && top.CPURequestMilli == top.CPULimitMilli &&
		top.CPULimitMilli <= vmv1.RuntimeMaximumMillicores
}

// 仅在发行明确覆盖该档位与内存组合时展示可变 CPU。缺失授权时保持原值。
func (row dsgaProjectPolicy) singleCPUAtBirth() bool {
	return row.ComputeSizing != nil && (row.Creation.VM.CompactBoot != nil || row.Creation.VM.ProtocolVersion == 6) && !row.cpuAutomationReady()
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
	request := max(floor.CPURequestMilli, pod.CPURequestMilli-int64(top.MaxCPU-b.MaxCPU))
	limit := request
	if row.Creation.VM.ProtocolVersion == 5 {
		// Only the historical burst contract uses a proportional limit.
		// Both inputs fit signed 32 bits and the ratio is at most four.
		burst := (uint64(pod.CPULimitMilli)*uint64(b.MaxCPU) + uint64(top.MaxCPU-1)) / uint64(top.MaxCPU)
		limit = max(request, floor.CPULimitMilli, int64(burst))
	} else if row.Creation.VM.ProtocolVersion != 6 {
		return empty, errDSGACreationPlan
	}
	memory := max(floor.MemoryRequestBytes, pod.MemoryRequestBytes-(int64(top.MaxMem-b.MaxMem)<<20))
	result := dsgaRunnerPodResources{
		CPURequestMilli:    request,
		CPULimitMilli:      limit,
		MemoryRequestBytes: memory,
		MemoryLimitBytes:   memory,
	}
	if row.Creation.VM.ProtocolVersion == 6 {
		if !row.ordinaryCommittedCPU() || result.CPULimitMilli != request {
			return empty, errDSGACreationPlan
		}
		// Validate the exact frozen reservation with the same production
		// validator used again at VM rendering. Never change the catalog.
		vm := row.Creation.VM
		vm.RunnerPodResources = &result
		if vm.validatePodResourcesForBounds(b.MaxCPU, b.MaxMem) != nil {
			return empty, errDSGACreationPlan
		}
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
	if !row.containsCompute(b) || (row.singleCPUAtBirth() && b.MinCPU != b.MaxCPU) {
		return dsgaCreationPolicy{}, errDSGAProjectBounds
	}
	if row.ComputeSizing == nil {
		return c, nil
	}
	if !row.supportsBirthMemory(b.MinMem, b.MaxMem) {
		return dsgaCreationPolicy{}, errDSGAProjectBounds
	}
	if row.selectableCompact() {
		if err := row.validateCompactSizing(); err != nil {
			return dsgaCreationPolicy{}, err
		}
		return row.bindCompactSize(b)
	}
	grid, err := row.selectedCPU(b)
	if err != nil {
		return dsgaCreationPolicy{}, err
	}
	c.automaticCPU = grid
	resources, err := row.projectRunner(b)
	if err != nil {
		return dsgaCreationPolicy{}, err
	}
	c.VM = c.VM.clone()
	c.VM.RunnerPodResources = &resources
	return c, nil
}
