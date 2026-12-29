package control

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestComputeLifecycleExactPolicy(t *testing.T) {
	c := idleCapability("available", true)
	if c.DefaultScaleToZero || c.DefaultIdleTimeoutSeconds != 300 || c.MinIdleTimeoutSeconds != 60 || c.MaxIdleTimeoutSeconds != 3600 || c.StepSeconds != 1 {
		t.Fatal("capability disagrees with endpoint migration", c)
	}
	for _, p := range []computeLifecycle{{true, 60}, {true, 61}, {true, 719}, {false, 3600}} {
		raw, err := json.Marshal(p)
		var got computeLifecycle
		if err != nil || json.Unmarshal(raw, &got) != nil || got != p {
			t.Fatalf("policy changed: %s", raw)
		}
	}
	for _, raw := range []string{
		`null`, `{}`, `{"idle_timeout_seconds":120}`, `{"scale_to_zero":true}`,
		`{"scale_to_zero":false,"idle_timeout_seconds":59}`,
		`{"scale_to_zero":true,"idle_timeout_seconds":3601}`,
		`{"scale_to_zero":true,"idle_timeout_seconds":120.5}`,
		`{"scale_to_zero":true,"idle_timeout_seconds":"120"}`,
		`{"scale_to_zero":false,"idle_timeout_seconds":120,"extra":true}`,
	} {
		var request endpointCreateRequest
		if json.Unmarshal([]byte(`{"lifecycle":`+raw+`}`), &request) == nil {
			t.Fatal("accepted malformed policy", raw)
		}
	}
	raw, err := json.Marshal(endpointCreateRequest{BranchID: "br", Type: "read_only"})
	if err != nil || string(raw) != `{"branch_id":"br","password":"","type":"read_only","autoscaling":null}` {
		t.Fatal("omission changed historic idempotency bytes", string(raw))
	}
}

func TestComputeLifecycleIndependentDefaults(t *testing.T) {
	rows := dsgaFlavorCatalogFixture(t).Releases
	d := projectComputeDefaults{PostgresVersion: 17, RegionID: "test", Inherited: true, LifecycleInherited: true, Lifecycle: defaultComputeLifecycle()}
	c := d.catalog(rows)
	choice := computeLifecycle{true, 617}
	p := projectComputePatch{Revision: &d.Revision, CatalogVersion: c.version, Lifecycle: choice}
	saved, err := d.apply(c, p)
	if err != nil || !saved.Inherited || saved.LifecycleInherited || saved.Lifecycle != choice || saved.Revision != 1 {
		t.Fatal(saved, err)
	}
	if _, err = saved.apply(c, p); !errors.Is(err, errComputeDefaultsChanged) {
		t.Fatal("old idle revision accepted", err)
	}
	sizing := projectComputePatch{Revision: &saved.Revision, CatalogVersion: c.version, FlavorID: &rows[1].Creation.FlavorID, Autoscaling: &rows[1].Bounds}
	selected, err := saved.apply(c, sizing)
	if err != nil || selected.Lifecycle != choice || selected.Inherited || selected.Revision != 2 {
		t.Fatal(selected, err)
	}
	rotated := d.catalog(rows[:1])
	reset := projectComputePatch{Revision: &selected.Revision, CatalogVersion: rotated.version, LifecycleInherited: true}
	cleared, err := selected.apply(rotated, reset)
	if err != nil || !cleared.LifecycleInherited || cleared.Lifecycle != defaultComputeLifecycle() || cleared.CatalogVersion != c.version || cleared.FlavorID != selected.FlavorID || cleared.Revision != 3 {
		t.Fatal("idle reset relabeled stale sizing", cleared, err)
	}
	if v, err := cleared.view(rotated); err != nil || !v.Stale {
		t.Fatal(v, err)
	}
	explicitOff := computeLifecycle{false, 617}
	replaced, err := cleared.apply(rotated, projectComputePatch{Revision: &cleared.Revision, CatalogVersion: rotated.version, Inherited: true, Lifecycle: explicitOff})
	if err != nil || !replaced.Inherited || replaced.LifecycleInherited || replaced.Lifecycle != explicitOff || replaced.Revision != 4 {
		t.Fatal(replaced, err)
	}
	reset.Lifecycle = choice
	if reset.valid() || (projectComputePatch{Revision: &d.Revision, CatalogVersion: c.version}).valid() {
		t.Fatal("accepted mixed or empty update")
	}
}

