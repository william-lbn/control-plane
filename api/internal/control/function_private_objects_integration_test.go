package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const privateTestDeployment = "fdp_1123456789abcdef"
const privateTestBody = `{"type":"storage_object_created","name":"receipts","function_slug":"onupload","function_path":"/uploaded","storage_object_created":{"bucket_name":"event-bucket","prefix":"uploads/"},"enabled":true,"acknowledge_at_least_once":true,"private_deployment_id":"fdp_1123456789abcdef"}`

func privateTestMode(t *testing.T, private bool) {
	t.Helper()
	t.Setenv("NEON_FUNCTION_OBJECT_EVENTS_PRIVATE_ONLY", strconv.FormatBool(private))
	origin := "https://public.example"
	if private {
		origin = ""
	}
	t.Setenv("NEON_FUNCTIONS_PUBLIC_ORIGIN", origin)
}
func (f *storageEventFixture) privateExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if tag, err := f.db.Exec(f.ctx, sql, args...); err != nil || tag.RowsAffected() != 1 {
		t.Fatal(sql, err)
	}
}
func (f *storageEventFixture) privateMode(t *testing.T) {
	t.Helper()
	privateTestMode(t, true)
	if err := f.s.activateObjectMode(f.ctx); err != nil {
		t.Fatal(err)
	}
}

