package control

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

type birthReleaseFixture struct {
	PG             uint32
	Flavor         string
	MinMem, MaxMem int
	Slot           uint64
	Budget         dsgaBootstrapBudget
	Limits         resourceguard.Limits
	Runner         dsgaRunnerPodResources
	Templates      json.RawMessage
	Protocol       uint32
	Targets        []qualificationissuer.QualifiedIntent
	Automatic      policy.Config
}

func checkQualifiedBirth(t *testing.T, row birthReleaseFixture) {
	t.Helper()
	input, base := supplyFixture(t, row.PG)
	base.VM.ResourceLimits = &row.Limits
	base.VM.RunnerPodResources = &row.Runner
	g := base.VM.GenericGuest
	g.PolicyTemplates = row.Templates
	s := g.Supply
	s.QualifiedBirthVersion, s.ProtocolVersion, s.Targets, s.Automatic = 1, row.Protocol, row.Targets, row.Automatic
	release := dsgaCreationPolicy{PostgresVersion: row.PG, NativeBootstrapVersion: 3, Namespace: base.Namespace,
		Image: base.Image, MemorySlotBytes: row.Slot, Budget: row.Budget, VM: base.VM, Storage: base.Storage,
		FlavorID: row.Flavor, RetainedCatalog: true}
	before, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	configured := dsgaProjectPolicy{Creation: release, Bounds: createBounds{input.MinCPU, input.MaxCPU, row.MinMem, row.MaxMem}}
	options := configured.memoryBirthRanges()
	if options == nil || !reflect.DeepEqual(*options, []birthMemoryRange{{row.MinMem, row.MinMem}, {row.MinMem, row.MaxMem}, {row.MaxMem, row.MaxMem}}) {
		t.Fatalf("published ranges %v", options)
	}
	for _, target := range row.Targets {
		mem := int(target.VMMemoryBytes >> 20)
		input.MinMem, input.MaxMem = mem, mem
		var want policy.Target
		for _, a := range row.Automatic.Targets {
			if a.VMMemoryBytes == target.VMMemoryBytes {
				want = a
				break
			}
		}
		plan, err := newDSGACreationPlan(input, release, time.Now())
		if err != nil {
			t.Fatalf("fixed %d: %v", mem, err)
		}
		if err := plan.checkBirthTarget(); err != nil {
			t.Fatal(err)
		}
		sp := plan.VM.supply()
		if len(sp.Targets) != 1 || len(sp.Automatic.Targets) != 1 || sp.Automatic.Targets[0] != want || sp.Automatic.Validate() != nil ||
			!reflect.DeepEqual(sp.Targets[0], target) || plan.Budget.BootstrapBufferBytes != uint64(want.Buffers)*8192 ||
			plan.Budget.MaximumBufferBytes != row.Budget.MaximumBufferBytes {
			t.Fatal("fixed policy or native budget differs from release target")
		}
		plan.Credentials = base.Credentials
		vm, err := renderDSGAVM(input, plan)
		if err != nil {
			t.Fatal(err)
		}
		n := int32(uint64(target.VMMemoryBytes) / row.Slot)
		if v := vm.Spec.Guest.MemorySlots; v.Min != n || v.Max != n || v.Use != n {
			t.Fatal("VM does not enforce fixed memory")
		}
		if vm.Spec.PodResources.Requests.Memory().Value() != row.Runner.MemoryRequestBytes {
			t.Fatal("runner reserve changed")
		}
		vm.UID = "original-vm"
		vm.Status.Node = "node-a"
		cm, _, err := dsgaQualificationJob(vm, plan, "original-node", 1)
		if err != nil {
			t.Fatal("collector configuration", err)
		}
		var cfg qualificationissuer.CollectorConfig
		if err := json.Unmarshal([]byte(cm.Data["collector.json"]), &cfg); err != nil || !reflect.DeepEqual(cfg.Targets, sp.Targets) {
			t.Fatal("collector widened or changed exact qualification")
		}
		again, err := newDSGAResumePlan(input, plan, release, time.Now())
		if err != nil || again.ResumeMinMem != mem || again.ResumeMaxMem != mem {
			t.Fatal("resume", err)
		}
		child := input
		child.EndpointID = ""
		child.ParentBranchID = "parent"
		child.ParentTimelineID = "cccccccccccccccccccccccccccccccc"
		child.ParentLSN = "0/1"
		child.CatalogPolicy = catalogPreserveInheritedSQL
		if _, err := newDSGACreationPlan(child, release, time.Now()); err != nil {
			t.Fatal("branch", err)
		}
		input.EndpointType = "read_only"
		if _, err := newDSGACreationPlan(input, release, time.Now()); err != nil {
			t.Fatal("reader", err)
		}
		input.EndpointType = "read_write"
	}
	input.MinMem, input.MaxMem = row.MinMem, row.MaxMem
	if _, err := newDSGACreationPlan(input, release, time.Now()); err != nil {
		t.Fatal("original complete bounds", err)
	}
	input.MinMem, input.MaxMem = row.MinMem+1, row.MaxMem
	if _, err := newDSGACreationPlan(input, release, time.Now()); err == nil {
		t.Fatal("unlisted lower bound accepted")
	}
	input.MinMem, input.MaxMem = row.MinMem, row.MaxMem-1
	if _, err := newDSGACreationPlan(input, release, time.Now()); err == nil {
		t.Fatal("unlisted upper bound accepted")
	}
	if row.MinMem == 7168 {
		input.MinMem, input.MaxMem, input.MinCPU, input.MaxCPU = 1024, 1024, 500, 500
		if _, err := newDSGACreationPlan(input, release, time.Now()); err == nil {
			t.Fatal("unqualified 500m/1GiB accepted")
		}
	}
	after, _ := json.Marshal(release)
	if !bytes.Equal(before, after) {
		t.Fatal("input release mutated")
	}
	legacy := release
	legacy.VM = release.VM.clone()
	legacy.VM.supply().QualifiedBirthVersion = 0
	configured.Creation = legacy
	if ranges := configured.memoryBirthRanges(); ranges == nil || !reflect.DeepEqual(*ranges, []birthMemoryRange{{row.MinMem, row.MaxMem}}) {
		t.Fatal("legacy release advertised new birth geometry")
	}
}

