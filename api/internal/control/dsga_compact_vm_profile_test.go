package control

import (
	"encoding/json"
	"fmt"
	"testing"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/dsga/bootprotocol"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

func TestCompactTaskBoundCatalogBothPGVersions(t *testing.T) {
	for _, major := range []uint32{17, 18} {
		_, plan := compactVMFixture(t, major)
		ref, err := resourceguard.LookupPhysicalKernelBuild(resourceguard.CompactFixedV2PhysicalKernelProfileID)
		if err != nil {
			t.Fatal(err)
		}
		fixed := plan.VM.CompactBoot
		fixed.ProtocolVersion, fixed.KernelSHA256 = 2, ref.KernelArtifactSHA256
		fixed.PIDHardLimit, fixed.ConcurrentTaskLimit = 4096, 300
		plan.VM.ResourceLimits.PidsMaxTasks = 128
		if err := plan.VM.validateCompactProfile(); err != nil {
			t.Fatalf("PG%d qualified source: %v", major, err)
		}
		plan.VM.ResourceLimits.PidsMaxTasks = 301
		if plan.VM.validateCompactProfile() == nil {
			t.Fatal("PG entitlement exceeds physical task ceiling")
		}
		plan.VM.ResourceLimits.PidsMaxTasks = 128
		plan.VM.ProtocolVersion = 5
		if plan.VM.validateCompactProfile() == nil {
			t.Fatal("v2 boot with legacy CPU contract")
		}
		plan.VM.ProtocolVersion = 6
		fixed.KernelSHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		if plan.VM.validateCompactProfile() == nil {
			t.Fatal("unregistered kernel under v2 budget")
		}
	}
}

func compactVMFixture(t *testing.T, major uint32) (createPayload, dsgaCreationPlan) {
	t.Helper()
	p, plan := supplyFixture(t, major)
	p.MinCPU, p.MaxCPU, p.MinMem, p.MaxMem = 500, 500, 1024, 1024
	plan.FlavorID, plan.MemorySlotBytes = "compact", 16<<20
	plan.Budget.MinimumGuestMemoryBytes = 976 << 20
	plan.Budget.MaximumBufferBytes = 128 << 20
	plan.VM.GenericGuest.PolicyTemplates = genericGuestFixture(major, plan.Budget).PolicyTemplates
	plan.VM.GenericGuest.PostgresBirth = &dsgaPostgresBirth{ProtocolVersion: 1, MaxConnections: 16, MaxWorkerProcesses: 4}
	plan.VM.ResourceLimits.MemoryMaxBytes = 352 << 20
	plan.VM.ResourceLimits.OutsideUpperBytes = 600 << 20
	plan.VM.ResourceLimits.SystemMemoryMaxBytes = 16 << 20
	plan.VM.ResourceLimits.PidsMaxTasks = 256
	plan.VM.ResourceLimits.AddressSpaceMaxBytes = 768 << 20
	for i := range plan.VM.ResourceLimits.HugePools {
		plan.VM.ResourceLimits.HugePools[i].Pages = 0
	}
	kernel, err := resourceguard.LookupPhysicalKernelBuild(resourceguard.CompactFixedV1PhysicalKernelProfileID)
	if err != nil {
		t.Fatal(err)
	}
	plan.VM.CompactBoot = &bootprotocol.CompactBoot{ProtocolVersion: 1, CPUMillicores: 500, MemoryBytes: 1 << 30,
		KernelCoreKiB: 262144, KernelSHA256: kernel.KernelArtifactSHA256, PIDHardLimit: 301}
	plan.VM.RunnerPodResources = &dsgaRunnerPodResources{500, 500, 4 << 30, 4 << 30}
	plan.VM.ProtocolVersion, plan.VM.RuntimeContractVersion = 6, vmv1.RuntimeContractFixedCPU
	s := plan.VM.supply()
	s.QualifiedBirthVersion = 1
	s.Targets = []qualificationissuer.QualifiedIntent{{VMMemoryBytes: 1 << 30, NormalMemoryMaxBytes: plan.VM.ResourceLimits.MemoryMaxBytes}}
	s.Automatic = policy.Config{}
	return p, plan
}

func TestDSGACompactProjectionUsesOneOriginalGeometry(t *testing.T) {
	for _, major := range []uint32{17, 18} {
		t.Run(fmt.Sprint(major), func(t *testing.T) {
			p, plan := compactVMFixture(t, major)
			vm, err := renderDSGAVM(p, plan)
			if err != nil {
				t.Fatalf("projection: %v", err)
			}
			raw, err := renderDSGAResourceBootstrap(p, plan, "actual-vm-uid", dsgaRenderFixture())
			var resource resourceguard.SourceConfig
			if err != nil || json.Unmarshal(raw, &resource) != nil || resource.CompactBoot == nil || *resource.CompactBoot != *plan.VM.CompactBoot {
				t.Fatalf("fixed source was not projected: %v", err)
			}
			if vm.Spec.Guest.CPUs.Min != 500 || vm.Spec.Guest.CPUs.Max != 500 || vm.Spec.Guest.MemorySlots.Min != 64 || vm.Spec.Guest.MemorySlots.Max != 64 {
				t.Fatalf("rendered VM differs from the original fixed CPU/memory: %+v", vm.Spec.Guest)
			}
			entitlement, reserved, err := vm.Spec.DSGARuntimeCPUBudget()
			if err != nil || entitlement != 500 || reserved != 500 || vm.Spec.DSGABootstrap.RuntimeContractVersion != vmv1.RuntimeContractFixedCPU {
				t.Fatalf("real Runner rejects the projected Compact CPU contract: maximum %d, reserved %d, %v", entitlement, reserved, err)
			}
			old := plan
			old.VM.ProtocolVersion, old.VM.RuntimeContractVersion = 5, 0
			previous, err := renderDSGAVM(p, old)
			if err != nil || previous.Spec.DSGABootstrap.RuntimeContractVersion != 0 {
				t.Fatalf("frozen historical Compact plan could not be read with its original contract: %v", err)
			}
			if old.VM.validateCompactCatalogAdmission() == nil {
				t.Fatal("historical v5 Compact runtime reopened for new orders")
			}
			changed := plan.VM.clone()
			changed.CompactBoot.CPUMillicores = 750
			if plan.VM.CompactBoot.CPUMillicores != 500 {
				t.Fatal("fixed resource aliases mutable catalog input")
			}
			p.MaxCPU = 750
			if _, err := renderDSGAVM(p, plan); err == nil {
				t.Fatal("fixed resource accepted dynamic CPU bounds")
			}
		})
	}
}