// Exercise the real authorized route with the version read by the user.
// The fixture's original public, idle and idle_suspended flags start true.
func (f *storageEventFixture) privatePolicy(t *testing.T, actor, key, version string, want int) {
	t.Helper()
	path := "/api/v1/projects/" + f.p.ProjectID + "/branches/" + f.p.BranchID + "/functions/onupload/http-policy"
	req := httptest.NewRequest("PATCH", path, strings.NewReader(`{"public_enabled":false,"idle_enabled":false,"idle_timeout_seconds":60,"acknowledge_public_access_and_background_eviction":false}`))
	req.Header.Set("Cookie", "neon_v2_session="+actor+"-session; neon_v2_csrf="+actor+"-csrf")
	req.Header.Set("X-CSRF-Token", actor+"-csrf")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("If-Match", `"`+version+`"`)
	w := httptest.NewRecorder()
	f.s.routes().ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("policy got %d want %d %s", w.Code, want, w.Body.String())
	}
	if want != 200 {
		return
	}
	var ok bool
	if err := f.db.QueryRow(f.ctx, `SELECT NOT h.public_enabled AND NOT h.idle_enabled AND NOT h.idle_suspended
 AND h.actor_id=$1 AND h.object_revision=f.version FROM function_http_policies h JOIN function_definitions f ON f.id=h.function_id
 WHERE f.branch_id=$2 AND f.slug='onupload'`, actor, f.p.BranchID).Scan(&ok); err != nil || !ok {
		t.Fatal("private policy and automatic stop marker", err)
	}
}
func (f *storageEventFixture) privateCreate(t *testing.T) {
	t.Helper()
	raw := f.call(t, "POST", "", "private-bound-accepted", "", privateTestBody, "event_actor", f.p.BranchID, 201).Body.Bytes()
	var reply struct {
		Trigger functionTriggerView `json:"trigger"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.Trigger.PrivateDeployment != privateTestDeployment {
		t.Fatal("private identity missing")
	}
	f.trigger = reply.Trigger.ID
}
func (f *storageEventFixture) privateClaim(t *testing.T, event string) *functionTriggerRun {
	t.Helper()
	run, err := f.s.claimFunctionTrigger(f.ctx)
	if err != nil || run == nil || run.ObjectEvent != event || run.Trigger != f.trigger || run.Snapshot.PrivateDeployment != privateTestDeployment || run.Snapshot.PrivatePolicy < 1 {
		t.Fatal("missing bound upload", err)
	}
	return run
}
func (f *storageEventFixture) privateReceipt(t *testing.T, event string) record {
	t.Helper()
	result := f.call(t, "GET", "/"+f.trigger+"/invocations?original_object_event_id="+event, "", "", "", "event_viewer", f.p.BranchID, 200)
	var page struct {
		Items []record `json:"items"`
	}
	if json.Unmarshal(result.Body.Bytes(), &page) != nil || len(page.Items) != 1 {
		t.Fatal("missing receipt")
	}
	return page.Items[0]
}
func (f *storageEventFixture) privateRetry(t *testing.T, id, key string, want int) {
	t.Helper()
	f.call(t, "POST", "/"+f.trigger+"/invocations/"+id+"/retry", key, `"`+id+`"`, `{"acknowledge_duplicate_side_effects":true}`, "event_actor", f.p.BranchID, want)
}

func TestPrivateObjectTriggerBindingAndRevocation(t *testing.T) {
	f := newStorageEventFixture(t)
	f.privateMode(t)
	// Model a resumed deployment with the stale automatic stop marker. Only
	// the policy route above may clear it or change the authorizing principal.
	f.privateExec(t, `UPDATE function_definitions SET state='active' WHERE slug='onupload'`)
	for _, actor := range []string{"policy_original", "policy_successor"} {
		f.privateExec(t, `INSERT INTO users(id,username,password_hash,role) VALUES($1,$1,'unused','owner')`, actor)
		f.privateExec(t, `INSERT INTO organization_members(org_id,user_id,role) VALUES('event_org',$1,'editor')`, actor)
		f.privateExec(t, `INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at) VALUES($1,$2,$3,now()+interval '1 hour')`, digest(actor+"-session"), actor, digest(actor+"-csrf"))
	}
	reject := func(key, input string) {
		t.Helper()
		f.call(t, "POST", "", key, "", input, "event_actor", f.p.BranchID, 409)
	}
	reject("private-public-rejected", privateTestBody)
	f.privatePolicy(t, "event_viewer", "private-viewer", "1", 403)
	f.privatePolicy(t, "policy_original", "private-original", "1", 200)
	f.privatePolicy(t, "policy_original", "private-original", "1", 200)
	if _, err := f.s.functionHTTPIdentity(f.ctx, f.p.BranchID, "onupload"); err == nil {
		t.Fatal("private target publicly reachable")
	}
	reject("private-unbound-rejected", strings.Replace(privateTestBody, `,"private_deployment_id":"`+privateTestDeployment+`"`, "", 1))
	reject("private-stale-rejected", strings.Replace(privateTestBody, privateTestDeployment, "fdp_2123456789abcdef", 1))
	f.privateCreate(t)
	event := f.publish(t, "uploads/failed.json", true)
	f.export(t)
	run := f.privateClaim(t, event)
	if run.Actor != "event_actor" || run.Snapshot.PrivatePolicy != 2 {
		t.Fatal("original trigger actor or policy missing")
	}
	f.s.finishFunctionTrigger(*run, "failed", "target_not_ready", 0, 0, false)
	queued := f.publish(t, "uploads/queued.json", true)
	f.export(t)
	pending := f.publish(t, "uploads/pending.json", true)
	f.privateExec(t, `UPDATE users SET disabled=true WHERE id='policy_original'`)
	if f.publish(t, "uploads/revoked.json", true) != "" {
		t.Fatal("captured after revocation")
	}
	f.privateRetry(t, run.ID, "private-before-successor", 409)
	f.privatePolicy(t, "policy_successor", "private-successor", "2", 200)
	if f.publish(t, "uploads/successor.json", true) != "" {
		t.Fatal("old subscription borrowed new approval")
	}
	f.privateRetry(t, run.ID, "private-after-successor", 409)
	// Re-approval is an explicit new generation. It cannot rewrite old
	// queued, outbox or redrive identities, even on the very same deployment.
	f.call(t, "PATCH", "/"+f.trigger, "private-reapprove", `"1"`, privateTestBody, "event_actor", f.p.BranchID, 200)
	f.export(t)
	for _, id := range []string{queued, pending} {
		old := f.privateClaim(t, id)
		if old.Snapshot.PrivatePolicy != 2 {
			t.Fatal("old policy rebound")
		}
		f.s.dispatchFunctionTrigger(f.ctx, *old)
		item := f.privateReceipt(t, id)
		if item["state"] != "skipped" || item["error_code"] != "target_authorization_unavailable" || item["request_event_id"] != nil {
			t.Fatal("revoked occurrence reached runtime")
		}
	}
	f.privateRetry(t, run.ID, "private-reapproved-old", 409)
	fresh := f.publish(t, "uploads/fresh.json", true)
	f.export(t)
	current := f.privateClaim(t, fresh)
	if current.Snapshot.PrivatePolicy != 3 || current.Generation != 2 {
		t.Fatal("new policy not bound")
	}
	f.privateExec(t, `UPDATE users SET disabled=true WHERE id='event_actor'`)
	if f.publish(t, "uploads/actor-disabled.json", true) != "" {
		t.Fatal("disabled trigger actor admitted")
	}
	f.s.dispatchFunctionTrigger(f.ctx, *current)
	if f.privateReceipt(t, fresh)["error_code"] != "actor_authorization_revoked" {
		t.Fatal("disabled trigger actor dispatched")
	}
}

func TestPrivateObjectPauseDrainAndRecovery(t *testing.T) {
	f := newStorageEventFixture(t)
	f.create(t)
	// Dispatcher pause is independent from capture, in both modes.
	t.Setenv("NEON_FUNCTION_OBJECT_EVENTS_ENABLED", "false")
	publicEvent := f.publish(t, "uploads/public.json", true)
	if publicEvent == "" {
		t.Fatal("operator pause lost public upload")
	}
	f.call(t, "PATCH", "/"+f.trigger, "pause-public-trigger", `"1"`, `{"type":"storage_object_created","enabled":false}`, "event_actor", f.p.BranchID, 200)
	blocked := func() {
		t.Helper()
		privateTestMode(t, true)
		if !errors.Is(f.s.activateObjectMode(f.ctx), errObjectModeDrain) {
			t.Fatal("cutover crossed outstanding work")
		}
		privateTestMode(t, false)
	}
	blocked()
	t.Setenv("NEON_FUNCTION_OBJECT_EVENTS_ENABLED", "true")
	f.export(t)
	blocked()
	original, err := f.s.claimFunctionTrigger(f.ctx)
	if err != nil || original == nil || original.ObjectEvent != publicEvent || original.Snapshot.PrivateDeployment != "" {
		t.Fatal("public drain failed", err)
	}
	blocked()
	f.privateExec(t, `UPDATE function_trigger_invocations SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, original.ID)
	f.privateMode(t)
	if f.privateReceipt(t, publicEvent)["state"] != "outcome_unknown" {
		t.Fatal("expired dispatch not retained")
	}
	f.privateRetry(t, original.ID, "private-mode-public-redrive", 409)
	f.privatePolicy(t, "event_actor", "private-suspended", "1", 200)
	// Only model a resumed runtime after the policy mutation. Never manipulate
	// policy flags directly or start a VM in this disposable database test.
	f.privateExec(t, `UPDATE function_definitions SET state='active',version=version+1 WHERE slug='onupload'`)
	f.privateCreate(t)
	t.Setenv("NEON_FUNCTION_OBJECT_EVENTS_ENABLED", "false")
	f.s.processRole = roleStorageGateway
	privateTestMode(t, false) // independent gateway has no controller mode env
	event := f.publish(t, "uploads/private.json", true)
	if event == "" {
		t.Fatal("operator pause lost private gateway upload")
	}
	f.s.processRole = roleAPI
	privateTestMode(t, true)
	if err = f.s.exportStorageFunctionEventsConn(f.ctx, f.native, storageEventBranch{Payload: f.p, Timeline: f.timeline}); err == nil {
		t.Fatal("paused export executed")
	}
	if run, err := f.s.claimFunctionTrigger(f.ctx); err != nil || run != nil {
		t.Fatal("paused dispatch", err)
	}
	var state string
	if err = f.native.QueryRow(f.ctx, `SELECT state FROM neon_storage.object_events WHERE id=$1`, event).Scan(&state); err != nil || state != "pending" {
		t.Fatal("lost paused outbox", err)
	}
	t.Setenv("NEON_FUNCTION_OBJECT_EVENTS_ENABLED", "true")
	f.export(t)
	run := f.privateClaim(t, event)
	f.s.finishFunctionTrigger(*run, "failed", "target_not_ready", 0, 0, false)
	f.privateRetry(t, run.ID, "private-authorized-retry", 202)
	retry, err := f.s.claimFunctionTrigger(f.ctx)
	if err != nil || retry == nil || retry.Parent != run.ID || retry.Snapshot.PrivatePolicy != run.Snapshot.PrivatePolicy {
		t.Fatal("retry lost approval", err)
	}
	f.s.finishFunctionTrigger(*retry, "failed", "target_not_ready", 0, 0, false)
	privateTestMode(t, false)
	if !errors.Is(f.s.activateObjectMode(f.ctx), errObjectModeDrain) {
		t.Fatal("switched across enabled subscription")
	}
	f.call(t, "PATCH", "/"+f.trigger, "pause-private-trigger", `"1"`, `{"type":"storage_object_created","enabled":false}`, "event_actor", f.p.BranchID, 200)
	if err = f.s.activateObjectMode(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.privateRetry(t, run.ID, "public-mode-private-redrive", 409)
}

