package control

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestRecoveryObservationMigratedPostgres binds the exact production query to
// a freshly migrated, dedicated control_ci schema. No Owner, tenant or cluster
// calls are involved. Live generation and Owner handoff need separate acceptance.
func TestRecoveryObservationMigratedPostgres(t *testing.T) {
	dsn := os.Getenv("NEON_V2_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires a disposable control_ci database")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || cfg.ConnConfig.Database != "control_ci" {
		t.Fatal("requires a disposable control_ci database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	admin, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal("open test database")
	}
	defer admin.Close()
	schema := newID("v2_migration_observe_")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal("create isolated schema")
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		if _, err := admin.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error("clean up isolated schema")
		}
	}()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	if cfg.MaxConns < 2 {
		cfg.MaxConns = 2
	}
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("open isolated schema")
	}
	defer db.Close()
	if err := migrate(ctx, db); err != nil {
		t.Fatalf("control migrations failed: %v", err)
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var current string
	if err := tx.QueryRow(ctx, "SELECT current_schema()").Scan(&current); err != nil || current != schema {
		t.Fatal("unexpected schema")
	}

	// Resolve every table and operator even when the original operation
	// cannot be found. A zero-row query must never become a clean snapshot.
	plan, err := tx.Prepare(ctx, "observe_generation", recoveryConflictsSQL)
	if err != nil {
		t.Fatalf("prepare recovery observation: %v", err)
	}
	g := recoveryInputForTest()
	if len(plan.ParamOIDs) != len(g.conflictArgs()) || len(plan.Fields) != 4 {
		t.Fatal("unexpected identity or observation shape")
	}
	for _, f := range plan.Fields {
		if f.DataTypeOID != pgtype.BoolOID {
			t.Fatal("expected boolean conflict flags")
		}
	}
	var flags recoveryConflicts
	err = tx.QueryRow(ctx, plan.Name, g.conflictArgs()...).
		Scan(&flags.ActiveOperation, &flags.PriorSuspension, &flags.SuspensionIntent, &flags.Retirement)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("missing generation should return no row, got %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	testRecoveryAdmission(t, ctx, db)
}

// Use the control-plane admission locks and migrated index on two PostgreSQL
// sessions. All rows live in the dedicated CI schema. No worker is started.
func testRecoveryAdmission(t *testing.T, ctx context.Context, db *pgxpool.Pool) {
	t.Helper()
	a, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	b, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	if a.Conn().PgConn().PID() == b.Conn().PgConn().PID() {
		t.Fatal("independent sessions required")
	}
	p := createPayload{ProjectID: newID("p_"), BranchID: newID("b_"), EndpointID: newID("ep_")}
	org := newID("org_")
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := a.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO organizations(id,slug,name) VALUES($1,$1,$1)`, org)
	seed(`INSERT INTO projects(id,org_id,name,tenant_id,region_id,postgres_version,state,source,created_at,updated_at)
 VALUES($1,$2,$1,$3,'test',17,'ready','managed',now(),now())`, p.ProjectID, org, newID("tenant_"))
	seed(`INSERT INTO branches(id,project_id,name,timeline_id,state,created_at)
 VALUES($1,$2,$1,$3,'ready',now())`, p.BranchID, p.ProjectID, newID("timeline_"))
	seed(`INSERT INTO endpoints(id,project_id,branch_id,selector,workload_kind,workload_name,service_name,state,role_name,database_name,created_at,updated_at)
 VALUES($1,$2,$3,$4,'neonvm',$5,$5,'active','app_owner','postgres',now(),now())`,
		p.EndpointID, p.ProjectID, p.BranchID, selector(p.EndpointID), kubeName(p.EndpointID))

	for _, finish := range []string{"rollback", "commit"} {
		t.Run(finish, func(t *testing.T) {
			tx, err := a.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if err := lockDSGAProjectParents(ctx, tx, p); err != nil {
				t.Fatal(err)
			}
			// NOWAIT distinguishes a real row conflict from a pool timeout.
			rows := []struct{ query, id string }{
				{"SELECT id FROM projects WHERE id=$1 FOR UPDATE NOWAIT", p.ProjectID},
				{"SELECT id FROM branches WHERE id=$1 FOR UPDATE NOWAIT", p.BranchID},
				{"SELECT id FROM endpoints WHERE id=$1 FOR UPDATE NOWAIT", p.EndpointID},
			}
			for _, row := range rows {
				var found string
				err := b.QueryRow(ctx, row.query, row.id).Scan(&found)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
					t.Fatalf("expected row contention for %s, got %v", row.query, err)
				}
			}
			if finish == "rollback" {
				err = tx.Rollback(ctx)
			} else {
				err = tx.Commit(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				var id string
				if err := b.QueryRow(ctx, row.query, row.id).Scan(&id); err != nil || id != row.id {
					t.Fatalf("row not released for %s, got %v", row.query, err)
				}
			}
		})
	}

	// The short admission transaction alone cannot span an Owner action.
	// Committed active operations must still exclude a second admission.
	for _, state := range []string{"queued", "running", "retry_wait"} {
		t.Run(state, func(t *testing.T) {
			const insert = `INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id)
 VALUES($1,$2,'endpoint',$3,'update_endpoint',$4,$5,$6)`
			first := newID("op_")
			insertOp := func(conn *pgxpool.Conn, id, status string) error {
				_, err := conn.Exec(ctx, insert, id, p.ProjectID, p.EndpointID, status, newID("actor_"), newID("req_"))
				return err
			}
			if err := insertOp(a, first, state); err != nil {
				t.Fatal(err)
			}
			second := newID("op_")
			err := insertOp(b, second, "queued")
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "one_active_endpoint_operation" {
				t.Fatalf("expected endpoint operation conflict, got %v", err)
			}
			finish := func(id string) {
				t.Helper()
				tag, err := a.Exec(ctx, "UPDATE operations SET state='cancelled',finished_at=now() WHERE id=$1", id)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("close isolated operation: %v", err)
				}
			}
			finish(first)
			if err := insertOp(b, second, "queued"); err != nil {
				t.Fatalf("endpoint remained blocked after terminal state: %v", err)
			}
			finish(second)
		})
	}
	t.Run("lifecycle_evidence", func(t *testing.T) {
		testRecoverySnapshot(t, ctx, a, b, p)
	})
}

// Exercise the migrated metadata query with all constraints and triggers on.
// The reader and the lifecycle writer are separate physical connections.
// No metadata outside the disposable test schema or Owner calls are needed.
func testRecoverySnapshot(t *testing.T, ctx context.Context, a, b *pgxpool.Conn, p createPayload) {
	t.Helper()
	g := recoveryInputForTest()
	g.Project, g.Branch, g.Endpoint, g.Operation = p.ProjectID, p.BranchID, p.EndpointID, newID("op_")
	one := func(query string, args ...any) {
		t.Helper()
		tag, err := b.Exec(ctx, query, args...)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("metadata write %s: %v", tag, err)
		}
	}
	one(`INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload,lease_owner,lease_expires_at)
 SELECT $1,br.project_id,'project',br.project_id,'create_project_dsga_v1','running',$2,$3,
 jsonb_build_object('project_id',br.project_id,'branch_id',br.id,'endpoint_id',$4::text,'timeline_id',br.timeline_id,
   'dsga_creation',jsonb_build_object('protocol_version',1,'postgres_version',p.postgres_version)),
 $5,clock_timestamp()+interval '5 minutes'
 FROM branches br JOIN projects p ON br.project_id=p.id WHERE br.id=$6 AND br.project_id=$7`,
		g.Operation, newID("actor_"), newID("req_"), g.Endpoint, newID("worker_"), g.Branch, g.Project)
	one(`INSERT INTO dsga_creation_bindings(operation_id,namespace,vm_name,incarnation,compute_instance_id,intent_digest,vm_uid,config_uid)
 SELECT id,$2,$3,$4,$5,pg_catalog.sha256(pg_catalog.convert_to(payload::text,'UTF8')),$6,$7 FROM operations WHERE id=$1`,
		g.Operation, g.Namespace, kubeName(g.Endpoint), g.Incarnation, g.Compute, g.VM, g.Config)
	one(`INSERT INTO dsga_creation_supply_facts(operation_id,kind,value) VALUES($1,'runtime_selection','{}')`, g.Operation)
	steps := dsgaProjectCreateSteps()
	for ordinal, name := range steps {
		one(`INSERT INTO operation_steps(operation_id,ordinal,name,state) VALUES($1,$2,$3,'succeeded')`, g.Operation, ordinal, name)
	}
	one(`UPDATE operations SET state='succeeded',finished_at=now(),lease_owner=NULL,lease_expires_at=NULL WHERE id=$1`, g.Operation)

	type reader interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}
	read := func(q reader, generation recoveryGeneration) (recoveryConflicts, error) {
		var c recoveryConflicts
		err := q.QueryRow(ctx, recoveryConflictsSQL, generation.conflictArgs()...).
			Scan(&c.ActiveOperation, &c.PriorSuspension, &c.SuspensionIntent, &c.Retirement)
		return c, err
	}
	expect := func(q reader, want recoveryConflicts) {
		t.Helper()
		got, err := read(q, g)
		if err != nil || got != want {
			t.Fatalf("recovery conflicts got %+v, want %+v: %v", got, want, err)
		}
	}
	expect(a, recoveryConflicts{})
	stale := g
	stale.VM = newID("vm_")
	if _, err := read(a, stale); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stale VM must not resolve: %v", err)
	}

	// Leave the final success intact. None of these damaged histories should
	// be confused with a complete and uncontested generation.
	for _, tc := range []struct {
		name, edit string
		rows       int64
	}{
		{"missing", `DELETE FROM operation_steps WHERE operation_id=$1 AND name='confirm_native_initialization'`, 1},
		{"reordered", `UPDATE operation_steps SET name=CASE name
 WHEN 'sql_probe_via_proxy' THEN 'publish_proxy_route' ELSE 'sql_probe_via_proxy' END
 WHERE operation_id=$1 AND name IN ('publish_proxy_route','sql_probe_via_proxy')`, 2},
		{"extra", `INSERT INTO operation_steps(operation_id,ordinal,name,state)
 SELECT operation_id,max(ordinal)+1,'unexpected','succeeded' FROM operation_steps WHERE operation_id=$1 GROUP BY operation_id`, 1},
		{"unfinished", `UPDATE operation_steps SET state='running' WHERE operation_id=$1 AND name='sql_probe_via_proxy'`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := b.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if tag, err := tx.Exec(ctx, tc.edit, g.Operation); err != nil || tag.RowsAffected() != tc.rows {
				t.Fatalf("test edit %s: %v", tag, err)
			}
			if _, err := read(tx, g); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("incomplete generation must not resolve: %v", err)
			}
		})
	}

	// A previously clean repeatable-read snapshot stays clean after admission.
	// Only a fresh check can see the new operation. Neither authorizes a write.
	tx, err := a.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	expect(tx, recoveryConflicts{})
	suspension := newID("op_")
	one(`INSERT INTO operations(id,project_id,resource_type,resource_id,action,state,actor_id,request_id,payload)
 SELECT $1,o.project_id,'endpoint',o.payload->>'endpoint_id',$2,'queued',$3,$4,
 jsonb_build_object('project_id',o.project_id,'branch_id',o.payload->>'branch_id',
 'endpoint_id',o.payload->>'endpoint_id','vm_uid',b.vm_uid,'creation_operation_id',o.id)
 FROM operations o JOIN dsga_creation_bindings b ON b.operation_id=o.id WHERE o.id=$5`,
		suspension, dsgaSuspendAction, newID("actor_"), newID("req_"), g.Operation)
	expect(tx, recoveryConflicts{})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	want := recoveryConflicts{ActiveOperation: true, PriorSuspension: true}
	expect(a, want)
	one(`UPDATE operations SET state='running',lease_owner=$2,lease_expires_at=clock_timestamp()+interval '5 minutes'
 WHERE id=$1 AND state='queued'`, suspension, newID("worker_"))
	one(`INSERT INTO dsga_suspension_intents(operation_id,intent)
 SELECT $1::text,jsonb_build_object('selection',jsonb_build_object('next',jsonb_build_object(
   'namespace',namespace,'name',vm_name,'incarnation',incarnation,'suspension_operation',$1::text,
   'instance',jsonb_build_object('vm_uid',vm_uid,'compute_instance_id',compute_instance_id))))
 FROM dsga_creation_bindings WHERE operation_id=$2`, suspension, g.Operation)
	want.SuspensionIntent = true
	expect(a, want)
	one(`INSERT INTO dsga_suspension_retirements(operation_id,vm_uid,drain_resource_version)
 VALUES($1,$2,$3)`, suspension, g.VM, newID("rv_"))
	want.Retirement = true
	expect(a, want)
	one(`UPDATE operations SET state='failed',finished_at=now(),lease_owner=NULL,lease_expires_at=NULL WHERE id=$1`, suspension)
	want.ActiveOperation = false
	expect(a, want)
}
