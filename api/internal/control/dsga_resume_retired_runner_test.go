package control

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	"github.com/neondatabase/autoscaling/pkg/dsga/hostguard"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/dsga/vmguard"
	coord "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stest "k8s.io/client-go/testing"
)

type retiredResumeFixture struct {
	vm      *vmv1.VirtualMachine
	binding journal.Binding
	anchor  hostguard.Retirement
	model   hostguard.Model
	node    *core.Node
	lease   *coord.Lease
	birth   *core.ConfigMap
	state   *core.ConfigMap
	exit    *core.ConfigMap
}

func retiredResumeFixtureJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func newRetiredResumeFixture(t *testing.T, stoppedPod bool) retiredResumeFixture {
	t.Helper()
	identity := vmguard.Identity{VMUID: "original-vm", Incarnation: strings.Repeat("a", 32),
		RunnerPodUID: "original-pod", RunnerBootID: strings.Repeat("b", 32), NodeUID: "original-node",
		MinimumBytes: 8 << 20, MaximumBytes: 16 << 20, BlockBytes: 8 << 20}
	b := journal.Binding{Namespace: "neon", Name: "compute", VMUID: types.UID(identity.VMUID), Incarnation: identity.Incarnation}
	host := hostguard.Binding{NodeName: "worker-original", NodeUID: types.UID(identity.NodeUID), Namespace: "platform",
		LeaseName: "original-lease", LeaseUID: "original-lease-uid"}
	p := hostguard.Placement{Namespace: b.Namespace, PodName: "original-runner", PodUID: identity.RunnerPodUID,
		VMName: b.Name, VMUID: identity.VMUID, Incarnation: b.Incarnation, Managed: true,
		MemoryBytes: 4 << 30, HostOverheadBytes: 64 << 20}
	vm := &vmv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: b.Namespace, Name: b.Name,
		UID: b.VMUID, ResourceVersion: "21", Annotations: map[string]string{}},
		Spec:   vmv1.VirtualMachineSpec{DSGABootstrap: &vmv1.DSGABootstrap{Incarnation: b.Incarnation}},
		Status: vmv1.VirtualMachineStatus{Phase: vmv1.VmFailed, PodName: p.PodName}}
	names := vmguard.BirthSourceNames(b)
	birthRef := budget.ObjectRef{Name: names[0], UID: "original-birth"}
	stateRef := budget.ObjectRef{Name: names[1], UID: "original-state"}
	birth := vmguard.Birth{ProtocolVersion: 1, Identity: identity, StateClaim: stateRef}
	termDigest := strings.Repeat("c", 64)
	exitRef := budget.ObjectRef{Name: vmguard.ExitClaimName(b, birth), UID: "original-exit"}
	kind := "process-exit-v1"
	var closed any = vmguard.ProcessExit{ProtocolVersion: 1, Identity: identity, BirthClaim: birthRef, StateClaim: stateRef,
		LaunchNonce: strings.Repeat("d", 32), CommandSHA256: strings.Repeat("e", 64), ProcessID: 128, ExitCode: 1,
		RecordSequence: 1, RecordSHA256: strings.Repeat("f", 64), ContainerID: "containerd://original"}
	if stoppedPod {
		exitRef.Name, kind = vmguard.StoppedPodClaimName(b, birth), vmguard.StoppedPodKind
		closed = vmguard.StoppedPod{ProtocolVersion: 1, Identity: identity, BirthClaim: birthRef, StateClaim: stateRef,
			PodName: p.PodName, NodeName: host.NodeName, TerminalSHA256: termDigest, ContainerID: "containerd://original"}
	}
	owner := *metav1.NewControllerRef(vm, vmv1.SchemeGroupVersion.WithKind("VirtualMachine"))
	cm := func(ref budget.ObjectRef, kind string, immutable bool, value any) *core.ConfigMap {
		return &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: b.Namespace, Name: ref.Name, UID: types.UID(ref.UID),
			ResourceVersion: "1", OwnerReferences: []metav1.OwnerReference{owner},
			Labels: map[string]string{vmguard.ClaimLabel: kind}, Finalizers: []string{vmguard.ProtectionFinalizer}},
			Immutable: &immutable, Data: map[string]string{vmguard.ClaimKey: retiredResumeFixtureJSON(t, value)}}
	}
	origin := strings.Repeat("9", 32)
	exit := cm(exitRef, kind, true, closed)
	retired := hostguard.Retirement{ProtocolVersion: 1, Binding: host, Origin: origin, BeforeSequence: 95,
		Placement: p, TerminalSHA256: termDigest, RunnerBirth: &birthRef, RunnerExit: &exitRef,
		RunnerExitSHA: vmguard.SourceDigest([]byte(exit.Data[vmguard.ClaimKey]))}
	placements := []hostguard.Placement{}
	m := hostguard.Model{ProtocolVersion: 5, Binding: host, Origin: origin, Sequence: 97, OutsideBytes: 1 << 30,
		LeaseFloor: journal.Owner{Epoch: 1, HolderID: "original-owner"}, Placements: &placements, Holds: []hostguard.Hold{},
		Profile: &hostguard.Profile{ID: "fixture", SchedulerName: "autoscale-scheduler", VMOverheadBytes: 64 << 20, PodOverheadBytes: 32 << 20}}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: host.NodeName, UID: host.NodeUID, ResourceVersion: "22",
		Annotations: map[string]string{hostguard.OriginAnnotation: "1:" + origin}, Finalizers: []string{hostguard.ProtectionFinalizer}}}
	lease := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: host.Namespace, Name: host.LeaseName, UID: host.LeaseUID, ResourceVersion: "23"}}
	return retiredResumeFixture{vm: vm, binding: b, anchor: retired, model: m, node: node, lease: lease,
		birth: cm(birthRef, "binding-v1", true, birth),
		state: cm(stateRef, "state-v1", false, vmguard.Publication{ProtocolVersion: 1, Identity: identity}), exit: exit}
}

