package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// SQLWakeRequest contains no password or verifier. The opaque ticket belongs
// to one authenticated proxy connection and must never enter logs or caches.
type SQLWakeRequest struct {
	Endpoint string `json:"endpointish"`
	Session  string `json:"session_id"`
	Role     string `json:"role"`
	Ticket   string `json:"ticket"`
}

type SQLWakeCheck struct {
	Request SQLWakeRequest    `json:"request"`
	Binding ManagedSQLBinding `json:"binding"`
	Access  string            `json:"access_sha256"`
}

type SQLWakeReply struct {
	Ticket  string `json:"ticket,omitempty"`
	Pending bool   `json:"pending,omitempty"`
	Ready   bool   `json:"ready,omitempty"`
}

type SQLWakeBroker func(context.Context, SQLWakeCheck) (SQLWakeReply, error)

// The Proxy reads the exact projected bytes once at startup. Keep this
// listener bound to the same immutable bytes. The compatibility endpoint
// still reloads its own credential, so check for later aliasing as well.
func sqlWakeToken(raw string) bool {
	if len(raw) < 32 || len(raw) > 4096 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 33 || raw[i] > 126 {
			return false
		}
	}
	return true
}

// Use a different bearer from the compatibility listener. Do not expose
// control hooks or metrics on the proxy-facing service.
func NewSQLWakeListener(config Config, kube Kubernetes, logger *slog.Logger, token Credential, broker SQLWakeBroker) (http.Handler, error) {
	original, err := config.ProxyToken.read()
	if err != nil {
		return nil, err
	}
	legacy := config.ProxyToken
	value := token.Value
	if token.File != "" {
		raw, err := os.ReadFile(token.File)
		if err != nil || value != "" {
			return nil, errManagedSQLRoute
		}
		value = string(raw)
	}
	if !sqlWakeToken(value) || value == original || broker == nil {
		return nil, errManagedSQLRoute
	}
	config.ProxyToken = Credential{Value: value}
	config.SQLWake = broker
	service, err := New(config, kube, logger)
	if err != nil {
		return nil, err
	}
	handler := service.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || !strings.HasPrefix(r.URL.Path, "/cplane/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		current, oldErr := legacy.read()
		hook, hookErr := config.HookToken.read()
		if oldErr != nil || hookErr != nil || current == value || hook == value {
			reply(w, http.StatusServiceUnavailable, map[string]any{"error": "credential_unavailable"})
			return
		}
		handler.ServeHTTP(w, r)
	}), nil
}

var sqlSession = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
var sqlTicket = regexp.MustCompile("^[A-Za-z0-9_-]+$")

func (q SQLWakeRequest) Valid(resume bool) bool {
	if q.Role != "app_owner" || !selectorName.MatchString(q.Endpoint) || !strings.HasPrefix(q.Endpoint, "ep-") ||
		!sqlSession.MatchString(q.Session) || q.Session == "00000000-0000-0000-0000-000000000000" {
		return false
	}
	if !resume {
		return q.Ticket == ""
	}
	return len(q.Ticket) <= 4096 && sqlTicket.MatchString(q.Ticket)
}

func (q SQLWakeCheck) Valid() bool {
	return q.Binding.Validate() == nil && managedSQLHash.MatchString(q.Access) &&
		q.Request.Valid(q.Request.Ticket != "") && q.Request.Endpoint == "ep-"+strings.TrimPrefix(q.Binding.EndpointID, "ep_")
}

