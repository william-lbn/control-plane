package control

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
	"github.com/william-lbn/control-plane/api/internal/adapter"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const serviceProbeThresholdEnv = "NEON_SERVICE_PROBE_STALE_AFTER_SECONDS"

// Zero selects the original three collection periods. A site can explicitly
// select the same threshold and still see its configuration as the source.
type serviceProbePolicy struct {
	siteSeconds int
}

func parseServiceProbePolicy(raw string) (serviceProbePolicy, error) {
	if raw == "" {
		return serviceProbePolicy{}, nil
	}
	seconds, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || seconds < 1 {
		return serviceProbePolicy{}, fmt.Errorf("%s must be a positive 32-bit integer in seconds", serviceProbeThresholdEnv)
	}
	return serviceProbePolicy{siteSeconds: int(seconds)}, nil
}

func (p serviceProbePolicy) threshold() (time.Duration, string) {
	if p.siteSeconds > 0 {
		return time.Duration(p.siteSeconds) * time.Second, "site_configuration"
	}
	return 3 * monitorSampleInterval, "worker_interval_default"
}

// Only the original selected endpoint, credential, tenant, timeline and VM
// checks in sampleDSGAStats can produce a bound SQL success.
func serviceProbeFailure(err error) string {
	f := classifySQLFailure(err)
	switch f.stage {
	case "connect":
		switch f.class {
		case "tls_verification":
			return "tls_rejected"
		case "authentication":
			return "authentication_rejected"
		default:
			return "connect_unconfirmed"
		}
	case "session", "query", "rows":
		return "query_unconfirmed"
	default:
		return "source_unavailable"
	}
}

type endpointServiceProbe struct {
	Source            string     `json:"source"`
	QueryCutoff       time.Time  `json:"query_cutoff"`
	LatestSampleAt    *time.Time `json:"latest_sample_at"`
	LastBoundSQLAt    *time.Time `json:"last_bound_sql_at"`
	SampleCount       int        `json:"sample_count"`
	BoundSQLCount     int        `json:"bound_sql_count"`
	Freshness         string     `json:"freshness"`
	StaleAfterSeconds int        `json:"stale_after_seconds"`
	ThresholdSource   string     `json:"threshold_source"`
	LatestStage       string     `json:"latest_stage"`
	TLSState          string     `json:"tls_state"`
	SQLState          string     `json:"sql_state"`
	PublicClientState string     `json:"public_client_state"`
}

func projectServiceProbe(items []record, cutoff time.Time, policy serviceProbePolicy) endpointServiceProbe {
	threshold, source := policy.threshold()
	view := endpointServiceProbe{Source: "dsga_worker_proxy_statistics_v1", QueryCutoff: cutoff,
		StaleAfterSeconds: int(threshold / time.Second), ThresholdSource: source,
		Freshness: "no_sample", LatestStage: "no_sample", TLSState: "unknown", SQLState: "unknown", PublicClientState: "not_collected"}
	// metrics returns endpoint-scoped rows ordered by their database insertion timestamp.
	for _, item := range items {
		stage, _ := item["probe_stage"].(string)
		stage, _, _ = strings.Cut(stage, ":")
		at, ok := item["sampled_at"].(time.Time)
		if stage == "" || !ok || at.After(cutoff) {
			continue
		}
		tlsState, sqlState := "unknown", "unknown"
		switch stage {
		case "sql_bound_verified_tls", "sql_bound_tls", "sql_bound":
			sqlState = "bound_query_succeeded"
			if stage == "sql_bound_verified_tls" {
				tlsState = "verified"
			} else if stage == "sql_bound_tls" {
				tlsState = "established"
			}
			view.BoundSQLCount++
			view.LastBoundSQLAt = &at
		case "tls_rejected":
			tlsState, sqlState = "verification_failed", "not_reached"
		case "authentication_rejected":
			sqlState = "authentication_rejected"
		case "query_unconfirmed", "connect_unconfirmed", "source_unavailable":
		case "not_attempted":
			sqlState = "not_attempted"
		default:
			continue
		}
		view.SampleCount++
		view.LatestSampleAt, view.LatestStage, view.TLSState, view.SQLState = &at, stage, tlsState, sqlState
	}
	if view.LatestSampleAt != nil {
		view.Freshness = "fresh"
		if cutoff.Sub(*view.LatestSampleAt) > threshold {
			view.Freshness = "stale"
			view.unconfirmSuccess()
		}
	}
	return view
}

