package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

var relayBranchID = regexp.MustCompile(`^br_[a-f0-9]{16}$`)

type relayIssuerPolicy struct {
	issuer, trust, duration, renewBefore string
}

func branchRelayIssuerPolicy(labFlag string) (relayIssuerPolicy, error) {
	policy := relayIssuerPolicy{
		issuer: os.Getenv("NEON_BRANCH_RELAY_SERVER_ISSUER"),
		trust:  os.Getenv("NEON_BRANCH_RELAY_TRUST_CONFIGMAP"),
	}
	if policy.issuer == "" && policy.trust == "" {
		return policy, nil
	}
	lifetime, durationErr := time.ParseDuration(os.Getenv("NEON_BRANCH_RELAY_CERT_DURATION"))
	renew, renewalErr := time.ParseDuration(os.Getenv("NEON_BRANCH_RELAY_CERT_RENEW_BEFORE"))
	if os.Getenv(labFlag) == "true" || !branchRelayTLSConfigured() ||
		len(validation.IsDNS1123Subdomain(policy.issuer)) != 0 || len(validation.IsDNS1123Subdomain(policy.trust)) != 0 ||
		durationErr != nil || renewalErr != nil || lifetime < 24*time.Hour || renew < time.Hour || renew >= lifetime {
		return policy, errors.New("invalid managed branch relay issuer policy")
	}
	policy.duration, policy.renewBefore = lifetime.String(), renew.String()
	return policy, nil
}

func relayServingSecret(service string) string { return service + "-relay-managed-tls" }

func relayCertificate(namespace, name, branch, project, endpoint string, service record, policy relayIssuerPolicy) (record, error) {
	dns := name + "." + namespace + ".svc." + branchRelayDomain()
	if !relayBranchID.MatchString(branch) || (name != managedAuthName(branch) && name != dataAPIName(branch)) ||
		len(validation.IsDNS1123Subdomain(dns)) != 0 || !owned(service, project, endpoint) ||
		nested(service, "metadata", "name") != name || nested(service, "metadata", "namespace") != namespace ||
		nested(service, "metadata", "labels", "neon-control/branch-id") != branch ||
		nested(service, "metadata", "deletionTimestamp") != nil {
		return nil, errors.New("original branch relay Service identity differs")
	}
	uid := stringVal(nested(service, "metadata", "uid"))
	if uid == "" {
		return nil, errors.New("original branch relay Service UID unavailable")
	}
	labels := credentialLabels(project, endpoint)
	labels["neon-control/branch-id"] = branch
	owner := []record{{"apiVersion": "v1", "kind": "Service", "name": name, "uid": uid, "controller": true}}
	return record{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": record{"name": relayServingSecret(name), "namespace": namespace, "labels": labels, "ownerReferences": owner},
		"spec": record{
			"secretName": relayServingSecret(name), "dnsNames": []string{dns}, "duration": policy.duration, "renewBefore": policy.renewBefore,
			"issuerRef":  record{"name": policy.issuer, "kind": "ClusterIssuer", "group": "cert-manager.io"},
			"privateKey": record{"algorithm": "ECDSA", "size": 256, "rotationPolicy": "Always", "encoding": "PKCS8"},
			"usages":     []string{"digital signature", "server auth"}, "revisionHistoryLimit": 1,
			"secretTemplate": record{"labels": labels},
		},
	}, nil
}

func relayJSONEqual(a, b any) bool {
	x, ex := json.Marshal(a)
	y, ey := json.Marshal(b)
	return ex == nil && ey == nil && bytes.Equal(x, y)
}

func checkRelayCertificate(live, wanted record) error {
	if nested(live, "metadata", "deletionTimestamp") != nil || nested(live, "metadata", "uid") == "" ||
		stringVal(nested(live, "metadata", "uid")) == "" || live["apiVersion"] != wanted["apiVersion"] || live["kind"] != wanted["kind"] {
		return errors.New("original branch relay Certificate identity unavailable")
	}
	for _, key := range []string{"name", "namespace", "ownerReferences"} {
		if !relayJSONEqual(nested(live, "metadata", key), nested(wanted, "metadata", key)) {
			return errors.New("original branch relay Certificate owner or name differs")
		}
	}
	for key, value := range nested(wanted, "metadata", "labels").(map[string]string) {
		if nested(live, "metadata", "labels", key) != value {
			return errors.New("original branch relay Certificate tenant identity differs")
		}
	}
	actual, _ := live["spec"].(map[string]any)
	expected := wanted["spec"].(map[string]any)
	for key, value := range expected {
		if !relayJSONEqual(actual[key], value) {
			return errors.New("original branch relay Certificate request differs")
		}
	}
	for key, value := range actual {
		if _, ok := expected[key]; ok || value == nil || value == false {
			continue
		}
		return errors.New("original branch relay Certificate has additional settings")
	}
	return nil
}

func (s *server) ensureBranchRelayCertificate(ctx context.Context, service record, name, branch, project, endpoint, labFlag string) error {
	policy, err := branchRelayIssuerPolicy(labFlag)
	if err != nil || policy.issuer == "" {
		return err
	}
	wanted, err := relayCertificate(s.kube.namespace, name, branch, project, endpoint, service, policy)
	if err != nil {
		return err
	}
	resource := s.kube.path("certificate", relayServingSecret(name))
	live, err := s.kube.request(ctx, http.MethodGet, resource, nil)
	if kubeStatusIs(err, http.StatusNotFound) {
		live, err = s.kube.request(ctx, http.MethodPost, s.kube.path("certificate", ""), wanted)
		if kubeStatusIs(err, http.StatusConflict) {
			live, err = s.kube.request(ctx, http.MethodGet, resource, nil)
		}
	}
	for err == nil {
		if err = checkRelayCertificate(live, wanted); err != nil {
			return err
		}
		liveUID := nested(live, "metadata", "uid")
		generation := number(nested(live, "metadata", "generation"))
		conditions, _ := nested(live, "status", "conditions").([]any)
		for _, cond := range conditions {
			if condition, ok := cond.(map[string]any); ok && condition["type"] == "Ready" && condition["status"] == "True" &&
				number(condition["observedGeneration"]) == generation && generation > 0 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		live, err = s.kube.request(ctx, http.MethodGet, resource, nil)
		if err == nil && nested(live, "metadata", "uid") != liveUID {
			return errors.New("original branch relay Certificate changed while issuing")
		}
	}
	return err
}
