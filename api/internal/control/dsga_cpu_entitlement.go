package control

import (
	"context"
	"errors"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/api/runnercpu"
	"github.com/neondatabase/autoscaling/pkg/dsga/cpureader"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition 只用于关闭尚未就绪的路径；LastTransitionTime 不代表本次新鲜读回。
// 凡新合同实际授权初始化、配置或 SQL 路由，均另行调用下面的 nonce Reader。
func dsgaCPUEntitlementQualified(vm *vmv1.VirtualMachine) bool {
	if vm == nil || vm.Spec.DSGABootstrap == nil {
		return false
	}
	switch vm.Spec.DSGABootstrap.RuntimeContractVersion {
	case 0:
		return true // 历史实例沿原语义恢复，不获得新 CPU 合同资格。
	case 1:
		if vm.Generation <= 0 || vm.DeletionTimestamp != nil || vm.Status.Phase != vmv1.VmRunning {
			return false
		}
	default:
		return false
	}
	count, ready := 0, false
	for _, condition := range vm.Status.Conditions {
		if condition.Type == "DSGACPUEntitlementReady" {
			count++
			ready = condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == vm.Generation
		}
	}
	return count == 1 && ready
}

// 仅包内协议测试可注入只读事实；构造生产客户端时此字段为 nil，不能由配置/HTTP 设置。
type dsgaCPUObserve func(context.Context, journal.Binding, string) (*runnercpu.Observation, error)

func observeDSGACPUEntitlement(ctx context.Context, k *kubeClient, vm *vmv1.VirtualMachine) error {
	_, err := readDSGACPUEntitlement(ctx, k, vm)
	return err
}

// 签发与就绪检查使用同一条有 nonce 的原 Runner 读回路径。
func readDSGACPUEntitlement(ctx context.Context, k *kubeClient, vm *vmv1.VirtualMachine) (*runnercpu.Observation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !dsgaCPUEntitlementQualified(vm) {
		return nil, errDSGAInitializationPending
	}
	if vm.Spec.DSGABootstrap.RuntimeContractVersion == 0 {
		return nil, nil
	}
	if k == nil {
		return nil, errDSGAInitializationPending
	}
	observe := k.cpuObserve
	if observe == nil {
		clients, vms, err := newDSGAKubeClients(k)
		if err != nil {
			return nil, errors.Join(errDSGAInitializationPending, err)
		}
		reader, err := cpureader.New(clients.CoreV1(), vms.NeonvmV1())
		if err != nil {
			return nil, errors.Join(errDSGAInitializationPending, err)
		}
		observe = reader.Observe
	}
	boot := vm.Spec.DSGABootstrap
	binding := journal.Binding{Namespace: vm.Namespace, Name: vm.Name, VMUID: vm.UID, Incarnation: boot.Incarnation}
	// Reader 每次新随机 challenge，独立重读原 VM/Birth/Pod/Node 账，并读原 Runner
	// 的实际 cpu.max/Guest online。不能用历史 Condition、摘要或成功缓存替代。
	fact, err := observe(ctx, binding, boot.ComputeInstanceID)
	if err != nil {
		return nil, errors.Join(errDSGAInitializationPending, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	maximum, committed, budgetErr := vm.Spec.DSGARuntimeCPUBudget()
	if fact == nil || budgetErr != nil || fact.Validate() != nil || fact.Pending ||
		runnercpu.ValidateObservationNonce(fact.ObservationNonce) != nil || fact.ObservedBootTimeNS == 0 ||
		fact.Identity.VMUID != string(vm.UID) || fact.Identity.Incarnation != boot.Incarnation ||
		fact.Identity.ComputeInstanceID != boot.ComputeInstanceID || fact.Generation != vm.Generation ||
		fact.MaximumMillicores != maximum || fact.CommittedMillicores != committed ||
		fact.TargetMillicores != uint32(vm.Spec.Guest.CPUs.Use) || fact.OnlineVCPUs != vm.Spec.Guest.CPUs.Use.RoundedUp() ||
		fact.MaximumVCPUs != vm.Spec.Guest.CPUs.Max.RoundedUp() {
		return nil, errDSGAInitializationPending
	}
	actual, err := fact.Millicores()
	if err != nil || actual != uint32(vm.Spec.Guest.CPUs.Use) {
		return nil, errDSGAInitializationPending
	}
	return fact, nil
}

func (binding *dsgaCreationBinding) originalReadyCompute(ctx context.Context) (*dsgaCreationBinding, *vmv1.VirtualMachine, error) {
	current, vm, err := binding.originalCompute(ctx)
	if err != nil {
		return nil, nil, err
	}
	if vm.Status.Phase != vmv1.VmRunning {
		return nil, nil, errDSGACreationIdentity
	}
	if err := observeDSGACPUEntitlement(ctx, current.server.kube, vm); err != nil {
		return nil, nil, err
	}
	return current, vm, nil
}
