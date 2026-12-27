package control

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func ordinaryBytes(t *testing.T, value any) []byte {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ordinaryPilotFixture(t *testing.T) (computePilot, dsgaRuntimeCatalog, dsgaRuntimeCatalog) {
	t.Helper()
	trial := sizingRelease(t)
	c := &trial.Creation
	v := &c.VM
	s := v.supply()
	for i := range v.ResourceLimits.HugePools {
		v.ResourceLimits.HugePools[i].Pages = 0
	}
	for i, node := range v.Placement.AllowedNodeNames {
		s.HostLeases[i] = dsgaSupplyLease{Namespace: c.Namespace, Name: "neon-dsga-host-" + node}
	}
	c.Budget.MaximumBufferBytes = c.Budget.MinimumGuestMemoryBytes - c.Budget.NonBufferReserveBytes
	guest := genericGuestFixture(c.PostgresVersion, c.Budget)
	entries, _, err := guest.templates()
	if err != nil {
		t.Fatal(err)
	}
	for i, entry := range entries {
		if entry.Asset == "dsga-normal-split.json" {
			entries[i].Policy = []byte(`{"protocol_version":1,"private_memory_max_bytes":"67108864","initial_arrays_memory_max_bytes":"67108864"}`)
		}
	}
	v.GenericGuest.PolicyTemplates = ordinaryBytes(t, map[string]any{
		"protocol_version": 1, "scope": "neon-dsga-policy-templates-v1", "templates": entries,
	})
	s.Automatic.MinimumVMMemoryBytes = s.Targets[0].VMMemoryBytes
	s.Automatic.MaximumVMMemoryBytes = s.Targets[1].VMMemoryBytes
	base := trial
	base.Creation.VM = trial.Creation.VM.clone()
	base.ComputeSizing = nil
	s.HostLeases = s.HostLeases[1:2]
	v.Placement.AllowedNodeNames = v.Placement.AllowedNodeNames[1:2]
	other := dsgaFlavorCatalogFixture(t).Releases[2]
	left := dsgaRuntimeCatalog{ProtocolVersion: 3, Releases: []dsgaProjectPolicy{base, other}}
	right := dsgaRuntimeCatalog{ProtocolVersion: 3, Releases: []dsgaProjectPolicy{trial, other}}
	p := computePilot{
		Version: ordinaryPilotVersion, Namespace: c.Namespace, PG: c.PostgresVersion, Region: trial.Region,
		Flavor: c.FlavorID, Actor: "owner", Organization: "trial", Key: "pilot-" + strings.Repeat("a", 32),
		Name: "Qualification", Nodes: append([]string(nil), v.Placement.AllowedNodeNames...), Bounds: trial.initialBounds(),
	}
	p.Project = p.ordinaryInput().ProjectID
	return p, left, right
}

func TestOrdinaryPilotSelection(t *testing.T) {
	p, public, next := ordinaryPilotFixture(t)
	before := ordinaryBytes(t, public)
	row := next.Releases[0]
	for _, bounds := range []createBounds{row.Bounds, row.initialBounds(), {500, 500, 1024, 1024}, {500, 500, 4096, 4096}} {
		p.Bounds = bounds
		if _, ok := p.ordinaryTrial(public, next); !ok {
			t.Fatalf("ordinary selection refused: %+v", bounds)
		}
	}
	if !bytes.Equal(before, ordinaryBytes(t, public)) {
		t.Fatal("private projection modified public policy")
	}
	for _, bounds := range []createBounds{{500, 750, 1024, 2048}, {250, 500, 1024, 1024}, {500, 501, 1024, 1024}, {750, 500, 1024, 1024}} {
		p.Bounds = bounds
		if _, ok := p.ordinaryTrial(public, next); ok {
			t.Fatal("unqualified selection")
		}
	}
	p.Bounds = row.initialBounds()
	p.Version = "neon-compute-pilot/v1"
	if p.validPilotSelection() {
		t.Fatal("v6 accepted a standard row")
	}
	p.Flavor = "ordinary-fixed"
	p.Bounds = createBounds{500, 500, 1024, 1024}
	if !p.validPilotSelection() {
		t.Fatal("fixed contract changed")
	}
	p.Version = ordinaryPilotVersion
	if p.validPilotSelection() {
		t.Fatal("ordinary contract accepted another flavor")
	}
}

func TestOrdinaryPilotIsolation(t *testing.T) {
	for name, mutate := range map[string]func(*dsgaProjectPolicy){
		"image":      func(r *dsgaProjectPolicy) { r.Creation.Image = r.Creation.VM.RunnerImage },
		"slot":       func(r *dsgaProjectPolicy) { r.Creation.MemorySlotBytes /= 2 },
		"selector":   func(r *dsgaProjectPolicy) { r.Creation.VM.Placement.NodeSelector["other"] = "added" },
		"lease":      func(r *dsgaProjectPolicy) { r.Creation.VM.supply().HostLeases[0].Name = "another" },
		"automatic":  func(r *dsgaProjectPolicy) { r.Creation.VM.supply().Automatic.CooldownSeconds++ },
		"huge":       func(r *dsgaProjectPolicy) { r.Creation.VM.ResourceLimits.HugePools[0].Pages++ },
		"untrusted":  func(r *dsgaProjectPolicy) { r.Creation.VM.supply().QualifiedBirthVersion = 0 },
		"vm6":        func(r *dsgaProjectPolicy) { r.Creation.VM.ProtocolVersion = 6 },
		"no sizing":  func(r *dsgaProjectPolicy) { r.ComputeSizing = nil },
		"floor":      func(r *dsgaProjectPolicy) { r.ComputeSizing.RunnerFloor.MemoryLimitBytes++ },
		"headroom":   func(r *dsgaProjectPolicy) { r.Creation.Budget.NonBufferReserveBytes++ },
		"bootstrap":  func(r *dsgaProjectPolicy) { r.Creation.VM.supply().Automatic.Targets[0].Buffers++ },
		"upper tier": func(r *dsgaProjectPolicy) { r.Creation.VM.supply().Targets[1].NormalMemoryMaxBytes = 64 << 20 },
	} {
		p, public, next := ordinaryPilotFixture(t)
		mutate(&next.Releases[0])
		if _, ok := p.ordinaryTrial(public, next); ok {
			t.Fatal("accepted drift", name)
		}
	}
	p, public, next := ordinaryPilotFixture(t)
	next.Releases[1].Region += "-changed"
	if _, ok := p.ordinaryTrial(public, next); ok {
		t.Fatal("changed another PostgreSQL version")
	}
	next.Releases[1] = public.Releases[1]
	public.Releases[0].ComputeSizing = next.Releases[0].ComputeSizing
	if _, ok := p.ordinaryTrial(public, next); ok {
		t.Fatal("placement alone treated as a resource qualification")
	}
	next.Releases = append(next.Releases, next.Releases[0])
	if _, ok := p.ordinaryTrial(public, next); ok {
		t.Fatal("appended private row")
	}
}

func TestOrdinaryPilotFrozenRecord(t *testing.T) {
	p, _, next := ordinaryPilotFixture(t)
	row := next.Releases[0]
	for _, choice := range []createBounds{row.Bounds, row.initialBounds(), {500, 500, 4096, 4096}} {
		p.Bounds = choice
		c, err := row.reserveComputeSelection(choice)
		if err != nil {
			t.Fatal(err)
		}
		input := p.ordinaryInput()
		plan, err := makeDSGACreationPlan(input, c, time.Unix(1900000000, 0), bytes.NewReader(bytes.Repeat([]byte{0x41}, 48)))
		if err != nil {
			t.Fatal(err)
		}
		draft := dsgaCreationDraft{ProtocolVersion: 1, ResourceName: p.Name, Region: p.Region, DefaultBranch: "main", Payload: input, Plan: plan}
		if _, ok := p.matchesPilotRecord(ordinaryBytes(t, draft), row, false); !ok {
			t.Fatal("original reserved vector refused")
		}
		plan.Credentials = dsgaCredentialReference{1, "frozen-credential", strings.Repeat("a", 64)}
		op := struct {
			createPayload
			Creation dsgaCreationPlan `json:"dsga_creation"`
		}{input, plan}
		frozen, ok := p.matchesPilotRecord(ordinaryBytes(t, op), row, true)
		if !ok || !bytes.Equal(frozen, ordinaryBytes(t, plan)) {
			t.Fatal("original plan differs from selected vector")
		}
		op.MinCPU += 250
		if _, ok := p.matchesPilotRecord(ordinaryBytes(t, op), row, true); ok {
			t.Fatal("accepted a different CPU floor with the same Runner")
		}
		op.createPayload = input
		op.Creation.VM.RunnerPodResources.CPULimitMilli++
		if _, ok := p.matchesPilotRecord(ordinaryBytes(t, op), row, true); ok {
			t.Fatal("accepted a different frozen Runner")
		}
	}
	if !sameOrdinaryPolicy(json.RawMessage(`{"x":1,"y":2}`), json.RawMessage(`{"y": 2, "x": 1}`)) ||
		sameOrdinaryPolicy(json.RawMessage(`{"x":9007199254740993}`), json.RawMessage(`{"x":9007199254740992}`)) {
		t.Fatal("JSON object order or precision")
	}
}
