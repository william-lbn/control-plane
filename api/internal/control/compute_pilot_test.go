package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestComputePilotContractIsOneFixedProject(t *testing.T) {
	now := time.Unix(1900000000, 0)
	p := computePilot{Version: "neon-compute-pilot/v1", Namespace: "trial", Release: "control", API: pilotObject{"control-api", "api-original"},
		Worker: pilotObject{"control-worker", "worker-original"}, Public: pilotCatalog{"runtime", "catalog-original", strings.Repeat("a", 64)},
		Image: "registry.test/neon/api@sha256:" + strings.Repeat("b", 64), Candidate: strings.Repeat("c", 64), Actor: "usr_owner", OwnerKey: "key_id", Organization: "org_trial",
		Name: "Qualification", Key: "pilot-" + strings.Repeat("4", 32), Flavor: "ordinary-fixed", PG: 17, Region: "region-1",
		Bounds: createBounds{4000, 4000, 8192, 8192}, Nodes: []string{"node1"}, Expires: now.Add(time.Hour).Unix()}
	p.Project = "prj_" + stableSuffix(p.Actor, "POST:/organizations/"+p.Organization+"/projects", p.Key)
	if err := p.valid(now); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func(*computePilot){"other-owner": func(q *computePilot) { q.Actor = "another" }, "another-org": func(q *computePilot) { q.Organization = "other" },
		"another-key": func(q *computePilot) { q.Key = "pilot-" + strings.Repeat("5", 32) }, "expired": func(q *computePilot) { q.Expires = now.Unix() }, "range": func(q *computePilot) { q.Bounds.MinCPU = 500 },
		"public": func(q *computePilot) { q.Flavor = "standard" }, "duplicate-node": func(q *computePilot) { q.Nodes = []string{"node1", "node1"} }} {
		t.Run(name, func(t *testing.T) {
			q := p
			f(&q)
			if q.valid(now) == nil {
				t.Fatal("accepted a different qualification scope")
			}
		})
	}
}

func TestComputePilotReadsOnlyOriginalServingObjects(t *testing.T) {
	p := computePilot{Release: "cp", Public: pilotCatalog{Name: "runtime", UID: "catalog"}, API: pilotObject{"api", "api-uid"}, Worker: pilotObject{"worker", "worker-uid"}, Image: "api-digest"}
	bad := false
	var methods []string
	serverURL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if strings.Contains(r.URL.Path, "/secrets/") {
			json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"uid": "catalog"}, "data": map[string][]byte{"catalog.json": []byte("catalog")}})
			return
		}
		role := "api"
		if strings.HasSuffix(r.URL.Path, "/worker") {
			role = "worker"
		}
		env := []map[string]any{{"name": "NEON_DSGA_RUNTIME_CATALOG", "valueFrom": map[string]any{"secretKeyRef": map[string]string{"name": "runtime", "key": "catalog.json"}}}, {"name": "NEON_DSGA_CREATE_ENABLED", "value": "true"}, {"name": "NEON_V2_CREATE_ENABLED", "value": "true"}}
		if bad && role == "api" {
			env = env[:1]
		}
		json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"uid": role + "-uid", "generation": 1, "labels": map[string]string{"app.kubernetes.io/instance": "cp"}},
			"spec":   map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": role, "image": "api-digest", "env": env}}}}},
			"status": map[string]int{"observedGeneration": 1, "updatedReplicas": 1, "availableReplicas": 1}})
	}))
	defer serverURL.Close()
	srv := server{kube: &kubeClient{base: serverURL.URL, namespace: "target", http: serverURL.Client()}}
	b, e := srv.pilotSite(context.Background(), p)
	if e != nil || string(b) != "catalog" {
		t.Fatalf("original site read failed: %v", e)
	}
	bad = true
	if _, e = srv.pilotSite(context.Background(), p); e == nil {
		t.Fatal("closed public creation gates accepted")
	}
	for _, m := range methods {
		if m != http.MethodGet {
			t.Fatal("site observation wrote a resource")
		}
	}
}
func TestComputePilotRequiresNamedOrganizationScopedOriginalOwner(t *testing.T) {
	p := computePilot{Actor: "actor", Organization: "org", OwnerKey: "key"}
	u := user{ID: "actor", APIKey: true, KeyID: "key", KeyOrg: "org", KeyRole: "editor"}
	a := resourceAccess{OrganizationID: "org", OrganizationRole: "admin", Level: 2}
	if !pilotOwner(p, u, a) {
		t.Fatal("original organization creator with administrative membership and scoped key unavailable")
	}
	for name, f := range map[string]func(*user, *resourceAccess){"global-key": func(u *user, _ *resourceAccess) { u.KeyOrg = "" },
		"other-project": func(u *user, _ *resourceAccess) { u.KeyProject = "other" }, "replacement-actor": func(u *user, _ *resourceAccess) { u.ID = "other" },
		"org-editor": func(_ *user, a *resourceAccess) { a.OrganizationRole = "editor" }, "revoked-write": func(u *user, _ *resourceAccess) { u.KeyRole = "viewer" }} {
		t.Run(name, func(t *testing.T) {
			v, b := u, a
			f(&v, &b)
			if pilotOwner(p, v, b) {
				t.Fatal("accepted unbound actor or insufficient membership")
			}
		})
	}
}
func TestComputePilotRestrictsPrivateCatalogProjection(t *testing.T) {
	base := dsgaFlavorCatalogFixture(t).Releases[0]
	node := base.Creation.VM.Placement.AllowedNodeNames[0]
	base.Creation.VM.supply().HostLeases = []dsgaSupplyLease{{Namespace: base.Creation.Namespace, Name: "neon-dsga-host-" + node}}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	var trial dsgaProjectPolicy
	if err = json.Unmarshal(raw, &trial); err != nil {
		t.Fatal(err)
	}
	trial.DefaultFlavor = false
	trial.Creation.FlavorID = "private-cpu"
	trial.Creation.VM.ProtocolVersion = 6
	trial.Creation.VM.RuntimeContractVersion = 1
	trial.Creation.VM.Placement.AllowedNodeNames = []string{node}
	if !pilotProjection(base, trial) {
		t.Fatal("expected only resource and placement selection")
	}
	for name, f := range map[string]func(*dsgaProjectPolicy){"credential": func(c *dsgaProjectPolicy) { c.Creation.Storage.CredentialSecretName = "foreign" },
		"image": func(c *dsgaProjectPolicy) { c.Creation.Image = "foreign" }, "other-node": func(c *dsgaProjectPolicy) { c.Creation.VM.Placement.AllowedNodeNames = []string{"other"} },
		"service-account": func(c *dsgaProjectPolicy) { c.Creation.VM.ServiceAccount = "other" }} {
		t.Run(name, func(t *testing.T) {
			var q dsgaProjectPolicy
			b, _ := json.Marshal(trial)
			if err := json.Unmarshal(b, &q); err != nil {
				t.Fatal(err)
			}
			f(&q)
			if pilotProjection(base, q) {
				t.Fatal("private candidate escaped the original release binding")
			}
		})
	}
}
