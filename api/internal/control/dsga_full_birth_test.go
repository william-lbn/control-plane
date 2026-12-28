package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
)

func TestCompleteSingletonBirthRetainsCacheTransitions(t *testing.T) {
	input, plan := supplyFixture(t, 17)
	s := plan.VM.supply()
	s.QualifiedBirthVersion = 1
	s.Targets = s.Targets[:1]
	s.Targets[0].NormalMemoryMaxBytes = plan.VM.ResourceLimits.MemoryMaxBytes
	startup := s.Automatic.Targets[0]
	s.Automatic.Targets = []policy.Target{startup, {VMMemoryBytes: startup.VMMemoryBytes, Buffers: startup.Buffers + 1}}
	s.Automatic.MinimumVMMemoryBytes, s.Automatic.MaximumVMMemoryBytes = 0, 0
	input.MaxMem = input.MinMem

	saved, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.selectBirthTargets(input); err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(plan)
	if err != nil || string(result) != string(saved) {
		t.Fatal("complete singleton must keep original startup, buffers, bounds and version", err)
	}

	for _, delta := range []int{-1, 1} {
		unqualified := input
		unqualified.MinMem += delta
		unqualified.MaxMem += delta
		copy := plan
		copy.VM = plan.VM.clone()
		if err := copy.selectBirthTargets(unqualified); !errors.Is(err, errDSGAProjectBounds) {
			t.Fatalf("geometry outside the original fixed point returned %v", err)
		}
	}
	s.Automatic.MinimumVMMemoryBytes = startup.VMMemoryBytes
	s.Automatic.MaximumVMMemoryBytes = startup.VMMemoryBytes + 1
	if err := plan.selectBirthTargets(input); err == nil {
		t.Fatal("explicit bounds must still agree with the original exact singleton")
	}
}

// 校验默认 CI 夹具能被产品目录解析器接受，真实 HTTP 元数据库测试也复用同一路径。
func TestQualifiedBirthFixedCatalogFixture(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		t.Run("PG"+strconv.Itoa(int(pg)), func(t *testing.T) {
			raw, err := os.ReadFile("testdata/qualified_birth/fixed-pg" + strconv.Itoa(int(pg)) + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var catalog dsgaRuntimeCatalog
			if err := decodeDSGAObject(raw, &catalog); err != nil || len(catalog.Releases) != 5 {
				t.Fatal("invalid four-profile release and private test candidate", err)
			}
			trial := catalog.Releases[4]
			setDSGACatalog(t, catalog)
			row, err := selectDSGAFlavorPolicy(trial.Creation.Namespace, pg, trial.Region, trial.Creation.FlavorID)
			if err != nil || !reflect.DeepEqual(row, trial) {
				t.Fatal("default CI catalog is not accepted by the runtime parser", err)
			}
		})
	}
}

