package control

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
)

func cacheSupplyFixture(t *testing.T, pg uint32) (createPayload, dsgaCreationPlan) {
	t.Helper()
	input, plan := supplyFixture(t, pg)
	input.MaxMem = input.MinMem
	s := plan.VM.supply()
	s.QualifiedBirthVersion, s.Automatic = 1, policy.Config{}
	s.Targets = s.Targets[:1:1]
	plan.VM.ResourceLimits.MemoryMaxBytes = s.Targets[0].NormalMemoryMaxBytes
	for i := range plan.VM.ResourceLimits.HugePools {
		plan.VM.ResourceLimits.HugePools[i].Pages = 0
	}
	s.CacheAllocation = &dsgaCacheAllocationProfile{
		ProtocolVersion: 1,
		Targets: []qualificationissuer.NormalAllocationIntent{
			{ID: "cold", VMMemoryBytes: s.Targets[0].VMMemoryBytes, Buffers: uint32(plan.Budget.BootstrapBufferBytes / 8192)},
			{ID: "warm", VMMemoryBytes: s.Targets[0].VMMemoryBytes, Buffers: uint32(plan.Budget.MaximumBufferBytes / 8192), LFCLimitBytes: 32 << 20},
		},
		Transitions: []qualificationissuer.NormalAllocationEdge{{From: "cold", To: "warm"}, {From: "warm", To: "cold"}},
	}
	enableCacheTemplatesFixture(t, plan.VM.GenericGuest, false)
	return input, plan
}

