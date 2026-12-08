package control

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
)

func enableCacheTemplatesFixture(t *testing.T, guest *dsgaGenericGuestProfile, legacy bool) {
	t.Helper()
	var template struct {
		ProtocolVersion int                       `json:"protocol_version"`
		Scope           string                    `json:"scope"`
		Templates       []dsgaGuestPolicyTemplate `json:"templates"`
	}
	if err := json.Unmarshal(guest.PolicyTemplates, &template); err != nil {
		t.Fatal(err)
	}
	for i := range template.Templates {
		asset := &template.Templates[i]
		var value map[string]any
		if err := json.Unmarshal(asset.Policy, &value); err != nil {
			t.Fatal(err)
		}
		switch asset.Asset {
		case "dsga-normal-split.json":
			value["protocol_version"] = 5
			if legacy {
				value["protocol_version"] = 4
			}
			value["physical_profile_id"] = resourceguard.NormalSplitMetadataV1PhysicalKernelProfileID
			value["private_memory_max_bytes"] = "67108864"
			value["private_base_floor_bytes"] = "67108864"
		case "dsga-native-birth.json":
			value["protocol_version"] = 2
			value["scope"] = "neon-native-birth-policy-v2"
			value["array_helper_protocol_version"] = 1
			value["cache_allocation_protocol_version"] = 3
			value["prewarm_envelope"] = resourceguard.PrewarmEnvelope{ProtocolVersion: 1}
		}
		asset.Policy, _ = json.Marshal(value)
	}
	guest.PolicyTemplates, _ = json.Marshal(template)
}

func TestDSGACacheStrategyRejectsLegacyPhysicalTemplates(t *testing.T) {
	_, v := cacheSupplyFixture(t, 17)
	if err := v.VM.validate(); err != nil {
		t.Fatal(err)
	}
	enableCacheTemplatesFixture(t, v.VM.GenericGuest, true)
	if err := v.VM.validate(); err == nil {
		t.Fatal("fixed cache accepted an older Guest physical contract")
	}
}

func TestDSGACacheStrategyBindsOriginalBranch(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		input, fixture := cacheSupplyFixture(t, pg)
		profile := fixture.VM.cacheAllocationProfile()
		profile.Strategy = &dsgaCacheStrategy{SampleIntervalSeconds: 5, MaximumSampleGapSeconds: 60,
			GrowWindowSeconds: 10, ShrinkWindowSeconds: 30, CooldownSeconds: 10,
			UseLimitPermille: 800, NormalGuardPermille: 900, RequestDeadlineSeconds: 120}
		policy := dsgaCreationPolicy{FlavorID: "fixed-cache", PostgresVersion: pg,
			NativeBootstrapVersion: fixture.NativeBootstrapVersion, Namespace: fixture.Namespace, MemorySlotBytes: fixture.MemorySlotBytes,
			Image: fixture.Image, Budget: fixture.Budget, VM: fixture.VM, Storage: fixture.Storage, RetainedCatalog: true}
		plan, err := newDSGACreationPlan(input, policy, time.Unix(100000, 0))
		if err != nil || !plan.LogicalBufferDemand || policy.LogicalBufferDemand {
			t.Fatalf("PG%d failed to freeze opt-in demand collection: %v", pg, err)
		}
		manual := selectionFixture(t)
		manual.Automatic = nil
		source := budget.QualificationSource{Claim: budget.ObjectRef{Name: "allocation", UID: "allocation-claim"},
			SHA256: strings.Repeat("b", 64)}
		manual, err = runtimeselection.WithCacheAllocationQualification(manual, source)
		if err != nil {
			t.Fatal(err)
		}
		frozen := plan.VM.cacheAllocationProfile()
		selected, err := frozen.authorizeCacheStrategy(manual, input)
		if err != nil || selected.ProtocolVersion != 3 || selected.CacheAutomatic == nil ||
			selected.CacheAutomatic.TenantID != input.TenantID || selected.CacheAutomatic.TimelineID != input.TimelineID ||
			selected.CacheAutomatic.Policy.Targets[0].ID != frozen.Targets[0].ID ||
			selected.CacheAutomatic.Policy.Targets[1].LFCLimitBytes != frozen.Targets[1].LFCLimitBytes ||
			*selected.CacheAllocationQualification != source || selected.Qualification != manual.Qualification {
			t.Fatalf("PG%d fixed cache selection changed the qualified source or storage branch: %v", pg, err)
		}
		profile.Strategy.SampleIntervalSeconds++
		if frozen.Strategy.SampleIntervalSeconds != 5 {
			t.Fatal("later station change mutated the original plan")
		}
		input.TimelineID = "foreign"
		if _, err := frozen.authorizeCacheStrategy(manual, input); err == nil {
			t.Fatal("cache strategy accepted a malformed original branch")
		}
		frozen.Strategy = nil
		selected, err = frozen.authorizeCacheStrategy(manual, input)
		if err != nil || selected.ProtocolVersion != 2 || selected.CacheAutomatic != nil {
			t.Fatal("manual v2 changed when a station did not select automatic cache")
		}
	}
}
