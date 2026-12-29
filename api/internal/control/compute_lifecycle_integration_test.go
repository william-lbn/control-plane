package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The CI fixture migrates a disposable PostgreSQL schema. Only the credential
// broker is simulated. Routing, RBAC, locks, reservations and drafts are real.
func TestComputeLifecyclePostgres(t *testing.T) {
	f := newDSGAProjectFixture(t)
	catalog := dsgaFlavorCatalogFixture(t)
	setDSGACatalog(t, catalog)
	t.Setenv("NEON_DSGA_SUSPENSION_ENABLED", "true")
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "false")
	const admin = "creation_admin"
	const rootKey = "idle-source-project"
	if w := f.request(admin, rootKey, f.body); w.Code != 202 {
		t.Fatal("source project", w.Code, w.Body.String())
	}
	op, rootDraft, _ := f.reservation(rootKey)
	var root dsgaCreationDraft
	if err := json.Unmarshal([]byte(rootDraft), &root); err != nil {
		t.Fatal(err)
	}
	p := root.Payload
	f.exec(`UPDATE operations SET state='running',lease_owner='fixture-worker',lease_expires_at=clock_timestamp()+interval '1 hour' WHERE id=$1`, op)
	binding, err := f.s.loadDSGACreationBinding(f.ctx, op, "fixture-worker")
	if err != nil {
		t.Fatal(err)
	}
	for _, config := range []string{"", "fixture-defaults-config"} {
		if err := binding.bind(f.ctx, "fixture-defaults-writer", config); err != nil {
			t.Fatal(err)
		}
	}
	f.exec("UPDATE projects SET state='ready' WHERE id=$1", p.ProjectID)
	f.exec("UPDATE branches SET state='ready' WHERE id=$1", p.BranchID)
	f.exec("UPDATE endpoints SET state='active' WHERE id=$1", p.EndpointID)
	f.exec("UPDATE operations SET state='succeeded',finished_at=clock_timestamp(),lease_owner=NULL,lease_expires_at=NULL WHERE id=$1", op)
	mux := f.s.routes()
	request := func(actor, method, key string, body any) *httptest.ResponseRecorder {
		path := "/api/v1/projects/" + p.ProjectID + "/compute-defaults"
		if method == "instance" {
			method = http.MethodPatch
			path = "/api/v1/projects/" + p.ProjectID + "/endpoints/" + p.EndpointID + "/lifecycle"
		}
		if method == http.MethodPost {
			path = "/api/v1/projects/" + p.ProjectID + "/endpoints"
		}
		data, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.AddCookie(&http.Cookie{Name: "neon_v2_session", Value: actor + "-session"})
		r.AddCookie(&http.Cookie{Name: "neon_v2_csrf", Value: actor + "-csrf"})
		r.Header.Set("X-CSRF-Token", actor+"-csrf")
		if method == http.MethodPatch && key != "" {
			r.Header.Set("If-Match", key)
		} else if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	read := func() projectComputeDefaults {
		t.Helper()
		w := request("creation_viewer", http.MethodGet, "", nil)
		var d projectComputeDefaults
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &d) != nil || d.ProjectID != p.ProjectID {
			t.Fatal(w.Code, w.Body.String())
		}
		return d
	}
	before := read()
	if before.Lifecycle != defaultComputeLifecycle() || !before.LifecycleInherited || before.LifecycleCapability.Reason != "dsga_auto_suspend_disabled" {
		t.Fatal(before)
	}
	policy := computeLifecycle{true, 617}
	patch := projectComputePatch{Revision: &before.Revision, CatalogVersion: before.CatalogVersion, Lifecycle: policy}
	for _, actor := range []string{"creation_viewer", "creation_editor"} {
		if w := request(actor, http.MethodPatch, "", patch); w.Code != 403 {
			t.Fatal("unauthorized save", w.Code, w.Body.String())
		}
	}
	if w := request(admin, http.MethodPatch, "", patch); w.Code != 409 || read() != before {
		t.Fatal("unsupported policy was persisted", w.Code, w.Body.String())
	}
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "true")
	if w := request(admin, http.MethodPatch, "", patch); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	saved := read()
	if saved.Revision != 1 || !saved.Inherited || saved.LifecycleInherited || saved.Lifecycle != policy || !saved.LifecycleCapability.Enabled {
		t.Fatal(saved)
	}
	body := endpointCreateRequest{BranchID: p.BranchID, Type: "read_only", ComputeDefaultsRevision: &saved.Revision, CatalogVersion: saved.CatalogVersion}
	auth := dsgaCreationAuth{Actor: admin, SessionHash: digest(admin + "-session"), CSRFHash: digest(admin + "-csrf")}
	ctx := context.WithValue(f.ctx, dsgaCreationAuthKey{}, auth)
	scope := "POST:/projects/" + p.ProjectID + "/endpoints"
	const key = "idle-frozen-reader"
	reserved, err := f.s.reserveDSGAEndpoint(ctx, admin, "org_creation", p.ProjectID, scope, key, f.s.createRequestHash(scope, body), body.Type, body)
	if err != nil || reserved.Accepted || reserved.Draft.Lifecycle == nil || *reserved.Draft.Lifecycle != policy {
		t.Fatal("idle selection not frozen", err)
	}
	replica, draft, _ := f.reservation(key)
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "false")
	if w := request(admin, http.MethodPost, key, body); w.Code != 409 {
		t.Fatal("unsafe pending retry", w.Code, w.Body.String())
	}
	if w := request(admin, http.MethodPost, "idle-gated-reader", body); w.Code != 409 {
		t.Fatal("unsafe inheritance", w.Code, w.Body.String())
	}
	override := body
	override.Lifecycle = computeLifecycle{false, 127}
	if w := request(admin, http.MethodPost, "idle-explicit-reader", override); w.Code != 202 {
		t.Fatal("disable override rejected", w.Code, w.Body.String())
	}
	overrideOp, _, _ := f.reservation("idle-explicit-reader")
	reset := projectComputePatch{Revision: &saved.Revision, CatalogVersion: saved.CatalogVersion, LifecycleInherited: true}
	if w := request(admin, http.MethodPatch, "", reset); w.Code != 200 {
		t.Fatal("reset", w.Code, w.Body.String())
	}
	current := read()
	if current.Revision != 2 || !current.LifecycleInherited || current.Lifecycle != defaultComputeLifecycle() {
		t.Fatal(current)
	}
	if w := request(admin, http.MethodPost, "idle-stale-reader", body); w.Code != 409 {
		t.Fatal("stale preview", w.Code, w.Body.String())
	}
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "true")
	if w := request(admin, http.MethodPost, key, body); w.Code != 202 {
		t.Fatal("old reservation rejected", w.Code, w.Body.String())
	}
	if got, raw, _ := f.reservation(key); got != replica || raw != draft {
		t.Fatal("draft rewritten")
	}
	if w := request(admin, http.MethodPost, key, override); w.Code != 409 {
		t.Fatal("policy changed under old key", w.Code, w.Body.String())
	}
	for id, want := range map[string]computeLifecycle{replica: policy, overrideOp: override.Lifecycle} {
		var got computeLifecycle
		if err := f.s.db.QueryRow(f.ctx, `SELECT e.scale_to_zero,e.idle_timeout_seconds FROM endpoints e JOIN operations o ON o.resource_id=e.id WHERE o.id=$1`, id).
			Scan(&got.ScaleToZero, &got.IdleTimeoutSeconds); err != nil || got != want {
			t.Fatal("wrong birth policy", id, got, err)
		}
	}
	var original computeLifecycle
	var version int64
	if err := f.s.db.QueryRow(f.ctx, `SELECT version,scale_to_zero,idle_timeout_seconds FROM endpoints WHERE id=$1`, p.EndpointID).
		Scan(&version, &original.ScaleToZero, &original.IdleTimeoutSeconds); err != nil || original != before.Lifecycle {
		t.Fatal("existing writer changed", err)
	}
	// The fixture has a VM binding but no confirmed runtime selection. A
	// writer may disable, never enable, and only at the current version.
	match := fmt.Sprintf("\"%d\"", version)
	if w := request(admin, "instance", match, policy); w.Code != 409 {
		t.Fatal("missing runtime accepted", w.Code, w.Body.String())
	}
	w := request("creation_editor", "instance", match, override.Lifecycle)
	var updated struct {
		Version     int64               `json:"version"`
		ScaleToZero bool                `json:"scale_to_zero"`
		Timeout     int                 `json:"idle_timeout_seconds"`
		Capability  lifecycleCapability `json:"lifecycle_capability"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &updated) != nil || updated.Version != version+1 || updated.ScaleToZero ||
		updated.Timeout != override.Lifecycle.IdleTimeoutSeconds || !updated.Capability.CanDisable || updated.Capability.Enabled {
		t.Fatal("instance receipt", w.Code, w.Body.String())
	}
	if w := request(admin, "instance", match, override.Lifecycle); w.Code != 412 {
		t.Fatal("stale endpoint write", w.Code, w.Body.String())
	}
	if after := read(); after.Revision != current.Revision || after.Lifecycle != current.Lifecycle {
		t.Fatal("instance edited project defaults", after)
	}
}
