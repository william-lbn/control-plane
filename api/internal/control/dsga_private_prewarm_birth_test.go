package control

import (
	"context"
	"encoding/json"
	"testing"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDSGAPrivatePrewarmCannotRebindServiceAfterOriginalConfig(t *testing.T) {
	p := dsgaPrivatePrewarmBirth{Trust: resourceguard.RuntimePrewarmTrust{
		ProtocolVersion: 1, Namespace: "compute", ClusterDomain: "site.internal", CertificateIssuer: "compute-private-ca", Port: 18443,
	}, ValiditySeconds: 86400, RenewBeforeSeconds: 21600}
	vm := &vmv1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-original", Namespace: "compute", UID: "original-vm"},
		Spec:       vmv1.VirtualMachineSpec{DSGABootstrap: &vmv1.DSGABootstrap{ProtocolVersion: 1, Ready: true, ConfigSecretUID: "sealed-config"}},
	}
	vm.Spec.Guest.Ports = []vmv1.Port{{Name: "postgres", Port: dsgaPostgresPort, Protocol: vmv1.ProtocolTCP}}
	if err := p.apply(vm); err != nil || vm.Spec.TLS.MountPath != resourceguard.FixedManagementTLSPath ||
		vm.Spec.TLS.ServerName != "cp-original-prewarm-private.compute.svc.site.internal" || len(vm.Spec.Guest.Ports) != 2 {
		t.Fatalf("incorrect original certificates or ports: %+v, %v", vm.Spec.TLS, err)
	}
	if err := p.apply(vm); err == nil {
		t.Fatal("duplicate original private port was accepted")
	}
	intent := createPayload{ProjectID: "original-project", EndpointID: "original-endpoint"}
	operation := "original-creation"
	service := p.desiredService(vm, intent, operation)
	service.UID, service.ResourceVersion, service.Spec.ClusterIP = "original-service", "10", "10.2.0.15"
	target := dsgaPrivatePrewarmTarget{ServiceUID: string(service.UID), Port: p.Trust.Port, ClusterDomain: p.Trust.ClusterDomain}
	var native dsgaCredentialConfig
	native.Ctl.PrivatePrewarm, native.Ctl.PrivatePrewarmTLS = &target, &p.Trust
	data, err := json.Marshal(native)
	if err != nil {
		t.Fatal(err)
	}
	immutable := true
	config := &core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: vm.Namespace, Name: vm.Name + "-config",
		UID: "sealed-config", ResourceVersion: "11", Labels: credentialLabels(intent.ProjectID, intent.EndpointID),
		OwnerReferences: service.OwnerReferences}, Immutable: &immutable, Type: core.SecretTypeOpaque,
		Data: map[string][]byte{"config.json": data}}
	ctx := context.Background()
	original := fake.NewSimpleClientset(config, service)
	got, err := p.ensureService(ctx, original.CoreV1(), vm, intent, operation)
	if err != nil || got != target {
		t.Fatalf("same original sealed target could not be read: %+v %v", got, err)
	}
	foreignUID := service.DeepCopy()
	foreignUID.UID = "new-service"
	foreignOwner := service.DeepCopy()
	foreignOwner.OwnerReferences[0].UID = "new-vm"
	for _, fixture := range []*core.Service{nil, foreignUID, foreignOwner} {
		kube := fake.NewSimpleClientset(config)
		if fixture != nil {
			kube = fake.NewSimpleClientset(config, fixture)
		}
		if _, err := p.ensureService(ctx, kube.CoreV1(), vm, intent, operation); err == nil {
			t.Fatal("a missing or replaced service was accepted after the original config was sealed")
		}
		for _, action := range kube.Actions() {
			if action.GetVerb() != "get" {
				t.Fatalf("sealed service resolution attempted %s", action.GetVerb())
			}
		}
	}
}
