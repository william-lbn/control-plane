package adapter

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSQLWakeRequestScope(t *testing.T) {
	q := SQLWakeRequest{Endpoint: "ep-user", Session: "66add011-10ea-49c8-bc16-f965bd30bbb5", Role: "app_owner"}
	if !q.Valid(false) || q.Valid(true) {
		t.Fatal("a proof request cannot resume")
	}
	q.Ticket = "aB19_0-2"
	if q.Valid(false) || !q.Valid(true) {
		t.Fatal("ticket must be presented only after authentication")
	}
	for _, change := range []func(*SQLWakeRequest){
		func(p *SQLWakeRequest) { p.Session = "00000000-0000-0000-0000-000000000000" },
		func(p *SQLWakeRequest) { p.Session = strings.ToUpper(p.Session) },
		func(p *SQLWakeRequest) { p.Role = "control_probe" },
		func(p *SQLWakeRequest) { p.Role = "app_reader" },
		func(p *SQLWakeRequest) { p.Endpoint = "ep_user" },
		func(p *SQLWakeRequest) { p.Endpoint = "ep-user/other" },
		func(p *SQLWakeRequest) { p.Ticket = "x+1=" },
		func(p *SQLWakeRequest) { p.Ticket = strings.Repeat("x", 4097) },
	} {
		copy := q
		change(&copy)
		if copy.Valid(true) {
			t.Fatal("invalid request admitted")
		}
	}
}

func TestSQLWakeRequestWire(t *testing.T) {
	q := SQLWakeRequest{Endpoint: "ep-user", Session: "66add011-10ea-49c8-bc16-f965bd30bbb5", Role: "app_owner", Ticket: "test-opaque"}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := decodeSQLWakeRequest(raw)
	if !ok || got != q {
		t.Fatal("wire round trip")
	}
	for _, suffix := range []string{`,"session_id":"second"}`, `,"role":"app_owner"}`, `,"extra":1}`, `}{}`} {
		if _, ok := decodeSQLWakeRequest([]byte(string(raw[:len(raw)-1]) + suffix)); ok {
			t.Fatal("ambiguous body admitted")
		}
	}
}

func TestSQLWakeAccessBindsIPPolicy(t *testing.T) {
	seen := map[string]bool{}
	for _, ips := range [][]string{nil, {}, {"0.0.0.0/0"}, {"10.0.0.0/8"}, {"::1/128"}} {
		h := SQLWakeAccessSHA256("one", ips)
		if seen[h] || h == SQLWakeAccessSHA256("two", ips) {
			t.Fatal("role or policy not bound")
		}
		seen[h] = true
	}
}
