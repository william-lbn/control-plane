package control

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	dsga "github.com/neondatabase/autoscaling/pkg/api/dsga"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

// These references are sealed in the operator's catalog after installing the
// site chart. Neither a request nor a tenant annotation can select a binding.
type dsgaFixedRunnerAccess struct {
	VMNamespace      string         `json:"vm_namespace"`
	VMNamespaceUID   string         `json:"vm_namespace_uid"`
	HostNamespace    string         `json:"host_namespace"`
	HostNamespaceUID string         `json:"host_namespace_uid"`
	Nodes            dsgaFixedGrant `json:"nodes"`
	Hosts            dsgaFixedGrant `json:"hosts"`
}

type dsgaFixedGrant struct {
	Name       string `json:"name"`
	RoleUID    string `json:"role_uid"`
	BindingUID string `json:"binding_uid"`
}

func (a *dsgaFixedRunnerAccess) valid(p *dsgaSupplyProfile) bool {
	if a.VMNamespace == a.HostNamespace || len(validation.IsDNS1123Label(a.VMNamespace)) != 0 ||
		len(validation.IsDNS1123Label(a.HostNamespace)) != 0 || !dsgaPlanUUID.MatchString(a.VMNamespaceUID) ||
		!dsgaPlanUUID.MatchString(a.HostNamespaceUID) || a.VMNamespaceUID == a.HostNamespaceUID || p.NodeReadClusterRole != a.Nodes.Name {
		return false
	}
	for _, g := range []dsgaFixedGrant{a.Nodes, a.Hosts} {
		if len(validation.IsDNS1123Label(g.Name)) != 0 || !dsgaPlanUUID.MatchString(g.RoleUID) || !dsgaPlanUUID.MatchString(g.BindingUID) || g.RoleUID == g.BindingUID {
			return false
		}
	}
	for _, l := range p.HostLeases {
		if l.Namespace != a.HostNamespace {
			return false
		}
	}
	return true
}

const fixedRunnersAnnotation = "internal.neon-control/fixed-runner-identities"

type fixedRunner struct {
	VM          string `json:"vm"`
	VMUID       string `json:"vmUID"`
	AccountUID  string `json:"accountUID"`
	Incarnation string `json:"incarnation"`
}

func (r fixedRunner) account() string { return dsgaRunnerAccount(r.VM) + "-" + r.Incarnation }

