package control

import (
	"net/http"
	"slices"
)

// The retained plan is authoritative even after a catalog update or a suspend.
// The public response contains no object identities or cluster placement details.
type endpointSizingContract struct {
	Kind          string        `json:"kind"`
	Bounds        *createBounds `json:"bounds,omitempty"`
	MemorySlotMiB uint64        `json:"memory_slot_mib,omitempty"`
	MemoryTargets []int         `json:"memory_targets_mib,omitempty"`
}

func sizingForEndpoint(e *dsgaEndpointRuntime) endpointSizingContract {
	if e == nil {
		return endpointSizingContract{Kind: "legacy"}
	}
	supply := e.Plan.VM.supply()
	if supply == nil {
		return endpointSizingContract{Kind: "unavailable"}
	}
	b := createBounds{e.Payload.MinCPU, e.Payload.MaxCPU, e.Payload.MinMem, e.Payload.MaxMem}
	var targets []int
	for _, target := range supply.Automatic.Targets {
		memory := int(target.VMMemoryBytes >> 20)
		if memory >= b.MinMem && memory <= b.MaxMem && !slices.Contains(targets, memory) {
			targets = append(targets, memory)
		}
	}
	if len(targets) == 0 {
		return endpointSizingContract{Kind: "unavailable"}
	}
	return endpointSizingContract{Kind: "managed", Bounds: &b, MemorySlotMiB: e.Plan.MemorySlotBytes >> 20, MemoryTargets: targets}
}

func (s *server) endpointSizing(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireEndpoint(w, r); !ok {
		return
	}
	e, err := s.dsgaEndpointRuntime(r.Context(), r.PathValue("project"), r.PathValue("endpoint"))
	if err != nil {
		fail(w, r, http.StatusServiceUnavailable, "runtime_unavailable", "Original endpoint sizing plan unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonResponse(w, http.StatusOK, sizingForEndpoint(e))
}
