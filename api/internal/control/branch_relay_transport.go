package control

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/william-lbn/control-plane/api/internal/branchrelay"
	"k8s.io/apimachinery/pkg/util/validation"
)

func branchRelayTLSConfigured() bool {
	name := os.Getenv("NEON_BRANCH_RELAY_CLIENT_DNS")
	return name != "" && len(validation.IsDNS1123Subdomain(name)) == 0
}

func branchRelayTarget(service, namespace, port, labFlag string, connections int) (*url.URL, *http.Transport, error) {
	name := service + "." + namespace + ".svc.cluster.local"
	target := &url.URL{Scheme: "https", Host: net.JoinHostPort(name, port)}
	transport := &http.Transport{ResponseHeaderTimeout: 130 * time.Second, MaxConnsPerHost: connections, DisableKeepAlives: true, TLSHandshakeTimeout: 10 * time.Second}
	if os.Getenv(labFlag) == "true" {
		target.Scheme = "http"
		return target, transport, nil
	}
	cfg, err := branchrelay.ClientTLS(branchrelay.ClientDir, name)
	if err != nil {
		return nil, nil, err
	}
	transport.TLSClientConfig = cfg
	return target, transport, nil
}

func addBranchRelayTLS(pod record, service, labFlag string) bool {
	if os.Getenv(labFlag) == "true" || !branchRelayTLSConfigured() {
		return false
	}
	c := pod["containers"].([]any)[0].(record)
	c["env"] = append(c["env"].([]any), record{"name": "NEON_BRANCH_RELAY_CLIENT_DNS", "value": os.Getenv("NEON_BRANCH_RELAY_CLIENT_DNS")})
	c["volumeMounts"] = append(c["volumeMounts"].([]any), record{"name": "relay-tls", "mountPath": branchrelay.ServerDir, "readOnly": true})
	pod["volumes"] = append(pod["volumes"].([]any), record{"name": "relay-tls", "secret": record{"secretName": service + "-relay-tls", "defaultMode": 0440,
		"items": []record{{"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"}, {"key": "client-ca.crt", "path": "client-ca.crt"}}}})
	return true
}
