package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	"github.com/neondatabase/autoscaling/pkg/dsga/budgetclaims"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The immutable flavor supplies workload vectors. The issuer still derives
// every limit and peak from the original VM, Base and physical Guest source.
type dsgaCacheAllocationProfile struct {
	Strategy        *dsgaCacheStrategy                           `json:"strategy,omitempty"`
	ProtocolVersion uint32                                       `json:"protocol_version"`
	Targets         []qualificationissuer.NormalAllocationIntent `json:"targets"`
	Transitions     []qualificationissuer.NormalAllocationEdge   `json:"transitions"`
}

func (p dsgaCacheAllocationProfile) validate(memory dsgapi.Uint64) error {
	if p.ProtocolVersion != 1 || len(p.Targets) < 2 || len(p.Targets) > 32 || len(p.Transitions) == 0 || len(p.Transitions) > 128 ||
		p.Targets[0].LFCLimitBytes != 0 {
		return errDSGACreationPlan
	}
	type vector struct {
		buffers uint32
		lfc     dsgapi.Uint64
	}
	targets := make(map[string]vector, len(p.Targets))
	vectors := make(map[vector]bool, len(p.Targets))
	for _, target := range p.Targets {
		value := vector{target.Buffers, target.LFCLimitBytes}
		if dsgapi.ValidateID(target.ID, "cache target") != nil || target.VMMemoryBytes != memory ||
			target.Buffers < 16 || target.LFCLimitBytes%(1<<20) != 0 || target.LFCLimitBytes>>20 > 1<<31-1 || targets[target.ID] != (vector{}) || vectors[value] {
			return errDSGACreationPlan
		}
		targets[target.ID], vectors[value] = value, true
	}
	edges := make(map[qualificationissuer.NormalAllocationEdge]bool, len(p.Transitions))
	for _, edge := range p.Transitions {
		from, fromOK := targets[edge.From]
		to, toOK := targets[edge.To]
		if !fromOK || !toOK || from.buffers == to.buffers || edges[edge] {
			return errDSGACreationPlan
		}
		edges[edge] = true
	}
	for edge := range edges {
		if !edges[qualificationissuer.NormalAllocationEdge{From: edge.To, To: edge.From}] {
			return errDSGACreationPlan
		}
	}
	reachable := map[string]bool{p.Targets[0].ID: true}
	queue := []string{p.Targets[0].ID}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, edge := range p.Transitions {
			if edge.From == current && !reachable[edge.To] {
				reachable[edge.To] = true
				queue = append(queue, edge.To)
			}
		}
	}
	if p.Strategy != nil && (p.Strategy.RequestDeadlineSeconds < 60 || p.Strategy.RequestDeadlineSeconds > 3600 ||
		p.strategyPolicy().Validate() != nil) {
		return errDSGACreationPlan
	}
	if len(reachable) != len(targets) {
		return errDSGACreationPlan
	}
	return nil
}

// PostgreSQL preallocates LFC metadata to this boot ceiling. Runtime activation
// remains zero until an authenticated allocation completes the original Plan2.
func (p *dsgaCacheAllocationProfile) lfcMaximumMiB() uint64 {
	if p == nil {
		return 0
	}
	var maximum uint64
	for _, target := range p.Targets {
		maximum = max(maximum, uint64(target.LFCLimitBytes)>>20)
	}
	return maximum
}

func (p dsgaCacheAllocationProfile) validateBoot(b dsgaBootstrapBudget) error {
	first := p.Targets[0]
	if uint64(first.Buffers)*8192 != b.BootstrapBufferBytes {
		return errDSGACreationPlan
	}
	for _, target := range p.Targets {
		if target.Buffers < first.Buffers || uint64(target.Buffers)*8192 > b.MaximumBufferBytes {
			return errDSGACreationPlan
		}
	}
	return nil
}

func (v dsgaVMProfile) cacheAllocationProfile() *dsgaCacheAllocationProfile {
	if supply := v.supply(); supply != nil {
		return supply.CacheAllocation
	}
	return nil
}

func (v dsgaVMProfile) fixedMemoryProfile() bool {
	return v.CompactBoot != nil || v.cacheAllocationProfile() != nil
}

func (v dsgaVMProfile) cacheAllocationZeroPools() bool {
	return v.ResourceLimits != nil && !slices.ContainsFunc(v.ResourceLimits.HugePools, func(pool resourceguard.HugePool) bool {
		return pool.Pages != 0
	})
}

func dsgaCacheQualificationJob(vm *vmv1.VirtualMachine, plan dsgaCreationPlan, nodeUID string,
	instance dsgapi.Instance, base budget.QualificationSource,
) (*core.ConfigMap, *batch.Job, error) {
	s := plan.VM.supply()
	if s == nil || s.validate() != nil || s.CacheAllocation == nil || s.CacheAllocation.validateBoot(plan.Budget) != nil ||
		vm == nil || vm.UID == "" || vm.Status.Node == "" || instance.Validate() != nil || instance.VMUID != string(vm.UID) ||
		instance.ComputeInstanceID != plan.ComputeInstanceID || base.Validate() != nil {
		return nil, nil, errDSGACreationIdentity
	}
	name := "dsga-aqjob-" + managedSQLDigest([]byte(string(vm.UID) + "/" + fmt.Sprint(instance.PGBootID)))[:40]
	cfg := newDSGACollectorConfig(vm, plan, nodeUID, 2)
	cfg.Targets = []qualificationissuer.QualifiedIntent{{VMMemoryBytes: s.Targets[0].VMMemoryBytes}}
	cfg.CacheAllocationBase = &base
	cfg.CacheTargets = slices.Clone(s.CacheAllocation.Targets)
	cfg.CacheTransitions = slices.Clone(s.CacheAllocation.Transitions)
	return dsgaQualificationWorkload(vm, plan, name, cfg)
}

