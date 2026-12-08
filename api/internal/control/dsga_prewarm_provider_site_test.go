package control

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func prewarmPEMFixture(t *testing.T) (ed25519.PrivateKey, []byte, []byte) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return private, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv})
}

func TestDSGAManagedPrewarmSiteRequiresBoundServiceAndIndependentIssuer(t *testing.T) {
	managerKey, managerPublic, managerPrivate := prewarmPEMFixture(t)
	_, workerPublic, workerPrivate := prewarmPEMFixture(t)
	cert := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(cert.Close)
	profile := dsgaPrewarmProviderSite{
		ClusterDomain: "internal.example", ServiceName: "pageserver-prewarm", ServiceUID: "prewarm-service-uid",
		PageStreamPort: 6401, ManagementPort: 9943,
		Management:   dsgaPrewarmSecretRef{Namespace: "storage", Name: "prewarm-manager", UID: "manager-uid"},
		WorkerIssuer: dsgaPrewarmSecretRef{Namespace: "control", Name: "prewarm-issuer", UID: "issuer-uid"},
	}
	service := &core.Service{ObjectMeta: metav1.ObjectMeta{
		Namespace: "storage", Name: profile.ServiceName, UID: types.UID(profile.ServiceUID), ResourceVersion: "5",
	}, Spec: core.ServiceSpec{
		Type: core.ServiceTypeClusterIP, ClusterIP: "10.96.0.25",
		Ports: []core.ServicePort{
			{Name: "prewarm-https", Port: 9943, Protocol: core.ProtocolTCP, TargetPort: intstr.FromString("prewarm-https")},
			{Name: "prewarm-pg", Port: 6401, Protocol: core.ProtocolTCP, TargetPort: intstr.FromString("prewarm-pg")},
		},
	}}
	secretFixture := func(ref dsgaPrewarmSecretRef, data map[string][]byte) *core.Secret {
		return &core.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: ref.Namespace, Name: ref.Name, UID: types.UID(ref.UID), ResourceVersion: "7",
		}, Type: core.SecretTypeOpaque, Data: data}
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"scope": "pageserverapi"}).SignedString(managerKey)
	if err != nil {
		t.Fatal(err)
	}
	manager := secretFixture(profile.Management, map[string][]byte{
		"public_key": managerPublic, "create_token": []byte(token),
		"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate().Raw}),
	})
	issuer := secretFixture(profile.WorkerIssuer, map[string][]byte{"public_key": workerPublic, "private_key": workerPrivate})

	provider, err := dsgaManagedPrewarmProviderSnapshot("storage", profile, service, manager, issuer)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.CloseIdleConnections()
	expectedHost := "pageserver-prewarm.storage.svc.internal.example"
	if provider.base != "https://10.96.0.25:9943" || provider.pageStreamHost != expectedHost ||
		provider.pageStreamPort != 6401 || provider.http.Transport.(*http.Transport).TLSClientConfig.ServerName != expectedHost {
		t.Fatal("trusted Service did not produce independent native and management endpoints")
	}

	for name, mutate := range map[string]func(*core.Service, *core.Secret, *core.Secret){
		"service uid":            func(s *core.Service, _, _ *core.Secret) { s.UID = "replacement" },
		"public service":         func(s *core.Service, _, _ *core.Secret) { s.Spec.ExternalIPs = []string{"10.1.1.1"} },
		"wrong port target":      func(s *core.Service, _, _ *core.Secret) { s.Spec.Ports[1].TargetPort = intstr.FromString("pg") },
		"issuer uid":             func(_ *core.Service, _, i *core.Secret) { i.UID = "replacement" },
		"manager namespace":      func(_ *core.Service, m, _ *core.Secret) { m.Namespace = "other" },
		"worker public mismatch": func(_ *core.Service, _, i *core.Secret) { i.Data["private_key"] = managerPrivate },
		"shared key material": func(_ *core.Service, _, i *core.Secret) {
			i.Data["public_key"], i.Data["private_key"] = managerPublic, managerPrivate
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, m, i := service.DeepCopy(), manager.DeepCopy(), issuer.DeepCopy()
			mutate(s, m, i)
			if provider, err := dsgaManagedPrewarmProviderSnapshot("storage", profile, s, m, i); err == nil || provider != nil {
				t.Fatal("unqualified prewarm deployment was accepted")
			}
		})
	}
}