func (f *retiredResumeFixture) client(t *testing.T, extras ...runtime.Object) *fake.Clientset {
	t.Helper()
	f.vm.Annotations[hostguard.VMRetirementAnnotation] = retiredResumeFixtureJSON(t, f.anchor)
	f.node.Annotations[hostguard.LedgerAnnotation] = retiredResumeFixtureJSON(t, f.model)
	return fake.NewSimpleClientset(append([]runtime.Object{f.node, f.lease, f.birth, f.state, f.exit}, extras...)...)
}

func TestDSGAResumeRetirementUsesSettledOriginalRunnerAnchor(t *testing.T) {
	for _, stoppedPod := range []bool{false, true} {
		for _, sequence := range []dsgapi.Uint64{0, 96} {
			f := newRetiredResumeFixture(t, stoppedPod)
			client := f.client(t)
			got, err := readDSGAFailedResumeIntent(t.Context(), client, f.vm, f.binding, "original-config", true, sequence)
			if err != nil {
				t.Fatal(err)
			}
			want := dsgaFailedResumeIntent{VMUID: string(f.vm.UID), ConfigUID: "original-config",
				RunnerUID: types.UID(f.anchor.Placement.PodUID), RunnerName: f.vm.Status.PodName,
				Host: dsgaSuspendedHost{Binding: f.anchor.Binding, Origin: f.anchor.Origin, Sequence: max(sequence, f.anchor.BeforeSequence)}}
			if got != want {
				t.Fatalf("original intent changed: %+v", got)
			}
			if err := verifyDSGASuspensionHostSettlement(got.Host, f.node, got.VMUID, string(got.RunnerUID)); err != nil {
				t.Fatalf("valid earlier settlement would stall post-deletion: %v", err)
			}
			for _, action := range client.Actions() {
				if action.GetVerb() != "get" {
					t.Fatalf("intent verification modified %s", action.GetResource().Resource)
				}
			}
		}
	}
}

