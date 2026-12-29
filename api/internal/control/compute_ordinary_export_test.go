package control

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestOrdinaryExportCommandIsolation(t *testing.T) {
	pin := pilotSHA([]byte("independent original"))
	hold := []string{"hold-ordinary-export"}
	read := []string{"export-ordinary", pin}
	if ok, err := ordinaryExportMode(hold, pin, 1); err != nil || !ok {
		t.Fatal("the inert entrypoint was rejected")
	}
	if ok, err := ordinaryExportMode(read, pin, 2); err != nil || ok {
		t.Fatal("the separate private reader was rejected")
	}
	for _, args := range [][]string{nil, {}, {"export-ordinary"}, {"export-ordinary", pin, "extra"}, {"unknown", pin}} {
		if _, err := ordinaryExportMode(args, pin, 2); err == nil {
			t.Fatal("ambiguous export arguments")
		}
	}
	for _, wrong := range []string{"", strings.Repeat("0", 64), strings.Repeat("A", 64), pilotSHA([]byte("another"))} {
		if _, err := ordinaryExportMode(read, wrong, 2); err == nil {
			t.Fatal("wrong export approval")
		}
	}
	if _, err := ordinaryExportMode(read, pin, 1); err == nil {
		t.Fatal("originals would be logged by the Job entrypoint")
	}
	if _, err := ordinaryExportMode(hold, pin, 2); err == nil {
		t.Fatal("hold accepted as the separate reader")
	}
}

func TestOrdinaryExportOriginalAcceptance(t *testing.T) {
	p, _, next := committedOrdinaryFixture(t)
	p.Candidate = pilotSHA(ordinaryBytes(t, next))
	op, plan := "op_"+strings.Repeat("7", 24), pilotSHA([]byte("plan"))
	fields := map[string]string{"status": "accepted", "operation": op, "project": p.Project,
		"frozenPlanSHA256": plan, "candidateSHA256": p.Candidate}
	original := append(ordinaryBytes(t, fields), '\n')
	pin := pilotSHA(original)
	if id, hash, err := p.ordinaryAcceptance(original, pin); err != nil || id != op || hash != plan {
		t.Fatal("lost the original receipt")
	}
	if _, _, err := p.ordinaryAcceptance(bytes.TrimSpace(original), pin); err == nil {
		t.Fatal("receipt whitespace was normalized")
	}
	for _, version := range []string{ordinaryPilotVersion, compactPilotVersion, ""} {
		other := p
		other.Version = version
		if _, _, err := other.ordinaryAcceptance(original, pin); err == nil {
			t.Fatal("wrong contract")
		}
	}
	for key, bad := range map[string]string{"status": "queued", "project": "different", "operation": "unknown",
		"candidateSHA256": plan, "frozenPlanSHA256": "", "extra": "unexpected"} {
		saved, exists := fields[key]
		fields[key] = bad
		changed := ordinaryBytes(t, fields)
		if _, _, err := p.ordinaryAcceptance(changed, pilotSHA(changed)); err == nil {
			t.Fatal("invalid receipt field", key)
		}
		if exists {
			fields[key] = saved
		} else {
			delete(fields, key)
		}
	}
	duplicate := bytes.Replace(original, []byte("{"), []byte(`{"status":"accepted",`), 1)
	if _, _, err := p.ordinaryAcceptance(duplicate, pilotSHA(duplicate)); err == nil {
		t.Fatal("duplicate receipt field")
	}
}

func TestOrdinaryExportPreservesFrozenBytes(t *testing.T) {
	p, _, next := committedOrdinaryFixture(t)
	p.Bounds = createBounds{750, 750, 1024, 4096}
	row := next.Releases[0]
	creation, err := row.reserveComputeSelection(p.Bounds)
	if err != nil {
		t.Fatal(err)
	}
	input := p.ordinaryInput()
	plan, err := makeDSGACreationPlan(input, creation, time.Unix(1900000000, 0), bytes.NewReader(bytes.Repeat([]byte{0x43}, 48)))
	if err != nil {
		t.Fatal(err)
	}
	op, pin := "op_"+strings.Repeat("7", 24), pilotSHA([]byte("accepted"))
	draft := dsgaCreationDraft{ProtocolVersion: 1, ResourceName: p.Name, Region: p.Region, DefaultBranch: "main", Payload: input, Plan: plan}
	var spaced bytes.Buffer
	if err := json.Indent(&spaced, fixedPilotAccepted(t, draft), "", "  "); err != nil {
		t.Fatal(err)
	}
	payload := spaced.Bytes()
	var original struct {
		Plan json.RawMessage `json:"dsga_creation"`
	}
	if err := json.Unmarshal(payload, &original); err != nil {
		t.Fatal(err)
	}
	frozen := pilotSHA(original.Plan)
	got, binding, err := p.ordinaryOriginals(row, op, frozen, pin, payload)
	if err != nil {
		t.Fatal(err)
	}
	var wire ordinaryOperationExport
	if err := json.Unmarshal(ordinaryBytes(t, got), &wire); err != nil || !bytes.Equal(wire.Payload, payload) ||
		!bytes.Equal(wire.Plan, original.Plan) || wire.PayloadSHA256 != pilotSHA(payload) || wire.PlanSHA256 != frozen ||
		wire.AcceptedSHA256 != pin || wire.Version != "neon-ordinary-operation-export/v2" ||
		binding.digest != sha256.Sum256(payload) || binding.intent.createPayload != input ||
		binding.operationID != op || binding.intent.Creation != plan.dsgaCreationIdentity ||
		wire.Binding.OperationID != op || wire.Binding.OperationUUID != plan.OperationUUID ||
		wire.Binding.VMName != kubeName(input.EndpointID) || wire.Binding.ProjectID != input.ProjectID ||
		wire.Binding.BranchID != input.BranchID || wire.Binding.EndpointID != input.EndpointID ||
		wire.Binding.Namespace != plan.Namespace || wire.Binding.Incarnation != plan.Incarnation ||
		wire.Binding.ComputeInstanceID != plan.ComputeInstanceID {
		t.Fatal("export changed original bytes or binding")
	}
	if _, _, err := p.ordinaryOriginals(row, op, pin, pin, payload); err == nil {
		t.Fatal("wrong plan digest accepted")
	}
	draft.Payload.MinCPU += dsgaCPUStepMilli
	if _, _, err := p.ordinaryOriginals(row, op, frozen, pin, fixedPilotAccepted(t, draft)); err == nil {
		t.Fatal("different original payload accepted")
	}
}
