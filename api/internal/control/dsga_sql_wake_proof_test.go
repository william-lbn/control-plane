package control

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"

	"github.com/william-lbn/control-plane/api/internal/adapter"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Exercise the pure comparison with the actual credential producer,
// configuration renderer and route encoding. No Kube or network calls.
func TestDSGASQLWakeProofCredentialsAndRoute(t *testing.T) {
	p, plan := dsgaVMFixture(t)
	credentials := credentialSourceSecret()
	data, err := makeDSGACredentialData(newID("application_"), dsgaCredentialSnapshot{}, false, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credentials.Data = data
	credentials.Annotations = map[string]string{
		dsgaCredentialOperation: "original", dsgaCredentialIncarnation: plan.Incarnation, dsgaCredentialCompute: plan.ComputeInstanceID,
	}
	name := kubeName(p.EndpointID)
	snap, err := snapshotDSGACredentials(credentials, plan.Namespace, name+"-credentials", p.ProjectID, p.EndpointID)
	if err != nil {
		t.Fatal(err)
	}
	plan.Credentials = snap.reference()
	const vm = "original-vm"
	files, err := renderDSGABootstrapFiles(p, plan, vm, snap.credentials)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(value any) []byte {
		t.Helper()
		raw, e := json.Marshal(value)
		if e != nil {
			t.Fatal(e)
		}
		return raw
	}
	native := initializationFactFixture(t, p, plan, vm)
	b := adapter.ManagedSQLBinding{ProtocolVersion: 1, Namespace: plan.Namespace, ProjectID: p.ProjectID,
		BranchID: p.BranchID, EndpointID: p.EndpointID, TenantID: p.TenantID, TimelineID: p.TimelineID,
		VMUID: vm, ConfigSecretUID: "original-config", ConfigSHA256: managedSQLDigest(files["config.json"]),
		SecretDataSHA256: managedSQLDataDigest(files), ServiceUID: "original-service",
		CredentialSecretUID: plan.Credentials.UID, CredentialDataSHA256: managedSQLDataDigest(data),
		Incarnation: plan.Incarnation, ComputeInstanceID: plan.ComputeInstanceID,
		NativeInitializationSHA256: managedSQLDigest(encode(native)),
	}
	source := dsgaSQLWakeSource{
		dsgaSQLWakeObservation: dsgaSQLWakeObservation{ProjectID: p.ProjectID, BranchID: p.BranchID, EndpointID: p.EndpointID,
			TenantID: p.TenantID, TimelineID: p.TimelineID, SuspensionID: "idle", CreationID: "original",
			VMUID: vm, ConfigUID: b.ConfigSecretUID, ServiceUID: b.ServiceUID,
			Incarnation: plan.Incarnation, ComputeInstanceID: plan.ComputeInstanceID,
			PGBootID: uint64(native.Observed.Instance.PGBootID), Version: 2, Role: dsgaApplicationRole, Selector: selector(p.EndpointID)},
		namespace: plan.Namespace, origin: "original", originIncarnation: plan.Incarnation, credentials: plan.Credentials,
	}
	app, probe := snap.credentials.ApplicationVerifier, snap.credentials.ProbeVerifier
	allowed := []string{"192.0.2.0/24", "2001:db8::1"}
	access := adapter.SQLWakeAccessSHA256(app, allowed)
	route := func() map[string]any {
		return map[string]any{"project_id": p.ProjectID, "branch_id": p.BranchID, "tenant_id": p.TenantID,
			"kind": "neonvm", "workload": name, "address": name + "." + plan.Namespace + ".svc.cluster.local:55432",
			"role": dsgaApplicationRole, "verifier": app, "roles": map[string]string{dsgaApplicationRole: app, "control_probe": probe},
			"state": "active", "allowed_ips": allowed, "managed_binding": b}
	}
	registry := func(entry map[string]any) *core.Secret {
		return &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: plan.Namespace, Name: routesSecret, UID: "registry", ResourceVersion: "1"},
			Data: map[string][]byte{"routes.json": encode(map[string]any{source.Selector: entry})}}
	}
	original := registry(route())
	proof, err := source.verify(b, access, credentials, original)
	if err != nil || proof.RegistryUID != string(original.UID) || proof.RouteSHA256 != managedSQLDigest(encode(route())) {
		t.Fatal("original proof unavailable", err)
	}
	for _, sensitive := range data {
		if bytes.Contains(encode(proof), sensitive) {
			t.Fatal("credential material escaped the proof")
		}
	}
	inherited := route()
	delete(inherited, "allowed_ips")
	if _, err = source.verify(b, adapter.SQLWakeAccessSHA256(app, nil), credentials, registry(inherited)); err != nil {
		t.Fatal("missing ACL must retain the inherited policy", err)
	}
	for _, acl := range []any{nil, []string{}, []string{"invalid"}} {
		candidate := route()
		candidate["allowed_ips"] = acl
		ips, _ := acl.([]string)
		if _, e := source.verify(b, adapter.SQLWakeAccessSHA256(app, ips), credentials, registry(candidate)); e == nil {
			t.Fatal("explicit null, empty or malformed ACL admitted")
		}
	}
	for label, change := range map[string]func(map[string]any){
		"alias":          func(r map[string]any) { r["ALLOWED_IPS"] = allowed },
		"lost_acl":       func(r map[string]any) { delete(r, "allowed_ips") },
		"changed_acl":    func(r map[string]any) { r["allowed_ips"] = allowed[:1] },
		"probe_login":    func(r map[string]any) { r["role"] = "control_probe" },
		"probe_verifier": func(r map[string]any) { r["roles"].(map[string]string)["control_probe"] = app },
		"role_map":       func(r map[string]any) { r["roles"].(map[string]string)[dsgaApplicationRole] = probe },
		"verifier":       func(r map[string]any) { r["verifier"] = probe },
		"workload":       func(r map[string]any) { r["workload"] = "other" },
		"address":        func(r map[string]any) { r["address"] = "other" },
		"retired":        func(r map[string]any) { r["state"] = "deleted" },
		"template":       func(r map[string]any) { r["vm_template"] = map[string]any{} },
		"native": func(r map[string]any) {
			v := b
			v.NativeInitializationSHA256 = managedSQLDigest(nil)
			r["managed_binding"] = v
		},
	} {
		r := route()
		change(r)
		if result, e := source.verify(b, access, credentials, registry(r)); e == nil || result != (dsgaSQLWakeObservation{}) {
			t.Fatal("stale route admitted", label)
		}
	}
	for label, change := range map[string]func(*core.Secret){
		"recreated":        func(c *core.Secret) { c.UID = "replacement" },
		"mutable":          func(c *core.Secret) { c.Immutable = nil },
		"provenance":       func(c *core.Secret) { c.Annotations[dsgaCredentialOperation] = "replacement" },
		"control_identity": func(c *core.Secret) { c.Data["controlSigningSeed"][0] ^= 1 },
		"verifier":         func(c *core.Secret) { c.Data["applicationVerifier"] = []byte(probe) },
	} {
		other := credentials.DeepCopy()
		change(other)
		if _, e := source.verify(b, access, other, original); e == nil {
			t.Fatal("credential change admitted", label)
		}
	}
	// A later resume keeps the logical credentials of the first creation.
	resumed, next := source, b
	resumed.CreationID = "resume"
	resumed.Incarnation = strings.Repeat("b", 32)
	next.Incarnation = resumed.Incarnation
	next.VMUID, next.ConfigSecretUID, next.ServiceUID = "new-vm", "new-config", "new-service"
	resumed.VMUID, resumed.ConfigUID, resumed.ServiceUID = next.VMUID, next.ConfigSecretUID, next.ServiceUID
	after := route()
	after["managed_binding"] = next
	if _, e := resumed.verify(next, access, credentials, registry(after)); e != nil {
		t.Fatal("original credential provenance lost", e)
	}
	if _, e := resumed.verify(b, access, credentials, original); e == nil {
		t.Fatal("predecessor binding reused")
	}
}

