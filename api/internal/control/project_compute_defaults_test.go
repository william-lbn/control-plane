package control

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestProjectComputeDefaultsExactSelection(t *testing.T) {
	row := sizingRelease(t)
	alt := row
	alt.DefaultFlavor = false
	alt.Creation.FlavorID = "alternate"
	d := projectComputeDefaults{ProjectID: "prj_example", PostgresVersion: 17, RegionID: row.Region, Inherited: true}
	c := d.catalog([]dsgaProjectPolicy{row, alt})
	first, err := d.view(c)
	if err != nil || !first.Inherited || first.Stale || first.Revision != 0 || first.Autoscaling != row.initialBounds() || first.FlavorID != row.Creation.FlavorID || len(first.CatalogVersion) != 64 {
		t.Fatal(first, err)
	}
	fixed := createBounds{500, 500, 1024, 1024}
	patch := projectComputePatch{Revision: &first.Revision, CatalogVersion: c.version, FlavorID: &alt.Creation.FlavorID, Autoscaling: &fixed}
	saved, err := d.apply(c, patch)
	if err != nil || saved.Inherited || saved.Revision != 1 || saved.Autoscaling != fixed {
		t.Fatal(saved, err)
	}
	for _, kind := range []string{"read_write", "read_only"} {
		body := endpointCreateRequest{Type: kind, ComputeDefaultsRevision: &saved.Revision, CatalogVersion: c.version}
		policy, selected, creation, err := saved.endpoint(c, body)
		if err != nil || selected != fixed || policy.Creation.FlavorID != "alternate" || creation.VM.RunnerPodResources.CPURequestMilli != 500 {
			t.Fatal(kind, selected, err)
		}
	}
	for _, tc := range []struct {
		body   endpointCreateRequest
		flavor string
		bounds createBounds
	}{
		{endpointCreateRequest{}, "alternate", fixed},
		{endpointCreateRequest{FlavorID: "alternate"}, "alternate", row.initialBounds()},
		{endpointCreateRequest{Autoscaling: &row.Bounds}, row.Creation.FlavorID, row.Bounds},
		{endpointCreateRequest{FlavorID: row.Creation.FlavorID, Autoscaling: &row.Bounds, CatalogVersion: c.version}, row.Creation.FlavorID, row.Bounds},
	} {
		policy, selected, _, err := saved.endpoint(c, tc.body)
		if err != nil || selected != tc.bounds || policy.Creation.FlavorID != tc.flavor {
			t.Fatal("override mixed with persisted settings", selected, err)
		}
	}
	if _, err = saved.apply(c, patch); !errors.Is(err, errComputeDefaultsChanged) {
		t.Fatal("old revision accepted", err)
	}
	reset, err := saved.apply(c, projectComputePatch{Revision: &saved.Revision, CatalogVersion: c.version, Inherited: true})
	if err != nil || !reset.Inherited || reset.Revision != 2 || reset.CatalogVersion != "" {
		t.Fatal(reset, err)
	}
	_, bounds, _, err := reset.endpoint(c, endpointCreateRequest{})
	if err != nil || bounds != row.initialBounds() {
		t.Fatal("reset kept old bounds", bounds, err)
	}
	if saved.Autoscaling != fixed || row.initialBounds() == fixed {
		t.Fatal("setting or catalog mutated")
	}
}

