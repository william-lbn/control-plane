package control

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

func TestGuestHugeRangeFreezesExactBootAndAuthorizedCeiling(t *testing.T) {
	raw, err := os.ReadFile("testdata/qualified_birth/profiles.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []birthReleaseFixture
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	var majors []uint32
	for _, row := range rows {
		if row.Protocol != 2 {
			continue
		}
		majors = append(majors, row.PG)
		input, base := supplyFixture(t, row.PG)
		base.VM.ResourceLimits, base.VM.RunnerPodResources = &row.Limits, &row.Runner
		base.VM.ResourceLimits.HugePools = slices.Clone(row.Targets[0].HugePools)
		g := base.VM.GenericGuest
		g.PolicyTemplates = row.Templates
		s := g.Supply
		s.QualifiedBirthVersion, s.ProtocolVersion, s.Targets, s.Automatic = 1, row.Protocol, row.Targets, row.Automatic
		s.HugePoolCeiling, err = selectedPoolCeiling(s.Targets)
		if err != nil {
			t.Fatal(err)
		}
		original, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		release := dsgaCreationPolicy{PostgresVersion: row.PG, NativeBootstrapVersion: 3, Namespace: base.Namespace, Image: base.Image,
			MemorySlotBytes: row.Slot, Budget: row.Budget, VM: base.VM, Storage: base.Storage, FlavorID: row.Flavor, RetainedCatalog: true}
		for _, bounds := range [][2]int{{row.MinMem, row.MaxMem}, {row.MinMem, row.MinMem}, {row.MaxMem, row.MaxMem}} {
			input.MinMem, input.MaxMem = bounds[0], bounds[1]
			plan, err := newDSGACreationPlan(input, release, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			got := plan.VM.supply()
			if got.QualifiedBirthVersion != 1 {
				t.Fatal("selected range lost its qualification")
			}
			if err := plan.checkBirthTarget(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Targets[0].HugePools, plan.VM.ResourceLimits.HugePools) {
				t.Fatal("inexact startup pool")
			}
			expected, err := selectedPoolCeiling(got.Targets)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(expected, got.HugePoolCeiling) {
				t.Fatal("wrong selected ceiling")
			}
			if input.MinMem != input.MaxMem {
				if slices.Equal(expected, plan.VM.ResourceLimits.HugePools) {
					t.Fatal("full range grew the boot pool")
				}
			}
			var frozen dsgaCreationPlan
			snapshot, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(snapshot, &frozen); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(expected, frozen.VM.supply().HugePoolCeiling) {
				t.Fatal("stored range changed")
			}
		}
		after, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(original, after) {
			t.Fatal("catalog modified by a birth")
		}
	}
	slices.Sort(majors)
	if !slices.Equal([]uint32{17, 18}, majors) {
		t.Fatal("missing both PostgreSQL fixtures", majors)
	}
}

func TestGuestHugeRangeCeilingAcrossHstates(t *testing.T) {
	targets := []qualificationissuer.QualifiedIntent{
		{HugePools: []resourceguard.HugePool{{PageSizeKB: 2048, Pages: 10}, {PageSizeKB: 1048576, Pages: 1}}},
		{HugePools: []resourceguard.HugePool{{PageSizeKB: 2048, Pages: 5}, {PageSizeKB: 1048576, Pages: 2}}},
	}
	ceiling, err := selectedPoolCeiling(targets)
	if err != nil {
		t.Fatal(err)
	}
	if ceiling[0].Pages != 10 || ceiling[1].Pages != 2 {
		t.Fatal("page sizes did not keep independent ceilings")
	}
	targets[1].HugePools[1].PageSizeKB = 0
	_, err = selectedPoolCeiling(targets)
	if err == nil {
		t.Fatal("inconsistent page size accepted")
	}
}
