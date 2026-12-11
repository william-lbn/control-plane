package control

import (
	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

// New catalog selections require the same explicit CPU commitment the
// original Runner enforces. Keep v5 readable for frozen operation ownership,
// diagnostics and retirement without rewriting its originally selected VM.
func (v dsgaVMProfile) validateCompactCatalogAdmission() error {
	if v.CompactBoot != nil && (v.ProtocolVersion != 6 || v.RuntimeContractVersion != vmv1.RuntimeContractFixedCPU) {
		return errDSGACreationPlan
	}
	return nil
}

func (v dsgaVMProfile) validateCompactProfile() error {
	fixed := v.CompactBoot
	if fixed == nil {
		return nil
	}
	supply := v.supply()
	kernel := resourceguard.CompactKernelForPolicy(fixed)
	tasks := fixed.PIDHardLimit
	if fixed.ProtocolVersion == 2 {
		if v.ProtocolVersion != 6 || v.RuntimeContractVersion != vmv1.RuntimeContractFixedCPU {
			return errDSGACreationPlan
		}
		tasks = fixed.ConcurrentTaskLimit
	}
	if fixed.Validate() != nil || kernel.KernelArtifactSHA256 == "" ||
		(v.ProtocolVersion != 5 && v.ProtocolVersion != 6) || v.Architecture != "amd64" || supply == nil || supply.ProtocolVersion != 1 || supply.QualifiedBirthVersion != 1 ||
		v.GenericGuest.PostgresBirth == nil || !v.GenericGuest.PostgresBirth.valid() ||
		len(supply.Targets) != 1 || supply.Targets[0].VMMemoryBytes != fixed.MemoryBytes || v.ResourceLimits == nil ||
		supply.Targets[0].NormalMemoryMaxBytes != v.ResourceLimits.MemoryMaxBytes ||
		v.ResourceLimits.PidsMaxTasks == 0 || uint64(v.ResourceLimits.PidsMaxTasks) > uint64(tasks) ||
		v.ResourceLimits.SystemMemoryMaxBytes == 0 || v.ResourceLimits.AddressSpaceMaxBytes == 0 {
		return errDSGACreationPlan
	}
	for _, pool := range v.ResourceLimits.HugePools {
		if pool.Pages != 0 {
			return errDSGACreationPlan
		}
	}
	return nil
}

func (v dsgaVMProfile) validateCompactGeometry(flavor string, minCPU, maxCPU, minMem, maxMem int) error {
	fixed := v.CompactBoot
	if fixed == nil {
		return nil
	}
	if flavor == "" || minCPU <= 0 || minMem <= 0 || minCPU != maxCPU || minMem != maxMem ||
		uint64(minCPU) != uint64(fixed.CPUMillicores) || uint64(minMem)<<20 != uint64(fixed.MemoryBytes) ||
		v.RunnerPodResources == nil || v.RunnerPodResources.CPURequestMilli != int64(minCPU) ||
		v.RunnerPodResources.CPULimitMilli != int64(minCPU) {
		return errDSGACreationPlan
	}
	return nil
}