func TestPrivateObjectCompletedAttempt(t *testing.T) {
	f := newStorageEventFixture(t)
	f.privateMode(t)
	f.privateExec(t, `UPDATE function_definitions SET state='active' WHERE slug='onupload'`)
	f.privatePolicy(t, "event_actor", "private-active", "1", 200)
	f.privateCreate(t)
	event := f.publish(t, "uploads/receipt.json", true)
	f.export(t)
	var first string
	for attempt := 1; attempt <= 2; attempt++ {
		run := f.privateClaim(t, event)
		if run.Attempts != attempt {
			t.Fatal("wrong attempt")
		}
		target := functionInstanceTarget{FunctionID: run.Function, ProjectID: run.Project, BranchID: run.Branch, DeploymentID: privateTestDeployment, Generation: 1, Slug: "onupload"}
		req := httptest.NewRequest("POST", "http://event.test/", nil)
		req = req.WithContext(context.WithValue(f.ctx, requestIDKey, run.ID+"-"+strconv.Itoa(attempt)))
		request, err := f.s.beginFunctionEvent(f.ctx, req, target, "fni_1123456789abcdef", "object_storage", "POST")
		if err != nil {
			t.Fatal(err)
		}
		if err = f.s.attachFunctionTriggerAttempt(f.ctx, *run, request.ID); err != nil {
			t.Fatal(err)
		}
		if attempt == 1 {
			first = request.ID
			f.s.finishFunctionEvent(request, 503, 0, "completed")
			f.s.finishFunctionTrigger(*run, "failed", "application_response_failed", 503, 0, true)
			f.privateExec(t, `UPDATE function_trigger_invocations SET next_attempt_at=now() WHERE id=$1`, run.ID)
			continue
		}
		f.s.finishFunctionTrigger(*run, "succeeded", "", 201, 5, false)
		if f.privateReceipt(t, event)["successful_attempt"] != nil {
			t.Fatal("unconfirmed journal treated as success")
		}
		f.s.finishFunctionEvent(request, 201, 5, "completed")
		item := f.privateReceipt(t, event)
		last, ok := item["successful_attempt"].(map[string]any)
		if !ok || item["request_event_id"] != first || last["request_event_id"] != request.ID || last["attempt"] != float64(2) || last["deployment_id"] != privateTestDeployment || last["request_id"] != run.ID+"-2" {
			t.Fatal("missing final request proof")
		}
	}
}

