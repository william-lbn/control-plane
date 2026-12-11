package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	dsga "github.com/neondatabase/autoscaling/pkg/api/dsga"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestFixedRunnerAccess(t *testing.T) {
	for _, mode := range []string{"normal", "host-conflict", "wrong-vm-namespace", "wrong-host-namespace", "replaced-sa-owner", "wrong-role", "broadened-host-read", "replaced-binding", "injected-subject"} {
		t.Run(mode, func(t *testing.T) {
			input, p := supplyFixture(t, 17)
			const ns = "neon-private"
			const hosts = "neon-product"
			const vmUID = "a38235d2-1692-4233-93b1-7e44c8f23003"
			const saUID = "34b65829-e4f6-4c57-872f-2460e79d3bd8"
			a := &dsgaFixedRunnerAccess{VMNamespace: ns, VMNamespaceUID: "9ea51f46-ad03-409f-918b-ac634f02f4f8", HostNamespace: hosts, HostNamespaceUID: "1332b07d-cd41-4505-be78-19f9ebec0788",
				Nodes: dsgaFixedGrant{"b5-nodes", "bbeb1565-8353-4ee9-8006-34637a6be93a", "8300f6df-dee3-4ad8-871a-376ac0188a13"}, Hosts: dsgaFixedGrant{"b5-hosts", "a509b1d0-05ee-4893-8936-83e57912ac33", "57bb5496-37b8-43dc-9ab3-a3995ac38862"}}
			p.Namespace = ns
			p.VM.Placement.AllowedNodeNames = []string{"node1"}
			s := p.VM.supply()
			s.NodeReadClusterRole = a.Nodes.Name
			s.HostLeases = []dsgaSupplyLease{{Namespace: hosts, Name: "neon-dsga-host-node1"}}
			if p.runnerAccount("vm") != "vm-runner" {
				t.Fatal("unexpected legacy birth name")
			}
			s.FixedRunnerAccess = a
			if err := p.validateSupply(input); err != nil {
				t.Fatal(err)
			}
			puid := *s.FixedRunnerAccess
			vm := &vmv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: ns, UID: types.UID(vmUID), Annotations: map[string]string{dsga.ModeAnnotation: "1:" + p.Incarnation}}}
			account := p.runnerAccount(vm.Name)
			if account != "vm-runner-"+p.Incarnation {
				t.Fatal(account)
			}
			vm.Spec.ServiceAccountName = account
			for _, obj := range dsgaSupplyAccess(vm, p) {
				switch v := obj.(type) {
				case *rbac.ClusterRoleBinding:
					t.Fatal("cluster create")
				case *rbac.Role:
					if v.Namespace != ns {
						t.Fatal("foreign role create")
					}
				case *rbac.RoleBinding:
					if v.Namespace != ns {
						t.Fatal("foreign binding create")
					}
				}
			}
			ctrl := true
			sa := &core.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: account, Namespace: ns, UID: types.UID(saUID), OwnerReferences: []metav1.OwnerReference{{APIVersion: vmv1.SchemeGroupVersion.String(), Kind: "VirtualMachine", Name: vm.Name, UID: vm.UID, Controller: &ctrl}}}}
			if mode == "replaced-sa-owner" {
				sa.OwnerReferences[0].UID = "replacement"
			}
			root := "/apis/rbac.authorization.k8s.io/v1/"
			hostRoot := root + "namespaces/" + hosts + "/"
			bindingPath := root + "clusterrolebindings/" + a.Nodes.Name
			hostPath := hostRoot + "rolebindings/" + a.Hosts.Name
			objects := map[string]any{"/api/v1/namespaces/" + ns: core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, UID: types.UID(a.VMNamespaceUID)}}, "/api/v1/namespaces/" + hosts: core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hosts, UID: types.UID(a.HostNamespaceUID)}},
				"/api/v1/namespaces/" + ns + "/serviceaccounts/" + account: sa, "/apis/" + vmv1.SchemeGroupVersion.String() + "/namespaces/" + ns + "/virtualmachines/vm": vm}
			role := func(g dsgaFixedGrant, name, group, resource string) rbac.Role {
				return rbac.Role{ObjectMeta: metav1.ObjectMeta{Name: g.Name, UID: types.UID(g.RoleUID)}, Rules: []rbac.PolicyRule{{APIGroups: []string{group}, Resources: []string{resource}, ResourceNames: []string{name}, Verbs: []string{"get"}}}}
			}
			bind := func(g dsgaFixedGrant, kind string) *rbac.RoleBinding {
				return &rbac.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: g.Name, UID: types.UID(g.BindingUID), ResourceVersion: "7"}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: kind, Name: g.Name}}
			}
			nodes := role(a.Nodes, "node1", "", "nodes")
			host := role(a.Hosts, "neon-dsga-host-node1", "coordination.k8s.io", "leases")
			nodeBind := bind(a.Nodes, "ClusterRole")
			hostBind := bind(a.Hosts, "Role")
			if mode == "wrong-vm-namespace" {
				puid.VMNamespaceUID = a.HostNamespaceUID
				s.FixedRunnerAccess = &puid
			}
			if mode == "wrong-host-namespace" {
				puid.HostNamespaceUID = "15b3b81f-da81-4a91-b110-31bf74d1c20b"
				s.FixedRunnerAccess = &puid
			}
			if mode == "wrong-role" {
				nodeBind.RoleRef.Name = "cluster-admin"
			}
			if mode == "broadened-host-read" {
				host.Rules[0].ResourceNames = nil
			}
			if mode == "replaced-binding" {
				nodeBind.UID = "replacement"
			}
			if mode == "injected-subject" {
				nodeBind.Subjects = []rbac.Subject{{Kind: "Group", Name: "system:authenticated"}}
			}
			objects[root+"clusterroles/"+a.Nodes.Name] = nodes
			objects[hostRoot+"roles/"+a.Hosts.Name] = host
			objects[bindingPath] = nodeBind
			objects[hostPath] = hostBind
			writes := map[string]int{}
			conflict := mode == "host-conflict"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				path := req.URL.Path
				if req.Method == http.MethodGet {
					obj, ok := objects[path]
					if !ok {
						http.NotFound(w, req)
						return
					}
					_ = json.NewEncoder(w).Encode(obj)
					return
				}
				if req.Method != http.MethodPut || (path != bindingPath && path != hostPath) {
					t.Errorf("unexpected mutation %s %s", req.Method, path)
					w.WriteHeader(403)
					return
				}
				var updated rbac.RoleBinding
				if json.NewDecoder(req.Body).Decode(&updated) != nil || updated.ResourceVersion != "7" || len(updated.Subjects) != 1 || updated.Subjects[0] != (rbac.Subject{Kind: "ServiceAccount", Name: account, Namespace: ns}) {
					t.Error("mutation lost original holder or fence")
					w.WriteHeader(422)
					return
				}
				if conflict && path == hostPath {
					conflict = false
					w.WriteHeader(409)
					return
				}
				writes[path]++
				updated.ResourceVersion = "8"
				objects[path] = updated
				_ = json.NewEncoder(w).Encode(updated)
			}))
			defer server.Close()
			client := kubeClient{base: server.URL, http: server.Client()}
			ctx := context.Background()
			err := client.ensureFixedRunnerAccess(ctx, vm, p)
			if mode == "normal" || mode == "host-conflict" {
				if (err != nil) != (mode == "host-conflict") {
					t.Fatalf("first attempt %v", err)
				}
				if err = client.ensureFixedRunnerAccess(ctx, vm, p); err != nil {
					t.Fatal(err)
				}
				if writes[bindingPath] != 1 || writes[hostPath] != 1 {
					t.Fatal(writes)
				}
				return
			}
			if err == nil || writes[hostPath] != 0 || (mode != "broadened-host-read" && len(writes) > 0) {
				t.Fatalf("mismatch accepted: %s %v %v", mode, writes, err)
			}
		})
	}
}