// Each rejection runs against the same isolated original suspension and
// rolls back its one changed condition, without calling Kubernetes.
func TestDSGASQLWakeProofSuspensionIntegration(t *testing.T) {
	ctx, s, o := dsgaSQLWakeAdmissionFixture(t)
	for _, c := range []struct{ label, query, id string }{
		{"selection_incomplete", `UPDATE operation_steps SET state='running' WHERE operation_id=$1 AND ordinal=0`, o.SuspensionID},
		{"drain_incomplete", `UPDATE operation_steps SET state='running' WHERE operation_id=$1 AND ordinal=1`, o.SuspensionID},
		{"manual", `UPDATE operations SET actor_id='manual' WHERE id=$1`, o.SuspensionID},
		{"deleted", `UPDATE endpoints SET deleted_at=clock_timestamp() WHERE id=$1`, o.EndpointID},
		{"selector", `UPDATE endpoints SET selector='ep-other' WHERE id=$1`, o.EndpointID},
		{"role", `UPDATE endpoints SET role_name='control_probe' WHERE id=$1`, o.EndpointID},
		{"reader", `UPDATE endpoints SET endpoint_type='read_only' WHERE id=$1`, o.EndpointID},
	} {
		t.Run(c.label, func(t *testing.T) {
			tx, err := s.db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			tag, err := tx.Exec(ctx, c.query, c.id)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatal("condition not applied", err)
			}
			if proof, e := readDSGASQLWakeObservation(ctx, tx, o.ProjectID, o.EndpointID); e == nil || proof != (dsgaSQLWakeObservation{}) {
				t.Fatal("ineligible endpoint observed")
			}
		})
	}
}
