package control

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestSizingCorrectionContract(t *testing.T) {
	row := sizingRelease(t)
	for _, v := range []struct {
		input  createBounds
		reason string
	}{
		{createBounds{250, 500, 1024, 1024}, "cpu_bounds"},
		{createBounds{500, 501, 1024, 1024}, "cpu_bounds"},
		{createBounds{500, 500, 1024, 1025}, "memory_bounds"},
		{createBounds{500, 500, 4096, 1024}, "memory_bounds"},
		{createBounds{500, 500, 2048, 2048}, "memory_pair"},
	} {
		_, err := row.reserveComputeSelection(v.input)
		var h *dsgaSizingHint
		if !errors.As(err, &h) || !errors.Is(err, errDSGAProjectBounds) || h.Reason != v.reason ||
			h.Bounds != row.Bounds || h.MemorySlotMiB != 1024 || h.MinSelectableMaxCPU != 500 {
			t.Fatal("wrong correction", v.reason, err)
		}
		if v.reason == "memory_pair" && (h.MemoryBirthRanges == nil || len(*h.MemoryBirthRanges) != 3) {
			t.Fatal("qualified memory pairs missing")
		}
		raw, err := json.Marshal(h.response("original-id"))
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]json.RawMessage
		if json.Unmarshal(raw, &out) != nil || len(out) != 5 || string(out["request_id"]) != `"original-id"` ||
			string(out["code"]) != `"invalid_dsga_bounds"` || string(out["retryable"]) != "false" || out["message"] == nil {
			t.Fatal("changed public error shape")
		}
		var detail map[string]json.RawMessage
		if json.Unmarshal(out["sizing"], &detail) != nil {
			t.Fatal("missing correction")
		}
		for field := range detail {
			switch field {
			case "reason", "bounds", "memory_slot_mib", "min_selectable_max_cpu_milli", "memory_birth_ranges":
			default:
				t.Fatalf("unexpected public field %q", field)
			}
		}
	}
}

func TestSizingCorrectionIsolation(t *testing.T) {
	row := sizingRelease(t)
	if _, err := row.reserveComputeSelection(row.initialBounds()); err != nil {
		t.Fatal("legitimate input rejected", err)
	}
	row.ComputeSizing.RunnerFloor.MemoryLimitBytes++
	if _, err := row.reserveComputeSelection(row.initialBounds()); !errors.Is(err, errDSGACreationPlan) {
		t.Fatal("platform error was blamed on tenant", err)
	}
	row = sizingRelease(t)
	row.ComputeSizing = nil
	_, err := row.reserveComputeSelection(createBounds{500, 500, 1024, 1024})
	var h *dsgaSizingHint
	if !errors.As(err, &h) || h.Reason != "cpu_bounds" || h.MinSelectableMaxCPU != 1000 {
		t.Fatal("original ceiling ignored", err)
	}
	row.Creation.VM.supply().QualifiedBirthVersion = 0
	_, err = row.reserveComputeSelection(createBounds{500, 2000, 1024, 1024})
	if !errors.As(err, &h) || h.Reason != "memory_pair" || h.MemoryBirthRanges == nil || len(*h.MemoryBirthRanges) != 1 {
		t.Fatal("legacy full-range qualification widened", err)
	}
}