func TestQualifiedBirthHTTPPreservesPublishedFixedTrials(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		t.Run("PG"+strconv.Itoa(int(pg)), func(t *testing.T) {
			path := os.Getenv("DSGA_TEST_FIXED_CATALOG_PG" + strconv.Itoa(int(pg)))
			if path == "" {
				path = "testdata/qualified_birth/fixed-pg" + strconv.Itoa(int(pg)) + ".json"
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var catalog dsgaRuntimeCatalog
			if err := decodeDSGAObject(raw, &catalog); err != nil || len(catalog.Releases) < 2 {
				t.Fatal("expected public release and an appended private candidate", err)
			}
			trial := catalog.Releases[len(catalog.Releases)-1]
			if trial.Creation.PostgresVersion != pg || trial.Bounds.MinCPU != 4000 || trial.Bounds.MaxCPU != 4000 ||
				trial.Bounds.MinMem != 8192 || trial.Bounds.MaxMem != 8192 || trial.Creation.VM.ProtocolVersion != 6 {
				t.Fatal("unexpected published trial")
			}
			original := trial.Creation.VM.supply()
			if original.QualifiedBirthVersion != 1 || len(original.Targets) != 1 || len(original.Automatic.Targets) < 2 ||
				original.Automatic.MinimumVMMemoryBytes != 0 || original.Automatic.MaximumVMMemoryBytes != 0 {
				t.Fatal("published trial must contain the reported implicit singleton with multiple buffer targets")
			}

			f := newDSGAProjectFixture(t)
			f.credentials.kube.namespace = trial.Creation.Namespace
			setDSGACatalog(t, catalog)
			selected, err := selectDSGAFlavorPolicy(trial.Creation.Namespace, pg, trial.Region, trial.Creation.FlavorID)
			if err != nil || !reflect.DeepEqual(selected, trial) {
				t.Fatal("exact private profile unavailable", err)
			}
			ranges := selected.memoryBirthRanges()
			if ranges == nil || !reflect.DeepEqual(*ranges, []birthMemoryRange{{8192, 8192}}) {
				t.Fatal("expected the original 8192 MiB choice only")
			}
			for _, row := range catalog.Releases[:len(catalog.Releases)-1] {
				ranges := row.memoryBirthRanges()
				if ranges == nil || !reflect.DeepEqual(*ranges, []birthMemoryRange{{7168, 7168}, {7168, 8192}, {8192, 8192}}) {
					t.Fatal("old public profile choices changed")
				}
			}

			body := f.body
			body.PostgresVersion, body.RegionID, body.FlavorID = int(pg), trial.Region, trial.Creation.FlavorID
			wrong := trial.Bounds
			wrong.MinMem, wrong.MaxMem = 7168, 7168
			body.Autoscaling = &wrong
			if result := f.request("creation_admin", "fixed-trial-outside-original", body); result.Code != http.StatusUnprocessableEntity {
				t.Fatalf("wrong fixed range returned %d: %s", result.Code, result.Body)
			}
			var reserved int
			if err := f.s.db.QueryRow(f.ctx, `SELECT count(*) FROM dsga_creation_reservations WHERE actor_id='creation_admin'`).Scan(&reserved); err != nil || reserved != 0 {
				t.Fatal("rejected request reserved capacity", reserved, err)
			}

			bounds := trial.Bounds
			body.Autoscaling = &bounds
			const key = "exact-fixed-trial"
			if result := f.request("creation_admin", key, body); result.Code != http.StatusAccepted {
				t.Fatalf("fixed trial returned %d: %s", result.Code, result.Body)
			}
			op, draft, _ := f.reservation(key)
			var persisted createBounds
			if err := f.s.db.QueryRow(f.ctx, `SELECT e.min_cpu_milli,e.max_cpu_milli,e.min_memory_mib,e.max_memory_mib,o.payload FROM operations o JOIN endpoints e ON e.id=o.payload->>'endpoint_id' AND e.project_id=o.project_id WHERE o.id=$1`, op).
				Scan(&persisted.MinCPU, &persisted.MaxCPU, &persisted.MinMem, &persisted.MaxMem, &raw); err != nil || persisted != bounds {
				t.Fatal("persisted fixed trial fee bounds differ", persisted, err)
			}
			var accepted struct {
				createPayload
				Creation dsgaCreationPlan `json:"dsga_creation"`
			}
			if err := json.Unmarshal(raw, &accepted); err != nil || accepted.Creation.validate(accepted.createPayload) != nil ||
				!reflect.DeepEqual(accepted.Creation.VM.supply(), original) || accepted.Creation.Budget != trial.Creation.Budget {
				t.Fatal("persistent operation changed the approved cache/VM budget", err)
			}
			// Exercise the actual acceptance query against this same migrated
			// database. Neither the happy path nor the negatives create a project.
			t.Run("pilot_receipt", func(t *testing.T) {
				p := computePilot{Version: "neon-compute-pilot/v1", Actor: "creation_admin",
					Organization: "org_creation", Key: key, Project: accepted.ProjectID,
					Namespace: selected.Creation.Namespace, Region: body.RegionID, Name: body.Name,
					PG: pg, Flavor: body.FlavorID, Bounds: bounds, Nodes: selected.Creation.VM.Placement.AllowedNodeNames}
				hash := f.s.createRequestHash(p.projectScope(), body)
				tx, err := f.s.db.BeginTx(f.ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(f.ctx)
				if prior, err := p.previousAcceptance(f.ctx, tx, hash, selected); err != nil || !prior {
					t.Fatal("original accepted operation was not recognized", err)
				}
				if _, err := p.previousAcceptance(f.ctx, tx, hash+"-other", selected); err == nil {
					t.Fatal("conflicting request treated as absent")
				}
				if err := tx.Commit(f.ctx); err != nil {
					t.Fatal(err)
				}
				found, err := p.readAcceptance(f.ctx, f.s.db, op, hash)
				if err != nil || !bytes.Equal(found, raw) {
					t.Fatal("versioned operation is not linked to its original reservation", err)
				}
				if _, ok := p.matchesPilotRecord([]byte(draft), selected, false); !ok {
					t.Fatal("original database draft was refused")
				}
				if _, ok := p.matchesPilotRecord(found, selected, true); !ok {
					t.Fatal("original JSONB operation was refused")
				}
				for _, change := range []func(*computePilot){
					func(x *computePilot) { x.Actor += "-other" },
					func(x *computePilot) { x.Project += "-other" },
					func(x *computePilot) { x.Organization += "-other" },
					func(x *computePilot) { x.Key += "-other" },
				} {
					other := p
					change(&other)
					if _, err := other.readAcceptance(f.ctx, f.s.db, op, hash); !errors.Is(err, pgx.ErrNoRows) {
						t.Fatal("wrong receipt identity did not fail closed", err)
					}
				}
				for _, args := range [][2]string{{op + "-other", hash}, {op, hash + "-other"}} {
					if _, err := p.readAcceptance(f.ctx, f.s.db, args[0], args[1]); !errors.Is(err, pgx.ErrNoRows) {
						t.Fatal("operation or keyed request hash mismatch", err)
					}
				}
			})
			input := accepted.createPayload
			input.MinMem++
			if err := accepted.Creation.validateSupply(input); !errors.Is(err, errDSGAProjectBounds) {
				t.Fatalf("frozen operation expanded beyond its original target: %v", err)
			}
			if accepted.Creation.VM.supply().Targets[0].VMMemoryBytes != dsgapi.Uint64(8<<30) {
				t.Fatal("original physical memory target differs")
			}
			t.Setenv("NEON_DSGA_RUNTIME_CATALOG", "not-json-after-acceptance")
			again := f.request("creation_admin", key, body)
			if again.Code != http.StatusAccepted || !strings.Contains(again.Body.String(), op) {
				t.Fatalf("original operation lost on replay: %d", again.Code)
			}
		})
	}
}

func TestPilotCreationErrorOnlyReportsBoundedCode(t *testing.T) {
	cases := []struct {
		body, want string
	}{
		{`{"code":"dsga_resource_plan_invalid","message":"private detail","request_id":"private header"}`, " (dsga_resource_plan_invalid)"},
		{`{"code":"private credential abc"}`, ""},
		{`{"code":"private-token-abc"}`, ""},
		{`{"error":"private body"}`, ""},
		{`{"code":"` + strings.Repeat("a", 65) + `"}`, ""},
		{`{"code":"resource_busy","message":"` + strings.Repeat("s", 4096) + `"}`, ""},
		{"broken JSON", ""},
	}
	for _, c := range cases {
		expected := "original project creation returned HTTP 422" + c.want + "; retain the same request key"
		if got := pilotCreationError(422, []byte(c.body)).Error(); got != expected {
			t.Errorf("unsafe or missing bounded status code: %q", got)
		}
	}
}
