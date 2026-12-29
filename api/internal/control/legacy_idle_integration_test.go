package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLegacyIdlePolicyIntegration(t *testing.T) {
	dsn := os.Getenv("NEON_V2_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("NEON_V2_TEST_DATABASE_URL not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil || config.ConnConfig.Database != "control_ci" {
		t.Fatal("dedicated disposable control_ci required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "v2_migration_legacy_idle_" + stableSuffix("test", "idle", newID("schema_"))
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	admin.Close()
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.MaxConns = 6
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEON_V2_SCALE_ZERO_ENABLED", "true")
	// Only the metadata DB is under test. An unconfigured kube client has
	// no URL scheme and reports an unavailable observation on decoration.
	s := &server{db: db, kube: &kubeClient{http: &http.Client{}}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, e := db.Exec(ctx, sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO organizations(id,slug,name) VALUES('org_idle','legacy-idle','Legacy idle')`)
	exec(`INSERT INTO users(id,username,password_hash,role) VALUES('idle_user','idle_user','unused','viewer')`)
	exec(`INSERT INTO organization_members(org_id,user_id,role) VALUES('org_idle','idle_user','viewer')`)
	exec(`INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at) VALUES($1,'idle_user',$2,now()+interval '1 hour')`, digest("idle-session"), digest("idle-csrf"))
	exec(`INSERT INTO projects(id,org_id,name,tenant_id,region_id,postgres_version,state,source,created_at,updated_at)
 VALUES('prj_idle','org_idle','Legacy idle','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','rke2-lab',16,'ready','managed',now(),now())`)
	exec(`INSERT INTO branches(id,project_id,name,timeline_id,is_default,protected,state,created_at)
 VALUES('br_idle','prj_idle','main','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',true,true,'ready',now())`)
	exec(`INSERT INTO project_grants(project_id,user_id,role) VALUES('prj_idle','idle_user','editor')`)
	exec(`INSERT INTO api_keys(id,user_id,org_id,project_id,name,key_hash,max_role,expires_at)
 VALUES('idle_key','idle_user','org_idle','prj_idle','test',$1,'editor',now()+interval '1 hour')`, digest("ncp_idle_fixture"))
	for _, endpoint := range []string{"ep_legacy", "ep_edit", "ep_race"} {
		kind := "read_only"
		if endpoint == "ep_legacy" {
			kind = "read_write"
		}
		exec(`INSERT INTO endpoints(id,project_id,branch_id,selector,workload_kind,workload_name,service_name,state,role_name,database_name,
 endpoint_type,scale_to_zero,idle_timeout_seconds,created_at,updated_at) VALUES($1,'prj_idle','br_idle',$2,'neonvm',$3,$3,
 'active','cloud_admin','postgres',$4,true,60,now()-interval '1 hour',now()-interval '30 minutes')`, endpoint, selector(endpoint), kubeName(endpoint), kind)
	}
	seed := func(endpoint string) {
		exec(`INSERT INTO metric_samples(endpoint_id,sampled_at,observed_state,connections)
 SELECT $1,now()-i*interval '1 second','active',0 FROM generate_series(5,95,30) i`, endpoint)
	}
	var born time.Time
	if err = db.QueryRow(ctx, "SELECT clock_timestamp()-interval '1 hour'").Scan(&born); err != nil {
		t.Fatal(err)
	}
	queue := func(endpoint string, version int64) (string, error) {
		p := suspendPayload{ProjectID: "prj_idle", EndpointID: endpoint, WorkloadName: kubeName(endpoint), ExpectedVMUID: "vm-legacy"}
		return s.queueLegacySuspend(ctx, p, dsgaIdleActor, newID("req_"), &legacyIdleObservation{version: version, seconds: 60, born: born})
	}
	mux := s.routes()
	patch := func(endpoint string, version int64, enable, key bool, afterAuth func()) int {
		path := "/api/v1/projects/prj_idle/endpoints/" + endpoint + "/lifecycle"
		body := fmt.Sprintf(`{"scale_to_zero":%t,"idle_timeout_seconds":60}`, enable)
		r := httptest.NewRequest(http.MethodPatch, path, strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("If-Match", fmt.Sprintf(`"%d"`, version))
		if key {
			r.Header.Set("Authorization", "Bearer ncp_idle_fixture")
		} else {
			r.AddCookie(&http.Cookie{Name: "neon_v2_session", Value: "idle-session"})
			r.AddCookie(&http.Cookie{Name: "neon_v2_csrf", Value: "idle-csrf"})
			r.Header.Set("X-CSRF-Token", "idle-csrf")
		}
		w := httptest.NewRecorder()
		if afterAuth == nil {
			mux.ServeHTTP(w, r)
		} else {
			// Force the exact interleaving between real route authorization
			// and the policy transaction. Do not forge an authenticated user.
			r.SetPathValue("project", "prj_idle")
			r.SetPathValue("endpoint", endpoint)
			called := false
			s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				afterAuth()
				s.endpointLifecycle(w, r)
			}), true).ServeHTTP(w, r)
			if !called {
				t.Fatal("initial authorization failed", w.Code)
			}
		}
		return w.Code
	}

	// A busy sample committed after discovery, or a still-running probe,
	// prevents a queue, even when the earlier window was eligible.
	seed("ep_legacy")
	release, err := s.acquireProbeGate(ctx, "ep_legacy", true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = queue("ep_legacy", 1)
	release()
	if !errors.Is(err, errLegacyIdleChanged) {
		t.Fatal("in-flight sample ignored", err)
	}
	exec(`INSERT INTO metric_samples(endpoint_id,sampled_at,observed_state,connections) VALUES('ep_legacy',clock_timestamp(),'active',1)`)
	if _, err = queue("ep_legacy", 1); !errors.Is(err, errLegacyIdleChanged) {
		t.Fatal("new activity ignored", err)
	}
	exec(`DELETE FROM metric_samples WHERE endpoint_id='ep_legacy' AND connections=1`)
	op, err := queue("ep_legacy", 1)
	if err != nil || op == "" {
		t.Fatal("eligible legacy endpoint", err)
	}
	for _, state := range []string{"queued", "running", "retry_wait", "failed"} {
		exec(`UPDATE operations SET state=$2,retryable=true WHERE id=$1`, op, state)
		if code := patch("ep_legacy", 1, false, false, nil); code != 409 {
			t.Fatal("pending operation allowed edit", state, code)
		}
		if _, e := queue("ep_legacy", 1); e == nil {
			t.Fatal("duplicate suspension", state)
		}
		var unchanged bool
		if err = db.QueryRow(ctx, `SELECT action='suspend_endpoint' AND state=$2 AND payload->>'expected_vm_uid'='vm-legacy'
 AND actor_id=$3 AND NOT (payload ? 'version') FROM operations WHERE id=$1`, op, state, dsgaIdleActor).Scan(&unchanged); err != nil || !unchanged {
			t.Fatal("existing operation changed", state, err)
		}
	}
	exec(`UPDATE operations SET retryable=false WHERE id=$1`, op)
	if code := patch("ep_legacy", 1, false, false, nil); code != 200 {
		t.Fatal("closed operation blocked policy edit", code)
	}
	if _, err = queue("ep_legacy", 1); !errors.Is(err, errLegacyIdleChanged) {
		t.Fatal("disabled policy queued", err)
	}
	if code := patch("ep_legacy", 2, true, true, nil); code != 200 {
		t.Fatal("scoped editor key", code)
	}
	for _, version := range []int64{1, 3} {
		if _, err = queue("ep_legacy", version); !errors.Is(err, errLegacyIdleChanged) {
			t.Fatal("old sample reused", version, err)
		}
	}

	// Both orderings must serialize on the same endpoint. The successful
	// decision excludes the other even if both started from version 1.
	seed("ep_race")
	queued := make(chan error, 1)
	go func() { _, e := queue("ep_race", 1); queued <- e }()
	code := patch("ep_race", 1, false, false, nil)
	queueErr := <-queued
	if !((code == 200 && errors.Is(queueErr, errLegacyIdleChanged)) || (code == 409 && queueErr == nil)) {
		t.Fatal("non-serial idle decision", code, queueErr)
	}
	var consistent bool
	if err = db.QueryRow(ctx, `SELECT e.scale_to_zero=(EXISTS(SELECT 1 FROM operations o
 WHERE o.resource_id=e.id AND o.action='suspend_endpoint' AND o.state='queued'))
 AND e.version=CASE WHEN e.scale_to_zero THEN 1 ELSE 2 END FROM endpoints e WHERE id='ep_race'`).Scan(&consistent); err != nil || !consistent {
		t.Fatal("persisted policy disagrees with operation", err)
	}

	for _, tc := range []struct {
		key             bool
		revoke, restore string
	}{
		{false, `DELETE FROM project_grants WHERE user_id='idle_user'`, `INSERT INTO project_grants(project_id,user_id,role) VALUES('prj_idle','idle_user','editor')`},
		{false, `UPDATE users SET disabled=true WHERE id='idle_user'`, `UPDATE users SET disabled=false WHERE id='idle_user'`},
		{false, `UPDATE sessions SET revoked_at=clock_timestamp() WHERE user_id='idle_user'`, `UPDATE sessions SET revoked_at=NULL WHERE user_id='idle_user'`},
		{true, `UPDATE api_keys SET expires_at=clock_timestamp() WHERE id='idle_key'`, `UPDATE api_keys SET expires_at=now()+interval '1 hour' WHERE id='idle_key'`},
		{true, `UPDATE api_keys SET max_role='viewer' WHERE id='idle_key'`, `UPDATE api_keys SET max_role='editor' WHERE id='idle_key'`},
	} {
		if code := patch("ep_edit", 1, false, tc.key, func() { exec(tc.revoke) }); code != 403 {
			t.Fatal("lost authorization accepted", code)
		}
		exec(tc.restore)
	}
	if code := patch("ep_edit", 1, false, false, nil); code != 200 {
		t.Fatal("failed edit changed version", code)
	}
	if _, err = s.queueSuspend(ctx, suspendPayload{ProjectID: "prj_idle", EndpointID: "ep_edit", WorkloadName: kubeName("ep_edit")}, "idle_user", "manual"); err != nil {
		t.Fatal("disabled auto policy prevented manual suspension", err)
	}
}
