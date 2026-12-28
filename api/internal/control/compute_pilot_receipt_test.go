package control

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Use the released fixed geometry in the two source fixtures. Exercise
// reservation and receipt parsing only. No client, registry or database.
func fixedPilotInput(t *testing.T, major string) (computePilot, dsgaProjectPolicy, dsgaCreationDraft) {
	t.Helper()
	b, err := os.ReadFile("testdata/qualified_birth/fixed-pg" + major + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog dsgaRuntimeCatalog
	if decodeDSGAObject(b, &catalog) != nil || len(catalog.Releases) == 0 {
		t.Fatal("fixed catalog")
	}
	row := catalog.Releases[len(catalog.Releases)-1]
	c := row.Creation
	p := computePilot{Version: "neon-compute-pilot/v1", Namespace: c.Namespace,
		PG: c.PostgresVersion, Region: row.Region, Flavor: c.FlavorID, Bounds: row.Bounds,
		Nodes: c.VM.Placement.AllowedNodeNames, Actor: "owner", Organization: "trial",
		Key: "pilot-" + strings.Repeat("b", 32), Name: "Original qualification"}
	input := p.ordinaryInput()
	p.Project = input.ProjectID
	release, err := row.reserveComputeSelection(p.Bounds)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := makeDSGACreationPlan(input, release, time.Unix(1900000000, 0), bytes.NewReader(bytes.Repeat([]byte{0x31}, 48)))
	if err != nil {
		t.Fatal(err)
	}
	return p, row, dsgaCreationDraft{ProtocolVersion: 1, ResourceName: p.Name, DefaultBranch: "main", Region: p.Region, Payload: input, Plan: plan}
}

func fixedPilotAccepted(t *testing.T, draft dsgaCreationDraft) []byte {
	t.Helper()
	draft.Plan.Credentials = dsgaCredentialReference{1, "frozen-credential", strings.Repeat("b", 64)}
	return ordinaryBytes(t, struct {
		createPayload
		Creation dsgaCreationPlan `json:"dsga_creation"`
	}{draft.Payload, draft.Plan})
}

func TestFixedPilotRequiresFullOriginalRecord(t *testing.T) {
	for _, pg := range []string{"17", "18"} {
		p, row, draft := fixedPilotInput(t, pg)
		if _, ok := p.matchesPilotRecord(ordinaryBytes(t, draft), row, false); !ok {
			t.Fatal("original draft rejected", pg)
		}
		op := fixedPilotAccepted(t, draft)
		got, ok := p.matchesPilotRecord(op, row, true)
		var persisted map[string]json.RawMessage
		if !ok || json.Unmarshal(op, &persisted) != nil || !bytes.Equal(got, persisted["dsga_creation"]) {
			t.Fatal("accepted plan not returned verbatim", pg)
		}
		for _, raw := range [][]byte{ordinaryBytes(t, draft.Plan), got, []byte("null")} {
			for _, accepted := range []bool{false, true} {
				if _, ok := p.matchesPilotRecord(raw, row, accepted); ok {
					t.Fatal("partial readback accepted", pg)
				}
			}
		}
		if _, ok := p.matchesPilotRecord(op, row, false); ok {
			t.Fatal("accepted payload counted as draft")
		}
		if _, ok := p.matchesPilotRecord(ordinaryBytes(t, draft), row, true); ok {
			t.Fatal("draft counted as acceptance")
		}
	}
}

func TestFixedPilotRejectsDrift(t *testing.T) {
	for _, pg := range []string{"17", "18"} {
		p, row, draft := fixedPilotInput(t, pg)
		for _, change := range []func(*dsgaCreationDraft){
			func(d *dsgaCreationDraft) { d.Payload.ProjectID += "x" },
			func(d *dsgaCreationDraft) { d.Payload.BranchID += "x" },
			func(d *dsgaCreationDraft) { d.Payload.EndpointID += "x" },
			func(d *dsgaCreationDraft) { d.Payload.MinCPU -= 250 },
			func(d *dsgaCreationDraft) { d.Payload.MaxMem++ },
			func(d *dsgaCreationDraft) { d.Plan.VM.RunnerPodResources.CPULimitMilli++ },
		} {
			other := draft
			other.Plan.VM = draft.Plan.VM.clone()
			change(&other)
			if _, ok := p.matchesPilotRecord(ordinaryBytes(t, other), row, false); ok {
				t.Fatal("changed draft", pg)
			}
			if _, ok := p.matchesPilotRecord(fixedPilotAccepted(t, other), row, true); ok {
				t.Fatal("changed receipt", pg)
			}
		}
		op := fixedPilotAccepted(t, draft)
		for _, change := range []func(*computePilot){
			func(x *computePilot) { x.Project += "x" },
			func(x *computePilot) { x.Actor += "x" },
			func(x *computePilot) { x.Organization += "x" },
			func(x *computePilot) { x.Key += "x" },
			func(x *computePilot) { x.Version = ordinaryPilotVersion },
			func(x *computePilot) { x.Region += "x" },
			func(x *computePilot) { x.Flavor += "x" },
		} {
			other := p
			change(&other)
			if _, ok := other.matchesPilotRecord(op, row, true); ok {
				t.Fatal("another selection accepted", pg)
			}
		}
	}
}
