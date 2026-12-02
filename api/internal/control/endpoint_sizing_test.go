package control

import (
	"slices"
	"testing"
)

func TestEndpointSizingRetainsPublishedMemoryTargets(t *testing.T) {
	if sizingForEndpoint(nil).Kind != "legacy" || sizingForEndpoint(&dsgaEndpointRuntime{}).Kind != "unavailable" {
		t.Fatal("missing managed supply must not expose legacy choices")
	}
	for _, version := range []uint32{17, 18} {
		p, plan := supplyFixture(t, version)
		e := &dsgaEndpointRuntime{Payload: p, Plan: plan}
		got := sizingForEndpoint(e)
		if got.Kind != "managed" || got.Bounds == nil || *got.Bounds != (createBounds{p.MinCPU, p.MaxCPU, p.MinMem, p.MaxMem}) || !slices.Equal(got.MemoryTargets, []int{p.MinMem, p.MaxMem}) {
			t.Fatalf("PG%d sizing contract: %+v", version, got)
		}
		for _, memory := range got.MemoryTargets {
			if e.validateBounds(boundsPayload{p.ProjectID, p.EndpointID, kubeName(p.EndpointID), p.MinCPU, p.MaxCPU, memory, memory}) != nil {
				t.Fatalf("PG%d cannot pin the advertised %d MiB target", version, memory)
			}
		}
	}
}
