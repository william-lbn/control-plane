package control

import (
	"net/http"

	"github.com/google/uuid"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
)

const (
	dsgaPrewarmPath             = "/dsg/v1/cache/prewarm"
	dsgaPrewarmStatusPath       = dsgaPrewarmPath + "/status"
	dsgaPrewarmCancelPath       = dsgaPrewarmPath + "/cancel"
	dsgaPrewarmProviderPlanPath = dsgaPrewarmPath + "/provider-plan"
	dsgaPrewarmOwnerAnnotation  = "internal.autoscaling.neon.tech/dsga-prewarm-v1"
)

type dsgaPrewarmIntent struct {
	ProtocolVersion uint32     `json:"protocol_version"`
	Origin          string     `json:"origin"`
	Key             dsgapi.Key `json:"key"`
}

type dsgaPrewarmCheckpoint struct {
	ProtocolVersion uint32            `json:"protocol_version"`
	Incarnation     string            `json:"incarnation"`
	Intent          dsgaPrewarmIntent `json:"intent"`
	Phase           string            `json:"phase"`
}

func isDSGAPrewarmPath(path string) bool {
	return path == dsgaPrewarmPath || path == dsgaPrewarmStatusPath || path == dsgaPrewarmCancelPath ||
		path == dsgaPrewarmProviderPlanPath
}

func decodeDSGAPrewarmIntent(raw []byte, intent *dsgaPrewarmIntent) bool {
	if _, err := dsgaArrayExactObject(raw, "protocol_version", "origin", "key"); err != nil || dsgaTokenObject(raw, intent) != nil {
		return false
	}
	process, err := uuid.Parse(intent.Origin)
	return err == nil && process != uuid.Nil && process.String() == intent.Origin &&
		intent.ProtocolVersion == 1 && intent.Key.Validate() == nil
}

// The original Owner commits a bounded per-lifecycle checkpoint to the same VM
// before an effect can reach Compute. The management gateway has read access
// to that record through its existing VM/Lease/credentials gate.
func validDSGAPrewarmProxy(method, path string, raw []byte, claims dsgaProxyClaims, state journal.Model, checkpoint string) bool {
	instance := state.PGInstance
	if claims.Scope != "compute_ctl:dsga" || instance == nil || instance.VMUID != claims.VMUID ||
		instance.ComputeInstanceID != claims.ComputeInstanceID || state.Owner.Epoch != claims.IssuerEpoch {
		return false
	}
	if path == dsgaPrewarmPath && method == http.MethodGet {
		return len(raw) == 0
	}
	var intent dsgaPrewarmIntent
	if method != http.MethodPost || len(raw) > 2048 || len(checkpoint) > 2048 || !decodeDSGAPrewarmIntent(raw, &intent) ||
		intent.Key.Instance != *instance || intent.Key.IssuerEpoch > claims.IssuerEpoch {
		return false
	}
	object, err := dsgaArrayExactObject([]byte(checkpoint), "protocol_version", "incarnation", "intent", "phase")
	var record dsgaPrewarmCheckpoint
	if err != nil || !decodeDSGAPrewarmIntent(object["intent"], &record.Intent) || dsgaTokenObject([]byte(checkpoint), &record) != nil ||
		record.ProtocolVersion != 1 || record.Incarnation != state.Incarnation || record.Intent != intent {
		return false
	}
	switch path {
	case dsgaPrewarmPath, dsgaPrewarmProviderPlanPath:
		return record.Phase == "dispatch_pending" && intent.Key.IssuerEpoch == claims.IssuerEpoch &&
			state.Active == nil && state.ServiceClosure == nil && !state.MigrationBlocksResources() &&
			(state.InitialHeld != nil || state.BudgetHeld != nil || state.CapacityHeld != nil)
	case dsgaPrewarmStatusPath:
		switch record.Phase {
		case "dispatch_pending", "admitted", "running", "cancel_pending", "stop_requested", "local_exited":
			return true
		}
	case dsgaPrewarmCancelPath:
		return record.Phase == "cancel_pending" || record.Phase == "stop_requested"
	}
	return false
}
