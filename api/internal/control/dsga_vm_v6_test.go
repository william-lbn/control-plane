package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func dsgaVMProfileV6Fixture() dsgaVMProfile {
	profile := dsgaVMProfileV5Fixture()
	profile.ProtocolVersion, profile.RuntimeContractVersion = 6, 1
	profile.RunnerPodResources.CPULimitMilli = profile.RunnerPodResources.CPURequestMilli
	return profile
}

func TestDSGAVM6StrictCPUFreezeAndHistoricalProjection(t *testing.T) {
	p, plan := dsgaVMFixture(t)
	plan.VM = dsgaVMProfileV6Fixture()
	vm, err := renderDSGAVM(p, plan)
	if err != nil || vm.Spec.DSGABootstrap.RuntimeContractVersion != 1 ||
		vm.Spec.PodResources.Requests.Cpu().MilliValue() != 2000 || vm.Spec.PodResources.Limits.Cpu().MilliValue() != 2000 {
		t.Fatalf("v6 did not freeze strict CPU budget: %v", err)
	}
	changed := vm.DeepCopy()
	changed.Spec.DSGABootstrap.RuntimeContractVersion = 0
	if sameDSGAVM(changed, vm) {
		t.Fatal("recovery silently downgraded the frozen runtime contract")
	}
	// 64 vCPU是实际CRD上限。允许平台明确多预留，不能继承旧4倍CPU limit剪裁。
	plan.VM.RunnerPodResources.CPURequestMilli, plan.VM.RunnerPodResources.CPULimitMilli = 64000, 64000
	if _, err := renderDSGAVM(p, plan); err != nil {
		t.Fatal("explicit supported whole-Pod commitment rejected:", err)
	}
	old := dsgaVMProfileV5Fixture()
	raw, _ := json.Marshal(old)
	if bytes.Contains(raw, []byte("runtime_contract_version")) || old.validatePodResourcesForBounds(2000, 4096) != nil {
		t.Fatal("historical v5 bytes or legacy limit semantics were changed")
	}
	plan.VM = old
	legacyVM, err := renderDSGAVM(p, plan)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(legacyVM.Spec.DSGABootstrap)
	if bytes.Contains(raw, []byte("runtimeContractVersion")) {
		t.Fatal("historical bootstrap received a new field")
	}
}

func TestDSGAVM6RejectsMissingFutureAndUncoveredCPUContract(t *testing.T) {
	for name, mutate := range map[string]func(*createPayload, *dsgaCreationPlan){
		"missing_marker":         func(_ *createPayload, p *dsgaCreationPlan) { p.VM.RuntimeContractVersion = 0 },
		"future_marker":          func(_ *createPayload, p *dsgaCreationPlan) { p.VM.RuntimeContractVersion = 2 },
		"legacy_hidden_marker":   func(_ *createPayload, p *dsgaCreationPlan) { p.VM.ProtocolVersion = 5 },
		"request_limit_mismatch": func(_ *createPayload, p *dsgaCreationPlan) { p.VM.RunnerPodResources.CPULimitMilli = 4000 },
		"max_not_reserved": func(_ *createPayload, p *dsgaCreationPlan) {
			p.VM.RunnerPodResources.CPURequestMilli = 1500
			p.VM.RunnerPodResources.CPULimitMilli = 1500
		},
		"above_real_vcpu_max": func(p *createPayload, v *dsgaCreationPlan) {
			p.MaxCPU = 65000
			v.VM.RunnerPodResources.CPURequestMilli = 65000
			v.VM.RunnerPodResources.CPULimitMilli = 65000
		},
		"missing_budget": func(_ *createPayload, p *dsgaCreationPlan) { p.VM.RunnerPodResources = nil },
	} {
		t.Run(name, func(t *testing.T) {
			p, plan := dsgaVMFixture(t)
			plan.VM = dsgaVMProfileV6Fixture()
			mutate(&p, &plan)
			if vm, err := renderDSGAVM(p, plan); err == nil || vm != nil {
				t.Fatal("unsupported frozen contract rendered a VM")
			}
		})
	}
}

func TestDSGACPUEntitlementUsesUniqueCurrentOriginalGeneration(t *testing.T) {
	original := &vmv1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Generation: 7},
		Spec:   vmv1.VirtualMachineSpec{DSGABootstrap: &vmv1.DSGABootstrap{RuntimeContractVersion: 1}},
		Status: vmv1.VirtualMachineStatus{Phase: vmv1.VmRunning, Conditions: []metav1.Condition{{Type: "DSGACPUEntitlementReady", Status: metav1.ConditionTrue, ObservedGeneration: 7}}}}
	if !dsgaCPUEntitlementQualified(original) {
		t.Fatal("current exact condition rejected")
	}
	for name, mutate := range map[string]func(*vmv1.VirtualMachine){
		"missing":           func(v *vmv1.VirtualMachine) { v.Status.Conditions = nil },
		"legacy_condition":  func(v *vmv1.VirtualMachine) { v.Status.Conditions[0].Type = "DSGACPUReady" },
		"stale_generation":  func(v *vmv1.VirtualMachine) { v.Status.Conditions[0].ObservedGeneration = 6 },
		"future_generation": func(v *vmv1.VirtualMachine) { v.Status.Conditions[0].ObservedGeneration = 8 },
		"unknown":           func(v *vmv1.VirtualMachine) { v.Status.Conditions[0].Status = metav1.ConditionUnknown },
		"false":             func(v *vmv1.VirtualMachine) { v.Status.Conditions[0].Status = metav1.ConditionFalse },
		"duplicate": func(v *vmv1.VirtualMachine) {
			v.Status.Conditions = append(v.Status.Conditions, v.Status.Conditions[0])
		},
		"zero_generation": func(v *vmv1.VirtualMachine) { v.Generation = 0; v.Status.Conditions[0].ObservedGeneration = 0 },
		"terminating":     func(v *vmv1.VirtualMachine) { now := metav1.Now(); v.DeletionTimestamp = &now },
		"not_running":     func(v *vmv1.VirtualMachine) { v.Status.Phase = vmv1.VmFailed },
		"future_contract": func(v *vmv1.VirtualMachine) { v.Spec.DSGABootstrap.RuntimeContractVersion = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			v := original.DeepCopy()
			mutate(v)
			if dsgaCPUEntitlementQualified(v) {
				t.Fatal("unconfirmed CPU became ready")
			}
		})
	}
}

