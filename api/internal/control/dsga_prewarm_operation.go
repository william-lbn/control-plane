package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

const dsgaPrewarmOperationAction = "prewarm_resumed_endpoint_dsga_v1"

var errDSGAPrewarmOperationChanged = errors.New("original resumed endpoint prewarm operation changed")

type dsgaPrewarmOperationIntent struct {
	ProtocolVersion uint32 `json:"protocol_version"`
	Operation       string `json:"operation_id"`
	Project         string `json:"project_id"`
	Endpoint        string `json:"endpoint_id"`
	Runtime         string `json:"runtime_operation_id"`
	VMUID           string `json:"vm_uid"`
	ConfigUID       string `json:"config_uid"`
	Incarnation     string `json:"incarnation"`
}

func (i dsgaPrewarmOperationIntent) validate() bool {
	for _, id := range []string{i.Operation, i.Project, i.Endpoint, i.Runtime, i.VMUID, i.ConfigUID} {
		if dsgapi.ValidateID(id, "prewarm identity") != nil {
			return false
		}
	}
	return i.ProtocolVersion == 1 && i.Operation != i.Runtime && dsgapi.ValidateIncarnation(i.Incarnation) == nil
}

type dsgaPrewarmOperationFact struct {
	ManualAuthorization bool                         `json:"manual_authorization,omitempty"`
	CancelRequested     bool                         `json:"cancel_requested,omitempty"`
	BackingSHA256       string                       `json:"backing_sha256,omitempty"`
	Intent              dsgaPrewarmOperationIntent   `json:"intent"`
	BranchID            string                       `json:"branch_id,omitempty"`
	Stage               string                       `json:"stage"`
	OriginalKey         *dsgapi.Key                  `json:"original_key,omitempty"`
	OriginalOrigin      string                       `json:"original_origin,omitempty"`
	ProviderPlan        *dsgaPrewarmWorkerPlan       `json:"provider_plan,omitempty"`
	FrozenRequestSHA256 string                       `json:"frozen_request_sha256,omitempty"`
	StartReceipt        *dsgapi.PrewarmReceipt       `json:"start_receipt,omitempty"`
	ComputeExit         *dsgaPrewarmComputeExit      `json:"compute_exit,omitempty"`
	ProviderDrain       []dsgaPrewarmProviderReceipt `json:"provider_drain,omitempty"`
	ProviderDrainSHA256 string                       `json:"provider_drain_sha256,omitempty"`
}

func (f dsgaPrewarmOperationFact) validate() bool {
	if !f.Intent.validate() || f.BranchID != "" && dsgapi.ValidateID(f.BranchID, "original prewarm branch") != nil {
		return false
	}
	if f.StartReceipt != nil && (f.ProviderPlan == nil || f.StartReceipt.Validate(f.ProviderPlan.Intent) != nil || f.StartReceipt.State == "unknown") {
		return false
	}
	if f.ComputeExit != nil && (f.Stage != "stopping" && f.Stage != "providers_drained" || !f.ComputeExit.matches(f)) ||
		len(f.ProviderDrain) != 0 && f.Stage != "providers_drained" {
		return false
	}
	if f.Stage == "queued" {
		return f.OriginalKey == nil && f.OriginalOrigin == "" && f.ProviderPlan == nil &&
			f.FrozenRequestSHA256 == "" && f.ProviderDrainSHA256 == ""
	}
	id, err := dsgapi.PrewarmOperationID(f.Intent.Operation)
	if err != nil || f.OriginalKey == nil || f.OriginalKey.Validate() != nil ||
		f.OriginalKey.OperationID != id || f.OriginalKey.Instance.VMUID != f.Intent.VMUID {
		return false
	}
	if f.Stage == "owner_selected" {
		return f.OriginalOrigin == "" && f.ProviderPlan == nil &&
			f.FrozenRequestSHA256 == "" && f.ProviderDrainSHA256 == ""
	}
	intent := dsgapi.PrewarmIntent{ProtocolVersion: 1, Origin: f.OriginalOrigin, Key: *f.OriginalKey}
	if intent.Validate() != nil {
		return false
	}
	if f.Stage == "provider_planning" {
		return f.ProviderPlan == nil && f.FrozenRequestSHA256 == "" && f.ProviderDrainSHA256 == ""
	}
	if f.ProviderPlan == nil || f.ProviderPlan.Intent != intent || f.ProviderPlan.validate() != nil {
		return false
	}
	switch f.Stage {
	case "provider_planned", "provider_registered":
		return f.FrozenRequestSHA256 == "" && f.ProviderDrainSHA256 == "" && f.StartReceipt == nil
	case "dispatch_requested", "dispatch_frozen":
		return canonicalPrewarmDigest(f.FrozenRequestSHA256) && f.ProviderDrainSHA256 == "" && f.StartReceipt == nil
	case "watching":
		return canonicalPrewarmDigest(f.FrozenRequestSHA256) && f.ProviderDrainSHA256 == "" && f.StartReceipt != nil
	case "stopping":
		return canonicalPrewarmDigest(f.FrozenRequestSHA256) && f.ProviderDrainSHA256 == ""
	case "providers_drained":
		return canonicalPrewarmDigest(f.FrozenRequestSHA256) && f.ComputeExit != nil && f.matchesProviderDrain()
	default:
		return false
	}
}

