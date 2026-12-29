package adapter

import "testing"

func TestSQLWakeManagedLoginGuard(t *testing.T) {
	// Compatibility before rollout, guarded HTTP, dedicated TLS.
	for _, tc := range []struct {
		label                           string
		probeOnly, broker, live, header bool
		owner, customer, probe          managedLoginDecision
	}{
		{"disabled live", false, false, true, false, managedLoginLive, managedLoginLive, managedLoginLive},
		{"disabled live with header", false, false, true, true, managedLoginLive, managedLoginLive, managedLoginLive},
		{"disabled retired", false, false, false, false, managedLoginDeny, managedLoginDeny, managedLoginDeny},
		{"HTTP live", true, false, true, false, managedLoginDeny, managedLoginDeny, managedLoginLive},
		{"HTTP retired", true, false, false, false, managedLoginDeny, managedLoginDeny, managedLoginDeny},
		{"HTTP header", true, false, true, true, managedLoginDeny, managedLoginDeny, managedLoginDeny},
		{"TLS normal live", false, true, true, false, managedLoginReadyOnly, managedLoginReadyOnly, managedLoginLive},
		{"TLS normal retired", false, true, false, false, managedLoginDeny, managedLoginDeny, managedLoginDeny},
		{"TLS negotiated live", false, true, true, true, managedLoginChallenge, managedLoginDeny, managedLoginDeny},
		{"TLS negotiated retired", false, true, false, true, managedLoginChallenge, managedLoginDeny, managedLoginDeny},
		{"conflicting modes", true, true, true, true, managedLoginDeny, managedLoginDeny, managedLoginDeny},
	} {
		t.Run(tc.label, func(t *testing.T) {
			for login, want := range map[string]managedLoginDecision{"app_owner": tc.owner, "app_reader": tc.customer, "control_probe": tc.probe} {
				if got := managedLoginPolicy(tc.probeOnly, tc.broker, tc.live, tc.header, login); got != want {
					t.Errorf("unexpected admission for %s, got %d want %d", login, got, want)
				}
			}
		})
	}
}

func TestSQLWakeManagedLoginRevocation(t *testing.T) {
	live := func() route {
		return route{State: "active", Role: "app_owner", Verifier: "primary", Roles: map[string]string{
			"app_owner": "primary", "app_reader": "reader", "control_probe": "probe",
		}}
	}
	before := live()
	if !sameManagedLoginCredentials(before, live(), "app_reader") || sameManagedLoginCredentials(before, live(), "absent") {
		t.Fatal("expected only the original login")
	}
	for label, change := range map[string]func(*route){
		"revoked":    func(r *route) { delete(r.Roles, "app_reader") },
		"changed":    func(r *route) { r.Roles["app_reader"] = "replacement" },
		"primary":    func(r *route) { r.Roles[r.Role] = "replacement"; r.Verifier = "replacement" },
		"blocked":    func(r *route) { r.AllowedIPs = []string{} },
		"restricted": func(r *route) { r.AllowedIPs = []string{"192.0.2.0/24"} },
		"retired":    func(r *route) { r.State = "suspended" },
	} {
		after := live()
		change(&after)
		if sameManagedLoginCredentials(before, after, "app_reader") {
			t.Fatal("accepted a stale login", label)
		}
	}
}
