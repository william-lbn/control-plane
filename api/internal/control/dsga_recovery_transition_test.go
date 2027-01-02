package control

import (
	"bytes"
	"encoding/json"
	"testing"
)

func transitionInput(t *testing.T, inspect bool) (recoveryReservation, recoveryArchiveIndex, []byte) {
	t.Helper()
	r, a, report := recoveryReceiptFixture(recoveryInputForTest())
	encode := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	in := recoveryTransition{Generation: encode(r.Generation), Index: encode(a), Operation: r.Operation, Request: r.Request, Plan: r.Plan, Selector: r.Selector}
	if inspect {
		in.Inspected = encode(report)
	}
	return r, a, encode(in)
}

func TestRecoveryTransitionEvidence(t *testing.T) {
	for _, mode := range []string{"reserve", "claim", "settle", "recorded"} {
		withReport := mode == "settle" || mode == "recorded"
		r, a, raw := transitionInput(t, withReport)
		got, archive, inspected, err := parseRecoveryTransition(mode, r.Actor, raw)
		if err != nil || r != got || archive != a || withReport != (len(inspected) > 0) {
			t.Fatalf("binding %s", mode)
		}
		_, _, other := transitionInput(t, !withReport)
		if _, _, _, err := parseRecoveryTransition(mode, r.Actor, other); err == nil {
			t.Fatalf("mixed transition %s", mode)
		}
	}
}

func TestRecoveryTransitionRejectsRebinding(t *testing.T) {
	r, a, raw := transitionInput(t, false)
	for _, p := range [][2]string{
		{r.Selector, digest("different")},
		{a.Original.VM, "alternate"},
		{r.Generation.Incarnation, "00000000000000000000000000000000"},
		{"\"owner_epoch\":", "\"owner_epoch\":\"7\",\"owner_epoch\":"},
		{"\"pg_boot_id\":", "\"pg_boot_id\":null,\"pg_boot_id\":"},
		{"\"lease_uid\":", "\"lease_uid\":\"duplicate\",\"lease_uid\":"},
		{"\"operation_id\":", "\"actor_id\":\"other\",\"operation_id\":"},
		{"\"sequence\":", "\"Sequence\":"},
		{"\"holder_sha256\":", "\"extra\":1,\"holder_sha256\":"},
	} {
		updated := bytes.Replace(raw, []byte(p[0]), []byte(p[1]), 1)
		if bytes.Equal(updated, raw) {
			t.Fatalf("unchanged case %s", p[0])
		}
		if _, _, _, err := parseRecoveryTransition("claim", r.Actor, updated); err == nil {
			t.Fatal("changed identity")
		}
	}
}
func TestRecoveryTransitionRejectsReplayModes(t *testing.T) {
	r, _, raw := transitionInput(t, true)
	for _, mode := range []string{"", "apply", "retry", "recover", "claim", "reserve"} {
		if _, _, _, err := parseRecoveryTransition(mode, r.Actor, raw); err == nil {
			t.Fatal(mode)
		}
	}
	if _, _, _, err := parseRecoveryTransition("recorded", "", raw); err == nil {
		t.Fatal("missing installation actor")
	}
	if _, _, _, err := parseRecoveryTransition("settle", r.Actor, bytes.Repeat([]byte(" "), RecoveryTransitionMaxBytes+1)); err == nil {
		t.Fatal("size")
	}
	invalid := bytes.Replace(raw, []byte("original_confirmed"), []byte("owner_serving"), 1)
	if _, _, _, err := parseRecoveryTransition("settle", r.Actor, invalid); err == nil {
		t.Fatal("write response accepted")
	}
}
