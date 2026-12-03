package control

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNativeBranchRelayProjection(t *testing.T) {
	p := dataAPITestPayload(t)
	t.Setenv("NEON_CLUSTER_DOMAIN", "cluster.local")
	t.Setenv("NEON_BRANCH_RELAY_CLIENT_DNS", "control-api.release.svc.cluster.local")
	t.Setenv("NEON_AUTH_LAB_HTTP", "false")
	t.Setenv("NEON_DATA_API_LAB_HTTP", "false")
	t.Setenv("NEON_DATA_API_VERIFY_WRITER_TLS", "true")
	t.Setenv("NEON_DATA_API_WRITER_CA_SECRET", "writer-ca")
	t.Setenv("NEON_PG_TLS_MODE", "verify-full")
	a, err := managedAuthDeployment(managedAuthPayload{ProjectID: p.ProjectID, EndpointID: p.EndpointID, BranchID: p.BranchID}, "release", true)
	if err != nil {
		t.Fatal(err)
	}
	d, err := dataAPIDeployment(p, "release", true)
	if err != nil {
		t.Fatal(err)
	}
	for name, dep := range map[string]record{managedAuthName(p.BranchID): a, dataAPIName(p.BranchID): d} {
		pod := nested(dep, "spec", "template", "spec").(record)
		raw, _ := json.Marshal(pod["volumes"])
		if !strings.Contains(string(raw), name+"-relay-tls") || !strings.Contains(string(raw), "client-ca.crt") {
			t.Fatal("missing branch-specific certificate")
		}
		for i, container := range pod["containers"].([]any) {
			raw, _ := json.Marshal(container)
			if strings.Contains(string(raw), "/run/branch-relay-server") != (i == 0) {
				t.Fatal("private key isolation failed")
			}
		}
	}
	t.Setenv("NEON_DATA_API_LAB_HTTP", "true")
	target, transport, err := branchRelayTarget(dataAPIName(p.BranchID), "release", "9080", "NEON_DATA_API_LAB_HTTP", 16)
	if err != nil || target.Scheme != "http" || transport.TLSClientConfig != nil || target.Host != dataAPIName(p.BranchID)+".release.svc.cluster.local:9080" {
		t.Fatal("explicit lab route changed")
	}
}

func TestBranchRelayUsesConfiguredServiceDomain(t *testing.T) {
	t.Setenv("NEON_CLUSTER_DOMAIN", "db.internal")
	t.Setenv("NEON_BRANCH_RELAY_CLIENT_DNS", "control-api.workload.svc.db.internal")
	t.Setenv("NEON_DATA_API_LAB_HTTP", "true")
	if !branchRelayTLSConfigured() {
		t.Fatal("custom domain must accept the matching client identity")
	}
	target, _, err := branchRelayTarget("branch-api", "workload", "9080", "NEON_DATA_API_LAB_HTTP", 2)
	if err != nil || target.Host != "branch-api.workload.svc.db.internal:9080" {
		t.Fatalf("unexpected custom relay target: %v (%v)", target, err)
	}
	t.Setenv("NEON_BRANCH_RELAY_CLIENT_DNS", "control-api.workload.svc.cluster.local")
	if branchRelayTLSConfigured() {
		t.Fatal("identity from another domain must not be accepted")
	}
	t.Setenv("NEON_CLUSTER_DOMAIN", "invalid..domain")
	if _, _, err := branchRelayTarget("branch-api", "workload", "9080", "NEON_DATA_API_LAB_HTTP", 2); err == nil {
		t.Fatal("invalid site domain must fail before dialing")
	}
}
