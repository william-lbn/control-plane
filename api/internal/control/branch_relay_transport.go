package control

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/william-lbn/control-plane/api/internal/branchrelay"
	"k8s.io/apimachinery/pkg/util/validation"
)

func branchRelayDomain() string {
	if domain, configured := os.LookupEnv("NEON_CLUSTER_DOMAIN"); configured {
		return domain
	}
	return "cluster.local"
}

func branchRelayTLSConfigured() bool {
	name := os.Getenv("NEON_BRANCH_RELAY_CLIENT_DNS")
	domain := branchRelayDomain()
	return len(validation.IsDNS1123Subdomain(domain)) == 0 &&
		len(validation.IsDNS1123Subdomain(name)) == 0 && strings.HasSuffix(name, ".svc."+domain)
}

func branchRelayTarget(service, namespace, port, labFlag string, connections int) (*url.URL, *http.Transport, error) {
	domain := branchRelayDomain()
	name := service + "." + namespace + ".svc." + domain
	if len(validation.IsDNS1123Subdomain(domain)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, nil, errors.New("invalid branch relay service DNS")
	}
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

func addBranchRelayTLS(pod record, service, namespace, labFlag string) (bool, error) {
	policy, err := branchRelayIssuerPolicy(labFlag)
	if err != nil {
		return false, err
	}
	if os.Getenv(labFlag) == "true" || !branchRelayTLSConfigured() {
		return false, nil
	}
	container := pod["containers"].([]any)[0].(record)
	container["env"] = append(container["env"].([]any), record{"name": "NEON_BRANCH_RELAY_CLIENT_DNS", "value": os.Getenv("NEON_BRANCH_RELAY_CLIENT_DNS")})
	container["volumeMounts"] = append(container["volumeMounts"].([]any), record{"name": "relay-tls", "mountPath": branchrelay.ServerDir, "readOnly": true})
	volume := record{"name": "relay-tls"}
	files := []record{{"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"}}
	if policy.issuer == "" {
		volume["secret"] = record{"secretName": service + "-relay-tls", "defaultMode": 0440,
			"items": append(files, record{"key": "client-ca.crt", "path": "client-ca.crt"})}
	} else {
		dns := service + "." + namespace + ".svc." + branchRelayDomain()
		if len(validation.IsDNS1123Subdomain(dns)) != 0 {
			return false, errors.New("invalid managed branch relay Service DNS")
		}
		container["env"] = append(container["env"].([]any), record{"name": "NEON_BRANCH_RELAY_SERVER_DNS", "value": dns})
		volume["projected"] = record{"defaultMode": 0440, "sources": []record{
			{"secret": record{"name": relayServingSecret(service), "items": files}},
			{"configMap": record{"name": policy.trust, "items": []record{
				{"key": "client-ca.crt", "path": "client-ca.crt"}, {"key": "server-ca.crt", "path": "server-ca.crt"}}}},
		}}
	}
	pod["volumes"] = append(pod["volumes"].([]any), volume)
	return true, nil
}
