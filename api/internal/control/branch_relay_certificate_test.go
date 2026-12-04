package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestManagedBranchRelayCertificateBindsExactServiceAndResumes(t *testing.T) {
	const branch = "br_0123456789abcdef"
	const project = "prj_0123456789abcdef"
	const endpoint = "ep_0123456789abcdef"
	const namespace = "product"
	t.Setenv("NEON_CLUSTER_DOMAIN", "db.internal")
	t.Setenv("NEON_BRANCH_RELAY_CLIENT_DNS", "control-api.product.svc.db.internal")
	t.Setenv("NEON_BRANCH_RELAY_SERVER_ISSUER", "branch-product-server")
	t.Setenv("NEON_BRANCH_RELAY_TRUST_CONFIGMAP", "branch-product-trust")
	t.Setenv("NEON_BRANCH_RELAY_CERT_DURATION", "360h")
	t.Setenv("NEON_BRANCH_RELAY_CERT_RENEW_BEFORE", "72h")
	t.Setenv("NEON_DATA_API_LAB_HTTP", "false")
	policy, err := branchRelayIssuerPolicy("NEON_DATA_API_LAB_HTTP")
	if err != nil {
		t.Fatal(err)
	}
	serviceName := dataAPIName(branch)
	localService := func(uid string) record {
		l := credentialLabels(project, endpoint)
		l["neon-control/branch-id"] = branch
		labels := record{}
		for key, value := range l {
			labels[key] = value
		}
		return record{"metadata": record{"name": serviceName, "namespace": namespace, "uid": uid, "labels": labels}}
	}
	expected, err := relayCertificate(namespace, serviceName, branch, project, endpoint, localService("original-service"), policy)
	if err != nil {
		t.Fatal(err)
	}
	var guard sync.Mutex
	read := record{}
	writes := 0
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		guard.Lock()
		defer guard.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if request.Method == http.MethodPost {
			writes++
			if err := json.NewDecoder(request.Body).Decode(&read); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if !relayJSONEqual(read["spec"], expected["spec"]) {
				t.Error("different submitted leaf identity")
				w.WriteHeader(400)
				return
			}
			read["metadata"].(map[string]any)["uid"] = "issued-certificate"
			read["metadata"].(map[string]any)["generation"] = float64(1)
			read["status"] = record{"conditions": []record{{"type": "Ready", "status": "True", "observedGeneration": 1}}}
			w.WriteHeader(201)
		} else if len(read) == 0 {
			w.WriteHeader(404)
			return
		}
		if err := json.NewEncoder(w).Encode(read); err != nil {
			t.Error(err)
		}
	}))
	defer fake.Close()
	s := server{kube: &kubeClient{base: fake.URL, namespace: namespace, http: fake.Client()}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	check := func(service record) error {
		return s.ensureBranchRelayCertificate(ctx, service, serviceName, branch, project, endpoint, "NEON_DATA_API_LAB_HTTP")
	}
	if err := check(localService("original-service")); err != nil {
		t.Fatal(err)
	}
	if err := check(localService("original-service")); err != nil {
		t.Fatal(err)
	}
	if err := check(localService("replacement-service")); err == nil {
		t.Fatal("used a Certificate owned by a different Service UID")
	}
	guard.Lock()
	promotions := writes
	guard.Unlock()
	if promotions != 1 {
		t.Fatalf("created %d certificate requests", promotions)
	}
}
