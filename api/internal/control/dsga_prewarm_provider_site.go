package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

type dsgaPrewarmSecretRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

func (r dsgaPrewarmSecretRef) valid() bool {
	return len(validation.IsDNS1123Label(r.Namespace)) == 0 &&
		len(validation.IsDNS1123Subdomain(r.Name)) == 0 && r.UID != ""
}

func (r dsgaPrewarmSecretRef) matches(secret *core.Secret) bool {
	return secret != nil && secret.Namespace == r.Namespace && secret.Name == r.Name &&
		string(secret.UID) == r.UID && secret.ResourceVersion != "" &&
		secret.DeletionTimestamp == nil && secret.Type == core.SecretTypeOpaque
}

// This profile comes from the trusted Worker deployment and its immutable site configuration.
// The caller must resolve the original Pageserver node to this profile before querying its shard.
type dsgaPrewarmProviderSite struct {
	ClusterDomain  string               `json:"cluster_domain"`
	ServiceName    string               `json:"service_name"`
	ServiceUID     string               `json:"service_uid"`
	PageStreamPort uint16               `json:"pagestream_port"`
	ManagementPort uint16               `json:"management_port"`
	Management     dsgaPrewarmSecretRef `json:"management"`
	WorkerIssuer   dsgaPrewarmSecretRef `json:"worker_issuer"`
}

func (p dsgaPrewarmProviderSite) valid(namespace string) bool {
	return len(validation.IsDNS1123Label(namespace)) == 0 &&
		len(validation.IsDNS1123Subdomain(p.ClusterDomain)) == 0 &&
		len(validation.IsDNS1035Label(p.ServiceName)) == 0 && p.ServiceUID != "" &&
		p.PageStreamPort > 0 && p.ManagementPort > 0 && p.PageStreamPort != p.ManagementPort &&
		p.Management.valid() && p.WorkerIssuer.valid() && p.Management.UID != p.WorkerIssuer.UID
}

type dsgaManagedPrewarmProvider struct {
	*dsgaStorageClient
	workerKey      ed25519.PrivateKey
	pageStreamHost string
	pageStreamPort uint16
}

func newDSGAManagedPrewarmProvider(ctx context.Context, kube *kubeClient, p dsgaPrewarmProviderSite) (*dsgaManagedPrewarmProvider, error) {
	if kube == nil || !p.valid(kube.namespace) {
		return nil, errDSGAPrewarmProvider
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client, _, err := newDSGAKubeClients(kube)
	if err != nil {
		return nil, errDSGAPrewarmProvider
	}
	service, err := client.CoreV1().Services(kube.namespace).Get(ctx, p.ServiceName, metav1.GetOptions{})
	if err != nil {
		return nil, errDSGAPrewarmProvider
	}
	manager, err := client.CoreV1().Secrets(p.Management.Namespace).Get(ctx, p.Management.Name, metav1.GetOptions{})
	if err != nil {
		return nil, errDSGAPrewarmProvider
	}
	issuer, err := client.CoreV1().Secrets(p.WorkerIssuer.Namespace).Get(ctx, p.WorkerIssuer.Name, metav1.GetOptions{})
	if err != nil {
		return nil, errDSGAPrewarmProvider
	}
	return dsgaManagedPrewarmProviderSnapshot(kube.namespace, p, service, manager, issuer)
}

func prewarmSitePublicKey(raw []byte) ed25519.PublicKey {
	if len(raw) == 0 || len(raw) > 4096 {
		return nil
	}
	key, err := jwt.ParseEdPublicKeyFromPEM(raw)
	public, _ := key.(ed25519.PublicKey)
	if err != nil || len(public) != ed25519.PublicKeySize {
		return nil
	}
	return public
}

func dsgaManagedPrewarmProviderSnapshot(namespace string, p dsgaPrewarmProviderSite, service *core.Service, manager, issuer *core.Secret) (*dsgaManagedPrewarmProvider, error) {
	if !p.valid(namespace) || service == nil || service.Namespace != namespace || service.Name != p.ServiceName ||
		string(service.UID) != p.ServiceUID || service.ResourceVersion == "" || service.DeletionTimestamp != nil ||
		service.Spec.Type != core.ServiceTypeClusterIP || service.Spec.ExternalName != "" ||
		len(service.Spec.ExternalIPs) != 0 || len(service.Spec.Ports) != 2 ||
		!p.Management.matches(manager) || !p.WorkerIssuer.matches(issuer) {
		return nil, errDSGAPrewarmProvider
	}
	ip := net.ParseIP(service.Spec.ClusterIP)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsLoopback() {
		return nil, errDSGAPrewarmProvider
	}
	ports := map[string]uint16{"prewarm-pg": p.PageStreamPort, "prewarm-https": p.ManagementPort}
	for _, port := range service.Spec.Ports {
		want, ok := ports[port.Name]
		if !ok || port.Port != int32(want) || port.Protocol != core.ProtocolTCP || port.NodePort != 0 ||
			port.TargetPort != intstr.FromString(port.Name) {
			return nil, errDSGAPrewarmProvider
		}
		delete(ports, port.Name)
	}
	managerPublic := prewarmSitePublicKey(manager.Data["public_key"])
	workerPublic := prewarmSitePublicKey(issuer.Data["public_key"])
	token := string(manager.Data["create_token"])
	if managerPublic == nil || workerPublic == nil || managerPublic.Equal(workerPublic) ||
		!validDSGAStorageTokenScope(token, managerPublic, "pageserverapi", false) {
		return nil, errDSGAPrewarmProvider
	}
	private := issuer.Data["private_key"]
	if len(private) == 0 || len(private) > 4096 {
		return nil, errDSGAPrewarmProvider
	}
	rawKey, err := jwt.ParseEdPrivateKeyFromPEM(private)
	worker, _ := rawKey.(ed25519.PrivateKey)
	if err != nil || len(worker) != ed25519.PrivateKeySize || !workerPublic.Equal(worker.Public()) {
		return nil, errDSGAPrewarmProvider
	}
	host := p.ServiceName + "." + namespace + ".svc." + p.ClusterDomain
	if len(validation.IsDNS1123Subdomain(host)) != 0 {
		return nil, errDSGAPrewarmProvider
	}
	httpClient, err := newDSGAStorageHTTP(host, manager.Data["ca.crt"])
	if err != nil {
		return nil, errDSGAPrewarmProvider
	}
	target := net.JoinHostPort(ip.String(), strconv.Itoa(int(p.ManagementPort)))
	return &dsgaManagedPrewarmProvider{
		dsgaStorageClient: &dsgaStorageClient{
			base: "https://" + target, namespace: namespace,
			writeToken: token, publicKey: bytes.Clone(managerPublic), http: httpClient,
		},
		workerKey: bytes.Clone(worker), pageStreamHost: host, pageStreamPort: p.PageStreamPort,
	}, nil
}
