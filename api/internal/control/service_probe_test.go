package control

import (
	"crypto/tls"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestDSGAServiceProbeWindow(t *testing.T) {
	now := time.Now().UTC()
	older := now.Add(-4 * time.Minute)
	latest := now.Add(-20 * time.Second)
	rows := []record{
		{"sampled_at": older, "probe_stage": "sql_bound"},
		{"sampled_at": latest, "probe_stage": "tls_rejected"},
		{"sampled_at": now, "probe_stage": nil},
		{"sampled_at": now.Add(time.Second), "probe_stage": "sql_bound_verified_tls"},
	}
	view := projectServiceProbe(rows, now, serviceProbePolicy{})
	if view.SampleCount != 2 || view.BoundSQLCount != 1 || !view.LastBoundSQLAt.Equal(older) || !view.LatestSampleAt.Equal(latest) || view.TLSState != "verification_failed" || view.SQLState != "not_reached" || view.PublicClientState != "not_collected" || view.Freshness != "fresh" {
		t.Fatalf("unexpected projection: %#v", view)
	}
	legacy := projectServiceProbe(rows[:1], now, serviceProbePolicy{})
	if legacy.Freshness != "stale" || legacy.TLSState != "unknown" || legacy.SQLState != "bound_query_succeeded" {
		t.Fatalf("legacy: %#v", legacy)
	}
	empty := projectServiceProbe(nil, now, serviceProbePolicy{})
	if empty.LatestSampleAt != nil || empty.LastBoundSQLAt != nil || empty.Freshness != "no_sample" || empty.SampleCount != 0 || empty.StaleAfterSeconds != 90 || empty.ThresholdSource != "worker_interval_default" {
		t.Fatalf("empty: %#v", empty)
	}
}

func TestDSGAServiceProbeStageEvidence(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct{ stage, tls, sql string }{
		{"sql_bound_verified_tls", "verified", "bound_query_succeeded"},
		{"sql_bound_tls", "established", "bound_query_succeeded"},
		{"authentication_rejected", "unknown", "authentication_rejected"},
		{"source_unavailable", "unknown", "unknown"},
		{"not_attempted", "unknown", "not_attempted"},
		{"connect_unconfirmed", "unknown", "unknown"},
	} {
		v := projectServiceProbe([]record{{"sampled_at": now, "probe_stage": tc.stage}}, now, serviceProbePolicy{})
		if v.TLSState != tc.tls || v.SQLState != tc.sql {
			t.Fatalf("%s: %#v", tc.stage, v)
		}
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{sqlExecutionError{"connect", &tls.CertificateVerificationError{Err: errors.New("detail")}}, "tls_rejected"},
		{sqlExecutionError{"connect", &pgconn.PgError{Code: "28P01", Message: "private role"}}, "authentication_rejected"},
		{sqlExecutionError{"connect", io.EOF}, "connect_unconfirmed"},
		{sqlExecutionError{"rows", io.EOF}, "query_unconfirmed"},
		{errors.New("private diagnostic"), "source_unavailable"},
	} {
		if got := serviceProbeFailure(tc.err); got != tc.want {
			t.Fatalf("classification %q, want %q", got, tc.want)
		}
	}
}

func TestDSGAServiceProbeSiteExpiry(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		raw, source string
		seconds     int
	}{
		{"", "worker_interval_default", 90},
		{"12", "site_configuration", 12},
		{"90", "site_configuration", 90},
		{"240", "site_configuration", 240},
	} {
		policy, err := parseServiceProbePolicy(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		rows := []record{{"sampled_at": now.Add(-time.Duration(tc.seconds) * time.Second), "probe_stage": "connect_unconfirmed"}}
		view := projectServiceProbe(rows, now, policy)
		if view.Freshness != "fresh" || view.SampleCount != 1 || view.TLSState != "unknown" || view.SQLState != "unknown" || view.StaleAfterSeconds != tc.seconds || view.ThresholdSource != tc.source {
			t.Fatalf("inclusive %q: %#v", tc.raw, view)
		}
		if got := projectServiceProbe(rows, now.Add(time.Nanosecond), policy).Freshness; got != "stale" {
			t.Fatalf("%q: sample past the threshold was %q", tc.raw, got)
		}
	}
	for _, raw := range []string{"0", "-1", "2.5", "90s", "2147483648"} {
		if _, err := parseServiceProbePolicy(raw); err == nil {
			t.Errorf("accepted invalid threshold %q", raw)
		}
	}
}
