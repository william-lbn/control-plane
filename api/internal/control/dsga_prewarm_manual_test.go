package control

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestManualPrewarmOriginalResumeAdmissionAndCancellation(t *testing.T) {
	f := newStorageGCPGFixture(t)
	f.exec(`UPDATE projects SET postgres_version=17,tenant_id=repeat('1',32) WHERE id=$1`, f.project)
	f.exec(`INSERT INTO organization_members(org_id,user_id,role) VALUES('org_gc_fixture',$1,'admin')`, f.actor)
	f.exec(`INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at) VALUES($1,$2,$3,now()+interval '1 hour')`, digest("pw-session"), f.actor, digest("pw-csrf"))
	f.exec(`INSERT INTO branches(id,project_id,name,timeline_id,state,created_at) VALUES('br_pw',$1,'main',repeat('2',32),'ready',now())`, f.project)
	f.exec(`INSERT INTO endpoints(id,project_id,branch_id,selector,workload_kind,workload_name,service_name,state,role_name,database_name,created_at,updated_at)
 VALUES('ep_pw',$1,'br_pw','ep-pw','neonvm','cp-pw','cp-pw','suspended','app','postgres',now(),now())`, f.project)
	// Import a historical successful Resume into this disposable fixture. The
	// insert-only live Resume admission trigger requires a new queued operation.
	// Restore that trigger before exercising any admission, claim, or replay.
	f.exec(`ALTER TABLE operations DISABLE TRIGGER dsga_resume_admission`)
	f.exec(`INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload,finished_at)
 VALUES('op_pw_resume',$1,'endpoint','ep_pw',$2,'succeeded',$3,'resume-request',jsonb_build_object('project_id',$1::text,'branch_id','br_pw','endpoint_id','ep_pw','dsga_creation',
 jsonb_build_object('protocol_version',1,'postgres_version',17,'incarnation',repeat('ab',16))),now())`, f.project, dsgaResumeAction, f.actor)
	f.exec(`ALTER TABLE operations ENABLE TRIGGER dsga_resume_admission`)
	f.exec(`INSERT INTO dsga_creation_bindings(operation_id,namespace,vm_name,incarnation,compute_instance_id,intent_digest,vm_uid,config_uid)
 VALUES('op_pw_resume','compute','cp-pw',repeat('ab',16),'compute-original',decode(repeat('ab',32),'hex'),'vm-original','config-original')`)
	f.exec(`UPDATE endpoints SET state='active',dsga_runtime_operation_id='op_pw_resume' WHERE id='ep_pw'`)
	ctx := context.WithValue(f.ctx, dsgaCreationAuthKey{}, dsgaCreationAuth{Actor: f.actor, SessionHash: digest("pw-session"), CSRFHash: digest("pw-csrf")})
	admit := func(ctx context.Context, resume string, cancel bool) (string, error) {
		return f.s.authorizeManualDSGAPrewarm(ctx, f.project, "ep_pw", resume, f.actor, "manual-request", cancel)
	}
	route := f.s.routes()
	path := "/api/v1/projects/" + f.project + "/endpoints/ep_pw/resume/op_pw_resume/prewarm"
	call := func(withCredential bool) int {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		if withCredential {
			req.AddCookie(&http.Cookie{Name: "neon_v2_session", Value: "pw-session"})
			req.AddCookie(&http.Cookie{Name: "neon_v2_csrf", Value: "pw-csrf"})
			req.Header.Set("X-CSRF-Token", "pw-csrf")
		}
		res := httptest.NewRecorder()
		route.ServeHTTP(res, req)
		return res.Code
	}
	if code := call(false); code != 401 {
		t.Fatalf("anonymous route returned %d", code)
	}
	if _, err := admit(f.ctx, "op_pw_resume", false); !errors.Is(err, errDSGACreationAuthority) {
		t.Fatalf("missing credential: %v", err)
	}
	t.Setenv("NEON_DSGA_MANUAL_PREWARM_ENABLED", "")
	if code := call(true); code != 503 {
		t.Fatalf("disabled site accepted request: %d", code)
	}
	t.Setenv("NEON_DSGA_MANUAL_PREWARM_ENABLED", "true")
	if code := call(true); code != 503 {
		t.Fatalf("no live configured Worker: %d", code)
	}
	ready, err := f.s.announceManualPrewarm(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer closeManualPrewarmAnnouncement(ready)
	if _, err := admit(ctx, "op_wrong", false); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("wrong Resume: %v", err)
	}
	id, err := admit(ctx, "op_pw_resume", false)
	if err != nil {
		t.Fatal(err)
	}
	if code := call(true); code != 202 {
		t.Fatalf("authorized route returned %d", code)
	}
	again, err := admit(ctx, "op_pw_resume", false)
	if err != nil || again != id {
		t.Fatalf("duplicate: %v %s", err, again)
	}
	fact, err := f.s.claimDSGAPrewarmOperation(ctx, "pw-worker")
	if err != nil || !fact.ManualAuthorization || fact.Intent.Operation != id {
		t.Fatalf("claim: %v %+v", err, fact)
	}
	if err = f.s.renewDSGAPrewarmLease(ctx, fact, "pw-worker"); err != nil {
		t.Fatalf("cannot renew the original claim: %v", err)
	}
	t.Setenv("NEON_DSGA_MANUAL_PREWARM_ENABLED", "false")
	if _, err = admit(ctx, "op_pw_resume", true); err != nil {
		t.Fatal(err)
	}
	if err = f.s.renewDSGAPrewarmLease(ctx, fact, "pw-worker"); !errors.Is(err, errDSGAPrewarmOperationChanged) {
		t.Fatalf("pre-cancel payload renewed a stale lease: %v", err)
	}
	if done, _ := f.s.finishManualDSGAPrewarm(ctx, "pw-worker", fact); done {
		t.Fatal("stale pre-cancel worker changed terminal state")
	}
	// 允许取消的旧载荷仍须匹配整份原件，不能只凭持有租约就结算。
	stale := fact
	stale.CancelRequested = true
	stale.BranchID = "br_old"
	if !stale.validate() {
		t.Fatal("invalid stale fixture")
	}
	if err = f.s.renewDSGAPrewarmLease(ctx, stale, "pw-worker"); !errors.Is(err, errDSGAPrewarmOperationChanged) {
		t.Fatalf("branch replacement renewed a stale lease: %v", err)
	}
	if done, err := f.s.finishManualDSGAPrewarm(ctx, "pw-worker", stale); done || !errors.Is(err, errDSGAPrewarmOperationChanged) {
		t.Fatalf("stale payload bypassed the lease CAS: %v %v", done, err)
	}
	if err = f.s.deferDSGAPrewarmOperation(ctx, id, "pw-worker", nil); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE operations SET lease_expires_at=now() WHERE id=$1`, id)
	fact, err = f.s.claimDSGAPrewarmOperation(ctx, "pw-recovery")
	if err != nil || !fact.CancelRequested {
		t.Fatalf("cancel was lost: %v", err)
	}
	if err = f.s.renewDSGAPrewarmLease(ctx, fact, "pw-worker"); !errors.Is(err, errLeaseLost) {
		t.Fatalf("superseded worker renewed a lease: %v", err)
	}
	if err = f.s.renewDSGAPrewarmLease(ctx, fact, "pw-recovery"); err != nil {
		t.Fatalf("recovery could not renew the cancelled payload: %v", err)
	}
	done, err := f.s.stepManualDSGAPrewarm(ctx, "pw-recovery", fact, dsgaPrewarmWorkerSettings{}, nil)
	if !done || err != nil {
		t.Fatalf("cancel: %v", err)
	}
	var state, actor, request, outcome string
	err = f.s.db.QueryRow(ctx, `SELECT state,actor_id,request_id,payload->>'accounting_outcome' FROM operations WHERE id=$1`, id).Scan(&state, &actor, &request, &outcome)
	if err != nil || state != "cancelled" || actor != f.actor || request != "manual-request" || !strings.Contains(outcome, "before_owner") {
		t.Fatalf("terminal row: %s %s %s %s %v", state, actor, request, outcome, err)
	}
	f.exec(`UPDATE sessions SET revoked_at=now() WHERE user_id=$1`, f.actor)
	if _, err = admit(ctx, "op_pw_resume", false); !errors.Is(err, errDSGACreationAuthority) {
		t.Fatalf("revoked replay: %v", err)
	}
}
