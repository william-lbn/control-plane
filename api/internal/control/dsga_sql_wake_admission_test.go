package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/dsga/hostguard"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDSGASQLWakeAdmissionKey(t *testing.T) {
	o := dsgaSQLWakeObservation{
		ProjectID: "prj_a", BranchID: "br_b", EndpointID: "ep_c", TenantID: strings.Repeat("a", 32), TimelineID: strings.Repeat("b", 32),
		CreationID: "op_create", SuspensionID: "op_suspend", VMUID: "vm", ConfigUID: "config", ServiceUID: "service",
		ComputeInstanceID: "compute", Incarnation: strings.Repeat("c", 32), PGBootID: 17, Version: 2, Role: dsgaApplicationRole,
		Selector: "ep-c", RegistryUID: "registry", RouteSHA256: strings.Repeat("d", 64),
	}
	key, err := dsgaSQLWakeAdmissionKey(o)
	if err != nil || len(key) > 128 || len(key) < 8 {
		t.Fatal("invalid key", err)
	}
	if again, e := dsgaSQLWakeAdmissionKey(o); e != nil || again != key {
		t.Fatal("unstable SQL wake key", e)
	}
	for _, change := range []func(*dsgaSQLWakeObservation){
		func(x *dsgaSQLWakeObservation) { x.Role = "control_probe" },
		func(x *dsgaSQLWakeObservation) { x.Version = 0 },
		func(x *dsgaSQLWakeObservation) { x.Selector = "ep-other" },
		func(x *dsgaSQLWakeObservation) { x.RegistryUID = "" },
		func(x *dsgaSQLWakeObservation) { x.RouteSHA256 = "invalid" },
		func(x *dsgaSQLWakeObservation) { x.CreationID = "" },
		func(x *dsgaSQLWakeObservation) { x.PGBootID = 0 },
	} {
		bad := o
		change(&bad)
		if _, e := dsgaSQLWakeAdmissionKey(bad); e == nil {
			t.Fatal("invalid proof admitted")
		}
	}
	for _, change := range []func(*dsgaSQLWakeObservation){
		func(x *dsgaSQLWakeObservation) { x.Version++ },
		func(x *dsgaSQLWakeObservation) { x.SuspensionID = "another" },
		func(x *dsgaSQLWakeObservation) { x.VMUID = "another" },
		func(x *dsgaSQLWakeObservation) { x.ConfigUID = "another" },
		func(x *dsgaSQLWakeObservation) { x.Incarnation = strings.Repeat("e", 32) },
		func(x *dsgaSQLWakeObservation) { x.PGBootID++ },
		func(x *dsgaSQLWakeObservation) { x.RouteSHA256 = strings.Repeat("a", 64) },
		func(x *dsgaSQLWakeObservation) { x.RegistryUID = "another" },
	} {
		next := o
		change(&next)
		if other, e := dsgaSQLWakeAdmissionKey(next); e != nil || other == key {
			t.Fatal("wake key crossed attestations", e)
		}
	}
}

func TestDSGASQLWakePromotedReplay(t *testing.T) {
	a := dsgaSQLWakeAttempt{id: "original", state: "succeeded", hash: "bound"}
	if !a.promoted("original", "bound", 3, 2) ||
		a.promoted("successor", "bound", 3, 2) || a.promoted("original", "other", 3, 2) ||
		a.promoted("original", "bound", 2, 2) || a.promoted("original", "bound", 4, 2) {
		t.Fatal("promoted generation was not bound to exactly one original receipt")
	}
	for _, state := range []string{"queued", "running", "retry_wait", "failed", "cancelled"} {
		a.state = state
		if a.promoted("original", "bound", 3, 2) {
			t.Fatal("non-successful attempt treated as promoted", state)
		}
	}
}