func TestComputeLifecyclePreviewGuards(t *testing.T) {
	rows := dsgaFlavorCatalogFixture(t).Releases
	d := projectComputeDefaults{PostgresVersion: 17, RegionID: "test", Inherited: true, Lifecycle: computeLifecycle{true, 607}, Revision: 3}
	c := d.catalog(rows)
	off := computeLifecycle{false, 180}
	other := rows[1].Creation.FlavorID
	older := d.Revision - 1
	for _, body := range []endpointCreateRequest{
		{CatalogVersion: c.version, ComputeDefaultsRevision: &d.Revision},
		{CatalogVersion: c.version, ComputeDefaultsRevision: &d.Revision, Lifecycle: off},
		{CatalogVersion: c.version, FlavorID: other, Autoscaling: &rows[1].Bounds, LifecycleRevision: &d.Revision},
		{CatalogVersion: c.version, FlavorID: other, Autoscaling: &rows[1].Bounds, Lifecycle: off},
	} {
		if _, _, _, err := d.endpoint(c, body); err != nil {
			t.Fatal(body, err)
		}
	}
	for _, body := range []endpointCreateRequest{
		{Lifecycle: off},
		{CatalogVersion: c.version, Lifecycle: off},
		{CatalogVersion: c.version, ComputeDefaultsRevision: &older, Lifecycle: off},
		{CatalogVersion: c.version, LifecycleRevision: &d.Revision},
		{CatalogVersion: c.version, LifecycleRevision: &older, FlavorID: other},
		{CatalogVersion: c.version, LifecycleRevision: &d.Revision, FlavorID: other, Lifecycle: off},
		{CatalogVersion: c.version, LifecycleRevision: &d.Revision, ComputeDefaultsRevision: &d.Revision},
		{LifecycleRevision: &d.Revision, Autoscaling: &rows[1].Bounds},
	} {
		if _, _, _, err := d.endpoint(c, body); err == nil {
			t.Fatal("accepted invalid or stale guard", body)
		}
	}
}

func TestComputeLifecycleAvailabilityAndDraft(t *testing.T) {
	t.Setenv("NEON_V2_CREATE_ENABLED", "true")
	t.Setenv("NEON_DSGA_CREATE_ENABLED", "true")
	t.Setenv("NEON_V2_SCALE_ZERO_ENABLED", "true")
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "false")
	t.Setenv("NEON_DSGA_SUSPENSION_ENABLED", "false")
	s := server{kube: &kubeClient{namespace: "neon"}, idempotencyKey: make([]byte, 32)}
	catalog := dsgaFlavorCatalogFixture(t)
	setDSGACatalog(t, catalog)
	row := catalog.Releases[0]
	if got := s.birthIdleCapability(row.Creation); got.Enabled || !got.CanDisable || got.Reason != "dsga_resume_disabled" {
		t.Fatal(got)
	}
	t.Setenv("NEON_DSGA_SUSPENSION_ENABLED", "true")
	if got := s.birthIdleCapability(row.Creation); got.Enabled || got.Reason != "dsga_auto_suspend_disabled" {
		t.Fatal(got)
	}
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "true")
	if got := s.dsgaIdleCapability(false, true); got.Enabled || got.Reason != "dsga_supply_required" {
		t.Fatal(got)
	}
	d := projectComputeDefaults{PostgresVersion: 17, RegionID: "test", Inherited: true, Lifecycle: defaultComputeLifecycle(), LifecycleInherited: true}
	view, err := s.defaultsView(d, d.catalog(catalog.Releases))
	_, flavors := s.runtimeChoices()
	if err != nil || !view.LifecycleCapability.Enabled || len(flavors) != 4 || flavors[0].LifecycleCapability != view.LifecycleCapability {
		t.Fatal(view, err)
	}
	_, plan := supplyFixture(t, 17)
	if legacy, err := s.frozenLifecycle(dsgaCreationDraft{Plan: plan}); err != nil || legacy != defaultComputeLifecycle() {
		t.Fatal(legacy, err)
	}
	draft := dsgaCreationDraft{Plan: plan, Lifecycle: &computeLifecycle{true, 731}}
	if frozen, err := s.frozenLifecycle(draft); err != nil || frozen != *draft.Lifecycle {
		t.Fatal(frozen, err)
	}
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "false")
	if _, err := s.frozenLifecycle(draft); !errors.Is(err, errLifecycleUnavailable) || !draft.Lifecycle.ScaleToZero {
		t.Fatal("silently downgraded a reserved policy", err)
	}
}

func TestComputeLifecycleResumeEnvelope(t *testing.T) {
	payload, plan := supplyFixture(t, 17)
	plan.FlavorID = "standard"
	raw, err := json.Marshal(struct {
		createPayload
		Plan dsgaCreationPlan `json:"dsga_creation"`
	}{payload, plan})
	rows := dsgaFlavorCatalogFixture(t).Releases
	if err != nil || !supportsIdleResume(rows, 17, "test", raw) {
		t.Fatal("missing owner or release", err)
	}
	if supportsIdleResume(rows[1:], 17, "test", raw) || supportsIdleResume(rows, 18, "test", raw) || supportsIdleResume(rows, 17, "another", raw) {
		t.Fatal("unavailable resume reported as ready")
	}
}
