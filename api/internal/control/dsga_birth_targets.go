package control

import (
	"encoding/json"
	"slices"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

// Both the guest and the policy engine must start in the same exact state.
// The caller validates the original release before it projects a private copy.
func (p dsgaCreationPlan) checkBirthTarget() error {
	s := p.VM.supply()
	limits := p.VM.ResourceLimits
	if s == nil || limits == nil || len(s.Targets) == 0 {
		return errDSGACreationPlan
	}
	if fixed := p.VM.CompactBoot; fixed != nil {
		if len(s.Targets) != 1 || s.hasAutomaticPolicy() || s.Targets[0].VMMemoryBytes != fixed.MemoryBytes ||
			s.Targets[0].NormalMemoryMaxBytes != limits.MemoryMaxBytes {
			return errDSGACreationPlan
		}
		return nil
	}
	if s.CacheAllocation != nil {
		if s.validate() != nil || s.Targets[0].NormalMemoryMaxBytes != limits.MemoryMaxBytes {
			return errDSGACreationPlan
		}
		return s.CacheAllocation.validateBoot(p.Budget)
	}
	if len(s.Automatic.Targets) == 0 {
		return errDSGACreationPlan
	}
	first, automatic := s.Targets[0], s.Automatic.Targets[0]
	if automatic.VMMemoryBytes != first.VMMemoryBytes || uint64(automatic.Buffers)*8192 != p.Budget.BootstrapBufferBytes ||
		first.NormalMemoryMaxBytes != limits.MemoryMaxBytes ||
		(s.ProtocolVersion == 2 && !slices.Equal(first.HugePools, limits.HugePools)) {
		return errDSGACreationPlan
	}
	return nil
}

func (p *dsgaCreationPlan) selectBirthTargets(input createPayload) error {
	s := p.VM.supply()
	if input.MinMem <= 0 || input.MaxMem < input.MinMem || input.MaxMem > 1<<31-1 {
		return errDSGAProjectBounds
	}
	if s.validate() != nil || p.VM.validateResourceBudget(p.Budget) != nil ||
		p.VM.GenericGuest.validateNative(p.PostgresVersion, p.Budget) != nil {
		return errDSGACreationPlan
	}
	if p.VM.fixedMemoryProfile() {
		return p.validateSupply(input)
	}
	// Startup pool capacity can exceed the low target in older HugeTLB
	// releases. Use the explicitly declared complete pool for the chosen VM.
	firstSource, firstPolicy := s.Targets[0], s.Automatic.Targets[0]
	if firstPolicy.VMMemoryBytes != firstSource.VMMemoryBytes || uint64(firstPolicy.Buffers)*8192 != p.Budget.BootstrapBufferBytes ||
		firstSource.NormalMemoryMaxBytes != p.VM.ResourceLimits.MemoryMaxBytes {
		return errDSGACreationPlan
	}
	low, high := dsgapi.Uint64(input.MinMem)<<20, dsgapi.Uint64(input.MaxMem)<<20
	if !s.Automatic.Allows(policy.Target{VMMemoryBytes: low}) || !s.Automatic.Allows(policy.Target{VMMemoryBytes: high}) {
		return errDSGAProjectBounds
	}
	if s.HugePoolCeiling == nil && low == s.Targets[0].VMMemoryBytes && high == s.Targets[len(s.Targets)-1].VMMemoryBytes {
		if len(s.Targets) == 1 {
			// The complete single-memory policy already defines its startup state.
			// Preserve the other buffer targets for cache-only transitions.
			return p.validateSupply(input)
		}
		// The original complete release keeps its existing startup pool ceiling
		// and its published startup order across creation and resume.
		s.QualifiedBirthVersion = 0
		return nil
	}
	targets := slices.DeleteFunc(s.Targets, func(t qualificationissuer.QualifiedIntent) bool {
		return t.VMMemoryBytes < low || t.VMMemoryBytes > high
	})
	automatic := slices.DeleteFunc(s.Automatic.Targets, func(t policy.Target) bool {
		return t.VMMemoryBytes < low || t.VMMemoryBytes > high
	})
	if len(targets) == 0 || len(automatic) == 0 || targets[0].VMMemoryBytes != low || targets[len(targets)-1].VMMemoryBytes != high ||
		automatic[0].VMMemoryBytes != low || automatic[len(automatic)-1].VMMemoryBytes != high {
		return errDSGAProjectBounds
	}
	// Multiple buffer settings at the birth memory have no unique startup state.
	if len(automatic) > 1 && automatic[1].VMMemoryBytes == low {
		return errDSGAProjectBounds
	}
	first := targets[0]
	if s.ProtocolVersion == 2 {
		for _, target := range targets {
			if _, err := target.GuestHugeCreationTarget(s.hugeTargetLimits(*p.VM.ResourceLimits)); err != nil {
				return errDSGACreationPlan
			}
		}
	}
	s.Targets, s.Automatic.Targets = targets, automatic
	if s.HugePoolCeiling != nil {
		ceiling, err := selectedPoolCeiling(targets)
		if err != nil {
			return err
		}
		s.HugePoolCeiling = ceiling
	}
	s.Automatic.MinimumVMMemoryBytes, s.Automatic.MaximumVMMemoryBytes = low, high
	p.VM.ResourceLimits.MemoryMaxBytes = first.NormalMemoryMaxBytes
	if s.ProtocolVersion == 2 {
		p.VM.ResourceLimits.HugePools = slices.Clone(first.HugePools)
	}
	if size := uint64(automatic[0].Buffers) * 8192; size != p.Budget.BootstrapBufferBytes {
		if size < p.Budget.BootstrapBufferBytes || size > p.Budget.MaximumBufferBytes {
			return errDSGACreationPlan
		}
		if err := p.VM.GenericGuest.setStartupBuffers(automatic[0].Buffers); err != nil {
			return err
		}
		p.Budget.BootstrapBufferBytes = size
	}
	return nil
}

// Project only the selected targets. Multiple hstates can peak in different
// targets, so the ceiling cannot be copied from the largest memory size.
func selectedPoolCeiling(targets []qualificationissuer.QualifiedIntent) ([]resourceguard.HugePool, error) {
	if len(targets) == 0 || len(targets[0].HugePools) == 0 {
		return nil, errDSGACreationPlan
	}
	ceiling := slices.Clone(targets[0].HugePools)
	for _, target := range targets {
		if len(target.HugePools) != len(ceiling) {
			return nil, errDSGACreationPlan
		}
		for i, pool := range target.HugePools {
			if pool.PageSizeKB != ceiling[i].PageSizeKB || pool.PageSizeKB == 0 || (i > 0 && pool.PageSizeKB <= ceiling[i-1].PageSizeKB) {
				return nil, errDSGACreationPlan
			}
			ceiling[i].Pages = max(ceiling[i].Pages, pool.Pages)
		}
	}
	return ceiling, nil
}

func (s *dsgaSupplyProfile) hugeTargetLimits(limits resourceguard.Limits) resourceguard.Limits {
	if s.HugePoolCeiling != nil {
		limits.HugePools = s.HugePoolCeiling
	}
	return limits
}

func (g *dsgaGenericGuestProfile) setStartupBuffers(buffers uint32) error {
	var envelope map[string]json.RawMessage
	var entries []dsgaGuestPolicyTemplate
	if json.Unmarshal(g.PolicyTemplates, &envelope) != nil || json.Unmarshal(envelope["templates"], &entries) != nil {
		return errDSGACreationPlan
	}
	for i, entry := range entries {
		if entry.Asset != "dsga-native-birth.json" {
			continue
		}
		var birth map[string]json.RawMessage
		if json.Unmarshal(entry.Policy, &birth) != nil || birth["startup_buffers"] == nil {
			return errDSGACreationPlan
		}
		birth["startup_buffers"], _ = json.Marshal(buffers)
		entries[i].Policy, _ = json.Marshal(birth)
		envelope["templates"], _ = json.Marshal(entries)
		g.PolicyTemplates, _ = json.Marshal(envelope)
		return nil
	}
	return errDSGACreationPlan
}
