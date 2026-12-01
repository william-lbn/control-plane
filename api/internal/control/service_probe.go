package control

import "time"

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
	LatestStage       string     `json:"latest_stage"`
	TLSState          string     `json:"tls_state"`
	SQLState          string     `json:"sql_state"`
	PublicClientState string     `json:"public_client_state"`
}

func projectServiceProbe(items []record, cutoff time.Time) endpointServiceProbe {
	view := endpointServiceProbe{Source: "dsga_worker_proxy_statistics_v1", QueryCutoff: cutoff,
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
		if cutoff.Sub(*view.LatestSampleAt) > 90*time.Second {
			view.Freshness = "stale"
		}
	}
	return view
}
