package control

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neondatabase/autoscaling/pkg/dsga/hostguard"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestDSGASuspensionRecovery(t *testing.T) {
	t.Run("fresh idle window", func(t *testing.T) { testSuspensionRecovery(t, false) })
	t.Run("authorized manual takeover", func(t *testing.T) { testSuspensionRecovery(t, true) })
}

func testSuspensionRecovery(t *testing.T, manual bool) {
	ctx, b, fact := dsgaSuspensionAdmissionFixture(t)
	s := b.server
	t.Setenv("NEON_V2_CREATE_ENABLED", "true")
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "true")
	project, endpoint := b.intent.ProjectID, b.intent.EndpointID
	vm := fact.Observed.Instance.VMUID
	candidate := dsgaIdleCandidate{vmUID: vm, window: 60}
	queue := func() (string, error) {
		return s.queueDSGASuspension(ctx, project, endpoint, 1, dsgaIdleActor, "recovery", "", "", &candidate)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var now time.Time
	if err := s.db.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	boot := now.Add(-time.Hour)
	since := now.Add(-3 * time.Minute)
	exec(`UPDATE endpoints SET scale_to_zero=true,idle_timeout_seconds=60,updated_at=$2 WHERE id=$1`, endpoint, since)
	for i, age := range []int{65, 35, 5} {
		exec(`INSERT INTO metric_samples(endpoint_id,sampled_at,observed_state,connections,dsga_vm_uid,dsga_pg_started_at,dsga_pg_sessions)
 VALUES($1,$2,'active',0,$3,$4,$5)`, endpoint, now.Add(-time.Duration(age)*time.Second), vm, boot, 100+i)
	}
	id, err := queue()
	if err != nil || id == "" {
		t.Fatalf("initial admission %q: %v", id, err)
	}
	exec(`UPDATE operations SET state='running',lease_owner=$2,lease_expires_at=clock_timestamp()+interval '5 minutes' WHERE id=$1`, id, b.workerID)
	if err := s.setCreateStep(ctx, id, b.workerID, 0, "running", ""); err != nil {
		t.Fatal(err)
	}
	p := dsgaSuspensionPayload{ProjectID: project, BranchID: b.intent.BranchID, EndpointID: endpoint, CreationOperation: b.operationID, VMUID: vm}
	binding := journal.Binding{Namespace: b.intent.Creation.Namespace, Name: kubeName(endpoint), VMUID: types.UID(vm), Incarnation: b.intent.Creation.Incarnation}
	current := selectionFixture(t)
	current.Namespace, current.Name, current.Incarnation = binding.Namespace, binding.Name, binding.Incarnation
	current.Instance.VMUID, current.Instance.ComputeInstanceID = vm, b.intent.Creation.ComputeInstanceID
	next := current
	next.Generation++
	next.Automatic, next.SuspensionOperation = nil, id
	proposed := dsgaSuspensionIntent{
		Selection:  dsgaPolicyIntent{SelectionUID: "selection-original", PreviousSHA256: current.Digest(), Next: next},
		RunnerName: "runner-original", RunnerUID: "runner-uid",
		Host: dsgaSuspendedHost{Binding: hostguard.Binding{NodeName: "worker-test", NodeUID: "node-uid",
			Namespace: "platform", LeaseName: "host-lease", LeaseUID: "lease-uid"}, Origin: strings.Repeat("b", 32), Sequence: 10},
	}
	intent, err := s.dsgaSuspensionIntent(ctx, id, b.workerID, p, binding, &proposed)
	if err != nil {
		t.Fatal(err)
	}
	cm := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{UID: "selection-original"}}
	if published, err := intent.published(cm, current); err != nil || published {
		t.Fatalf("crash before PUT skipped live validation: %v", err)
	}
	// A lost response must not open another SQL session or issue another PUT.
	if published, err := intent.published(cm, next); err != nil || !published {
		t.Fatalf("exact target not recognized: %v", err)
	}
	if err := writeDSGASelection(ctx, nil, cm, next, intent.Selection); err != nil {
		t.Fatal(err)
	}
	foreign := next
	foreign.Instance.PGBootID++
	if _, err := intent.published(cm, foreign); !errors.Is(err, errDSGACreationIdentity) {
		t.Fatal("replacement boot inherited the drain")
	}
	foreign = current
	foreign.Generation++
	if _, err := intent.published(cm, foreign); !errors.Is(err, errDSGACreationIdentity) {
		t.Fatal("different selection inherited the drain")
	}
	replaced := cm.DeepCopy()
	replaced.UID = "replacement-selection"
	if _, err := intent.published(replaced, next); !errors.Is(err, errDSGACreationIdentity) {
		t.Fatal("replacement ConfigMap inherited the drain")
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for _, sessions := range []int64{103, 104} {
		ok, err := dsgaIdleWindow(ctx, tx, endpoint, vm, since, 60, &dsgaLiveIdleSample{boot: boot, sessions: sessions})
		if err != nil || ok != (sessions == 103) {
			t.Fatalf("live sessions %d: accepted=%v err=%v", sessions, ok, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.setCreateStep(ctx, id, b.workerID, 0, "failed", "live evidence changed"); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE operations SET state='failed',retryable=true,error_code='idle_evidence_changed',finished_at=clock_timestamp(),
 lease_owner=NULL,lease_expires_at=NULL WHERE id=$1`, id)
	reject := func() {
		t.Helper()
		if op, err := queue(); op != "" || !errors.Is(err, errDSGAIdleSuspensionIneligible) {
			t.Fatalf("unexpected admission %q: %v", op, err)
		}
	}
	reject()
	if _, err := s.queueDSGASuspension(ctx, project, endpoint, 1, dsgaIdleActor, "manual", "fake", "fake", nil); !errors.Is(err, errDSGACreationAuthority) {
		t.Fatal("manual caller impersonated the idle controller")
	}
	if manual {
		t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "false")
		t.Setenv("NEON_DSGA_SUSPENSION_ENABLED", "true")
		reject()
		s.idempotencyKey = bytes.Repeat([]byte{1}, 32)
		s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		exec("INSERT INTO users(id,username,password_hash,role) VALUES('suspend-admin','suspend-admin','unused','viewer')")
		exec("INSERT INTO organization_members(org_id,user_id,role) VALUES('local','suspend-admin','admin')")
		exec(`INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at)
 VALUES($1,'suspend-admin',$2,clock_timestamp()+interval '1 hour')`, digest("suspension-session"), digest("suspension-csrf"))
		router := s.routes()
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+project+"/endpoints/"+endpoint+"/suspend", nil)
			req.AddCookie(&http.Cookie{Name: "neon_v2_session", Value: "suspension-session"})
			req.AddCookie(&http.Cookie{Name: "neon_v2_csrf", Value: "suspension-csrf"})
			req.Header.Set("X-CSRF-Token", "suspension-csrf")
			req.Header.Set("If-Match", `"1"`)
			req.Header.Set("Idempotency-Key", "recover-original-suspension")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != 202 || !strings.HasSuffix(w.Header().Get("Location"), "/"+id) {
				t.Fatalf("manual takeover %d: %d %s", i, w.Code, w.Body.String())
			}
		}
	} else {
		// Move the failure boundary without sleeping. A short connection in
		// the new window still disqualifies this exact operation.
		exec("UPDATE operations SET finished_at=$2 WHERE id=$1", id, now.Add(-75*time.Second))
		exec("UPDATE metric_samples SET dsga_pg_sessions=104 WHERE endpoint_id=$1 AND dsga_pg_sessions=102", endpoint)
		reject()
		exec("UPDATE metric_samples SET dsga_pg_sessions=102 WHERE endpoint_id=$1 AND dsga_pg_sessions=104", endpoint)
		if op, err := queue(); op != id || err != nil {
			t.Fatalf("did not resume original operation %q: %v", op, err)
		}
		if _, err := queue(); !errors.Is(err, errDSGACreationConflict) {
			t.Fatalf("second pending admission: %v", err)
		}
	}
	var unchanged bool
	if err := s.db.QueryRow(ctx, `SELECT o.state='queued' AND o.actor_id=$2 AND o.finished_at IS NULL
 AND i.intent #>> '{selection,next,suspension_operation}'=o.id
 AND (EXISTS(SELECT 1 FROM idempotency_keys k WHERE k.operation_id=o.id AND k.actor_id='suspend-admin'))=$3
 FROM operations o JOIN dsga_suspension_intents i ON i.operation_id=o.id WHERE o.id=$1`, id, dsgaIdleActor, manual).Scan(&unchanged); err != nil || !unchanged {
		t.Fatalf("operation identity or manual authorization changed: %v", err)
	}
}
