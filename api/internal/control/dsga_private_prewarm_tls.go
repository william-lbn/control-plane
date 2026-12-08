package control

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

const dsgaPrivatePrewarmServiceSuffix = "-prewarm-private"

var errDSGAPrivatePrewarmTransport = errors.New("original Compute private prewarm transport unavailable")

// This record is part of the original VM-bound Config Secret verified by bootstrap.
type dsgaPrivatePrewarmTarget struct {
	ServiceUID    string `json:"service_uid"`
	Port          uint16 `json:"port"`
	ClusterDomain string `json:"cluster_domain"`
}

func (p *dsgaPrivatePrewarmTarget) endpoint(service *core.Service, namespace, workload, project, endpoint string) (string, string, error) {
	name := workload + dsgaPrivatePrewarmServiceSuffix
	if p == nil || p.Port == 0 || p.ServiceUID == "" || project == "" || endpoint == "" ||
		len(validation.IsDNS1123Subdomain(p.ClusterDomain)) != 0 ||
		service == nil || service.Namespace != namespace || service.Name != name ||
		string(service.UID) != p.ServiceUID || service.ResourceVersion == "" || service.DeletionTimestamp != nil ||
		service.Labels["neon-control/project-id"] != project || service.Labels["neon-control/endpoint-id"] != endpoint ||
		service.Spec.Type != core.ServiceTypeClusterIP || service.Spec.ExternalName != "" || len(service.Spec.ExternalIPs) != 0 ||
		len(service.Spec.Selector) != 1 || service.Spec.Selector["vm.neon.tech/name"] != workload || len(service.Spec.Ports) != 1 {
		return "", "", errDSGAPrivatePrewarmTransport
	}
	ip := net.ParseIP(service.Spec.ClusterIP)
	port := service.Spec.Ports[0]
	hostname := name + "." + namespace + ".svc." + p.ClusterDomain
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsLoopback() ||
		port.Name != "prewarm-https" || port.Port != int32(p.Port) || port.TargetPort != intstr.FromInt32(int32(p.Port)) ||
		port.Protocol != core.ProtocolTCP || port.NodePort != 0 || len(validation.IsDNS1123Subdomain(hostname)) != 0 {
		return "", "", errDSGAPrivatePrewarmTransport
	}
	return "https://" + net.JoinHostPort(ip.String(), strconv.Itoa(int(p.Port))), hostname, nil
}

func newDSGAPrivatePrewarmClient(p *dsgaPrivatePrewarmTarget, service *core.Service, namespace, workload, project, endpoint string) (string, *http.Client, error) {
	base, dnsName, err := p.endpoint(service, namespace, workload, project, endpoint)
	if err != nil {
		return "", nil, err
	}
	dir := os.Getenv("NEON_DSG_GATEWAY_PREWARM_TLS_DIRECTORY")
	if !filepath.IsAbs(dir) {
		return "", nil, errDSGAPrivatePrewarmTransport
	}
	file, err := os.Open(filepath.Join(dir, "compute-ca.crt"))
	if err != nil {
		return "", nil, errDSGAPrivatePrewarmTransport
	}
	defer file.Close()
	caPEM, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil {
		return "", nil, errDSGAPrivatePrewarmTransport
	}
	client, err := newDSGAStorageHTTP(dnsName, caPEM)
	if err != nil {
		return "", nil, errDSGAPrivatePrewarmTransport
	}
	key, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return "", nil, errDSGAPrivatePrewarmTransport
	}
	client.Transport.(*http.Transport).TLSClientConfig.Certificates = []tls.Certificate{key}
	client.Timeout = 70 * time.Second
	return base, client, nil
}
