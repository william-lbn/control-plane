package control

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// Pure contract data. It does not stand in for a journal or live authority.
func recoveryReceiptFixture(g recoveryGeneration) (recoveryReservation, recoveryArchiveIndex, recoveryOriginalReceipt) {
	b := recoveryOwnerBinding{VM: g.VM, Compute: g.Compute, Boot: 9007199254740993, Epoch: 7,
		Holder: strings.Repeat("1", 64), Sequence: 9007199254740995, Journal: strings.Repeat("2", 64)}
	index := recoveryArchiveIndex{Generation: g.report(recoveryConflicts{}).GenerationSHA256, Original: b,
		Lease: "lease-1", Agent: "agent-1", Runner: "runner-1", Selection: "selection-1", Policy: strings.Repeat("4", 64)}
	selector := strings.Repeat("3", 64)
	r := recoveryReservation{Generation: g, Operation: "op_recover", Actor: "user_a", Request: "req_a",
		Plan: b.plan(selector), Selector: selector, Archive: index.fingerprint()}
	return r, index, recoveryOriginalReceipt{Status: "original_confirmed", Plan: r.Plan, Journal: strings.Repeat("5", 64), Sequence: b.Sequence + 3}
}

func TestRecoveryOriginalReceiptWire(t *testing.T) {
	r, a, v := recoveryReceiptFixture(recoveryInputForTest())
	// Canonical AutoScaling intent, including decimal uint64 strings beyond
	// JS integer precision. A field-order or wire-format drift must fail CI.
	if r.Plan != "973efd99329b44e4945a0d9b3dccff02c7e52406109c82cb2b52d87417e2202c" {
		t.Fatal("Owner plan changed")
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	got, err := originalRecoveryReceipt(append(raw, '\n'), r, a)
	if err != nil || got != v {
		t.Fatal("original receipt rejected")
	}
	for _, bad := range [][]byte{
		bytes.Replace(raw, []byte("original_confirmed"), []byte("owner_serving"), 1),
		bytes.Replace(raw, []byte("original_confirmed"), []byte("inspect_original"), 1),
		bytes.Replace(raw, []byte(v.Plan), []byte(digest("other")), 1),
		bytes.Replace(raw, []byte(v.Journal), []byte(a.Original.Journal), 1),
		bytes.Replace(raw, []byte(v.Journal), bytes.Repeat([]byte("0"), 64), 1),
		bytes.Replace(raw, []byte(`"9007199254740998"`), []byte("9007199254740998"), 1),
		bytes.Replace(raw, []byte("9007199254740998"), []byte("9007199254740995"), 1),
		bytes.Replace(raw, []byte(`"sequence"`), []byte(`"Sequence"`), 1),
		append([]byte(`{"status":"original_confirmed",`), raw[1:]...),
		append([]byte(`{"action":"dispatch",`), raw[1:]...),
		append(bytes.Clone(raw), []byte("{}")...),
		append(bytes.Clone(raw), bytes.Repeat([]byte(" "), 4096)...),
	} {
		if _, err := originalRecoveryReceipt(bad, r, a); err == nil {
			t.Fatal("unconfirmed, stale or ambiguous result accepted")
		}
	}
}

func TestRecoveryArchiveAndPlanBinding(t *testing.T) {
	r, a, v := recoveryReceiptFixture(recoveryInputForTest())
	raw, _ := json.Marshal(v)
	for _, mutate := range []func(*recoveryReservation){
		func(x *recoveryReservation) { x.Generation.Config += "x" },
		func(x *recoveryReservation) { x.Generation.Operation += "x" },
		func(x *recoveryReservation) { x.Archive = digest("another archive") },
		func(x *recoveryReservation) { x.Selector = digest("another selector") },
		func(x *recoveryReservation) { x.Operation = x.Generation.Operation },
	} {
		other := r
		mutate(&other)
		if _, err := originalRecoveryReceipt(raw, other, a); err == nil {
			t.Fatal("changed reservation")
		}
	}
	other := a
	other.Original.Boot++
	r.Archive = other.fingerprint()
	if _, err := originalRecoveryReceipt(raw, r, other); err == nil {
		t.Fatal("rehashed archive overrode plan")
	}
}

func TestRecoveryIndependentOwnerMatch(t *testing.T) {
	_, a, v := recoveryReceiptFixture(recoveryInputForTest())
	current := a
	current.Original.Sequence = v.Sequence
	current.Original.Journal = v.Journal
	if !v.matchesOwner(a, current) || v.matchesOwner(a, a) {
		t.Fatal("journal advancement")
	}
	for _, mutate := range []func(*recoveryArchiveIndex){
		func(x *recoveryArchiveIndex) { x.Generation = digest("new generation") },
		func(x *recoveryArchiveIndex) { x.Lease += "x" },
		func(x *recoveryArchiveIndex) { x.Agent += "x" },
		func(x *recoveryArchiveIndex) { x.Runner += "x" },
		func(x *recoveryArchiveIndex) { x.Selection += "x" },
		func(x *recoveryArchiveIndex) { x.Policy = digest("new policy") },
		func(x *recoveryArchiveIndex) { x.Original.VM += "x" },
		func(x *recoveryArchiveIndex) { x.Original.Compute += "x" },
		func(x *recoveryArchiveIndex) { x.Original.Boot++ },
		func(x *recoveryArchiveIndex) { x.Original.Epoch++ },
		func(x *recoveryArchiveIndex) { x.Original.Holder = digest("replacement") },
		func(x *recoveryArchiveIndex) { x.Original.Sequence++ },
		func(x *recoveryArchiveIndex) { x.Original.Journal = digest("another journal") },
	} {
		other := current
		mutate(&other)
		if v.matchesOwner(a, other) {
			t.Fatal("changed independent observation")
		}
	}
}

func TestRecoveryStoredReceiptIsDigestOnly(t *testing.T) {
	r, a, v := recoveryReceiptFixture(recoveryInputForTest())
	result, err := v.resultPayload(r)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := r.payload()
	var want, got map[string]string
	if json.Unmarshal(before, &want) != nil || json.Unmarshal(result, &got) != nil ||
		len(got) != len(want)+1 || got["verified_owner_receipt_sha256"] != v.digest() {
		t.Fatal("receipt storage contract")
	}
	for k, original := range want {
		if got[k] != original {
			t.Fatal("reservation changed")
		}
	}
	for _, private := range []string{a.Agent, a.Lease, a.Runner, a.Original.Journal, a.Original.Holder, v.Journal} {
		if bytes.Contains(result, []byte(private)) {
			t.Fatal("private field copied to result")
		}
	}
	v.Status = "owner_serving"
	if _, err := v.resultPayload(r); err == nil {
		t.Fatal("write reply treated as confirmation")
	}
}