func (v *endpointServiceProbe) unconfirmSuccess() {
	if v.SQLState == "bound_query_succeeded" {
		v.LatestStage, v.TLSState, v.SQLState = "source_unavailable", "unknown", "unknown"
	}
}

// Store opaque digests in the internal stage only. The selection digest
// covers the native boot observed during this sample. The API can rebind
// the sample to the metadata generation without contacting the Compute.
func probeGeneration(operation, vm, runner, selection string, boot time.Time) string {
	witness := fmt.Sprintf("%x", sha256.Sum256([]byte(runner+"\x00"+selection)))
	return witness + ":" + probeBinding(operation, vm, witness, boot)
}

func probeBinding(operation, vm, witness string, boot time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"v2", operation, vm, witness, strconv.FormatInt(boot.UnixMicro(), 10)}, "\x00")))
	return fmt.Sprintf("%x", sum)
}

func checkedProbeHistory(items []record, cutoff time.Time, policy serviceProbePolicy) endpointServiceProbe {
	view := projectServiceProbe(items, cutoff, policy)
	if view.SQLState != "bound_query_succeeded" {
		return view
	}
	// The sample is historical. A later change of admission or Runner within
	// the same VM is observed on the next collection, never inferred here.
	last := items[len(items)-1]
	boot, _ := last["probe_boot"].(time.Time)
	vm, _ := last["probe_vm"].(string)
	op, _ := last["probe_operation"].(string)
	stage, _ := last["probe_stage"].(string)
	_, digest, _ := strings.Cut(stage, ":")
	witness, binding, _ := strings.Cut(digest, ":")
	at := *view.LatestSampleAt
	if last["observed_state"] != "active" || last["sampled_at"] != at ||
		(len(items) > 1 && items[len(items)-2]["sampled_at"] == at) ||
		boot.IsZero() || boot.After(at) || vm == "" || op == "" || len(witness) != 64 ||
		binding != probeBinding(op, vm, witness, boot) {
		view.unconfirmSuccess()
	}
	return view
}

// Reuse the bound secret and clients from sampleDSGAStats. This observation
// is read-only and does not establish a second SQL session.
func (s *server) sampledAdmissionOpen(ctx context.Context, clients kubernetes.Interface, e *dsgaEndpointRuntime,
	credentials *core.Secret, runner string, selected runtimeselection.Selection) bool {
	project, id, uid := e.Payload.ProjectID, e.Payload.EndpointID, e.VMUID
	name := e.binding().Name
	cfg, err := clients.CoreV1().Secrets(e.Plan.Namespace).Get(ctx, name+"-config", metav1.GetOptions{})
	if err != nil || string(cfg.UID) != e.ConfigUID || cfg.Immutable == nil || !*cfg.Immutable {
		return false
	}
	var serviceUID, sqlUID string
	if err = s.db.QueryRow(ctx, `SELECT m.service_uid,p.service_uid FROM dsga_creation_services m
 JOIN dsga_creation_services p ON p.operation_id=m.operation_id AND p.vm_uid=m.vm_uid
 WHERE m.operation_id=$1 AND m.vm_uid=$2 AND m.service_kind='management' AND p.service_kind='postgres'`,
		e.Operation, uid).Scan(&serviceUID, &sqlUID); err != nil {
		return false
	}
	in := managedSQLRouteInput{ProtocolVersion: 1, ManagementServiceUID: serviceUID, Binding: adapter.ManagedSQLBinding{ProtocolVersion: 1, Namespace: e.Plan.Namespace, ProjectID: project,
		EndpointID: id, BranchID: e.Payload.BranchID, TenantID: e.Payload.TenantID, TimelineID: e.Payload.TimelineID,
		VMUID: uid, Incarnation: e.Plan.Incarnation, ComputeInstanceID: e.Plan.ComputeInstanceID, ConfigSecretUID: e.ConfigUID,
		ConfigSHA256: managedSQLDigest(cfg.Data["config.json"]), SecretDataSHA256: managedSQLDataDigest(cfg.Data), CredentialSecretUID: string(credentials.UID), CredentialDataSHA256: managedSQLDataDigest(credentials.Data), ServiceUID: sqlUID}}
	source, err := readManagedSQLRouteSource(ctx, s.kube, in)
	if err != nil || source.vm.Status.PodName != runner {
		return false
	}
	client := newDSGAProxy(nil).observer
	defer client.CloseIdleConnections()
	fact, err := observeManagedSQLNative(ctx, client, in, source)
	return err == nil && fact.validate(e.Payload, e.Plan, uid) == nil &&
		fact.Observed.Instance == selected.Instance && fact.Observed.AdmissionOpen
}
