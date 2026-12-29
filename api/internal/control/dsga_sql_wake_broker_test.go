package control

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/william-lbn/control-plane/api/internal/adapter"
)

func sqlWakeTicketInputs() adapter.SQLWakeCheck {
	return adapter.SQLWakeCheck{
		Request: adapter.SQLWakeRequest{Role: "app_owner", Endpoint: "ep-a", Session: "66add011-10ea-49c8-bc16-f965bd30bbb5"},
		Binding: adapter.ManagedSQLBinding{
			ProtocolVersion: 1, Namespace: "site", ProjectID: "prj_a", EndpointID: "ep_a", BranchID: "br_a",
			TenantID: strings.Repeat("a", 32), TimelineID: strings.Repeat("b", 32), VMUID: "old", Incarnation: strings.Repeat("1", 32),
			ComputeInstanceID: "ci", ConfigSecretUID: "original", ServiceUID: "old-service", CredentialSecretUID: "logical",
			SecretDataSHA256: strings.Repeat("1", 64), ConfigSHA256: strings.Repeat("2", 64), CredentialDataSHA256: strings.Repeat("3", 64),
			NativeInitializationSHA256: strings.Repeat("4", 64),
		}, Access: adapter.SQLWakeAccessSHA256("original", nil)}
}

func TestSQLWakeTicketScope(t *testing.T) {
	if _, err := newSQLWakeSeal(nil); err == nil {
		t.Fatal("missing key accepted")
	}
	box, err := newSQLWakeSeal(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	b := sqlWakeBroker{seal: box, budget: 30 * time.Second}
	now := time.Unix(100000, 0)
	q := sqlWakeTicketInputs()
	o := dsgaSQLWakeObservation{ProjectID: q.Binding.ProjectID, EndpointID: q.Binding.EndpointID, Version: 2, SuspensionID: "op_idle"}
	ticket, err := b.issue(q, o, now)
	if err != nil {
		t.Fatal(err)
	}
	q.Request.Ticket = ticket
	got, err := b.open(q, now.Add(time.Second))
	if err != nil || got.Observation != o || got.Previous != q.Binding {
		t.Fatal("cannot recover the original generation", err)
	}
	for _, when := range []time.Time{now.Add(-time.Millisecond), now.Add(b.budget)} {
		if _, err := b.open(q, when); err == nil {
			t.Fatal("ticket accepted outside its lifetime")
		}
	}
	for _, edit := range []func(*adapter.SQLWakeCheck){
		func(p *adapter.SQLWakeCheck) { p.Request.Ticket = p.Request.Ticket[:len(p.Request.Ticket)-2] },
		func(p *adapter.SQLWakeCheck) { p.Request.Session = "77add011-10ea-49c8-bc16-f965bd30bbb5" },
		func(p *adapter.SQLWakeCheck) { p.Binding.ServiceUID = "different" },
		func(p *adapter.SQLWakeCheck) { p.Binding.CredentialSecretUID = "rotated" },
		func(p *adapter.SQLWakeCheck) { p.Access = adapter.SQLWakeAccessSHA256("original", []string{}) },
		func(p *adapter.SQLWakeCheck) { p.Request.Role = "control_probe" },
	} {
		copy := q
		edit(&copy)
		if _, err := b.open(copy, now); err == nil {
			t.Fatal("foreign session, route or access policy accepted")
		}
	}
	next := q
	next.Binding.VMUID = "new"
	next.Binding.ServiceUID = "new-service"
	next.Binding.Incarnation = strings.Repeat("2", 32)
	next.Binding.ConfigSecretUID = "new-config"
	next.Binding.SecretDataSHA256 = strings.Repeat("a", 64)
	next.Binding.ConfigSHA256 = strings.Repeat("b", 64)
	if _, err := b.open(next, now); err != nil {
		t.Fatal("physical successor with original logical identity rejected", err)
	}
	next.Binding.TimelineID = strings.Repeat("e", 32)
	if _, err := b.open(next, now); err == nil {
		t.Fatal("swapped timeline admitted")
	}
}

func TestSQLWakeStatusNeedsPublishedGeneration(t *testing.T) {
	for _, row := range []struct {
		state                        string
		current, old, pending, ready bool
	}{
		{"queued", false, true, true, false}, {"running", false, false, true, false}, {"retry_wait", false, true, true, false},
		{"succeeded", true, false, false, true}, {"succeeded", false, true, true, false},
		{"succeeded", true, true, false, false}, {"succeeded", false, false, false, false},
		{"failed", false, true, false, false}, {"cancelled", false, true, false, false}, {"running", true, false, false, false},
	} {
		result, err := sqlWakeStatus(row.state, row.current, row.old)
		if result.Ready != row.ready || result.Pending != row.pending || (err == nil) != (row.pending || row.ready) {
			t.Fatalf("invalid result for %+v", row)
		}
	}
}

func TestSQLWakeAccessStatus(t *testing.T) {
	for _, row := range []struct {
		state         string
		live, pending bool
		action        string
	}{
		{"suspended", true, false, "prove"}, {"suspended", false, false, "prove"},
		{"suspended", true, true, "wait"}, {"suspended", false, true, "wait"},
		{"active", true, false, "ready"}, {"active", false, false, "reject"},
		{"active", true, true, "reject"}, {"deleted", true, false, "reject"},
		{"suspending", true, false, "reject"},
	} {
		result, done, err := sqlWakeAccessStatus(row.state, row.live, row.pending)
		action := "reject"
		switch {
		case err != nil:
		case !done:
			action = "prove"
		case result.Pending && !result.Ready:
			action = "wait"
		case result.Ready && !result.Pending:
			action = "ready"
		}
		if action != row.action || result.Ticket != "" {
			t.Fatalf("unexpected pre-auth decision %s for %+v", action, row)
		}
	}
}

func TestSQLWakeTransportBoundaries(t *testing.T) {
	if !sqlWakeDNS("broker.team.svc.cluster.local") {
		t.Fatal("valid service DNS name rejected")
	}
	for _, name := range []string{"127.0.0.1", "*.svc", "broker.a/b", "a:4", "a.b@c", "a.b.", "http://a.b", "a..b", "a.-b"} {
		if sqlWakeDNS(name) {
			t.Fatal("invalid peer name", name)
		}
	}
	if name, err := sqlWakePort("4123"); err != nil || name != ":4123" {
		t.Fatal("invalid bind")
	}
	for _, p := range []string{"", "0", "-1", "1234/health", "001", "65536", "*"} {
		if _, err := sqlWakePort(p); err == nil {
			t.Fatal("invalid port accepted", p)
		}
	}
}

// Exercise both broker queries on the same PostgreSQL records as admission,
// including the interval where a second client is still pre-authentication.
func TestSQLWakeProgressIntegration(t *testing.T) {
	ctx, s, o := dsgaSQLWakeAdmissionFixture(t)
	previous := adapter.ManagedSQLBinding{ProjectID: o.ProjectID, EndpointID: o.EndpointID, BranchID: o.BranchID, TenantID: o.TenantID,
		TimelineID: o.TimelineID, VMUID: o.VMUID, ConfigSecretUID: o.ConfigUID, ServiceUID: o.ServiceUID,
		Incarnation: o.Incarnation, ComputeInstanceID: o.ComputeInstanceID}
	ticket := sqlWakeTicket{Observation: o, Previous: previous}
	for _, admitted := range []bool{false, true} {
		if admitted {
			if id, err := s.admitDSGASQLWake(ctx, o); err != nil || id == "" {
				t.Fatal("cannot admit original operation", err)
			}
		}
		access, done, err := s.sqlWakeAccessProgress(ctx, previous)
		if err != nil || done != admitted || access.Pending != admitted || access.Ready || access.Ticket != "" {
			t.Fatal("pre-authentication observation", err)
		}
		progress, found, err := s.sqlWakeProgress(ctx, ticket, previous)
		if err != nil || found != admitted || progress.Pending != admitted || progress.Ready || progress.Ticket != "" {
			t.Fatal("original operation observation", err)
		}
	}
}
