package control

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/api/runnercpu"
	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// 仍使用原 runtime_selection 唯一不可变事实。没有 CPU 字段的旧事实不产生新权利。
type dsgaRuntimeReceipt struct {
	dsgaSupplyObject
	CPU *dsgaCPULink `json:"cpu_link,omitempty"`
}

type dsgaCPULink struct {
	UnlinkedVersion string                       `json:"unlinked_resource_version"`
	ProofUID        string                       `json:"proof_uid"`
	Approval        runtimeselection.CPUApproval `json:"approval"`
}

func (b *dsgaCreationBinding) cpuVersion(ctx context.Context) (int64, error) {
	tx, err := b.lockOperation(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var v int64
	p := b.intent
	err = tx.QueryRow(ctx, `SELECT version FROM endpoints WHERE id=$1 AND project_id=$2 AND branch_id=$3
 AND deleted_at IS NULL AND min_cpu_milli=$4 AND max_cpu_milli=$5 AND workload_kind='neonvm' AND workload_name=$6`,
		p.EndpointID, p.ProjectID, p.BranchID, p.MinCPU, p.MaxCPU, kubeName(p.EndpointID)).Scan(&v)
	if err != nil {
		return 0, err
	}
	if v < 1 {
		return 0, errDSGACreationIdentity
	}
	return v, b.checkLease(ctx, tx)
}

func originalCPUExecution(f *runnercpu.Observation, q budget.PlatformQualification, s runtimeselection.Selection) bool {
	return f != nil && !f.Pending && f.Validate() == nil && runnercpu.ValidateObservationNonce(f.ObservationNonce) == nil &&
		f.ObservedBootTimeNS > 0 && f.Generation > 0 && f.Identity.VMUID == s.Instance.VMUID &&
		f.Identity.ComputeInstanceID == s.Instance.ComputeInstanceID && f.Identity.Incarnation == s.Incarnation &&
		q.Identity.VMUID == f.Identity.VMUID && q.Identity.ComputeInstanceID == f.Identity.ComputeInstanceID &&
		q.Incarnation == s.Incarnation && q.RunnerPodUID == f.Identity.RunnerPodUID && q.NodeUID == f.Identity.NodeUID
}

// 资格 Job 可能已经等待过调度。发布前重读原 VM、当前 Runner 与节点承诺。
// 选择仅提供将要发布的代次，CPU 权限来自数据库原操作和冻结计划。
func (b *dsgaCreationBinding) prepareCPU(ctx context.Context, plan dsgaCreationPlan, q budget.PlatformQualification, s *runtimeselection.Selection) (*runtimeselection.CPUApproval, error) {
	if plan.AutomaticCPU == nil {
		return nil, nil
	}
	current, vm, err := b.originalCompute(ctx)
	if err != nil {
		return nil, err
	}
	if current.digest != b.digest || current.vmUID != s.Instance.VMUID || current.configUID != b.configUID ||
		vm.Status.RestartCount != 0 || vm.Status.PodName != q.RunnerPodName || vm.Status.Node != q.NodeName ||
		vm.Labels["neon-control/project-id"] != current.intent.ProjectID || vm.Labels["neon-control/endpoint-id"] != current.intent.EndpointID ||
		s.Generation != 1 || s.ProtocolVersion != 1 || s.CPU != nil || !plan.cpuBirthPolicy(s) || s.SuspensionOperation != "" {
		return nil, errDSGACreationIdentity
	}
	fact, err := readDSGACPUEntitlement(ctx, b.server.kube, vm)
	if err != nil {
		return nil, err
	}
	if !originalCPUExecution(fact, q, *s) {
		return nil, errDSGACreationIdentity
	}
	version, err := current.cpuVersion(ctx)
	if err != nil {
		return nil, err
	}
	return acceptedCPUApproval(plan, current.intent.createPayload, current.operationID, version, fact, s, time.Now())
}

// An ordinary selection must retain its memory policy. A compact selection
// must keep its single memory allocation and cannot inherit another policy.
func (plan dsgaCreationPlan) cpuBirthPolicy(s *runtimeselection.Selection) bool {
	if s == nil || s.CacheAutomatic != nil || s.CacheAllocationQualification != nil {
		return false
	}
	if plan.VM.CompactBoot != nil {
		return s.Automatic == nil && plan.VM.compactCPUOnly()
	}
	return s.Automatic != nil
}

func acceptedCPUApproval(plan dsgaCreationPlan, p createPayload, op string, v int64, f *runnercpu.Observation, s *runtimeselection.Selection, now time.Time) (*runtimeselection.CPUApproval, error) {
	c, err := plan.cpuIntent(p, op, v)
	if err != nil || s == nil || s.Validate() != nil || s.CPU != nil || s.ProtocolVersion != 1 || s.Generation != 1 ||
		s.Instance.ComputeInstanceID != plan.ComputeInstanceID || s.Incarnation != plan.Incarnation ||
		s.Name != kubeName(p.EndpointID) || s.Namespace != plan.Namespace || !plan.cpuBirthPolicy(s) || s.SuspensionOperation != "" ||
		now.Unix() < int64(c.IssuedAtUnix) || now.Unix() >= int64(c.ExpiresAtUnix) ||
		f == nil || f.Pending || f.ObservedBootTimeNS == 0 || f.Generation <= 0 || f.Validate() != nil || runnercpu.ValidateObservationNonce(f.ObservationNonce) != nil ||
		f.Identity.VMUID != s.Instance.VMUID || f.Identity.Incarnation != s.Incarnation || f.Identity.ComputeInstanceID != plan.ComputeInstanceID ||
		!slices.Contains(c.QualifiedMillicores, f.TargetMillicores) || f.MaximumMillicores != c.MaximumMillicores ||
		(plan.VM.CompactBoot != nil && f.TargetMillicores != c.MinimumMillicores) ||
		int64(f.CommittedMillicores) != plan.VM.RunnerPodResources.CPURequestMilli {
		return nil, errDSGACreationIdentity
	}
	desired := c
	desired.QualifiedMillicores = slices.Clone(c.QualifiedMillicores)
	s.ProtocolVersion, s.CPU = runtimeselection.CPUIntentVersion, &desired
	return &runtimeselection.CPUApproval{Version: 1, Instance: s.Instance, Accepted: c, Runner: f.Identity, LedgerOrigin: f.NodeCommitment.LedgerOrigin}, nil
}

// 证明和选择同属受保护的平台命名空间。证明只从属于原选择，
// 选择删除时由 Kubernetes 按原 UID 级联回收，不跨域指向租户的 VM。
func cpuApprovalObject(cm *core.ConfigMap, s runtimeselection.Selection, a runtimeselection.CPUApproval, now time.Time) (*core.ConfigMap, error) {
	if cm == nil || cm.Namespace == "" || cm.Namespace == s.Namespace || cm.Name != runtimeselection.Name(s.Instance.VMUID) ||
		cm.DeletionTimestamp != nil || cm.ResourceVersion == "" || a.Check(now, string(cm.UID), s) != nil {
		return nil, errDSGACreationIdentity
	}
	immutable := true
	body, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	ref := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: cm.Name, UID: cm.UID}
	return &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: runtimeselection.CPUApprovalName(string(cm.UID), s.Generation),
		Namespace: cm.Namespace, OwnerReferences: []metav1.OwnerReference{ref}}, Immutable: &immutable,
		Data: map[string]string{runtimeselection.CPUApprovalKey: string(body)}}, nil
}