// nil is the inherited policy, [] is explicit deny-all. Never normalize these
// into one another, including when comparing the old and successor routes.
func SQLWakeAccessSHA256(verifier string, allowed []string) string {
	raw, _ := json.Marshal([]any{"dsga/sql-wake/access/v1", verifier, allowed})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func sqlWakeHeaders(r *http.Request, session string) bool {
	return r.TLS != nil && len(r.Header.Values("Authorization")) == 1 &&
		len(r.Header.Values("X-Neon-DSGA-Wake")) == 1 && r.Header.Get("X-Neon-DSGA-Wake") == "v1" &&
		len(r.Header.Values("X-Request-ID")) == 1 && r.Header.Get("X-Request-ID") == session
}

// Signing an observation performs no writes. Only a separate POST from the
// authenticated Proxy, after the IP check and password exchange, can submit it.
func (s *Server) managedAccess(w http.ResponseWriter, r *http.Request, key, role string, item route, values url.Values, live bool) {
	q := SQLWakeRequest{Endpoint: key, Role: role, Session: values.Get("session_id")}
	if s.config.SQLWake == nil || r.Method != http.MethodGet || !q.Valid(false) || len(values["session_id"]) != 1 ||
		!sqlWakeHeaders(r, q.Session) {
		s.unavailable(w, "managed_route", errManagedSQLRoute)
		return
	}
	proof, err := s.checkSQLWake(r.Context(), q, item)
	w.Header().Set("Cache-Control", "no-store")
	if err == nil && proof.Pending && !proof.Ready && proof.Ticket == "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	q.Ticket = proof.Ticket
	if err != nil || proof.Pending || live != proof.Ready || !q.Valid(!live) || !s.sameLogin(r.Context(), key, item) {
		s.unavailable(w, "managed_route", errManagedSQLRoute)
		return
	}
	allowed := item.AllowedIPs
	if allowed == nil {
		allowed = []string{"0.0.0.0/0"}
	}
	body := map[string]any{"role_secret": item.Verifier, "allowed_ips": allowed}
	if !live {
		body["dsga_wake_ticket"] = q.Ticket
	}
	reply(w, 200, body)
}

// Cold requests use a separate bounded pool, never the endpoint lock or the
// warm wake pool. The Worker needs those for its own sql_probe_via_proxy.
func (s *Server) checkSQLWake(ctx context.Context, q SQLWakeRequest, item route) (SQLWakeReply, error) {
	b, err := s.managedSQLBinding(q.Endpoint, item)
	check := SQLWakeCheck{Request: q, Binding: b, Access: SQLWakeAccessSHA256(item.Verifier, item.AllowedIPs)}
	if err != nil || !check.Valid() || item.State != "" && item.State != "active" && item.State != "ready" && item.State != "suspended" ||
		item.Verifier == "" || item.Roles[q.Role] != item.Verifier || item.AllowedIPs != nil && len(item.AllowedIPs) == 0 {
		return SQLWakeReply{}, errManagedSQLRoute
	}
	select {
	case s.sqlWakeSlots <- struct{}{}:
		defer func() { <-s.sqlWakeSlots }()
	default:
		return SQLWakeReply{}, errManagedSQLRoute
	}
	return s.config.SQLWake(ctx, check)
}

func decodeSQLWakeRequest(raw []byte) (SQLWakeRequest, bool) {
	var q SQLWakeRequest
	var fields map[string]json.RawMessage
	if dsgapi.ValidateJSON(raw, 8192, 32) != nil || json.Unmarshal(raw, &fields) != nil ||
		len(fields) != 4 || fields["endpointish"] == nil || fields["session_id"] == nil || fields["role"] == nil || fields["ticket"] == nil ||
		dsgapi.UnmarshalObject(raw, &q) != nil || !q.Valid(true) {
		return SQLWakeRequest{}, false
	}
	return q, true
}

// sameRoute only compares physical routing. A login also depends on the
// current verifier and the exact IP policy admitted by the original lookup.
func (s *Server) sameLogin(ctx context.Context, key string, expected route) bool {
	routes, err := s.routes(ctx)
	if err != nil {
		return false
	}
	current, ok := routes[key]
	if !ok || current.State != expected.State || current.Roles["app_owner"] != expected.Verifier {
		return false
	}
	actual, e := s.managedSQLBinding(key, current)
	before, f := s.managedSQLBinding(key, expected)
	return e == nil && f == nil && actual == before &&
		SQLWakeAccessSHA256(current.Verifier, current.AllowedIPs) == SQLWakeAccessSHA256(expected.Verifier, expected.AllowedIPs)
}

func (s *Server) resumeSQL(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.authorized(w, r, s.config.ProxyToken) {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	q, ok := decodeSQLWakeRequest(raw)
	if err != nil || !ok || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/json" || !sqlWakeHeaders(r, q.Session) {
		reply(w, 400, map[string]any{"error": "invalid_wake"})
		return
	}
	routes, err := s.routes(r.Context())
	if err != nil {
		s.unavailable(w, "routes", err)
		return
	}
	item := routes[q.Endpoint]
	result, err := s.checkSQLWake(r.Context(), q, item)
	if err != nil || result.Ticket != "" || result.Pending == result.Ready {
		s.unavailable(w, "sql_resume", errManagedSQLRoute)
		return
	}
	if result.Pending {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	// The broker confirmed this exact successor. The normal GET wake_compute
	// will repeat the live checks before returning the route to the Proxy.
	if s.validateManagedSQLRoute(r.Context(), q.Endpoint, item) != nil || !s.sameLogin(r.Context(), q.Endpoint, item) {
		s.unavailable(w, "sql_successor", errManagedSQLRoute)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
