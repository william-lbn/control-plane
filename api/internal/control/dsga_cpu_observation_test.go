package control

import (
	"context"
	"errors"
	"strings"
	"testing"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/api/runnercpu"
	"github.com/neondatabase/autoscaling/pkg/dsga/cpureader"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func dsgaCPUObservationReaderFixture(current func() *vmv1.VirtualMachine) dsgaCPUObserve {
	return func(ctx context.Context, _ journal.Binding, _ string) (*runnercpu.Observation, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return dsgaCPUObservationFixture(current()), nil
	}
}

// 此样本只验证 CP 如何消费 Reader，原 Reader/Kernel 自身的真实性由 SDK 测试与 228 验收负责。
func dsgaCPUObservationFixture(vm *vmv1.VirtualMachine) *runnercpu.Observation {
	maximum, committed, err := vm.Spec.DSGARuntimeCPUBudget()
	if err != nil {
		panic(err)
	}
	return &runnercpu.Observation{ProtocolVersion: runnercpu.ProtocolVersion, Scope: runnercpu.Scope,
		ObservationNonce: strings.Repeat("a", 32), ObservedBootTimeNS: 1,
		NodeCommitment: runnercpu.NodeCommitment{ProtocolVersion: 1, Scope: runnercpu.NodeCommitmentScope,
			LedgerOrigin: strings.Repeat("6", 32), LedgerSequence: 1, NodeResourceVersion: "9", CommittedMillicores: uint64(committed)},
		Identity: runnercpu.Identity{VMUID: string(vm.UID), ComputeInstanceID: vm.Spec.DSGABootstrap.ComputeInstanceID,
			Incarnation: vm.Spec.DSGABootstrap.Incarnation, RunnerPodUID: "synthetic-runner", NodeUID: "synthetic-node", RunnerBootID: strings.Repeat("7", 32)},
		Generation: vm.Generation, MaximumMillicores: maximum, CommittedMillicores: committed,
		QEMUPID: 123, QEMUStartTicks: 456, CgroupDevice: 1, CgroupInode: 2, Weight: 100,
		QuotaUS: uint64(vm.Spec.Guest.CPUs.Use) * 100, PeriodUS: 100000,
		OnlineVCPUs: vm.Spec.Guest.CPUs.Use.RoundedUp(), MaximumVCPUs: vm.Spec.Guest.CPUs.Max.RoundedUp(), TargetMillicores: uint32(vm.Spec.Guest.CPUs.Use)}
}

func TestDSGACPUObservationRequiresFreshReaderOnEveryBoundary(t *testing.T) {
	p, plan := dsgaVMFixture(t)
	plan.VM = dsgaVMProfileV6Fixture()
	vm, err := renderDSGAVM(p, plan)
	if err != nil {
		t.Fatal(err)
	}
	vm.UID = "original-test-vm"
	vm.Generation = 7
	vm.Status.Phase = vmv1.VmRunning
	vm.Status.Conditions = []metav1.Condition{{Type: "DSGACPUEntitlementReady", Status: metav1.ConditionTrue, ObservedGeneration: 7}}
	fact := dsgaCPUObservationFixture(vm)
	if err := fact.Validate(); err != nil {
		t.Fatal(err)
	}
	calls := 0
	k := &kubeClient{cpuObserve: func(ctx context.Context, b journal.Binding, compute string) (*runnercpu.Observation, error) {
		calls++
		if b.VMUID != vm.UID || b.Incarnation != plan.Incarnation || compute != plan.ComputeInstanceID {
			t.Fatal("changed original identity")
		}
		copy := *fact
		return &copy, nil
	}}
	for range 2 {
		if err := observeDSGACPUEntitlement(context.Background(), k, vm); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatal("current unchanged Condition reused an old CPU observation", calls)
	}
	for _, change := range []func(*runnercpu.Observation){
		func(f *runnercpu.Observation) { f.Generation-- }, func(f *runnercpu.Observation) { f.ObservationNonce = "" },
		func(f *runnercpu.Observation) { f.Pending = true }, func(f *runnercpu.Observation) { f.Identity.ComputeInstanceID = "foreign-compute" },
		func(f *runnercpu.Observation) { f.QuotaUS++ },
	} {
		original := *fact
		change(fact)
		if err := observeDSGACPUEntitlement(context.Background(), k, vm); !errors.Is(err, errDSGAInitializationPending) {
			t.Fatal("unconfirmed CPU accepted", err)
		}
		*fact = original
	}
	k.cpuObserve = func(context.Context, journal.Binding, string) (*runnercpu.Observation, error) {
		return fact, cpureader.ErrPending
	}
	if err := observeDSGACPUEntitlement(context.Background(), k, vm); !errors.Is(err, errDSGAInitializationPending) {
		t.Fatal("pending target granted admission", err)
	}
	k.cpuObserve = func(context.Context, journal.Binding, string) (*runnercpu.Observation, error) { return nil, nil }
	if err := observeDSGACPUEntitlement(context.Background(), k, vm); !errors.Is(err, errDSGAInitializationPending) {
		t.Fatal("nil observation granted admission", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := observeDSGACPUEntitlement(ctx, k, vm); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