func TestDSGACacheFixedCatalogBirthAndTwoQualificationJobs(t *testing.T) {
	catalog := dsgaFlavorCatalogFixture(t)
	for _, pg := range []uint32{17, 18} {
		input, fixture := cacheSupplyFixture(t, pg)
		row := dsgaProjectPolicy{
			ProtocolVersion: 1, Region: "test",
			Bounds: createBounds{input.MinCPU, input.MaxCPU, input.MinMem, input.MaxMem},
			Creation: dsgaCreationPolicy{FlavorID: "fixed-cache", PostgresVersion: pg,
				NativeBootstrapVersion: fixture.NativeBootstrapVersion, Namespace: fixture.Namespace,
				Image: fixture.Image, MemorySlotBytes: fixture.MemorySlotBytes, Budget: fixture.Budget,
				VM: fixture.VM, Storage: fixture.Storage, RetainedCatalog: true},
		}
		if _, err := validateDSGAProjectPolicy("neon", row); err != nil {
			t.Fatalf("PG%d fixed profile is invalid: %v", pg, err)
		}
		catalog.Releases = append(catalog.Releases, row)
	}
	setDSGACatalog(t, catalog)
	s := &server{kube: newCredentialProducerAPI(t, "success").kube}
	defaults, flavors := s.runtimeChoices()
	if len(defaults) != 2 || len(flavors) != 6 {
		t.Fatalf("fixed profiles changed the original set: %d defaults %d flavors", len(defaults), len(flavors))
	}
	for _, p := range flavors {
		if p.FlavorID != "fixed-cache" {
			if p.MemoryScaling != "vm_and_postgres" {
				t.Fatalf("legacy flavor changed: %+v", p)
			}
			continue
		}
		t.Run(fmt.Sprint(p.PostgresVersion), func(t *testing.T) {
			if p.MemoryScaling != "fixed" || p.MemoryBirthRanges == nil ||
				!reflect.DeepEqual(*p.MemoryBirthRanges, []birthMemoryRange{{p.Bounds.MinMem, p.Bounds.MinMem}}) {
				t.Fatalf("cache flavor projects wrong geometry: %+v", p)
			}
			row, err := selectDSGAFlavorPolicy("neon", p.PostgresVersion, "test", "fixed-cache")
			if err != nil {
				t.Fatal(err)
			}
			input, fixture := cacheSupplyFixture(t, p.PostgresVersion)
			plan, err := newDSGACreationPlan(input, row.Creation, time.Unix(100000, 0))
			if err != nil {
				t.Fatal(err)
			}
			plan.Credentials = fixture.Credentials
			vm, err := renderDSGAVM(input, plan)
			if err != nil {
				t.Fatal(err)
			}
			if vm.Spec.Guest.MemorySlots.Min != vm.Spec.Guest.MemorySlots.Max {
				t.Fatal("fixed VM has elastic guest slots")
			}
			vm.UID, vm.Status.Node = "original-vm", "worker-119"
			instance := dsgapi.Instance{VMUID: string(vm.UID), ComputeInstanceID: plan.ComputeInstanceID, PGBootID: 17}
			base := budget.QualificationSource{Claim: budget.ObjectRef{Name: "base", UID: "original-base-uid"}, SHA256: strings.Repeat("a", 64)}
			baseCM, baseJob, err := dsgaQualificationJob(vm, plan, "original-node", instance.PGBootID)
			if err != nil {
				t.Fatal(err)
			}
			allocationCM, allocationJob, err := dsgaCacheQualificationJob(vm, plan, "original-node", instance, base)
			if err != nil {
				t.Fatal(err)
			}
			var old, allocation qualificationissuer.CollectorConfig
			if json.Unmarshal([]byte(baseCM.Data["collector.json"]), &old) != nil ||
				json.Unmarshal([]byte(allocationCM.Data["collector.json"]), &allocation) != nil ||
				old.ProtocolVersion != 1 || allocation.ProtocolVersion != 2 ||
				allocation.CacheAllocationBase == nil || *allocation.CacheAllocationBase != base ||
				old.CacheAllocationBase != nil || old.Binding != allocation.Binding ||
				allocation.Targets[0].NormalMemoryMaxBytes != 0 || old.Targets[0].NormalMemoryMaxBytes == 0 ||
				!reflect.DeepEqual(allocation.CacheTargets, plan.VM.cacheAllocationProfile().Targets) ||
				baseJob.Name == allocationJob.Name || baseJob.Spec.Template.Spec.ServiceAccountName != allocationJob.Spec.Template.Spec.ServiceAccountName {
				t.Fatal("two separate original qualification variants were not preserved")
			}
			input.MaxMem++
			if _, err := newDSGACreationPlan(input, row.Creation, time.Unix(100000, 0)); err == nil {
				t.Fatal("fixed profile admitted elastic geometry")
			}
			copy := plan.VM.clone()
			copy.cacheAllocationProfile().Targets[0].ID = "unrelated"
			if plan.VM.cacheAllocationProfile().Targets[0].ID != "cold" {
				t.Fatal("private profile selection modified its frozen target")
			}
		})
	}
}

func TestDSGACacheProfileRejectsUnpaidOrUnusableIntents(t *testing.T) {
	for name, mutate := range map[string]func(*dsgaSupplyProfile){
		"nonzero_initial_lfc": func(s *dsgaSupplyProfile) { s.CacheAllocation.Targets[0].LFCLimitBytes = 1 << 20 },
		"same_buffers": func(s *dsgaSupplyProfile) {
			s.CacheAllocation.Targets[1].Buffers = s.CacheAllocation.Targets[0].Buffers
		},
		"elastic_target": func(s *dsgaSupplyProfile) { s.CacheAllocation.Targets[1].VMMemoryBytes += 1 << 20 },
		"no_return":      func(s *dsgaSupplyProfile) { s.CacheAllocation.Transitions = s.CacheAllocation.Transitions[:1] },
		"old_automatic":  func(s *dsgaSupplyProfile) { s.Automatic.SampleIntervalSeconds = 1 },
		"huge_source":    func(s *dsgaSupplyProfile) { s.ProtocolVersion = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			_, plan := cacheSupplyFixture(t, 17)
			s := plan.VM.supply()
			if err := s.validate(); err != nil {
				t.Fatal(err)
			}
			mutate(s)
			if s.validate() == nil {
				t.Fatal("accepted unsupported qualification")
			}
		})
	}
}
