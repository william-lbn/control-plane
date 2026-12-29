package control

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestDSGAProjectCatalogGuardMatchesPublishedScope(t *testing.T) {
	for _, release := range []dsgaRuntimeCatalog{dsgaReleaseCatalogFixture(t), dsgaFlavorCatalogFixture(t)} {
		setDSGACatalog(t, release)
		s := &server{kube: &kubeClient{namespace: "neon"}}
		runtimes, flavors := s.runtimeChoices()
		if len(runtimes) != 2 || len(flavors) != 0 && len(flavors) != 4 {
			t.Fatal("missing project choices")
		}
		if (release.ProtocolVersion == 3) != (len(flavors) == 4) {
			t.Fatal("named projection differs")
		}
		rows, err := readDSGARuntimePolicies(s.kube.namespace)
		if err != nil {
			t.Fatal(err)
		}
		for _, choice := range append(runtimes, flavors...) {
			if !choice.ProjectCatalogGuard || !computeCatalogToken.MatchString(choice.CatalogVersion) {
				t.Fatal("project guard not advertised")
			}
			body := dsgaProjectDescription{PostgresVersion: choice.PostgresVersion, Region: choice.RegionID,
				FlavorID: choice.FlavorID, CatalogVersion: projectCatalogVersion(choice.CatalogVersion)}
			policy, err := body.selectPolicy(rows)
			if err != nil || policy.Region != choice.RegionID || policy.Creation.postgresVersion() != choice.PostgresVersion ||
				(choice.FlavorID != "" && policy.Creation.FlavorID != choice.FlavorID) {
				t.Fatal("advertised selection rejected", err)
			}
		}
	}
}

func TestDSGAProjectCatalogGuardRejectsReplacedPolicy(t *testing.T) {
	row := sizingRelease(t)
	scope := projectComputeDefaults{PostgresVersion: row.Creation.postgresVersion(), RegionID: row.Region}
	version := scope.catalog([]dsgaProjectPolicy{row}).version
	bounds := row.initialBounds()
	body := dsgaProjectDescription{Region: row.Region, PostgresVersion: scope.PostgresVersion,
		FlavorID: row.Creation.FlavorID, Bounds: &bounds, CatalogVersion: projectCatalogVersion(version)}
	changed := row
	changed.Creation.Image = "registry.test/neon/replacement@sha256:" + strings.Repeat("b", 64)
	if _, _, err := changed.requestedCompute(body.Bounds); err != nil {
		t.Fatal("same sizing must remain admissible", err)
	}
	if _, err := body.selectPolicy([]dsgaProjectPolicy{changed}); !errors.Is(err, errComputeDefaultsChanged) {
		t.Fatal("silently switched runtime", err)
	}
	if _, err := body.selectPolicy(nil); !errors.Is(err, errComputeDefaultsChanged) {
		t.Fatal("withdrawn regional catalog", err)
	}
	other := changed
	other.Region += "-other"
	if _, err := body.selectPolicy([]dsgaProjectPolicy{other, row}); err != nil {
		t.Fatal("unrelated region invalidated token", err)
	}
	body.Region = ""
	if _, err := body.selectPolicy([]dsgaProjectPolicy{row, other}); !errors.Is(err, errDSGARuntimeUnavailable) {
		t.Fatal("token resolved an ambiguous region", err)
	}
	if _, err := body.selectPolicy([]dsgaProjectPolicy{changed}); !errors.Is(err, errComputeDefaultsChanged) {
		t.Fatal("omitted region bypassed token", err)
	}
	body.CatalogVersion = ""
	if policy, err := body.selectPolicy([]dsgaProjectPolicy{changed}); err != nil || policy.Creation.Image != changed.Creation.Image {
		t.Fatal("legacy selection lost", err)
	}
}

func TestDSGAProjectCatalogGuardPreservesRequestIdentity(t *testing.T) {
	s := &server{idempotencyKey: make([]byte, 32)}
	const scope = "POST:/organizations/org/projects"
	const legacy = `{"name":"Project","password":"","default_branch_name":"main","region_id":"test","flavor_id":"standard","postgres_version":17,"autoscaling":null}`
	var request projectCreateRequest
	if err := json.Unmarshal([]byte(legacy), &request); err != nil {
		t.Fatal(err)
	}
	oldHash := s.createRequestHash(scope, json.RawMessage(legacy))
	if request.CatalogVersion != "" || s.createRequestHash(scope, request) != oldHash {
		t.Fatal("changed pre-guard idempotency hash")
	}
	request.CatalogVersion = projectCatalogVersion(strings.Repeat("a", 64))
	raw, err := json.Marshal(request)
	var replay projectCreateRequest
	if err != nil || json.Unmarshal(raw, &replay) != nil || replay.CatalogVersion != request.CatalogVersion {
		t.Fatal("guard did not round trip")
	}
	hash := s.createRequestHash(scope, request)
	if hash == oldHash || s.createRequestHash(scope, replay) != hash {
		t.Fatal("unstable guarded replay")
	}
	replay.CatalogVersion = projectCatalogVersion(strings.Repeat("b", 64))
	if s.createRequestHash(scope, replay) == hash {
		t.Fatal("same key could silently change selection")
	}
	for _, raw := range []string{`null`, `""`, `42`, `"expired"`, `"` + strings.Repeat("A", 64) + `"`} {
		if json.Unmarshal([]byte(`{"catalog_version":`+raw+`}`), &projectCreateRequest{}) == nil {
			t.Fatal("malformed precondition accepted", raw)
		}
	}
}