// Use the existing isolated PostgreSQL fixture, real automatic admission,
// immutable selection and retirement records, and terminal suspension SQL.
// No VM, live SQL connection or Proxy authentication is asserted here.
func dsgaSQLWakeAdmissionFixture(t *testing.T) (context.Context, *server, dsgaSQLWakeObservation) {
	t.Helper()
	ctx, b, fact := dsgaSuspensionAdmissionFixture(t)
	s, p := b.server, b.intent.createPayload
	s.idempotencyKey = bytes.Repeat([]byte{0x5a}, 32)
	t.Setenv("NEON_V2_CREATE_ENABLED", "true")
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "true")
	t.Setenv("NEON_DSGA_SUSPENSION_ENABLED", "true")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE endpoints SET scale_to_zero=true,idle_timeout_seconds=60,updated_at=now()-interval '3 minutes',
 min_cpu_milli=$2,max_cpu_milli=$3,min_memory_mib=$4,max_memory_mib=$5 WHERE id=$1`,
		p.EndpointID, p.MinCPU, p.MaxCPU, p.MinMem, p.MaxMem)
	vm := fact.Observed.Instance.VMUID
	exec(`INSERT INTO metric_samples(endpoint_id,sampled_at,observed_state,connections,dsga_vm_uid,dsga_pg_started_at,dsga_pg_sessions)
 SELECT $1,now()-interval '65 seconds'+i*interval '30 seconds','active',0,$2,now()-interval '1 hour',100+i
 FROM generate_series(0,2) i`, p.EndpointID, vm)
	id, err := s.queueDSGASuspension(ctx, p.ProjectID, p.EndpointID, 1, dsgaIdleActor, "idle-wake-test", "", "", &dsgaIdleCandidate{vmUID: vm, window: 60})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE operations SET state='running',lease_owner=$2,lease_expires_at=clock_timestamp()+interval '5 minutes' WHERE id=$1`, id, b.workerID)
	runtime, err := readDSGAEndpointRuntime(ctx, s.db, p.ProjectID, p.EndpointID)
	if err != nil || runtime == nil || runtime.Operation != b.operationID {
		t.Fatal("current generation", err)
	}
	binding := runtime.binding()
	current := selectionFixture(t)
	current.Namespace, current.Name, current.Incarnation = binding.Namespace, binding.Name, binding.Incarnation
	current.Instance = fact.Observed.Instance
	next := current
	next.Generation++
	next.Automatic, next.SuspensionOperation = nil, id
	intent := dsgaSuspensionIntent{
		Selection:  dsgaPolicyIntent{SelectionUID: "selection-original", PreviousSHA256: current.Digest(), Next: next},
		RunnerName: "runner-original", RunnerUID: "runner-uid",
		Host: dsgaSuspendedHost{Binding: hostguard.Binding{NodeName: "worker-test", NodeUID: "node-uid",
			Namespace: "platform", LeaseName: "host-lease", LeaseUID: "lease-uid"}, Origin: strings.Repeat("b", 32), Sequence: 10},
	}
	scope := dsgaSuspensionPayload{ProjectID: p.ProjectID, BranchID: p.BranchID, EndpointID: p.EndpointID, CreationOperation: b.operationID, VMUID: vm}
	if _, err = s.dsgaSuspensionIntent(ctx, id, b.workerID, scope, binding, &intent); err != nil {
		t.Fatal(err)
	}
	proof := &vmv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Name, UID: binding.VMUID, ResourceVersion: "42"}}
	if err = s.recordDSGASuspensionRetirement(ctx, id, b.workerID, proof); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `UPDATE operation_steps SET state='succeeded' WHERE operation_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE operations SET state='succeeded',finished_at=clock_timestamp(),lease_owner=NULL,lease_expires_at=NULL WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err = commitDSGASuspension(ctx, tx, id, p.ProjectID, p.EndpointID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	previous := runtime.Plan
	_, release := supplyFixture(t, previous.PostgresVersion)
	setDSGACatalog(t, dsgaRuntimeCatalog{1, []dsgaProjectPolicy{{ProtocolVersion: 1, Region: "test",
		Bounds: createBounds{p.MinCPU, p.MaxCPU, p.MinMem, p.MaxMem}, Creation: dsgaCreationPolicy{
			PostgresVersion: previous.PostgresVersion, NativeBootstrapVersion: release.NativeBootstrapVersion,
			Namespace: previous.Namespace, Image: release.Image, MemorySlotBytes: release.MemorySlotBytes, Budget: release.Budget,
			VM: release.VM, Storage: previous.Storage, RetainedCatalog: true,
		}}}})
	o, err := readDSGASQLWakeObservation(ctx, s.db, p.ProjectID, p.EndpointID)
	if err != nil || o.Version != 2 || o.SuspensionID != id || o.CreationID != b.operationID || o.VMUID != vm {
		t.Fatal("suspension proof", err)
	}
	o.RegistryUID, o.RouteSHA256 = "registry-wake", strings.Repeat("a", 64)
	return ctx, s, o
}

func TestDSGASQLWakeAdmissionIntegration(t *testing.T) {
	ctx, s, o := dsgaSQLWakeAdmissionFixture(t)
	reject := func(x dsgaSQLWakeObservation) {
		t.Helper()
		if id, err := s.admitDSGASQLWake(ctx, x); err == nil || id != "" {
			t.Fatal("unexpected SQL wake", id, err)
		}
	}
	for _, change := range []func(*dsgaSQLWakeObservation){
		func(x *dsgaSQLWakeObservation) { x.Version++ },
		func(x *dsgaSQLWakeObservation) { x.TimelineID = strings.Repeat("f", 32) },
		func(x *dsgaSQLWakeObservation) { x.CreationID = "stale" },
		func(x *dsgaSQLWakeObservation) { x.SuspensionID = "stale" },
		func(x *dsgaSQLWakeObservation) { x.VMUID = "stale" },
		func(x *dsgaSQLWakeObservation) { x.ConfigUID = "stale" },
		func(x *dsgaSQLWakeObservation) { x.ServiceUID = "stale" },
		func(x *dsgaSQLWakeObservation) { x.ComputeInstanceID = "stale" },
		func(x *dsgaSQLWakeObservation) { x.Incarnation = "stale" },
		func(x *dsgaSQLWakeObservation) { x.PGBootID++ },
	} {
		x := o
		change(&x)
		reject(x)
	}
	for _, gate := range []string{"NEON_V2_CREATE_ENABLED", "NEON_DSGA_AUTO_SUSPENSION_ENABLED", "NEON_DSGA_SUSPENSION_ENABLED"} {
		t.Setenv(gate, "false")
		reject(o)
		t.Setenv(gate, "true")
	}
	// Verify the refusal is enforced after the signed observation was made.
	if _, err := s.db.Exec(ctx, "UPDATE endpoints SET scale_to_zero=false WHERE id=$1", o.EndpointID); err != nil {
		t.Fatal(err)
	}
	reject(o)
	if _, err := s.db.Exec(ctx, "UPDATE endpoints SET scale_to_zero=true WHERE id=$1", o.EndpointID); err != nil {
		t.Fatal(err)
	}
	var ids [4]string
	var errs [4]error
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() { ids[i], errs[i] = s.admitDSGASQLWake(ctx, o) })
	}
	wg.Wait()
	for i, id := range ids {
		if errs[i] != nil || id == "" || id != ids[0] {
			t.Fatal("parallel wake did not coalesce", i, id, errs[i])
		}
	}
	key, err := dsgaSQLWakeAdmissionKey(o)
	if err != nil {
		t.Fatal(err)
	}
	var verified bool
	if err = s.db.QueryRow(ctx, `SELECT r.actor_id=$2 AND r.state='queued' AND r.payload->>'resume_from'=$3
 AND NOT (r.payload ? 'resume_replaces')
 AND (SELECT count(*) FROM operations WHERE action='resume_endpoint_dsga_v1' AND payload->>'resume_from'=$3)=1
 AND (SELECT count(*) FROM operation_steps WHERE operation_id=r.id AND state='queued')=$4
 AND EXISTS(SELECT 1 FROM idempotency_keys k WHERE k.actor_id=$2 AND k.key_hash=$5 AND k.operation_id=r.id)
 FROM operations r WHERE r.id=$1`, ids[0], dsgaSQLWakeActor, o.SuspensionID, len(dsgaEndpointCreateSteps()), keyHash(key)).Scan(&verified); err != nil || !verified {
		t.Fatal("wrong operation, actor, steps or predecessor", err)
	}
	other := o
	other.RegistryUID = "another-registry"
	reject(other)
	if _, err = s.db.Exec(ctx, `UPDATE operations SET state='failed',retryable=true,finished_at=clock_timestamp() WHERE id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if id, e := s.admitDSGASQLWake(ctx, o); e != nil || id != ids[0] {
		t.Fatal("terminal receipt lost", id, e)
	}
	reject(other)
	if err = s.db.QueryRow(ctx, `SELECT state='failed' AND NOT EXISTS(SELECT 1 FROM operations later WHERE later.payload->>'resume_replaces'=$1)
 FROM operations WHERE id=$1`, ids[0]).Scan(&verified); err != nil || !verified {
		t.Fatal("failed resume retried or replaced", err)
	}
}

