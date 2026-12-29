package control

import (
	"encoding/json"
	"testing"
)

func TestVMSizeOptionsAgreeWithAdmission(t *testing.T) {
	seen := make(map[createBounds]bool)
	for _, b := range vmSizeOptions() {
		if seen[b] || !b.valid() {
			t.Fatalf("duplicate or inadmissible option %+v", b)
		}
		seen[b] = true
	}
	// The original fractional protocol couples CPU and memory, while whole
	// cores admit independent memory ranges. Never publish their product.
	for _, b := range []createBounds{defaults(nil), {250, 500, 1024, 2048}, {500, 500, 2048, 2048}, {1000, 2000, 2048, 2048}} {
		if !seen[b] {
			t.Errorf("lost supported VM size %+v", b)
		}
	}
	for _, b := range []createBounds{{250, 500, 1024, 1024}, {250, 1000, 1024, 2048}, {1250, 1250, 2048, 2048}} {
		if seen[b] || b.valid() {
			t.Errorf("admitted unsupported combination %+v", b)
		}
	}
	for low := vmCPUUnitMilli; low <= vmMaxCPUMilli; low += vmCPUUnitMilli {
		for high := vmCPUUnitMilli; high <= vmMaxCPUMilli; high += vmCPUUnitMilli {
			for start := vmSlotMiB; start <= vmMaxMemoryMiB; start += vmSlotMiB {
				for end := vmSlotMiB; end <= vmMaxMemoryMiB; end += vmSlotMiB {
					b := createBounds{low, high, start, end}
					if seen[b] != b.valid() {
						t.Fatalf("capability and admission diverged %+v", b)
					}
				}
			}
		}
	}
}

func TestVMSizingInitialSelectionIsNotALowerBound(t *testing.T) {
	initial := defaults(nil)
	vm := postgresRuntimeOption{MemoryScaling: "vm", Bounds: initial, MemorySlotMiB: vmSlotMiB, VMSizeOptions: vmSizeOptions()}
	limits := sizingLimits([]postgresRuntimeOption{vm}, nil)
	if limits.MinCPU != vmCPUUnitMilli || vm.Bounds != initial || limits.MinCPU >= initial.MinCPU {
		t.Fatal("initial selection was confused with the VM envelope")
	}
	managed := postgresRuntimeOption{MemoryScaling: "vm_and_postgres", Bounds: initial}
	if s := sizingLimits([]postgresRuntimeOption{vm}, []postgresRuntimeOption{managed}); *s.createBounds != initial {
		t.Fatal("VM profile leaked into a named catalog")
	}
	for _, option := range []postgresRuntimeOption{vm, managed} {
		raw, err := json.Marshal(option)
		var wire map[string]json.RawMessage
		if err != nil || json.Unmarshal(raw, &wire) != nil {
			t.Fatal("invalid public representation")
		}
		_, listed := wire["vm_size_options"]
		if listed != (option.MemoryScaling == "vm") {
			t.Fatal("unexpected VM profile exposure")
		}
	}
}
