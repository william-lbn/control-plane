package control

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestComputePilotDynamicProjection(t *testing.T) {
	base := sizingRelease(t)
	vm := &base.Creation.VM
	for i, name := range vm.Placement.AllowedNodeNames {
		vm.supply().HostLeases[i] = dsgaSupplyLease{Namespace: base.Creation.Namespace, Name: "neon-dsga-host-" + name}
	}
	before, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var trial dsgaProjectPolicy
	if err := json.Unmarshal(before, &trial); err != nil {
		t.Fatal(err)
	}
	trial.ComputeSizing = nil
	trial.DefaultFlavor = false
	trial.Creation.FlavorID = "private-cpu"
	trial.Bounds = createBounds{500, 500, 1024, 1024}
	v := &trial.Creation.VM
	v.ProtocolVersion, v.RuntimeContractVersion = 6, 1
	v.RunnerPodResources = &dsgaRunnerPodResources{500, 500, 4 << 30, 4 << 30}
	for i := range v.ResourceLimits.HugePools {
		v.ResourceLimits.HugePools[i].Pages = 0
	}
	v.Placement.AllowedNodeNames = v.Placement.AllowedNodeNames[:1]
	s := v.supply()
	s.HostLeases = s.HostLeases[:1]
	s.Targets = s.Targets[:1]
	s.Automatic.Targets = s.Automatic.Targets[:1]
	s.Automatic.MinimumVMMemoryBytes = s.Targets[0].VMMemoryBytes
	s.Automatic.MaximumVMMemoryBytes = s.Targets[0].VMMemoryBytes
	if !pilotProjection(base, trial) {
		t.Fatal("fixed private row did not project from its dynamic source")
	}
	after, err := json.Marshal(base)
	if err != nil || string(before) != string(after) {
		t.Fatal("public source changed")
	}
	for _, change := range []func(*dsgaProjectPolicy){
		func(p *dsgaProjectPolicy) { p.ComputeSizing = base.ComputeSizing },
		func(p *dsgaProjectPolicy) { p.Bounds.MaxCPU += 250 },
		func(p *dsgaProjectPolicy) { p.Creation.VM.ProtocolVersion = 5 },
		func(p *dsgaProjectPolicy) { p.Creation.Storage.CredentialSecretName = "other" },
		func(p *dsgaProjectPolicy) { p.Creation.VM.supply().HostLeases[0].Name = "other" },
		func(p *dsgaProjectPolicy) { p.Creation.VM.supply().QualifiedBirthVersion = 0 },
		func(p *dsgaProjectPolicy) { p.Creation.VM.ServiceAccount = "other" },
	} {
		q := trial
		q.Creation.VM = trial.Creation.VM.clone()
		change(&q)
		if pilotProjection(base, q) {
			t.Fatal("replaced qualification or an invalid trial was accepted")
		}
	}
	base.ComputeSizing.Defaults.MaxCPU = base.Bounds.MaxCPU + 250
	if pilotProjection(base, trial) {
		t.Fatal("invalid dynamic source was accepted")
	}
}

func TestOpenAPIComputeDefaultBounds(t *testing.T) {
	contract := loadOpenAPI(t)
	schemas := contract["components"].(map[string]any)["schemas"].(map[string]any)
	runtime := schemas["PostgresRuntime"].(map[string]any)
	properties := runtime["properties"].(map[string]any)
	initial := properties["default_bounds"].(map[string]any)
	if initial["$ref"] != "#/components/schemas/PostgresRuntime/properties/bounds" {
		t.Fatal("initial selection and envelope have different schemas")
	}
	for _, field := range runtime["required"].([]any) {
		if field == "default_bounds" {
			t.Fatal("existing catalogs must remain valid")
		}
	}
	row := sizingRelease(t)
	defaults := row.initialBounds()
	option := postgresRuntimeOption{Bounds: row.Bounds}
	check := func() map[string]any {
		t.Helper()
		raw, err := json.Marshal(option)
		if err != nil {
			t.Fatal(err)
		}
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	original := check()
	if _, ok := original["default_bounds"]; ok {
		t.Fatal("absent defaults must be omitted")
	}
	option.DefaultBounds = &defaults
	got := check()
	if !reflect.DeepEqual(got["bounds"], original["bounds"]) || reflect.DeepEqual(got["bounds"], got["default_bounds"]) {
		t.Fatal("defaults replaced the envelope")
	}
	shape := properties["bounds"].(map[string]any)
	required := shape["required"].([]any)
	public := got["default_bounds"].(map[string]any)
	if len(public) != 4 || len(required) != len(public) {
		t.Fatal("invalid public default shape")
	}
	for _, key := range required {
		if _, ok := public[key.(string)].(float64); !ok {
			t.Fatalf("missing numeric bound %v", key)
		}
	}
}