func nextDSGAPrewarmOperationFact(old, next dsgaPrewarmOperationFact) bool {
	if old.ManualAuthorization != next.ManualAuthorization || old.CancelRequested != next.CancelRequested || old.BackingSHA256 != "" && old.BackingSHA256 != next.BackingSHA256 || !old.validate() || !next.validate() || old.Intent != next.Intent || old.BranchID != next.BranchID ||
		old.OriginalKey != nil && (next.OriginalKey == nil || *old.OriginalKey != *next.OriginalKey) ||
		old.OriginalOrigin != "" && old.OriginalOrigin != next.OriginalOrigin ||
		old.FrozenRequestSHA256 != "" && old.FrozenRequestSHA256 != next.FrozenRequestSHA256 ||
		old.StartReceipt != nil && (next.StartReceipt == nil || old.StartReceipt.State != next.StartReceipt.State) ||
		old.ComputeExit != nil && (next.ComputeExit == nil || *old.ComputeExit != *next.ComputeExit) {
		return false
	}
	if old.ProviderPlan != nil {
		if next.ProviderPlan == nil {
			return false
		}
		before, _ := json.Marshal(old.ProviderPlan)
		after, _ := json.Marshal(next.ProviderPlan)
		if !bytes.Equal(before, after) {
			return false
		}
	}
	if old.Stage == "dispatch_frozen" {
		return next.Stage == "watching" || next.Stage == "stopping" && next.StartReceipt == nil
	}
	if old.Stage == "stopping" && next.Stage == "stopping" {
		return old.ComputeExit == nil && next.ComputeExit != nil
	}
	following := map[string]string{
		"queued": "owner_selected", "owner_selected": "provider_planning", "provider_planning": "provider_planned",
		"provider_planned":    "provider_registered",
		"provider_registered": "dispatch_requested", "dispatch_requested": "dispatch_frozen",
		"watching": "stopping", "stopping": "providers_drained",
	}
	return following[old.Stage] == next.Stage
}

// freezeDSGAPrewarmOperation advances the original persisted operation under
// the standard Worker lease. A stopped endpoint can still record evidence for
// its old runtime, but cannot acquire a new prewarm dispatch authorization.
func (s *server) freezeDSGAPrewarmOperation(ctx context.Context, worker string, old, next dsgaPrewarmOperationFact) error {
	if !nextDSGAPrewarmOperationFact(old, next) {
		return errDSGAPrewarmOperationChanged
	}
	intent := old.Intent
	previous, err := json.Marshal(old)
	if err != nil {
		return err
	}
	proposed, err := json.Marshal(next)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := assertDSGAPrewarmLease(ctx, tx, intent.Operation, worker); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE operations p SET payload=$1::jsonb
 FROM endpoints e
 JOIN operations r ON r.resource_id=e.id AND r.project_id=e.project_id
 JOIN dsga_creation_bindings b ON b.operation_id=r.id
 WHERE p.id=$2 AND p.action=$3 AND p.resource_type='endpoint_prewarm'
 AND p.project_id=e.project_id AND p.resource_id=e.id AND p.payload=$4::jsonb
 AND e.project_id=$5 AND e.id=$6
 AND (e.dsga_runtime_operation_id=r.id AND e.state='active' AND e.deleted_at IS NULL OR $12::boolean)
 AND r.id=$7 AND r.action=$8 AND r.state='succeeded'
 AND b.vm_uid=$9 AND b.config_uid=$10
 AND r.payload->'dsga_creation'->>'incarnation'=$11 AND ($13='' OR e.branch_id=$13)`,
		string(proposed), intent.Operation, dsgaPrewarmOperationAction, string(previous), intent.Project,
		intent.Endpoint, intent.Runtime, dsgaResumeAction, intent.VMUID, intent.ConfigUID, intent.Incarnation,
		next.Stage == "stopping" || next.Stage == "providers_drained", old.BranchID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errDSGAPrewarmOperationChanged
	}
	return tx.Commit(ctx)
}