// Restore a public publisher snapshot and a separate queued occurrence
// into a private site. Both retain distinct original receipts without a
// dispatch lease. This fixture does not write any HTTP policy directly.
func TestPrivateObjectRestoredForeignMode(t *testing.T) {
	f := newStorageEventFixture(t)
	publicTrigger := f.create(t)
	tx, err := f.native.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = storageDirectoryLock(f.ctx, tx); err != nil {
		t.Fatal(err)
	}
	id, err := f.s.stageStorageFunctionEvent(f.ctx, tx, f.p, "event-bucket", "uploads/restore.json", strings.Repeat("e", 64), 3)
	if err != nil || id == "" {
		t.Fatal("missing original capture", err)
	}
	var raw []byte
	var mac string
	if err = tx.QueryRow(f.ctx, `SELECT envelope,mac FROM neon_storage.object_events WHERE id=$1`, id).Scan(&raw, &mac); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.export(t) // clear the original rollback marker
	f.call(t, "PATCH", "/"+publicTrigger, "pause-before-restore", `"1"`, `{"type":"storage_object_created","enabled":false}`, "event_actor", f.p.BranchID, 200)
	f.privateMode(t)
	// Model a restored active subscription from a prior public configuration.
	f.privateExec(t, `UPDATE function_triggers SET enabled=true WHERE id=$1`, publicTrigger)
	if f.publish(t, "uploads/no-public-target.json", true) != "" {
		t.Fatal("private capture included public subscription")
	}
	if _, err = f.native.Exec(f.ctx, `INSERT INTO neon_storage.object_events(id,project_id,branch_id,timeline_id,envelope,mac) VALUES($1,$2,$3,$4,$5,$6)`, id, f.p.ProjectID, f.p.BranchID, f.timeline, raw, mac); err != nil {
		t.Fatal(err)
	}
	f.privateExec(t, `UPDATE storage_event_branches SET dirty=true WHERE branch_id=$1`, f.p.BranchID)
	f.export(t)
	restored := f.privateReceipt(t, id)
	if restored["state"] != "failed" || restored["error_code"] != "object_delivery_mode_changed" || restored["attempts"] != float64(0) {
		t.Fatal("foreign outbox entered the live queue")
	}
	queued := "soe_" + randomToken(16)
	logical := storageEventInvocationID(f.p.ProjectID, f.p.BranchID, queued, publicTrigger)
	f.privateExec(t, `INSERT INTO function_trigger_invocations(id,trigger_id,project_id,branch_id,function_id,actor_id,trigger_generation,scheduled_at,snapshot,state,object_event_id)
 SELECT $1,trigger_id,project_id,branch_id,function_id,actor_id,trigger_generation,scheduled_at,
 jsonb_set(snapshot,'{logical_invocation_id}',to_jsonb($1::text)),'queued',$2 FROM function_trigger_invocations WHERE id=$3`, logical, queued, restored["id"])
	if run, err := f.s.claimFunctionTrigger(f.ctx); err != nil || run != nil {
		t.Fatal("foreign queued occurrence claimed", err)
	}
	if item := f.privateReceipt(t, queued); item["state"] != "failed" || item["attempts"] != float64(0) || item["error_code"] != "object_delivery_mode_changed" {
		t.Fatal("foreign queue stranded")
	}
	f.privateRetry(t, logical, "refuse-restored-public", 409)
}
