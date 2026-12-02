package control

import "testing"

func TestVMResourceSummaryUsesOriginalSlotAndStatus(t *testing.T) {
	vm := map[string]any{
		"spec": map[string]any{"guest": map[string]any{
			"cpus": map[string]any{"use": "500m"}, "memorySlotSize": "256Mi", "memorySlots": map[string]any{"use": float64(4)},
		}},
		"status": map[string]any{"cpus": 1, "memorySize": "2Gi"},
	}
	got := map[string]any{}
	readVMResources(vm, got)
	if got["cpu_milli"] != 500 || got["memory_mib"] != int64(1024) || got["reported_cpu_milli"] != 1000 || got["reported_memory_mib"] != int64(2048) {
		t.Fatalf("config and controller facts mixed: %v", got)
	}
	delete(vm, "status")
	guest := nested(vm, "spec", "guest").(map[string]any)
	guest["memorySlotSize"] = "1Gi"
	got = map[string]any{}
	readVMResources(vm, got)
	if got["memory_mib"] != int64(4096) || got["reported_memory_mib"] != nil || got["reported_cpu_milli"] != nil {
		t.Fatalf("legacy slot or missing status: %v", got)
	}
	for _, invalid := range []any{nil, "invalid", "-1Gi", "0.5Mi"} {
		guest["memorySlotSize"] = invalid
		got = map[string]any{}
		readVMResources(vm, got)
		if got["memory_mib"] != nil {
			t.Fatalf("unusable slot %v presented a memory value", invalid)
		}
	}
}
