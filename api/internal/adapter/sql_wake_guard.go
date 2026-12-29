package adapter

import (
	"net/http"
	"net/url"
)

type managedLoginDecision uint8

const (
	managedLoginDeny managedLoginDecision = iota
	managedLoginLive
	managedLoginReadyOnly
	managedLoginChallenge
)

// The Worker authenticates control_probe through a normal Proxy GET after
// publishing the route, before the transaction marking the endpoint active.
// It needs the live checks and its own verifier, but must never start a VM.
func managedLoginPolicy(probeOnly, broker, live, negotiated bool, role string) managedLoginDecision {
	switch {
	case probeOnly && broker:
		return managedLoginDeny
	case !probeOnly && !broker && live:
		return managedLoginLive
	case negotiated:
		if broker && role == "app_owner" {
			return managedLoginChallenge
		}
	case !live:
		return managedLoginDeny
	case role == "control_probe":
		return managedLoginLive
	case broker:
		return managedLoginReadyOnly
	}
	return managedLoginDeny
}

// A non-negotiating Proxy still sends its real session_id and X-Request-ID.
// Ask only about the live route's primary binding, with no incoming ticket.
// Never submit a resume or expose a returned challenge to this caller.
func (s *Server) readyManagedLogin(r *http.Request, values url.Values, key, role string, item route) bool {
	q := SQLWakeRequest{Endpoint: key, Session: values.Get("session_id"), Role: item.Role}
	if r.Method != http.MethodGet || r.TLS == nil || len(r.Header.Values("Authorization")) != 1 ||
		len(values["session_id"]) != 1 || len(r.Header.Values("X-Request-ID")) != 1 ||
		r.Header.Get("X-Request-ID") != q.Session || !q.Valid(false) || item.Roles[role] == "" {
		return false
	}
	status, err := s.checkSQLWake(r.Context(), q, item)
	if err != nil || status != (SQLWakeReply{Ready: true}) {
		return false
	}
	// The broker may have waited across a revocation or a route replacement.
	// Check the requested login itself as well as the primary credential.
	routes, err := s.routes(r.Context())
	if err != nil {
		return false
	}
	current, ok := routes[key]
	if !ok || !sameManagedLoginCredentials(item, current, role) {
		return false
	}
	before, err := s.managedSQLBinding(key, item)
	if err != nil {
		return false
	}
	now, err := s.managedSQLBinding(key, current)
	return err == nil && before == now
}

func sameManagedLoginCredentials(before, after route, role string) bool {
	return before.State == after.State && before.Role == after.Role &&
		before.Verifier != "" && before.Verifier == before.Roles[before.Role] &&
		before.Verifier == after.Verifier && after.Verifier == after.Roles[after.Role] &&
		before.Roles[role] != "" && before.Roles[role] == after.Roles[role] &&
		SQLWakeAccessSHA256(before.Verifier, before.AllowedIPs) == SQLWakeAccessSHA256(after.Verifier, after.AllowedIPs)
}
