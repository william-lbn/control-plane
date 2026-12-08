package control

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/dsga/hostguard"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestDSGACompactPublicCatalogAndSupply(t *testing.T) {
	catalog := dsgaFlavorCatalogFixture(t)
	for i := range catalog.Releases {
		if !catalog.Releases[i].DefaultFlavor {
			continue
		}
		row := catalog.Releases[i]
		p, plan := compactVMFixture(t, row.Creation.PostgresVersion)
		row.DefaultFlavor = false
		row.Bounds = createBounds{p.MinCPU, p.MaxCPU, p.MinMem, p.MaxMem}
		row.Creation.FlavorID, row.Creation.Budget, row.Creation.VM, row.Creation.MemorySlotBytes = plan.FlavorID, plan.Budget, plan.VM, plan.MemorySlotBytes
		catalog.Releases = append(catalog.Releases, row)
	}
	setDSGACatalog(t, catalog)
	s := &server{kube: newCredentialProducerAPI(t, "success").kube}
	defaults, flavors := s.runtimeChoices()
	if len(defaults) != 2 || len(flavors) != 6 {
		t.Fatalf("original or Compact runtime choices lost: %+v %+v", defaults, flavors)
	}
	for _, opt := range flavors {
		if opt.FlavorID != "compact" {
			if opt.MemoryScaling != "vm_and_postgres" {
				t.Fatalf("elastic runtime changed: %+v", opt)
			}
			continue
		}
		if opt.MemoryScaling != "fixed" || opt.MemoryBirthRanges == nil || len(*opt.MemoryBirthRanges) != 1 ||
			(*opt.MemoryBirthRanges)[0] != (birthMemoryRange{1024, 1024}) || opt.Bounds != (createBounds{500, 500, 1024, 1024}) {
			t.Fatalf("fixed runtime exposes unexpected options: %+v", opt)
		}
		row, err := selectDSGAFlavorPolicy("neon", opt.PostgresVersion, "test", "compact")
		p, fixture := compactVMFixture(t, opt.PostgresVersion)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := newDSGACreationPlan(p, row.Creation, time.Unix(100000, 0))
		if err != nil {
			t.Fatal(err)
		}
		plan.Credentials = fixture.Credentials
		vm, err := renderDSGAVM(p, plan)
		if err != nil {
			t.Fatal(err)
		}
		vm.UID, vm.Status.Node = "original-vm", "worker-119"
		cm, _, err := dsgaQualificationJob(vm, plan, "original-node", 17)
		var cfg qualificationissuer.CollectorConfig
		if err != nil || json.Unmarshal([]byte(cm.Data["collector.json"]), &cfg) != nil || cfg.ProtocolVersion != 1 ||
			len(cfg.Targets) != 1 || cfg.Targets[0].VMMemoryBytes != 1<<30 || plan.VM.supply().hasAutomaticPolicy() {
			t.Fatalf("original fixed qualification job drifted: %v", err)
		}
		p.MaxMem++
		if _, err := newDSGACreationPlan(p, row.Creation, time.Unix(100000, 0)); err == nil {
			t.Fatal("fixed catalog accepted a different memory bound")
		}
		missingCeilings := row
		missingCeilings.Creation.VM = row.Creation.VM.clone()
		missingCeilings.Creation.VM.GenericGuest.PostgresBirth = nil
		if _, err := validateDSGAProjectPolicy("neon", missingCeilings); err == nil {
			t.Fatal("fixed profile admitted the unbounded legacy PostgreSQL startup defaults")
		}
		row.Creation.VM.CompactBoot = nil
		if _, err := validateDSGAProjectPolicy("neon", row); err == nil {
			t.Fatal("elastic profile admitted fixed-only supply")
		}
	}
	for i := range catalog.Releases {
		if catalog.Releases[i].Creation.VM.CompactBoot != nil {
			catalog.Releases[i].Creation.VM.ProtocolVersion, catalog.Releases[i].Creation.VM.RuntimeContractVersion = 5, 0
		}
	}
	setDSGACatalog(t, catalog)
	if _, err := selectDSGAFlavorPolicy("neon", 17, "test", "compact"); err == nil {
		t.Fatal("public catalog admitted historical v5 Compact source without an original fixed CPU contract")
	}
}

func TestDSGACompactSuspensionPreservesOriginalSelection(t *testing.T) {
	const id = "original-suspend"
	selected := selectionFixture(t)
	selected.Automatic = nil
	binding := journal.Binding{Namespace: selected.Namespace, Name: selected.Name, Incarnation: selected.Incarnation, VMUID: types.UID(selected.Instance.VMUID)}
	vm := &vmv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: binding.Namespace, Name: binding.Name, UID: binding.VMUID}}
	vm.Status.Node, vm.Status.PodName = "node-test", "runner-original"
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: vm.Namespace, Name: vm.Status.PodName, UID: "runner-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(vm, vmv1.SchemeGroupVersion.WithKind("VirtualMachine"))}},
		Spec: core.PodSpec{NodeName: vm.Status.Node, SchedulerName: "autoscale-scheduler"}, Status: core.PodStatus{Phase: core.PodRunning}}
	placements := []hostguard.Placement{{Namespace: vm.Namespace, PodName: pod.Name, PodUID: string(pod.UID), VMName: vm.Name,
		VMUID: string(vm.UID), Incarnation: binding.Incarnation, Managed: true, MemoryBytes: 1 << 30, HostOverheadBytes: 64 << 20}}
	host := hostguard.Model{ProtocolVersion: 5, Binding: hostguard.Binding{NodeName: vm.Status.Node, NodeUID: "node-uid",
		Namespace: "platform", LeaseName: "host-lease", LeaseUID: "lease-uid"}, Origin: strings.Repeat("b", 32),
		LeaseFloor: journal.Owner{Epoch: 1, HolderID: "owner-1"}, Sequence: 10, OutsideBytes: 1 << 30,
		Holds: []hostguard.Hold{}, Placements: &placements,
		Profile: &hostguard.Profile{ID: "fixture", SchedulerName: pod.Spec.SchedulerName, VMOverheadBytes: 64 << 20, PodOverheadBytes: 32 << 20}}
	raw, err := json.Marshal(host)
	if err != nil {
		t.Fatal(err)
	}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: host.Binding.NodeName, UID: host.Binding.NodeUID, ResourceVersion: "1",
		Annotations: map[string]string{hostguard.LedgerAnnotation: string(raw), hostguard.OriginAnnotation: "1:" + host.Origin},
		Finalizers:  []string{hostguard.ProtectionFinalizer}}}
	cm := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{UID: "selection-original"}}
	intent, err := newDSGASuspensionIntent(id, vm, cm, selected, pod, node, binding, true)
	if err != nil || intent.Selection.Next.Qualification != selected.Qualification || intent.Selection.Next.Automatic != nil ||
		intent.Selection.Next.Generation != selected.Generation+1 || intent.Selection.PreviousSHA256 != selected.Digest() {
		t.Fatalf("fixed original could not be suspended: %v", err)
	}
	if _, err := newDSGASuspensionIntent(id, vm, cm, selected, pod, node, binding, false); err == nil {
		t.Fatal("a dynamic endpoint lost the required policy silently")
	}
}