func (k *kubeClient) fixedRead(ctx context.Context, path string, out any) error {
	got, err := k.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(got)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
func (k *kubeClient) originalFixedRunner(ctx context.Context, ns string, r fixedRunner) (bool, error) {
	if len(validation.IsDNS1123Subdomain(r.VM)) != 0 || dsga.ValidateIncarnation(r.Incarnation) != nil || !dsgaPlanUUID.MatchString(r.VMUID) {
		return false, errDSGACreationIdentity
	}
	var sa core.ServiceAccount
	err := k.fixedRead(ctx, "/api/v1/namespaces/"+ns+"/serviceaccounts/"+r.account(), &sa)
	if kubeStatusIs(err, 404) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	owner := metav1.GetControllerOf(&sa)
	if !dsgaPlanUUID.MatchString(r.AccountUID) || string(sa.UID) != r.AccountUID || sa.DeletionTimestamp != nil {
		return false, nil
	}
	if owner == nil || owner.APIVersion != vmv1.SchemeGroupVersion.String() || owner.Kind != "VirtualMachine" ||
		owner.Name != r.VM || string(owner.UID) != r.VMUID || sa.Name != r.account() || sa.Namespace != ns {
		return false, errDSGACreationIdentity
	}
	var vm vmv1.VirtualMachine
	err = k.fixedRead(ctx, "/apis/"+vmv1.SchemeGroupVersion.String()+"/namespaces/"+ns+"/virtualmachines/"+r.VM, &vm)
	if kubeStatusIs(err, 404) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(vm.UID) != r.VMUID || vm.DeletionTimestamp != nil {
		return false, nil
	}
	return vm.Name == r.VM && vm.Namespace == ns && vm.Spec.ServiceAccountName == r.account() && vm.Annotations[dsga.ModeAnnotation] == "1:"+r.Incarnation, nil
}

func (k *kubeClient) ensureFixedRunnerAccess(ctx context.Context, vm *vmv1.VirtualMachine, p dsgaCreationPlan) error {
	s := p.VM.supply()
	a := s.FixedRunnerAccess
	if !a.valid(s) || vm == nil || vm.Namespace != a.VMNamespace || p.Namespace != vm.Namespace || vm.DeletionTimestamp != nil || p.VM.Placement == nil {
		return errDSGACreationIdentity
	}
	for _, item := range []struct{ name, uid string }{{a.VMNamespace, a.VMNamespaceUID}, {a.HostNamespace, a.HostNamespaceUID}} {
		var ns core.Namespace
		if err := k.fixedRead(ctx, "/api/v1/namespaces/"+item.name, &ns); err != nil {
			return err
		}
		if ns.Name != item.name || string(ns.UID) != item.uid || ns.DeletionTimestamp != nil {
			return errDSGACreationIdentity
		}
	}
	r := fixedRunner{VM: vm.Name, VMUID: string(vm.UID), Incarnation: p.Incarnation}
	if r.account() != vm.Spec.ServiceAccountName || dsga.ValidateIncarnation(p.Incarnation) != nil {
		return errDSGACreationIdentity
	}
	var sa core.ServiceAccount
	if err := k.fixedRead(ctx, "/api/v1/namespaces/"+vm.Namespace+"/serviceaccounts/"+r.account(), &sa); err != nil {
		return err
	}
	r.AccountUID = string(sa.UID)
	live, err := k.originalFixedRunner(ctx, vm.Namespace, r)
	if err != nil {
		return err
	}
	if !live {
		return errDSGACreationIdentity
	}
	hostNames := make([]string, 0, len(s.HostLeases))
	for _, l := range s.HostLeases {
		hostNames = append(hostNames, l.Name)
	}
	// Each resource update carries its original resourceVersion. A concurrent
	// update, an uncertain response, or a partial pair is retried by the durable
	// creation operation before the original VM startup barrier is released.
	root := "/apis/rbac.authorization.k8s.io/v1/"
	if err := k.bindFixedRunner(ctx, r, a.VMNamespace, root, "ClusterRole", a.Nodes, "", "nodes", p.VM.Placement.AllowedNodeNames); err != nil {
		return err
	}
	return k.bindFixedRunner(ctx, r, a.VMNamespace, root+"namespaces/"+a.HostNamespace+"/", "Role", a.Hosts, "coordination.k8s.io", "leases", hostNames)
}
func (k *kubeClient) bindFixedRunner(ctx context.Context, claim fixedRunner, ns, root, kind string, g dsgaFixedGrant, group, resource string, names []string) error {
	stem := strings.ToLower(kind)
	var role rbac.Role
	if err := k.fixedRead(ctx, root+stem+"s/"+g.Name, &role); err != nil {
		return err
	}
	if role.Name != g.Name || string(role.UID) != g.RoleUID || role.DeletionTimestamp != nil || len(role.Rules) != 1 || len(names) == 0 {
		return errDSGACreationIdentity
	}
	rule := role.Rules[0]
	wanted := slices.Clone(names)
	sort.Strings(wanted)
	sort.Strings(rule.ResourceNames)
	if !reflect.DeepEqual(rule, rbac.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, ResourceNames: wanted, Verbs: []string{"get"}}) {
		return errDSGACreationIdentity
	}
	path := root + stem + "bindings/" + g.Name
	raw, err := k.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	var binding rbac.RoleBinding
	if json.Unmarshal(b, &binding) != nil || binding.Name != g.Name || string(binding.UID) != g.BindingUID || binding.ResourceVersion == "" ||
		binding.DeletionTimestamp != nil || binding.RoleRef != (rbac.RoleRef{APIGroup: rbac.GroupName, Kind: kind, Name: g.Name}) {
		return errDSGACreationIdentity
	}
	prior := map[string]fixedRunner{}
	if note := binding.Annotations[fixedRunnersAnnotation]; note != "" {
		if json.Unmarshal([]byte(note), &prior) != nil || prior == nil {
			return errDSGACreationIdentity
		}
	}
	if len(prior) != len(binding.Subjects) || len(prior) > 64 {
		return errDSGACreationIdentity
	}
	next := map[string]fixedRunner{}
	for _, s := range binding.Subjects {
		old, ok := prior[s.Name]
		if !ok || s != (rbac.Subject{Kind: "ServiceAccount", Namespace: ns, Name: old.account()}) {
			return errDSGACreationIdentity
		}
		delete(prior, s.Name)
		if s.Name == claim.account() && old != claim {
			return errDSGACreationIdentity
		}
		live, err := k.originalFixedRunner(ctx, ns, old)
		if err != nil {
			return err
		}
		if live {
			next[s.Name] = old
		}
	}
	next[claim.account()] = claim
	if len(next) > 64 {
		return errDSGACreationPlan
	}
	subjects := make([]rbac.Subject, 0, len(next))
	for name := range next {
		subjects = append(subjects, rbac.Subject{Kind: "ServiceAccount", Name: name, Namespace: ns})
	}
	sort.Slice(subjects, func(i, j int) bool { return subjects[i].Name < subjects[j].Name })
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if binding.Annotations[fixedRunnersAnnotation] == string(encoded) && reflect.DeepEqual(subjects, binding.Subjects) {
		return nil
	}
	// Preserve API-managed metadata and all unrelated fields on the original object.
	metadata := raw["metadata"].(map[string]any)
	ann, ok := metadata["annotations"].(map[string]any)
	if !ok {
		ann = map[string]any{}
		metadata["annotations"] = ann
	}
	ann[fixedRunnersAnnotation] = string(encoded)
	raw["subjects"] = subjects
	updated, err := k.request(ctx, http.MethodPut, path, raw)
	if err != nil {
		return err
	}
	check, err := json.Marshal(updated)
	if err != nil {
		return err
	}
	var result rbac.RoleBinding
	if json.Unmarshal(check, &result) != nil || result.UID != binding.UID || result.RoleRef != binding.RoleRef ||
		result.Annotations[fixedRunnersAnnotation] != string(encoded) || !reflect.DeepEqual(result.Subjects, subjects) {
		return errDSGACreationIdentity
	}
	return nil
}
