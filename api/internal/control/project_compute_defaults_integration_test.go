package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The CI fixture migrates a disposable PostgreSQL schema. Only the credential
// broker is simulated. Routing, RBAC, locks, reservations and drafts are real.
func TestProjectComputeDefaultsPostgres(t *testing.T) {
	f := newDSGAProjectFixture(t)
	catalog := dsgaFlavorCatalogFixture(t)
	setDSGACatalog(t, catalog)
	const admin = "creation_admin"
	const rootKey = "defaults-source-project"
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
		if method == http.MethodPost {
			path = "/api/v1/projects/" + p.ProjectID + "/endpoints"
		}
		data, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.AddCookie(&http.Cookie{Name: "neon_v2_session", Value: actor + "-session"})
		r.AddCookie(&http.Cookie{Name: "neon_v2_csrf", Value: actor + "-csrf"})
		r.Header.Set("X-CSRF-Token", actor+"-csrf")
		if key != "" {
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
	if !before.Inherited || before.Stale || before.Revision != 0 || before.FlavorID != "standard" {
		t.Fatal(before)
	}
	alternate := catalog.Releases[1]
	patch := projectComputePatch{Revision: &before.Revision, CatalogVersion: before.CatalogVersion, FlavorID: &alternate.Creation.FlavorID, Autoscaling: &alternate.Bounds}
	for _, actor := range []string{"creation_viewer", "creation_editor"} {
		if w := request(actor, http.MethodPatch, "", patch); w.Code != 403 {
			t.Fatal("unauthorized write", actor, w.Code, w.Body.String())
		}
	}
	if read() != before {
		t.Fatal("rejected write changed defaults")
	}
	// Concurrent writers use the same preview. Exactly one may commit.
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- request(admin, http.MethodPatch, "", patch) }()
	}
	one, two := <-responses, <-responses
	if one.Code != 200 {
		one, two = two, one
	}
	var saved projectComputeDefaults
	if one.Code != 200 || two.Code != 409 || json.Unmarshal(one.Body.Bytes(), &saved) != nil || saved != read() || saved.Revision != 1 || saved.Inherited || saved.Stale || saved.FlavorID != "reader-preview" || saved.Autoscaling != alternate.Bounds {
		t.Fatal(one.Code, one.Body.String(), two.Code, two.Body.String())
	}
	var untouched bool
	if err := f.s.db.QueryRow(f.ctx, `SELECT state='active' AND min_cpu_milli=$2 AND max_cpu_milli=$3 AND min_memory_mib=$4 AND max_memory_mib=$5 FROM endpoints WHERE id=$1`,
		p.EndpointID, p.MinCPU, p.MaxCPU, p.MinMem, p.MaxMem).Scan(&untouched); err != nil || !untouched {
		t.Fatal("existing writer changed", err)
	}
	body := endpointCreateRequest{BranchID: p.BranchID, Type: "read_only", ComputeDefaultsRevision: &saved.Revision, CatalogVersion: saved.CatalogVersion}
	const key = "defaults-inherited-replica"
	// Stop between reservation and credential preparation. The first HTTP
	// retry must use the old draft even after this flavor leaves the catalog.
	auth := dsgaCreationAuth{Actor: admin, SessionHash: digest(admin + "-session"), CSRFHash: digest(admin + "-csrf")}
	ctx := context.WithValue(f.ctx, dsgaCreationAuthKey{}, auth)
	scope := "POST:/projects/" + p.ProjectID + "/endpoints"
	reserved, err := f.s.reserveDSGAEndpoint(ctx, admin, "org_creation", p.ProjectID, scope, key, f.s.createRequestHash(scope, body), body.Type, body)
	if err != nil || reserved.Accepted || reserved.Draft.Plan.FlavorID != saved.FlavorID {
		t.Fatal("new replica was not reserved with the saved flavor", err)
	}
	replica, draft, _ := f.reservation(key)
	var frozen dsgaCreationDraft
	if err := json.Unmarshal([]byte(draft), &frozen); err != nil || frozen.Plan.FlavorID != saved.FlavorID || frozen.Payload.EndpointType != "read_only" ||
		(createBounds{frozen.Payload.MinCPU, frozen.Payload.MaxCPU, frozen.Payload.MinMem, frozen.Payload.MaxMem}) != saved.Autoscaling {
		t.Fatal("replica selection differs", err)
	}
	catalog.Releases = append(catalog.Releases[:1], catalog.Releases[2:]...)
	setDSGACatalog(t, catalog)
	stale := read()
	if !stale.Stale || stale.FlavorID != saved.FlavorID || stale.CatalogVersion == saved.CatalogVersion {
		t.Fatal(stale)
	}
	oldReset := projectComputePatch{Revision: &saved.Revision, CatalogVersion: saved.CatalogVersion, Inherited: true}
	if w := request(admin, http.MethodPatch, "", oldReset); w.Code != 409 || read() != stale {
		t.Fatal("reset applied from a stale catalog", w.Code, w.Body.String())
	}
	if w := request(admin, http.MethodPost, key, body); w.Code != 202 {
		t.Fatal("pending key re-resolved after catalog rotation", w.Code, w.Body.String())
	}
	if got, raw, _ := f.reservation(key); got != replica || raw != draft {
		t.Fatal("pending reservation was replaced")
	}
	if w := request(admin, http.MethodPost, "defaults-removed-replica", endpointCreateRequest{BranchID: p.BranchID, Type: "read_only"}); w.Code != 409 {
		t.Fatal("silent fallback", w.Code, w.Body.String())
	}
	override := endpointCreateRequest{BranchID: p.BranchID, Type: "read_only", FlavorID: "standard", Autoscaling: &before.Autoscaling, CatalogVersion: stale.CatalogVersion}
	if w := request(admin, http.MethodPost, "defaults-override-replica", override); w.Code != 202 {
		t.Fatal("override rejected", w.Code, w.Body.String())
	}
	reset := projectComputePatch{Revision: &stale.Revision, CatalogVersion: stale.CatalogVersion, Inherited: true}
	if w := request(admin, http.MethodPatch, "", reset); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	current := read()
	if !current.Inherited || current.Stale || current.Revision != 2 || current.FlavorID != "standard" {
		t.Fatal(current)
	}
	if w := request(admin, http.MethodPost, key, body); w.Code != 202 {
		t.Fatal("old key re-resolved after reset", w.Code, w.Body.String())
	}
	if w := request(admin, http.MethodPost, key, override); w.Code != 409 {
		t.Fatal("key replay allowed changed sizing intent", w.Code, w.Body.String())
	}
	if got, raw, _ := f.reservation(key); got != replica || raw != draft {
		t.Fatal("frozen reservation changed")
	}
	if w := request(admin, http.MethodPost, "defaults-stale-preview", body); w.Code != 409 {
		t.Fatal("new key accepted stale preview", w.Code, w.Body.String())
	}
	var writes int
	if err := f.s.db.QueryRow(f.ctx, `SELECT count(*) FROM audit_events WHERE resource_type='project' AND resource_id=$1 AND action='update_compute_defaults'`, p.ProjectID).Scan(&writes); err != nil || writes != 2 {
		t.Fatal("audit count", writes, err)
	}
}