func TestDSGAResumeRetirementRejectsUnverifiedSettledRunnerAnchor(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, f *retiredResumeFixture){
		"other VM":            func(_ *testing.T, f *retiredResumeFixture) { f.vm.UID = "replacement-vm" },
		"live VM":             func(_ *testing.T, f *retiredResumeFixture) { f.vm.Status.Phase = vmv1.VmRunning },
		"restarted VM":        func(_ *testing.T, f *retiredResumeFixture) { f.vm.Status.RestartCount = 1 },
		"other Runner name":   func(_ *testing.T, f *retiredResumeFixture) { f.anchor.Placement.PodName = "replacement-runner" },
		"other Node":          func(_ *testing.T, f *retiredResumeFixture) { f.node.UID = "replacement-node" },
		"other Lease":         func(_ *testing.T, f *retiredResumeFixture) { f.lease.UID = "replacement-lease" },
		"unchanged ledger":    func(_ *testing.T, f *retiredResumeFixture) { f.model.Sequence = f.anchor.BeforeSequence },
		"other ledger origin": func(_ *testing.T, f *retiredResumeFixture) { f.model.Origin = strings.Repeat("8", 32) },
		"held original runner": func(_ *testing.T, f *retiredResumeFixture) {
			*f.model.Placements = []hostguard.Placement{f.anchor.Placement}
		},
		"other birth UID":   func(_ *testing.T, f *retiredResumeFixture) { f.birth.UID = "replacement-birth" },
		"other state UID":   func(_ *testing.T, f *retiredResumeFixture) { f.state.UID = "replacement-state" },
		"other exit UID":    func(_ *testing.T, f *retiredResumeFixture) { f.exit.UID = "replacement-exit" },
		"other exit digest": func(_ *testing.T, f *retiredResumeFixture) { f.anchor.RunnerExitSHA = strings.Repeat("7", 64) },
		"held another runner for original VM": func(_ *testing.T, f *retiredResumeFixture) {
			placement := f.anchor.Placement
			placement.PodUID, placement.PodName = "other-runner-uid", "other-runner"
			*f.model.Placements = []hostguard.Placement{placement}
		},
		"other boot even with matching exit digest": func(t *testing.T, f *retiredResumeFixture) {
			var exited vmguard.ProcessExit
			if err := json.Unmarshal([]byte(f.exit.Data[vmguard.ClaimKey]), &exited); err != nil {
				t.Fatal(err)
			}
			exited.Identity.RunnerBootID = strings.Repeat("e", 32)
			f.exit.Data[vmguard.ClaimKey] = retiredResumeFixtureJSON(t, exited)
			f.anchor.RunnerExitSHA = vmguard.SourceDigest([]byte(f.exit.Data[vmguard.ClaimKey]))
		},
		"published original state": func(t *testing.T, f *retiredResumeFixture) {
			var state vmguard.Publication
			if err := json.Unmarshal([]byte(f.state.Data[vmguard.ClaimKey]), &state); err != nil {
				t.Fatal(err)
			}
			state.BindingClaim = f.anchor.RunnerBirth
			f.state.Data[vmguard.ClaimKey] = retiredResumeFixtureJSON(t, state)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetiredResumeFixture(t, false)
			mutate(t, &f)
			if _, err := readDSGAFailedResumeIntent(t.Context(), f.client(t), f.vm, f.binding, "original-config", true, 0); err == nil {
				t.Fatal("accepted changed original evidence")
			}
		})
	}
}

func TestDSGAResumeRetirementFallbackRequiresDefinitivePodAbsenceAndBeforeRunning(t *testing.T) {
	f := newRetiredResumeFixture(t, false)
	client := f.client(t)
	if _, err := readDSGAFailedResumeIntent(t.Context(), client, f.vm, f.binding, "original-config", false, 0); !apierrors.IsNotFound(err) {
		t.Fatalf("ordinary missing Runner changed original behavior: %v", err)
	}
	delete(f.vm.Annotations, hostguard.VMRetirementAnnotation)
	if _, err := readDSGAFailedResumeIntent(t.Context(), client, f.vm, f.binding, "original-config", true, 0); !errors.Is(err, errDSGACreationIdentity) {
		t.Fatalf("Pod absence was accepted without its original closure anchor: %v", err)
	}
	client = f.client(t)
	client.PrependReactor("get", "pods", func(k8stest.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, f.vm.Status.PodName, errors.New("not readable"))
	})
	if _, err := readDSGAFailedResumeIntent(t.Context(), client, f.vm, f.binding, "original-config", true, 0); !apierrors.IsForbidden(err) {
		t.Fatalf("a denied Pod read was treated as proof of absence: %v", err)
	}
	replacement := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: f.binding.Namespace, Name: f.vm.Status.PodName, UID: "replacement-pod"}}
	if _, err := readDSGAFailedResumeIntent(t.Context(), f.client(t, replacement), f.vm, f.binding, "original-config", true, 0); !errors.Is(err, errDSGACreationIdentity) {
		t.Fatalf("a replacement Runner was accepted: %v", err)
	}
	client = f.client(t)
	reads := 0
	client.PrependReactor("get", "pods", func(k8stest.Action) (bool, runtime.Object, error) {
		reads++
		if reads == 2 {
			return true, replacement, nil
		}
		return false, nil, nil
	})
	if _, err := readDSGAFailedResumeIntent(t.Context(), client, f.vm, f.binding, "original-config", true, 0); !errors.Is(err, errDSGACreationIdentity) {
		t.Fatalf("a Runner created while the original sources were checked was accepted: %v", err)
	}
}
