package control

import (
	"errors"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestDSGAPrivatePrewarmTransportBindsOriginalService(t *testing.T) {
	const workload = "cp-original"
	target := &dsgaPrivatePrewarmTarget{ServiceUID: "original-service", Port: 16443, ClusterDomain: "site.internal"}
	original := &core.Service{ObjectMeta: metav1.ObjectMeta{
		Name: workload + dsgaPrivatePrewarmServiceSuffix, Namespace: "product", UID: "original-service", ResourceVersion: "7",
		Labels: map[string]string{"neon-control/project-id": "project", "neon-control/endpoint-id": "endpoint"},
	}, Spec: core.ServiceSpec{
		Type: core.ServiceTypeClusterIP, ClusterIP: "10.96.0.94", Selector: map[string]string{"vm.neon.tech/name": workload},
		Ports: []core.ServicePort{{
			Name: "prewarm-https", Port: 16443, TargetPort: intstr.FromInt32(16443), Protocol: core.ProtocolTCP,
		}},
	}}
	base, dns, err := target.endpoint(original, "product", workload, "project", "endpoint")
	if err != nil || base != "https://10.96.0.94:16443" || dns != "cp-original-prewarm-private.product.svc.site.internal" {
		t.Fatalf("original private HTTPS route was not identified: %v", err)
	}
	for name, change := range map[string]func(*core.Service){
		"new UID":          func(s *core.Service) { s.UID = "replacement" },
		"different VM":     func(s *core.Service) { s.Spec.Selector["vm.neon.tech/name"] = "cp-foreign" },
		"different tenant": func(s *core.Service) { s.Labels["neon-control/project-id"] = "foreign" },
		"plain fallback":   func(s *core.Service) { s.Spec.Ports[0].TargetPort = intstr.FromInt32(3080) },
		"external IP":      func(s *core.Service) { s.Spec.ExternalIPs = []string{"10.1.1.2"} },
	} {
		t.Run(name, func(t *testing.T) {
			service := original.DeepCopy()
			change(service)
			if address, _, err := target.endpoint(service, "product", workload, "project", "endpoint"); address != "" ||
				!errors.Is(err, errDSGAPrivatePrewarmTransport) {
				t.Fatal("a different service was available for the original scoped prewarm")
			}
		})
	}
	t.Setenv("NEON_DSG_GATEWAY_PREWARM_TLS_DIRECTORY", "")
	if address, client, err := newDSGAPrivatePrewarmClient(target, original, "product", workload, "project", "endpoint"); address != "" ||
		client != nil || !errors.Is(err, errDSGAPrivatePrewarmTransport) {
		t.Fatal("Gateway with missing mTLS identity did not fail closed")
	}
}