func TestDSGASQLWakeRefusesManualTakeoverIntegration(t *testing.T) {
	ctx, s, o := dsgaSQLWakeAdmissionFixture(t)
	// Manual takeover leaves the automatic actor intact and adds a key.
	if _, err := s.db.Exec(ctx, `INSERT INTO idempotency_keys(actor_id,key_hash,request_hash,operation_id)
 VALUES('manual-editor',$1,$2,$3)`, keyHash("manual-takeover"), strings.Repeat("e", 64), o.SuspensionID); err != nil {
		t.Fatal(err)
	}
	if id, err := s.admitDSGASQLWake(ctx, o); err == nil || id != "" {
		t.Fatal("manual suspension was auto-resumed", id)
	}
}

func TestDSGASQLWakeJoinsExplicitResumeIntegration(t *testing.T) {
	ctx, s, o := dsgaSQLWakeAdmissionFixture(t)
	s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, sql := range []string{
		"INSERT INTO users(id,username,password_hash,role) VALUES('wake-editor','wake-editor','unused','viewer')",
		"INSERT INTO organization_members(org_id,user_id,role) VALUES('local','wake-editor','editor')",
	} {
		if _, err := s.db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at)
 VALUES($1,'wake-editor',$2,now()+interval '1 hour')`, digest("wake-session"), digest("wake-csrf")); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+o.ProjectID+"/endpoints/"+o.EndpointID+"/resume", nil).WithContext(ctx)
	r.AddCookie(&http.Cookie{Name: "neon_v2_session", Value: "wake-session"})
	r.AddCookie(&http.Cookie{Name: "neon_v2_csrf", Value: "wake-csrf"})
	r.Header.Set("X-CSRF-Token", "wake-csrf")
	r.Header.Set("If-Match", `"2"`)
	r.Header.Set("Idempotency-Key", "explicit-original")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	var response struct{ Operation struct{ ID string } }
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Operation.ID == "" {
		t.Fatal("explicit resume failed", w.Code)
	}
	id, err := s.admitDSGASQLWake(ctx, o)
	if err != nil || id != response.Operation.ID {
		t.Fatal("did not join current explicit resume", err)
	}
	var preserved bool
	if err = s.db.QueryRow(ctx, `SELECT actor_id='wake-editor' AND
 (SELECT count(DISTINCT actor_id) FROM idempotency_keys WHERE operation_id=$1 AND actor_id IN ('wake-editor',$2))=2
 FROM operations WHERE id=$1`, id, dsgaSQLWakeActor).Scan(&preserved); err != nil || !preserved {
		t.Fatal("joining the resume changed its original principal or failed to bind independent receipts", err)
	}
}