// 真实隔离元数据库、TLS Kube协议和生产Driver，CPU原生事实由显式样本提供；
// 本测试不宣称已经取得实际Node/Kernel CPU资格。
func TestDSGAVM6WorkerInitializationAndRouteRejectLostCPUQualification(t *testing.T) {
	ctx, binding, f, _, _, client, state, _ := initializationBindingFixtureWithProfile(t, 0, dsgaVMProfileV6Fixture())
	binding.server.kube.cpuObserve = dsgaCPUObservationReaderFixture(func() *vmv1.VirtualMachine { f.mu.Lock(); defer f.mu.Unlock(); return f.vm.DeepCopy() })
	f.mu.Lock()
	f.vm.Generation = 7
	f.mu.Unlock()
	short, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	var wait vmWaitError
	if err := binding.waitOriginalCompute(short); !errors.As(err, &wait) || !errors.Is(err, context.DeadlineExceeded) || wait.phase != "Running" {
		t.Fatal("Running without CPU qualification bypassed startup wait:", err)
	}
	before := state.calls.Load()
	if _, err := binding.observeInitializationWithHTTP(ctx, client); !errors.Is(err, errDSGAInitializationPending) || state.calls.Load() != before {
		t.Fatal("unqualified CPU reached native initialization transport:", err)
	}
	f.mu.Lock()
	f.vm.Status.Conditions = []metav1.Condition{{Type: "DSGACPUEntitlementReady", Status: metav1.ConditionTrue, ObservedGeneration: 7}}
	f.mu.Unlock()
	if err := binding.waitOriginalCompute(ctx); err != nil {
		t.Fatal(err)
	}
	fact, err := binding.observeInitializationWithHTTP(ctx, client)
	if err != nil {
		t.Fatal("current CPU qualification blocked original initialization:", err)
	}
	f.mu.Lock()
	f.vm.Status.Conditions = nil
	f.mu.Unlock()
	puts := state.routePuts.Load()
	if err := binding.publishInitializedSQLRoute(ctx, fact); err == nil || state.routePuts.Load() != puts {
		t.Fatal("old initialization receipt published a route after CPU qualification was lost")
	}
	f.mu.Lock()
	f.vm.Status.Conditions = []metav1.Condition{{Type: "DSGACPUEntitlementReady", Status: metav1.ConditionTrue, ObservedGeneration: 7}}
	f.mu.Unlock()
	state.mu.Lock()
	state.afterRead = func() { f.mu.Lock(); f.vm.Status.Conditions = nil; f.mu.Unlock() }
	state.mu.Unlock()
	if _, err := binding.observeInitializationWithHTTP(ctx, client); !errors.Is(err, errDSGAInitializationPending) {
		t.Fatal("CPU lost during HTTP response was accepted:", err)
	}
}

func TestDSGAVM6ResumeCreatesNewFrozenContractWithoutRewritingPredecessor(t *testing.T) {
	for _, major := range []uint32{17, 18} {
		p, previous := supplyFixture(t, major)
		before, _ := json.Marshal(previous)
		policy := dsgaCreationPolicy{PostgresVersion: major, NativeBootstrapVersion: previous.NativeBootstrapVersion,
			Namespace: previous.Namespace, Image: previous.Image, MemorySlotBytes: previous.MemorySlotBytes,
			Budget: previous.Budget, Storage: previous.Storage, VM: previous.VM.clone(), RetainedCatalog: true}
		policy.VM.ProtocolVersion, policy.VM.RuntimeContractVersion = 6, 1
		policy.VM.RunnerPodResources.CPULimitMilli = policy.VM.RunnerPodResources.CPURequestMilli
		next, err := newDSGAResumePlan(p, previous, policy, time.Now())
		if err != nil {
			t.Fatal("compatible v6 controlled resume rejected:", err)
		}
		after, _ := json.Marshal(previous)
		if !bytes.Equal(before, after) || next.ComputeInstanceID != previous.ComputeInstanceID ||
			next.Credentials != previous.Credentials || next.Incarnation == previous.Incarnation || next.VM.RuntimeContractVersion != 1 {
			t.Fatal("resume rewrote old instance or changed logical identity")
		}
	}
}