func TestQualifiedBirthFreezesOnlySourceTargets(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		input, plan := supplyFixture(t, pg)
		s := plan.VM.supply()
		s.Targets[0].NormalMemoryMaxBytes = plan.VM.ResourceLimits.MemoryMaxBytes
		s.Targets[1].NormalMemoryMaxBytes = s.Targets[0].NormalMemoryMaxBytes + 64<<20
		s.Automatic.Targets[1].Buffers = s.Automatic.Targets[0].Buffers + 64
		checkQualifiedBirth(t, birthReleaseFixture{pg, "standard", input.MinMem, input.MaxMem, plan.MemorySlotBytes, plan.Budget,
			*plan.VM.ResourceLimits, *plan.VM.RunnerPodResources, plan.VM.GenericGuest.PolicyTemplates, s.ProtocolVersion, s.Targets, s.Automatic})
	}
}

// Release verification can supply the public numeric profiles of the actual
// PG17/18 package without importing site or workload identities into source.
func TestQualifiedBirthReleaseProfiles(t *testing.T) {
	path := os.Getenv("DSGA_TEST_BIRTH_PROFILES")
	if path == "" {
		t.Skip("release fixture is supplied by the package build")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []birthReleaseFixture
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != 4 {
		t.Fatal("expected both PG majors and both memory modes", err)
	}
	for _, row := range rows {
		t.Run(row.Flavor+"-PG"+strconv.Itoa(int(row.PG)), func(t *testing.T) { checkQualifiedBirth(t, row) })
	}
}

func TestQualifiedBirthPreservesExistingSourceBounds(t *testing.T) {
	input, p := supplyFixture(t, 17)
	s := p.VM.supply()
	s.QualifiedBirthVersion = 1
	s.Targets[0].NormalMemoryMaxBytes = p.VM.ResourceLimits.MemoryMaxBytes
	s.Automatic.MinimumVMMemoryBytes = dsgapi.Uint64(input.MaxMem) << 20
	s.Automatic.MaximumVMMemoryBytes = s.Automatic.MinimumVMMemoryBytes
	input.MaxMem = input.MinMem
	if p.selectBirthTargets(input) == nil {
		t.Fatal("existing policy bounds widened")
	}
}

func TestQualifiedBirthRangesRefreshOnReleaseChange(t *testing.T) {
	rows := dsgaFlavorCatalogFixture(t).Releases
	var cache birthRangeCache
	ranges := cache.forPolicies(rows)
	if len(ranges) != 4 || len(*ranges[0]) != 1 {
		t.Fatal("missing original bounds")
	}
	original := rows[0].Creation.VM.supply()
	original.QualifiedBirthVersion = 1
	original.Targets[0].NormalMemoryMaxBytes = rows[0].Creation.VM.ResourceLimits.MemoryMaxBytes
	original.Targets[1].NormalMemoryMaxBytes = original.Targets[0].NormalMemoryMaxBytes
	original.Automatic.Targets[1].Buffers = original.Automatic.Targets[0].Buffers + 64
	next := cache.forPolicies(rows)
	if len(*next[0]) != 3 || len(*ranges[0]) != 1 {
		t.Fatal("cached original choices changed or hid the release update")
	}
}

func TestQualifiedBirthNarrowRangeKeepsOnlyOriginalMembers(t *testing.T) {
	input, p := supplyFixture(t, 17)
	s := p.VM.supply()
	s.QualifiedBirthVersion = 1
	s.Targets[0].NormalMemoryMaxBytes = p.VM.ResourceLimits.MemoryMaxBytes
	low := s.Targets[0]
	mid := low
	mid.VMMemoryBytes = 2 << 30
	high := s.Targets[1]
	high.NormalMemoryMaxBytes = low.NormalMemoryMaxBytes + 64<<20
	s.Targets = []qualificationissuer.QualifiedIntent{low, mid, high}
	first := s.Automatic.Targets[0]
	s.Automatic.Targets = []policy.Target{first, {VMMemoryBytes: mid.VMMemoryBytes, Buffers: first.Buffers + 16}, {VMMemoryBytes: high.VMMemoryBytes, Buffers: first.Buffers + 32}}
	input.MinMem = 2048
	if err := p.selectBirthTargets(input); err != nil {
		t.Fatal(err)
	}
	if err := p.validate(input); err != nil {
		t.Fatal(err)
	}
	if len(s.Targets) != 2 || len(s.Automatic.Targets) != 2 || s.Targets[0].VMMemoryBytes != mid.VMMemoryBytes || s.Automatic.MaximumVMMemoryBytes != high.VMMemoryBytes {
		t.Fatal("wrong qualified subset")
	}
}

func TestQualifiedBirthCPUMaximumFloorMatchesRunner(t *testing.T) {
	_, p := supplyFixture(t, 17)
	row := dsgaProjectPolicy{Bounds: createBounds{500, 4000, 7168, 8192}, Creation: dsgaCreationPolicy{VM: p.VM}}
	r := row.Creation.VM.RunnerPodResources
	r.CPURequestMilli = 4000
	r.CPULimitMilli = 4000
	r.MemoryRequestBytes = 11 << 30
	r.MemoryLimitBytes = 11 << 30
	if row.minSelectableMaxCPU() != 1000 || row.Creation.VM.validatePodResourcesForBounds(750, 8192) == nil || row.Creation.VM.validatePodResourcesForBounds(1000, 8192) != nil {
		t.Fatal("v5 floor disagrees with the Runner")
	}
	r.CPULimitMilli = 4001
	if row.minSelectableMaxCPU() != 1250 {
		t.Fatal("fractional CPU limit rounded down")
	}
	r.CPULimitMilli = 4000
	row.Creation.VM.ProtocolVersion = 6
	row.Creation.VM.RuntimeContractVersion = 1
	if row.minSelectableMaxCPU() != 500 || row.Creation.VM.validatePodResourcesForBounds(500, 8192) != nil {
		t.Fatal("v6 does not use the v5 limit ratio")
	}
}

func TestQualifiedBirthHTTPPersistsFixedFeeBounds(t *testing.T) {
	f := newDSGAProjectFixture(t)
	catalog := dsgaFlavorCatalogFixture(t)
	for _, row := range catalog.Releases {
		s := row.Creation.VM.supply()
		s.QualifiedBirthVersion = 1
		s.Targets[0].NormalMemoryMaxBytes = row.Creation.VM.ResourceLimits.MemoryMaxBytes
		s.Targets[1].NormalMemoryMaxBytes = s.Targets[0].NormalMemoryMaxBytes + 64<<20
		s.Automatic.Targets[1].Buffers = s.Automatic.Targets[0].Buffers + 64
	}
	setDSGACatalog(t, catalog)
	row := catalog.Releases[0]
	bounds := row.Bounds
	bounds.MinCPU, bounds.MaxCPU = 1000, 1000
	bounds.MinMem = bounds.MaxMem
	f.body.RegionID = row.Region
	f.body.FlavorID = row.Creation.FlavorID
	f.body.Autoscaling = &bounds
	const key = "fixed-birth-public-request"
	if result := f.request("creation_admin", key, f.body); result.Code != 202 {
		t.Fatalf("create returned %d: %s", result.Code, result.Body)
	}
	op, _, _ := f.reservation(key)
	var persisted createBounds
	var raw []byte
	if err := f.s.db.QueryRow(f.ctx, `SELECT e.min_cpu_milli,e.max_cpu_milli,e.min_memory_mib,e.max_memory_mib,o.payload FROM operations o JOIN endpoints e ON e.id=o.payload->>'endpoint_id' AND e.project_id=o.project_id WHERE o.id=$1`, op).Scan(&persisted.MinCPU, &persisted.MaxCPU, &persisted.MinMem, &persisted.MaxMem, &raw); err != nil || persisted != bounds {
		t.Fatal("persisted endpoint bounds", persisted, err)
	}
	var accepted struct {
		createPayload
		Creation dsgaCreationPlan `json:"dsga_creation"`
	}
	if err := json.Unmarshal(raw, &accepted); err != nil || accepted.Creation.validate(accepted.createPayload) != nil || len(accepted.Creation.VM.supply().Targets) != 1 {
		t.Fatal("persisted operation target", err)
	}
	t.Setenv("NEON_DSGA_RUNTIME_CATALOG", "malformed-after-acceptance")
	if again := f.request("creation_admin", key, f.body); again.Code != 202 {
		t.Fatalf("original accepted fixed scope lost: %d", again.Code)
	}
}