func TestProjectComputeDefaultsVersionAndScope(t *testing.T) {
	rows := dsgaFlavorCatalogFixture(t).Releases
	d := projectComputeDefaults{ProjectID: "prj_example", PostgresVersion: 17, RegionID: "test", Inherited: true}
	c := d.catalog(rows)
	other := rows[0]
	other.Region = "elsewhere"
	other.Creation.FlavorID = "elsewhere"
	if len(c.policies) != 2 || c.version != d.catalog([]dsgaProjectPolicy{rows[1], other, rows[0]}).version {
		t.Fatal("scope changed during reorder")
	}
	f := rows[1].Creation.FlavorID
	patch := projectComputePatch{Revision: &d.Revision, CatalogVersion: c.version, FlavorID: &f, Autoscaling: &rows[1].Bounds}
	saved, err := d.apply(c, patch)
	if err != nil {
		t.Fatal(err)
	}
	replacement := d.catalog([]dsgaProjectPolicy{rows[0], rows[2], other})
	got, err := saved.view(replacement)
	if err != nil || !got.Stale || got.Inherited || got.FlavorID != f || got.CatalogVersion != replacement.version || got.Autoscaling != saved.Autoscaling {
		t.Fatal(got, err)
	}
	if _, _, _, err := saved.endpoint(replacement, endpointCreateRequest{}); !errors.Is(err, errComputeDefaultsChanged) {
		t.Fatal("removed flavor fell back to default", err)
	}
	if _, _, _, err := saved.endpoint(replacement, endpointCreateRequest{FlavorID: rows[0].Creation.FlavorID, CatalogVersion: replacement.version}); err != nil {
		t.Fatal("valid override rejected", err)
	}
	for _, flavor := range []string{"", other.Creation.FlavorID, "unknown"} {
		patch.FlavorID = &flavor
		if _, err := d.apply(c, patch); err == nil {
			t.Fatal("invalid or foreign flavor accepted", flavor)
		}
	}
	for _, body := range []endpointCreateRequest{
		{ComputeDefaultsRevision: &saved.Revision},
		{CatalogVersion: c.version},
		{CatalogVersion: "invalid", FlavorID: f},
		{ComputeDefaultsRevision: &d.Revision, CatalogVersion: c.version},
		{ComputeDefaultsRevision: &saved.Revision, CatalogVersion: c.version, FlavorID: f},
		{FlavorID: f, CatalogVersion: replacement.version},
	} {
		if _, _, _, err := saved.endpoint(c, body); err == nil {
			t.Fatal("stale or mixed preview accepted")
		}
	}
	// Historical hashes include password and autoscaling even on a reader.
	raw, err := json.Marshal(endpointCreateRequest{BranchID: "br", Type: "read_only"})
	if err != nil || string(raw) != `{"branch_id":"br","password":"","type":"read_only","autoscaling":null}` {
		t.Fatal("legacy key representation changed", string(raw), err)
	}
}

func TestProjectComputeDefaultsRejectInvalidBounds(t *testing.T) {
	row := sizingRelease(t)
	d := projectComputeDefaults{PostgresVersion: 17, RegionID: row.Region, Inherited: true}
	c := d.catalog([]dsgaProjectPolicy{row})
	p := projectComputePatch{Revision: &d.Revision, CatalogVersion: c.version, FlavorID: &row.Creation.FlavorID}
	if p.valid() {
		t.Fatal("incomplete selection accepted")
	}
	for _, b := range []createBounds{{500, 501, 1024, 1024}, {1000, 500, 1024, 1024}, {500, 500, 1025, 1025}, {500, 500, 2048, 2048}, {500, 2250, 1024, 1024}, {500, 500, 4096, 1024}} {
		p.Autoscaling = &b
		if _, err := d.apply(c, p); !errors.Is(err, errDSGAProjectBounds) {
			t.Fatal("invalid selection accepted", b, err)
		}
	}
	p.Inherited = true
	if p.valid() {
		t.Fatal("mixed reset accepted")
	}
	p = projectComputePatch{Inherited: true, CatalogVersion: c.version}
	if p.valid() {
		t.Fatal("revision omission treated as zero")
	}
}

func TestProjectComputeDefaultsCapabilityTokens(t *testing.T) {
	catalog := dsgaFlavorCatalogFixture(t)
	setDSGACatalog(t, catalog)
	s := server{kube: &kubeClient{namespace: "neon"}}
	runtimes, flavors := s.runtimeChoices()
	if len(runtimes) != 2 || len(flavors) != 4 {
		t.Fatal("catalog projection missing")
	}
	for _, option := range append(runtimes, flavors...) {
		d := projectComputeDefaults{ProjectID: "prj_example", PostgresVersion: option.PostgresVersion, RegionID: option.RegionID}
		if option.CatalogVersion != d.catalog(catalog.Releases).version {
			t.Fatal("capabilities and preview differ", option)
		}
	}
	if runtimes[0].CatalogVersion == runtimes[1].CatalogVersion {
		t.Fatal("different majors shared a token")
	}
}
