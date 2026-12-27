package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/google/uuid"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	dsgaPrewarmPath             = "/dsg/v1/cache/prewarm"
	dsgaPrewarmStatusPath       = dsgaPrewarmPath + "/status"
	dsgaPrewarmCancelPath       = dsgaPrewarmPath + "/cancel"
	dsgaPrewarmProviderPlanPath = dsgaPrewarmPath + "/provider-plan"
	dsgaPrewarmScopedStartPath  = dsgaPrewarmPath + "/scoped-start"
	dsgaPrewarmOwnerAnnotation  = "internal.autoscaling.neon.tech/dsga-prewarm-v1"
	dsgaPrewarmScopedStartLimit = 80 << 10
)

type dsgaPrewarmIntent struct {
	ProtocolVersion uint32     `json:"protocol_version"`
	Origin          string     `json:"origin"`
	Key             dsgapi.Key `json:"key"`
}

type dsgaPrewarmCheckpoint struct {
	ProtocolVersion uint32               `json:"protocol_version"`
	Incarnation     string               `json:"incarnation"`
	Intent          dsgaPrewarmIntent    `json:"intent"`
	Phase           string               `json:"phase"`
	ProviderPlanSHA string               `json:"provider_plan_sha256,omitempty"`
	Result          dsgapi.PrewarmResult `json:"result,omitempty,omitzero"`
	ProviderBodySHA string               `json:"provider_request_sha256,omitempty"`
}

// 仅转交读结果协议的明确协商。旧调用者继续接收严格的原结构。
func forwardPrewarmResultVersion(dst http.Header, r *http.Request) {
	const header = "X-Neon-Prewarm-Result"
	if r.Method == http.MethodPost && (r.URL.Path == dsgaPrewarmStatusPath || r.URL.Path == dsgaPrewarmCancelPath) {
		if values := r.Header.Values(header); len(values) == 1 && values[0] == "1" {
			dst.Set(header, "1")
		}
	}
}

func isDSGAPrewarmPath(path string) bool {
	return path == dsgaPrewarmPath || path == dsgaPrewarmStatusPath || path == dsgaPrewarmCancelPath ||
		path == dsgaPrewarmProviderPlanPath || path == dsgaPrewarmScopedStartPath
}

func canonicalPrewarmDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	raw, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(raw) == value
}

func decodeDSGAPrewarmIntent(raw []byte, intent *dsgaPrewarmIntent) bool {
	if _, err := dsgaArrayExactObject(raw, "protocol_version", "origin", "key"); err != nil || dsgaTokenObject(raw, intent) != nil {
		return false
	}
	process, err := uuid.Parse(intent.Origin)
	return err == nil && process != uuid.Nil && process.String() == intent.Origin &&
		intent.ProtocolVersion == 1 && intent.Key.Validate() == nil
}

func prewarmScopedRouteShape(endpoints, credentials json.RawMessage) bool {
	var routes []json.RawMessage
	var tickets [][]string
	if json.Unmarshal(endpoints, &routes) != nil || len(routes) == 0 || len(routes) > 128 ||
		json.Unmarshal(credentials, &tickets) != nil || len(tickets) == 0 || len(tickets) > 8 {
		return false
	}
	for _, route := range routes {
		fields, err := dsgaArrayExactObject(route, "host", "port")
		var host string
		var port uint16
		if err != nil || json.Unmarshal(fields["host"], &host) != nil ||
			len(validation.IsDNS1123Subdomain(host)) != 0 ||
			json.Unmarshal(fields["port"], &port) != nil || port == 0 {
			return false
		}
		for _, label := range strings.Split(host, ".") {
			if len(validation.IsDNS1123Label(label)) != 0 {
				return false
			}
		}
	}
	for _, row := range tickets {
		if len(row) != len(routes) {
			return false
		}
	}
	return true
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
	if method != http.MethodPost || len(checkpoint) > 2048 {
		return false
	}
	var intent dsgaPrewarmIntent
	var scopedPlan string
	if path == dsgaPrewarmScopedStartPath {
		if len(raw) > dsgaPrewarmScopedStartLimit || dsgapi.ValidateJSON(raw, dsgaPrewarmScopedStartLimit, 2048) != nil {
			return false
		}
		body, err := dsgaArrayExactObject(raw, "intent", "operation_digest", "provider_endpoints", "worker_credentials")
		if err != nil || !decodeDSGAPrewarmIntent(body["intent"], &intent) ||
			json.Unmarshal(body["operation_digest"], &scopedPlan) != nil || !canonicalPrewarmDigest(scopedPlan) ||
			!prewarmScopedRouteShape(body["provider_endpoints"], body["worker_credentials"]) {
			return false
		}
	} else if len(raw) > 2048 || !decodeDSGAPrewarmIntent(raw, &intent) {
		return false
	}
	if intent.Key.Instance != *instance || intent.Key.IssuerEpoch > claims.IssuerEpoch {
		return false
	}
	var record dsgaPrewarmCheckpoint
	if dsgaTokenObject([]byte(checkpoint), &record) != nil ||
		record.ProtocolVersion != 1 || record.Incarnation != state.Incarnation || record.Intent != intent {
		return false
	}
	fields := []string{"protocol_version", "incarnation", "intent", "phase"}
	if record.ProviderPlanSHA != "" || record.ProviderBodySHA != "" {
		if !canonicalPrewarmDigest(record.ProviderPlanSHA) || !canonicalPrewarmDigest(record.ProviderBodySHA) {
			return false
		}
		fields = append(fields, "provider_plan_sha256", "provider_request_sha256")
	}
	if record.Result != (dsgapi.PrewarmResult{}) {
		if record.Phase != "local_exited" || record.Result.Validate() != nil {
			return false
		}
		fields = append(fields, "result")
	}
	object, err := dsgaArrayExactObject([]byte(checkpoint), fields...)
	if err != nil || !decodeDSGAPrewarmIntent(object["intent"], &record.Intent) {
		return false
	}
	canDispatch := intent.Key.IssuerEpoch == claims.IssuerEpoch && state.Active == nil && state.ServiceClosure == nil &&
		!state.MigrationBlocksResources() && (state.InitialHeld != nil || state.BudgetHeld != nil || state.CapacityHeld != nil)
	switch path {
	case dsgaPrewarmPath:
		return record.Phase == "dispatch_pending" && record.ProviderPlanSHA == "" && canDispatch
	case dsgaPrewarmProviderPlanPath:
		return record.Phase == "provider_planning" && record.ProviderPlanSHA == "" && canDispatch
	case dsgaPrewarmScopedStartPath:
		digest := sha256.Sum256(raw)
		return record.Phase == "provider_dispatch_pending" && canDispatch &&
			record.ProviderPlanSHA == scopedPlan && record.ProviderBodySHA == hex.EncodeToString(digest[:])
	case dsgaPrewarmStatusPath:
		switch record.Phase {
		case "dispatch_pending", "provider_dispatch_pending", "admitted", "running", "cancel_pending", "stop_requested", "local_exited":
			return true
		}
	case dsgaPrewarmCancelPath:
		return record.Phase == "cancel_pending" || record.Phase == "stop_requested"
	}
	return false
}
