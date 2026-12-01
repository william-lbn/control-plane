package control

import (
	"fmt"
	"strconv"
	"time"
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
		}
	}
	return view
}
