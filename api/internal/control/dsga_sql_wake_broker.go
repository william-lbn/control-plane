package control

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/william-lbn/control-plane/api/internal/adapter"
)

var errSQLWake = errors.New("managed SQL wake unavailable")

// Tickets are bound to a single proxy connection and a retired generation.
// They do not grant project edit access and cannot be used on public APIs.
type sqlWakeTicket struct {
	Observation dsgaSQLWakeObservation
	Previous    adapter.ManagedSQLBinding
	Issued      int64
	Expires     int64
}

type sqlWakeBroker struct {
	api    *server
	seal   cipher.AEAD
	budget time.Duration
}

func sqlWakeSession(q adapter.SQLWakeCheck) []byte {
	b, _ := json.Marshal([]string{"dsga/sql-wake/v1", q.Request.Endpoint, q.Request.Session, q.Request.Role, q.Access})
	return b
}

func newSQLWakeSeal(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errSQLWake
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errSQLWake
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (b *sqlWakeBroker) issue(q adapter.SQLWakeCheck, proof dsgaSQLWakeObservation, now time.Time) (string, error) {
	if !q.Valid() || q.Request.Ticket != "" {
		return "", errSQLWake
	}
	raw, err := json.Marshal(sqlWakeTicket{Observation: proof, Previous: q.Binding, Issued: now.UnixMilli(), Expires: now.Add(b.budget).UnixMilli()})
	if err != nil {
		return "", errSQLWake
	}
	token := base64.RawURLEncoding.EncodeToString(b.seal.Seal(nil, nil, raw, sqlWakeSession(q)))
	if len(token) > 4096 {
		return "", errSQLWake
	}
	return token, nil
}

func (b *sqlWakeBroker) open(q adapter.SQLWakeCheck, now time.Time) (sqlWakeTicket, error) {
	var t sqlWakeTicket
	if !q.Valid() || q.Request.Ticket == "" {
		return t, errSQLWake
	}
	box, err := base64.RawURLEncoding.Strict().DecodeString(q.Request.Ticket)
	if err != nil {
		return t, errSQLWake
	}
	raw, err := b.seal.Open(nil, nil, box, sqlWakeSession(q))
	if err != nil || json.Unmarshal(raw, &t) != nil || now.UnixMilli() < t.Issued ||
		now.UnixMilli() >= t.Expires || t.Expires-t.Issued != b.budget.Milliseconds() ||
		t.Previous.Validate() != nil || t.Previous != q.Binding && (!managedSQLSuccessorIdentity(t.Previous, q.Binding) || t.Previous.ServiceUID == q.Binding.ServiceUID) {
		return sqlWakeTicket{}, errSQLWake
	}
	return t, nil
}

// commitDSGAResume publishes active, the new version and runtime ID in the
// transaction that finishes the seven steps. Never infer readiness from a
// route appearing: the Worker publishes the route before its own SQL probe.
func (s *server) sqlWakeProgress(ctx context.Context, t sqlWakeTicket, binding adapter.ManagedSQLBinding) (adapter.SQLWakeReply, bool, error) {
	old := t.Observation
	var state string
	var current bool
	err := s.db.QueryRow(ctx, `SELECT r.state, COALESCE(
 e.state='active' AND e.version=$5::bigint+1 AND e.dsga_runtime_operation_id=r.id
 AND r.finished_at IS NOT NULL AND r.lease_owner IS NULL AND r.lease_expires_at IS NULL
 AND b.vm_uid=$6 AND b.config_uid=$7 AND b.incarnation=$8 AND b.compute_instance_id=$9
 AND v.service_uid=$10, false)
 FROM operations r
 JOIN endpoints e ON e.id=r.resource_id AND e.project_id=r.project_id
 JOIN projects p ON p.id=e.project_id AND p.tenant_id=$11 AND p.state='ready' AND p.deleted_at IS NULL
 JOIN organizations org ON org.id=p.org_id AND org.state='active'
 JOIN branches br ON br.id=e.branch_id AND br.project_id=p.id AND br.timeline_id=$12
 AND br.state='ready' AND br.deleted_at IS NULL AND br.expires_at IS NULL
 LEFT JOIN dsga_creation_bindings b ON b.operation_id=r.id
 LEFT JOIN dsga_creation_services v ON v.operation_id=r.id AND v.vm_uid=b.vm_uid AND v.service_kind='postgres'
 WHERE r.project_id=$1 AND r.resource_type='endpoint' AND r.resource_id=$2
 AND e.branch_id=$3 AND e.deleted_at IS NULL AND e.endpoint_type='read_write'
 AND r.action='resume_endpoint_dsga_v1' AND r.payload->>'resume_from'=$4
 AND NOT (r.payload ? 'resume_replaces')`,
		old.ProjectID, old.EndpointID, old.BranchID, old.SuspensionID, old.Version,
		binding.VMUID, binding.ConfigSecretUID, binding.Incarnation, binding.ComputeInstanceID, binding.ServiceUID, old.TenantID, old.TimelineID).Scan(&state, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return adapter.SQLWakeReply{}, false, nil
	}
	if err != nil {
		return adapter.SQLWakeReply{}, false, err
	}
	result, err := sqlWakeStatus(state, current, t.Previous == binding)
	return result, true, err
}

func sqlWakeStatus(state string, current, previous bool) (adapter.SQLWakeReply, error) {
	switch state {
	case "queued", "running", "retry_wait":
		if !current {
			return adapter.SQLWakeReply{Pending: true}, nil
		}
	case "succeeded":
		if current && !previous {
			return adapter.SQLWakeReply{Ready: true}, nil
		}
		// The route was read immediately before publication. Retry the same ticket.
		if previous && !current {
			return adapter.SQLWakeReply{Pending: true}, nil
		}
	}
	return adapter.SQLWakeReply{}, errSQLWake
}

func (b *sqlWakeBroker) check(ctx context.Context, q adapter.SQLWakeCheck) (adapter.SQLWakeReply, error) {
	s := b.api
	if !q.Valid() || !dsgaAutoSuspensionEnabled() || os.Getenv("NEON_DSGA_SUSPENSION_ENABLED") != "true" ||
		q.Binding.Namespace != s.kube.namespace {
		return adapter.SQLWakeReply{}, errSQLWake
	}
	if q.Request.Ticket == "" {
		// A new VM may already exist. Wait for the same in-flight operation
		// instead of treating it as an absent VM or returning an early verifier.
		if status, done, err := s.sqlWakeAccessProgress(ctx, q.Binding); err != nil || done {
			return status, err
		}
		proof, err := s.proveDSGASQLWake(ctx, q.Binding, q.Access)
		if err != nil {
			if status, done, e := s.sqlWakeAccessProgress(ctx, q.Binding); e == nil && done && status.Pending {
				return status, nil
			}
			return adapter.SQLWakeReply{}, err
		}
		ticket, err := b.issue(q, proof, time.Now())
		return adapter.SQLWakeReply{Ticket: ticket}, err
	}
	t, err := b.open(q, time.Now())
	if err != nil {
		return adapter.SQLWakeReply{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(t.Expires))
	defer cancel()
	if status, found, err := s.sqlWakeProgress(ctx, t, q.Binding); err != nil || found {
		return status, err
	}
	if t.Previous != q.Binding {
		return adapter.SQLWakeReply{}, errSQLWake
	}
	// Re-read the cold identity after authentication. Never hold DB locks while
	// calling Kubernetes and never generate a new operation from a polling timeout.
	proof, err := s.proveDSGASQLWake(ctx, q.Binding, q.Access)
	if err != nil || proof != t.Observation {
		if status, found, e := s.sqlWakeProgress(ctx, t, q.Binding); e == nil && found {
			return status, nil
		}
		return adapter.SQLWakeReply{}, errSQLWake
	}
	if time.Now().UnixMilli() >= t.Expires {
		return adapter.SQLWakeReply{}, errSQLWake
	}
	if _, err = s.admitDSGASQLWake(ctx, proof); err != nil {
		return adapter.SQLWakeReply{}, err
	}
	return adapter.SQLWakeReply{Pending: true}, nil
}

func (b *sqlWakeBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost || r.URL.Path != "/internal/sql-wake/v1" || r.URL.RawQuery != "" ||
		r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || r.Header.Get("Content-Type") != "application/json" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), b.budget)
	defer cancel()
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16384))
	var q adapter.SQLWakeCheck
	if err != nil || dsgapi.ValidateJSON(raw, 16384, 128) != nil || dsgapi.UnmarshalObject(raw, &q) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	status, err := b.check(ctx, q)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}
