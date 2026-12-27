package control

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestDSGAPrewarmWorkerUsesOnlyOriginalGatewayAndSiteIssuer(t *testing.T) {
	dir := t.TempDir()
	provider := dsgaPrewarmProviderSite{
		ClusterDomain: "site.internal", ServiceName: "pageserver-private", ServiceUID: "service-uid",
		PageStreamPort: 16401, ManagementPort: 16402,
		Management:   dsgaPrewarmSecretRef{Namespace: "platform", Name: "provider-admin", UID: "original-admin"},
		WorkerIssuer: dsgaPrewarmSecretRef{Namespace: "platform", Name: "provider-worker", UID: "original-worker"},
	}
	settings := dsgaPrewarmWorkerSettings{
		ProtocolVersion: 1, ClusterDomain: "site.internal", GatewayName: "managed-gateway", GatewayNamespace: "platform",
		GatewayUID: "original-gateway", GatewayPort: 8444, OwnerSignerFile: filepath.Join(dir, "seed"),
		GatewayCAFile: filepath.Join(dir, "ca"), WorkerCount: 2, RequestLimit: 100, IOPSLimit: 10, WorkSeconds: 30,
		Profiles: map[uint64]dsgaPrewarmProviderSite{1: provider},
	}
	path := filepath.Join(dir, "policy.json")
	raw, err := json.Marshal(settings)
	if err != nil || os.WriteFile(path, raw, 0600) != nil {
		t.Fatal("cannot prepare original site policy")
	}
	loaded, err := readDSGAPrewarmWorkerSettings(path, "compute")
	if err != nil || loaded == nil || loaded.Profiles[1] != provider {
		t.Fatalf("cannot load original site policy: %v", err)
	}
	sni, err := settings.gatewayTLSName("compute", "cp-12af4afe884112ab")
	if err != nil || sni != "cp-12af4afe884112ab-management.compute.svc" {
		t.Fatalf("wrong original TLS identity: %q %v", sni, err)
	}
	service := &core.Service{ObjectMeta: metav1.ObjectMeta{Name: settings.GatewayName, Namespace: settings.GatewayNamespace,
		UID: types.UID(settings.GatewayUID), ResourceVersion: "1"}, Spec: core.ServiceSpec{
		Type: core.ServiceTypeClusterIP, ClusterIP: "192.0.2.10",
		Ports: []core.ServicePort{{Name: "dsga-tls", Port: 8444, TargetPort: intstr.FromString("dsga-tls"), Protocol: core.ProtocolTCP}},
	}}
	if !settings.gatewayServiceMatches(service) {
		t.Fatal("original Gateway service refused")
	}
	replaced := service.DeepCopy()
	replaced.UID = "same-name-new-uid"
	if settings.gatewayServiceMatches(replaced) {
		t.Fatal("recreated Gateway replaced the selected Service")
	}
	replaced = service.DeepCopy()
	replaced.Spec.ExternalIPs = []string{"192.0.2.11"}
	if settings.gatewayServiceMatches(replaced) {
		t.Fatal("external Gateway accepted for the private Worker")
	}
	if err := os.WriteFile(settings.OwnerSignerFile, bytes.Repeat([]byte{42}, ed25519.SeedSize), 0600); err != nil {
		t.Fatal(err)
	}
	if key, err := settings.ownerSigner(); err != nil || len(key) != ed25519.PrivateKeySize {
		t.Fatal("original Worker signer was refused")
	}
	if err := os.WriteFile(settings.OwnerSignerFile, make([]byte, ed25519.SeedSize), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.ownerSigner(); err == nil {
		t.Fatal("empty site signing material enabled the Worker")
	}
}
