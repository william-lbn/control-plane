package control

import (
	"bytes"
	"encoding/json"
	"testing"
)

func recoveryInputForTest() recoveryGeneration {
	return recoveryGeneration{Project: "p_a", Branch: "b_b", Endpoint: "ep_c", Operation: "op_d",
		Namespace: "managed-test", VM: "vm-uid", Compute: "compute-id", Config: "config-uid",
		Incarnation: "12000000000000000000000000000001"}
}

func TestRecoveryObservationInput(t *testing.T) {
	want := recoveryInputForTest()
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if g, err := parseRecoveryGeneration(b); err != nil || g != want {
		t.Fatal("valid binding rejected")
	}
	for name, bad := range map[string][]byte{
		"duplicate": append([]byte(`{"endpoint_id":"ep_c",`), b[1:]...),
		"unknown":   append([]byte(`{"ignore":false,`), b[1:]...),
		"trailing":  append(bytes.Clone(b), '{', '}'),
		"oversize":  append(bytes.Repeat([]byte(" "), 4096), b...),
		"missing":   bytes.Replace(b, []byte(`"vm_uid":"vm-uid",`), nil, 1),
		"zero":      bytes.Replace(b, []byte(want.Incarnation), bytes.Repeat([]byte("0"), 32), 1),
		"namespace": bytes.Replace(b, []byte(want.Namespace), []byte("not.valid"), 1),
	} {
		if _, err := parseRecoveryGeneration(bad); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestRecoveryObservationGeneration(t *testing.T) {
	g := recoveryInputForTest()
	var rt dsgaEndpointRuntime
	rt.Operation = g.Operation
	rt.Payload.ProjectID, rt.Payload.BranchID, rt.Payload.EndpointID = g.Project, g.Branch, g.Endpoint
	rt.VMUID, rt.ConfigUID = g.VM, g.Config
	rt.Plan.Namespace, rt.Plan.ComputeInstanceID, rt.Plan.Incarnation = g.Namespace, g.Compute, g.Incarnation
	if !g.matches(&rt) || g.matches(nil) {
		t.Fatal("current generation")
	}
	ref := g.report(recoveryConflicts{})
	for i := 0; i < 9; i++ {
		changed := g
		fields := []*string{&changed.Project, &changed.Branch, &changed.Endpoint, &changed.Operation, &changed.Namespace,
			&changed.VM, &changed.Compute, &changed.Config, &changed.Incarnation}
		*fields[i] += "x"
		if changed.matches(&rt) || changed.report(recoveryConflicts{}).GenerationSHA256 == ref.GenerationSHA256 {
			t.Errorf("field %d not bound", i)
		}
	}
}

func TestRecoveryObservationIndependentlyBlocksIntents(t *testing.T) {
	g := recoveryInputForTest()
	clean := g.report(recoveryConflicts{})
	if clean.State != "no_conflict_observed" {
		t.Fatal("unexpected conflict")
	}
	for mask := 1; mask < 16; mask++ {
		c := recoveryConflicts{ActiveOperation: mask&1 != 0, PriorSuspension: mask&2 != 0, SuspensionIntent: mask&4 != 0, Retirement: mask&8 != 0}
		v := g.report(c)
		if v.State != "inspect_original" || v.Conflicts != c || v.GenerationSHA256 != clean.GenerationSHA256 {
			t.Errorf("lost evidence for mask %d", mask)
		}
		b, err := json.Marshal(v)
		if err != nil || bytes.Contains(b, []byte(g.Compute)) || bytes.Contains(b, []byte(g.Operation)) {
			t.Fatal("unsafe diagnostic")
		}
	}
}
