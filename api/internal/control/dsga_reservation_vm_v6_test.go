package control

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDSGAReservationVM6ForwardMigrationPreservesOriginalAndVariableNodePool(t *testing.T) {
	f := newDSGAProjectFixture(t)
	makeDraft := func(profile dsgaVMProfile) map[string]any {
		t.Helper()
		payload, policy, _ := dsgaPlanFixture(t)
		policy.VM = profile
		plan, err := newDSGACreationPlan(payload, policy, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(dsgaCreationDraft{ProtocolVersion: 1, ResourceName: "v6-contract", DefaultBranch: "main", Region: "test-region", Payload: payload, Plan: plan})
		if err != nil {
			t.Fatal(err)
		}
		var draft map[string]any
		if json.Unmarshal(raw, &draft) != nil {
			t.Fatal("invalid fixture")
		}
		return draft
	}
	insert := func(name string, draft map[string]any) error {
		t.Helper()
		draft["resource_name"] = "v6-" + name
		raw, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.s.db.Exec(f.ctx, "INSERT INTO dsga_creation_reservations (actor_id,key_hash,request_hash,scope,org_id,base_action,operation_id,draft) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)",
			"creation_admin", keyHash("v6-reservation-"+name), "h1:"+strings.Repeat("a", 64),
			"POST:/organizations/org_creation/projects", "org_creation", "create_project", "op_dsga_v6_"+name, raw)
		return err
	}
	oldGuard, err := migrations.ReadFile("migrations/900000095_dsga_variable_node_pool.sql")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(string(oldGuard))
	if err := insert("historical", makeDraft(dsgaVMProfileV5Fixture())); err != nil {
		t.Fatal(err)
	}
	var before, xmin string
	if err := f.s.db.QueryRow(f.ctx, "SELECT row_to_json(r)::text,xmin::text FROM dsga_creation_reservations r WHERE operation_id='op_dsga_v6_historical'").Scan(&before, &xmin); err != nil {
		t.Fatal(err)
	}
	forward, err := migrations.ReadFile("migrations/900000097_dsga_vm_v6_cpu_contract.sql")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(string(forward))
	var after, nextXmin string
	if err := f.s.db.QueryRow(f.ctx, "SELECT row_to_json(r)::text,xmin::text FROM dsga_creation_reservations r WHERE operation_id='op_dsga_v6_historical'").Scan(&after, &nextXmin); err != nil {
		t.Fatal(err)
	}
	if before != after || xmin != nextXmin {
		t.Fatal("forward guard rewrote an original v5 reservation")
	}
	ref, _ := json.Marshal(dsgaCredentialReference{1, "original-v5-credentials", strings.Repeat("c", 64)})
	if _, err := f.s.db.Exec(f.ctx, "UPDATE dsga_creation_reservations SET credential_reference=$1::jsonb WHERE operation_id='op_dsga_v6_historical'", ref); err != nil {
		t.Fatal("original v5 transition rejected:", err)
	}
	if err := insert("legacy_new", makeDraft(dsgaVMProfileV5Fixture())); err != nil {
		t.Fatal("explicit compatible v5 catalog was disabled:", err)
	}
	valid := makeDraft(dsgaVMProfileV6Fixture())
	valid["plan"].(map[string]any)["vm"].(map[string]any)["placement"].(map[string]any)["allowed_node_names"] = []string{"one-original-node"}
	if err := insert("valid_one_node", valid); err != nil {
		t.Fatal("v6 regressed latest variable-node-pool semantics:", err)
	}
	for name, mutate := range map[string]func(map[string]any, map[string]any){
		"missing_marker":       func(vm, _ map[string]any) { delete(vm, "runtime_contract_version") },
		"future_marker":        func(vm, _ map[string]any) { vm["runtime_contract_version"] = 2 },
		"string_marker":        func(vm, _ map[string]any) { vm["runtime_contract_version"] = "1" },
		"legacy_hidden_marker": func(vm, _ map[string]any) { vm["protocol_version"] = 5 },
		"future_profile":       func(vm, _ map[string]any) { vm["protocol_version"] = 7 },
		"different_limit":      func(vm, _ map[string]any) { vm["runner_pod_resources"].(map[string]any)["cpu_limit_milli"] = 4000 },
		"fractional_request":   func(vm, _ map[string]any) { vm["runner_pod_resources"].(map[string]any)["cpu_request_milli"] = 2000.5 },
		"above_vcpu_max": func(vm, payload map[string]any) {
			vm["runner_pod_resources"].(map[string]any)["cpu_request_milli"] = 65000
			vm["runner_pod_resources"].(map[string]any)["cpu_limit_milli"] = 65000
			payload["max_cpu_milli"] = 65000
		},
		"missing_budget": func(vm, _ map[string]any) { delete(vm, "runner_pod_resources") },
		"duplicate_node": func(vm, _ map[string]any) {
			vm["placement"].(map[string]any)["allowed_node_names"] = []string{"same", "same"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			draft := makeDraft(dsgaVMProfileV6Fixture())
			mutate(draft["plan"].(map[string]any)["vm"].(map[string]any), draft["payload"].(map[string]any))
			if err := insert(name, draft); dsgaReservationPGCode(err) != "23514" {
				t.Fatal("invalid v6 contract bypassed real SQL guard:", err)
			}
		})
	}
}
