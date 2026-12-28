package control

import (
	"encoding/json"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// Keep the field order and decimal-string integers of dsga-service-recovery.
// Recreate its intent fingerprint without sending journal bytes or token data
// through the operations table. No tenant-supplied action or target is accepted.
type recoveryOwnerBinding struct {
	VM       string        `json:"vm_uid"`
	Compute  string        `json:"compute_id"`
	Boot     dsgapi.Uint64 `json:"pg_boot_id"`
	Epoch    dsgapi.Uint64 `json:"owner_epoch"`
	Holder   string        `json:"holder_sha256"`
	Sequence dsgapi.Uint64 `json:"sequence"`
	Journal  string        `json:"journal_sha256"`
}

func (b recoveryOwnerBinding) plan(selector string) string {
	plan := struct {
		Target   recoveryOwnerBinding      `json:"target"`
		Action   dsgapi.CoordinationAction `json:"action"`
		Selector string                    `json:"selector"`
	}{b, dsgapi.CoordinationRecoverServiceLifecycle, selector}
	raw, _ := json.Marshal(plan)
	return digest(string(raw))
}

// The private archive retains the canonical pre-write journal and this index.
// Journal is the SHA256 of that exact JSON, not a path, VM name or ConfigMap.
// The installer must durably save both before reserving the endpoint.
type recoveryArchiveIndex struct {
	Generation string               `json:"generation_sha256"`
	Original   recoveryOwnerBinding `json:"original"`
	Lease      string               `json:"lease_uid"`
	Agent      string               `json:"agent_uid"`
	Runner     string               `json:"runner_uid"`
	Selection  string               `json:"selection_uid"`
	Policy     string               `json:"selection_sha256"`
}

func (a recoveryArchiveIndex) fingerprint() string {
	raw, _ := json.Marshal(a)
	return digest(string(raw))
}

func (a recoveryArchiveIndex) matches(r recoveryReservation) bool {
	for _, uid := range []string{a.Lease, a.Agent, a.Runner, a.Selection} {
		if dsgapi.ValidateID(uid, "recovery identity") != nil {
			return false
		}
	}
	b := a.Original
	return a.Generation == r.Generation.report(recoveryConflicts{}).GenerationSHA256 &&
		a.fingerprint() == r.Archive && recoveryDigestValid(a.Policy) &&
		b.VM == r.Generation.VM && b.Compute == r.Generation.Compute && b.Boot != 0 &&
		b.Epoch != 0 && b.Sequence != 0 && recoveryDigestValid(b.Journal) && recoveryDigestValid(b.Holder) &&
		b.plan(r.Selector) == r.Plan
}

// Accept only the read-only inspector's final report, never the immediate
// write response. A digest only binds the evidence. The API must independently
// observe the same current journal under the archived Owner and generation.
type recoveryOriginalReceipt struct {
	Status   string        `json:"status"`
	Plan     string        `json:"plan_sha256"`
	Journal  string        `json:"journal_sha256"`
	Sequence dsgapi.Uint64 `json:"sequence"`
}

func originalRecoveryReceipt(raw []byte, r recoveryReservation, a recoveryArchiveIndex) (recoveryOriginalReceipt, error) {
	var v recoveryOriginalReceipt
	if _, err := r.payload(); err != nil || !a.matches(r) ||
		dsgapi.UnmarshalObjectBounded(raw, &v, 4096, 16) != nil ||
		v.Status != "original_confirmed" || v.Plan != r.Plan || !recoveryDigestValid(v.Journal) ||
		v.Journal == a.Original.Journal || v.Sequence <= a.Original.Sequence {
		return recoveryOriginalReceipt{}, errRecoveryReserved
	}
	return v, nil
}

func (v recoveryOriginalReceipt) matchesOwner(a recoveryArchiveIndex, current recoveryArchiveIndex) bool {
	if current.Original.Journal != v.Journal || current.Original.Sequence != v.Sequence {
		return false
	}
	// Only the journal and its sequence may advance. A replacement lease,
	// process, Agent, selection, policy or Runner invalidates the observation.
	current.Original.Journal = a.Original.Journal
	current.Original.Sequence = a.Original.Sequence
	return current == a
}

func (v recoveryOriginalReceipt) digest() string {
	raw, _ := json.Marshal(v)
	return digest(string(raw))
}