func (b *dsgaCreationBinding) issueDSGACacheQualification(ctx context.Context, clients kubernetes.Interface,
	reader *budgetclaims.Reader, vm *vmv1.VirtualMachine, plan dsgaCreationPlan, nodeUID string, selected runtimeselection.Selection,
) (runtimeselection.Selection, error) {
	config, job, err := dsgaCacheQualificationJob(vm, plan, nodeUID, selected.Instance, selected.Qualification)
	if err != nil {
		return selected, err
	}
	const resultKind = "cache_qualification_result"
	prior, err := b.supplyFact(ctx, resultKind, nil)
	if err != nil {
		return selected, err
	}
	var result qualificationissuer.Result
	if prior != nil {
		if dsgapi.UnmarshalObject(prior, &result) != nil {
			return selected, errDSGACreationIdentity
		}
	} else {
		if err := b.ensureDSGACollectorConfig(ctx, clients, config, "cache_collector_config"); err != nil {
			return selected, err
		}
		actual, err := b.ensureDSGACacheQualificationJob(ctx, clients, job)
		if err != nil {
			return selected, err
		}
		result, err = waitDSGAQualification(ctx, clients, actual, job)
		if err != nil {
			var failure *qualificationFailureError
			if errors.As(err, &failure) {
				return selected, errors.Join(err, b.keepQualificationFailure(ctx, failure.fact))
			}
			return selected, err
		}
	}
	if err := authenticateDSGACacheResult(ctx, reader, selected.Qualification, result); err != nil {
		return selected, err
	}
	if _, err := b.supplyFact(ctx, resultKind, result); err != nil {
		return selected, err
	}
	_, fresh, err := b.originalReadyCompute(ctx)
	if err != nil {
		return selected, err
	}
	if err := sameDSGACacheBirth(fresh, selected, vm.Status.Node, vm.Status.PodName); err != nil {
		return selected, err
	}
	selected, err = runtimeselection.WithCacheAllocationQualification(selected, result.Source)
	if err != nil {
		return selected, err
	}
	return plan.VM.cacheAllocationProfile().authorizeCacheStrategy(selected, b.intent.createPayload)
}

func authenticateDSGACacheResult(ctx context.Context, reader *budgetclaims.Reader, base budget.QualificationSource, result qualificationissuer.Result) error {
	if result.BaseSource == nil || *result.BaseSource != base || result.Source.Validate() != nil || result.Source.Claim == base.Claim {
		return errDSGACreationIdentity
	}
	return reader.AuthenticateAllocationSource(ctx, result.Source, base)
}

func sameDSGACacheBirth(vm *vmv1.VirtualMachine, selected runtimeselection.Selection, node, pod string) error {
	if vm == nil || vm.Status.Node != node || vm.Status.PodName != pod {
		return errDSGACreationIdentity
	}
	snapshot, err := journal.Inspect(vm, journal.Binding{Namespace: selected.Namespace, Name: selected.Name,
		VMUID: vm.UID, Incarnation: selected.Incarnation})
	if err != nil {
		return err
	}
	model := snapshot.State()
	if !snapshot.Dispatchable() || model.PGInstance == nil || *model.PGInstance != selected.Instance ||
		model.Active != nil || model.ServiceClosure != nil {
		return errDSGACreationIdentity
	}
	return nil
}

func (b *dsgaCreationBinding) ensureDSGACacheQualificationJob(ctx context.Context, clients kubernetes.Interface, wanted *batch.Job) (*batch.Job, error) {
	const kind = "cache_qualification_job"
	prior, err := b.supplyFact(ctx, kind, nil)
	if err != nil {
		return nil, err
	}
	var stored dsgaSupplyObject
	if prior != nil && dsgapi.UnmarshalObject(prior, &stored) != nil {
		return nil, errDSGACreationIdentity
	}
	actual, err := clients.BatchV1().Jobs(wanted.Namespace).Get(ctx, wanted.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && prior == nil {
		actual = &batch.Job{}
		err = clients.BatchV1().RESTClient().Post().Namespace(wanted.Namespace).Resource("jobs").
			Body(wanted).MaxRetries(0).Do(ctx).Into(actual)
	}
	if err != nil {
		return nil, err
	}
	if !sameDSGAQualificationJob(actual, wanted) || prior != nil && stored.UID != string(actual.UID) {
		return nil, errDSGACreationIdentity
	}
	spec, err := json.Marshal(wanted.Spec.Template.Spec)
	if err != nil {
		return nil, err
	}
	_, err = b.supplyFact(ctx, kind, dsgaSupplyObject{actual.Name, string(actual.UID), managedSQLDigest(spec)})
	return actual, err
}