func checkCPUObject(want, got *core.ConfigMap, uid string) error {
	if want == nil || len(want.OwnerReferences) != 1 || got == nil || got.UID == "" || got.UID == want.OwnerReferences[0].UID ||
		uid != "" && string(got.UID) != uid || got.ResourceVersion == "" || got.DeletionTimestamp != nil ||
		got.Immutable == nil || !*got.Immutable || got.Name != want.Name || got.Namespace != want.Namespace ||
		!reflect.DeepEqual(want.OwnerReferences, got.OwnerReferences) || len(got.BinaryData) != 0 || !reflect.DeepEqual(want.Data, got.Data) {
		return errDSGACreationIdentity
	}
	return nil
}

func ensureCPUObject(ctx context.Context, clients kubernetes.Interface, want *core.ConfigMap, uid string) (string, error) {
	cms := clients.CoreV1().ConfigMaps(want.Namespace)
	got, err := cms.Get(ctx, want.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && uid == "" {
		got = &core.ConfigMap{}
		err = clients.CoreV1().RESTClient().Post().Namespace(want.Namespace).Resource("configmaps").Body(want).MaxRetries(0).Do(ctx).Into(got)
	}
	if err != nil {
		return "", err
	}
	if err = checkCPUObject(want, got, uid); err != nil {
		return "", err
	}
	return string(got.UID), nil
}

func validateInitialLink(cm *core.ConfigMap, link *dsgaCPULink, a runtimeselection.CPUApproval) error {
	if cm == nil || link == nil || link.ProofUID == "" || link.UnlinkedVersion == "" || !reflect.DeepEqual(link.Approval, a) {
		return errDSGACreationIdentity
	}
	uid, linked := cm.Annotations[runtimeselection.CPUApprovalUID]
	// CAS 失答只读原证明。撤销后对象版本已变，不能将旧授权重新挂回。
	if linked && (uid != link.ProofUID || cm.ResourceVersion == link.UnlinkedVersion) || !linked && cm.ResourceVersion != link.UnlinkedVersion {
		return errDSGACreationIdentity
	}
	return nil
}

func (b *dsgaCreationBinding) linkCPU(ctx context.Context, clients kubernetes.Interface, cm *core.ConfigMap, s runtimeselection.Selection,
	a runtimeselection.CPUApproval, existing *dsgaRuntimeReceipt) error {
	a.SelectionUID, a.SelectionGeneration, a.SelectionSHA256 = string(cm.UID), s.Generation, s.Digest()
	want, err := cpuApprovalObject(cm, s, a, time.Now())
	if err != nil {
		return err
	}
	link := &dsgaCPULink{UnlinkedVersion: cm.ResourceVersion, Approval: a}
	if existing != nil {
		link = existing.CPU
		if existing.Name != cm.Name || existing.UID != a.SelectionUID || existing.SHA256 != s.Digest() || validateInitialLink(cm, link, a) != nil {
			return errDSGACreationIdentity
		}
	} else if _, known := cm.Annotations[runtimeselection.CPUApprovalUID]; known {
		return errDSGACreationIdentity
	}
	version, err := b.cpuVersion(ctx)
	if err != nil {
		return err
	}
	if version != int64(a.Accepted.EndpointVersion) {
		return errDSGACreationIdentity
	}
	uid, err := ensureCPUObject(ctx, clients, want, link.ProofUID)
	if err != nil {
		return err
	}
	link.ProofUID = uid
	ref := dsgaRuntimeReceipt{dsgaSupplyObject: dsgaSupplyObject{cm.Name, string(cm.UID), s.Digest()}, CPU: link}
	if _, err = b.supplyFact(ctx, "runtime_selection", ref); err != nil {
		return err
	}
	if cm.Annotations[runtimeselection.CPUApprovalUID] == uid {
		return nil
	}
	if a.Check(time.Now(), string(cm.UID), s) != nil {
		return errDSGACreationIdentity
	}
	return setCPUSelection(ctx, clients, cm, s, uid)
}

func setCPUSelection(ctx context.Context, clients kubernetes.Interface, cm *core.ConfigMap, s runtimeselection.Selection, uid string) error {
	if cm == nil || cm.Data == nil || cm.UID == "" || cm.ResourceVersion == "" || cm.DeletionTimestamp != nil || uid == "" || s.Validate() != nil ||
		s.SuspensionOperation != "" || s.CPU == nil || s.CPU.Mode != runtimeselection.CPUAutomatic {
		return errDSGACreationIdentity
	}
	next := cm.DeepCopy()
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	next.Data[runtimeselection.DataKey] = string(raw)
	if next.Annotations == nil {
		next.Annotations = map[string]string{}
	}
	next.Annotations[runtimeselection.CPUApprovalUID] = uid
	updated := &core.ConfigMap{}
	err = clients.CoreV1().RESTClient().Put().Namespace(cm.Namespace).Resource("configmaps").Name(cm.Name).Body(next).MaxRetries(0).Do(ctx).Into(updated)
	if err != nil {
		return err
	}
	if updated.UID != cm.UID || updated.Name != cm.Name || updated.Namespace != cm.Namespace || updated.ResourceVersion == "" ||
		updated.ResourceVersion == cm.ResourceVersion || updated.DeletionTimestamp != nil || updated.Annotations[runtimeselection.CPUApprovalUID] != uid ||
		len(updated.OwnerReferences) != 0 || len(updated.BinaryData) != 0 || updated.Labels[runtimeselection.LabelKey] != runtimeselection.LabelValue ||
		!reflect.DeepEqual(updated.Data, next.Data) {
		return errDSGACreationIdentity
	}
	return nil
}

// 内存变更只移动选择代次。授权来自原订单与独立保存的出生凭证，
// 新的选择不能自行改变 CPU 范围、Runner 身份或有效期。
func cpuNextLink(e *dsgaEndpointRuntime, ref dsgaRuntimeReceipt, cm *core.ConfigMap, current runtimeselection.Selection, in dsgaPolicyIntent, f *runnercpu.Observation, now time.Time) (runtimeselection.CPUApproval, error) {
	var none runtimeselection.CPUApproval
	if e == nil || ref.CPU == nil || cm == nil || ref.CPU.ProofUID == "" || ref.CPU.UnlinkedVersion == "" ||
		ref.UID != string(cm.UID) || in.SelectionUID != ref.UID || ref.Name != cm.Name || cm.Annotations[runtimeselection.CPUApprovalUID] == "" ||
		current.SuspensionOperation != "" || in.Next.SuspensionOperation != "" || current.Automatic == nil || in.Next.Automatic == nil ||
		current.Qualification != in.Next.Qualification || current.Instance != in.Next.Instance || current.Instance.VMUID != e.VMUID ||
		current.Namespace != in.Next.Namespace || current.Name != in.Next.Name || current.Incarnation != in.Next.Incarnation ||
		current.Namespace != e.Plan.Namespace || current.Name != e.binding().Name || current.Incarnation != e.Plan.Incarnation ||
		current.Instance.ComputeInstanceID != e.Plan.ComputeInstanceID || current.Generation == 0 ||
		f == nil || f.Pending || f.Validate() != nil || runnercpu.ValidateObservationNonce(f.ObservationNonce) != nil ||
		f.ObservedBootTimeNS == 0 || f.Generation <= 0 {
		return none, errDSGACreationIdentity
	}
	birth := ref.CPU.Approval
	c, err := e.Plan.cpuIntent(e.Payload, e.Operation, int64(birth.Accepted.EndpointVersion))
	if err != nil || !reflect.DeepEqual(c, birth.Accepted) || birth.SelectionSHA256 != ref.SHA256 ||
		birth.SelectionGeneration != 1 || birth.SelectionUID != ref.UID || birth.Instance != current.Instance ||
		birth.Runner != f.Identity || birth.LedgerOrigin != f.NodeCommitment.LedgerOrigin ||
		int64(f.CommittedMillicores) != e.Plan.VM.RunnerPodResources.CPURequestMilli ||
		f.MaximumMillicores != c.MaximumMillicores || !slices.Contains(c.QualifiedMillicores, f.TargetMillicores) ||
		current.Generation == 1 && (ref.SHA256 != current.Digest() || ref.CPU.ProofUID != cm.Annotations[runtimeselection.CPUApprovalUID]) {
		return none, errDSGACreationIdentity
	}
	if current.Digest() != in.Next.Digest() && (current.Digest() != in.PreviousSHA256 || current.Generation+1 != in.Next.Generation) {
		return none, errDSGACreationIdentity
	}
	for _, s := range []runtimeselection.Selection{current, in.Next} {
		birth.SelectionGeneration, birth.SelectionSHA256 = s.Generation, s.Digest()
		if birth.Check(now, ref.UID, s) != nil {
			return none, errDSGACreationIdentity
		}
	}
	return birth, nil
}

func (s *server) writeCPUBoundPolicy(ctx context.Context, id, worker string, clients kubernetes.Interface, e *dsgaEndpointRuntime,
	vm *vmv1.VirtualMachine, cm *core.ConfigMap, current runtimeselection.Selection, in dsgaPolicyIntent) error {
	if e.Plan.AutomaticCPU == nil && current.CPU == nil && in.Next.CPU == nil {
		return writeDSGASelection(ctx, clients, cm, current, in)
	}
	var raw []byte
	if err := s.db.QueryRow(ctx, "SELECT value FROM dsga_creation_supply_facts WHERE operation_id=$1 AND kind='runtime_selection'", e.Operation).Scan(&raw); err != nil {
		return err
	}
	var ref dsgaRuntimeReceipt
	if decodeDSGAObject(raw, &ref) != nil {
		return errDSGACreationIdentity
	}
	f, err := readDSGACPUEntitlement(ctx, s.kube, vm)
	if err != nil {
		return err
	}
	next, err := cpuNextLink(e, ref, cm, current, in, f, time.Now())
	if err != nil {
		return err
	}
	actual := next
	actual.SelectionGeneration, actual.SelectionSHA256 = current.Generation, current.Digest()
	previous, err := cpuApprovalObject(cm, current, actual, time.Now())
	if err != nil {
		return err
	}
	if _, err = ensureCPUObject(ctx, clients, previous, cm.Annotations[runtimeselection.CPUApprovalUID]); err != nil {
		return err
	}
	if current.Digest() == in.Next.Digest() {
		return nil
	}
	want, err := cpuApprovalObject(cm, in.Next, next, time.Now())
	if err != nil {
		return err
	}
	lease := func() error {
		tx, err := s.db.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		return assertCreateLeaseTx(ctx, tx, id, worker)
	}
	if err = lease(); err != nil {
		return err
	}
	uid, err := ensureCPUObject(ctx, clients, want, "")
	if err != nil {
		return err
	}
	if err = lease(); err != nil {
		return err
	}
	if next.Check(time.Now(), string(cm.UID), in.Next) != nil {
		return errDSGACreationIdentity
	}
	return setCPUSelection(ctx, clients, cm, in.Next, uid)
}
