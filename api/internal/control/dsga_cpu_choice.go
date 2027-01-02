package control

import (
	"math"
	"slices"
	"time"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	control "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
)

// 发行目录只可声明每个内存目标均已验证的 CPU 档位和有效期。
// 公开目录目前发布步长，非等距或缺一档都不能以连续区间对外开放。
type dsgaCPUGrid struct {
	Step     uint32   `json:"step_millicores"`
	Targets  []uint32 `json:"qualified_millicores"`
	ValidFor uint64   `json:"valid_for_seconds"`
}

func (g *dsgaCPUGrid) covers(low, high int) bool {
	if g == nil || g.Step == 0 || g.Step%dsgaCPUStepMilli != 0 || g.ValidFor == 0 || g.ValidFor > math.MaxInt64 ||
		low <= 0 || high <= low || int64(high) > vmv1.RuntimeMaximumMillicores || len(g.Targets) < 2 ||
		g.Targets[0] != uint32(low) || g.Targets[len(g.Targets)-1] != uint32(high) {
		return false
	}
	for i, t := range g.Targets {
		if t%g.Step != 0 || t > uint32(high) || i > 0 && (t <= g.Targets[i-1] || t-g.Targets[i-1] != g.Step) {
			return false
		}
	}
	return true
}

func (g *dsgaCPUGrid) clone() *dsgaCPUGrid {
	if g == nil {
		return nil
	}
	return &dsgaCPUGrid{Step: g.Step, Targets: slices.Clone(g.Targets), ValidFor: g.ValidFor}
}

func (row dsgaProjectPolicy) cpuStep() int {
	if row.ComputeSizing != nil && row.ComputeSizing.AutomaticCPU != nil {
		return int(row.ComputeSizing.AutomaticCPU.Step)
	}
	return dsgaCPUStepMilli
}

// 受信发行、用户明确的两个不同边界与原运行合同缺一不可。
// 内存弹性、最大预留和 VM 当前值均不授权 CPU 变化。
func (row dsgaProjectPolicy) cpuAutomationReady() bool {
	if row.ComputeSizing == nil || !row.ComputeSizing.AutomaticCPU.covers(row.Bounds.MinCPU, row.Bounds.MaxCPU) {
		return false
	}
	if row.selectableCompact() {
		v, b := row.Creation.VM, row.Bounds
		return row.Creation.RetainedCatalog && v.compactCPUOnly() && row.validateCatalogGeometry() == nil &&
			b.MinMem == b.MaxMem && row.containsCompute(row.initialBounds())
	}
	if !row.ordinaryCommittedCPU() {
		return false
	}
	s := row.Creation.VM.supply()
	return s.ProtocolVersion == 1 && s.QualifiedBirthVersion == 1 && s.hasAutomaticPolicy()
}

func (row dsgaProjectPolicy) selectedCPU(b createBounds) (*dsgaCPUGrid, error) {
	if row.ComputeSizing == nil || row.ComputeSizing.AutomaticCPU == nil {
		return nil, nil
	}
	if !row.cpuAutomationReady() {
		return nil, errDSGACreationPlan
	}
	if !row.containsCPU(b.MinCPU, b.MaxCPU) {
		return nil, errDSGAProjectBounds
	}
	if b.MinCPU == b.MaxCPU {
		return nil, nil
	}
	g := row.ComputeSizing.AutomaticCPU
	first, left := slices.BinarySearch(g.Targets, uint32(b.MinCPU))
	last, right := slices.BinarySearch(g.Targets, uint32(b.MaxCPU))
	if !left || !right || first >= last {
		return nil, errDSGAProjectBounds
	}
	return &dsgaCPUGrid{Step: g.Step, Targets: slices.Clone(g.Targets[first : last+1]), ValidFor: g.ValidFor}, nil
}

// A compact CPU policy changes bandwidth only. There must be exactly one
// qualified memory target and no separate memory or cache authority.
func (v dsgaVMProfile) compactCPUOnly() bool {
	if v.CompactBoot == nil || v.GenericGuest == nil || v.GenericGuest.usesRuntime4() || v.PrivatePrewarm != nil ||
		v.RunnerPodResources == nil || v.validateCompactCatalogAdmission() != nil || v.validateCompactProfile() != nil {
		return false
	}
	s := v.supply()
	return s != nil && s.CacheAllocation == nil && s.HugePoolCeiling == nil && !s.hasAutomaticPolicy()
}

func (p dsgaCreationPlan) validCPUChoice(input createPayload, at time.Time) bool {
	g := p.AutomaticCPU
	v := p.VM
	if g == nil {
		return v.CompactBoot == nil || input.MinCPU == input.MaxCPU
	}
	if !g.covers(input.MinCPU, input.MaxCPU) || at.Unix() <= 0 || g.ValidFor > uint64(math.MaxInt64-at.Unix()) || input.EndpointID == "" {
		return false
	}
	s := v.supply()
	if v.CompactBoot != nil {
		return v.compactCPUOnly() && v.validateCompactGeometry(p.FlavorID, input.MinCPU, input.MaxCPU, input.MinMem, input.MaxMem) == nil &&
			v.validateLaunchResources(input.MinCPU, input.MaxCPU, input.MaxMem) == nil && p.qualifiedCPUAllocation(input, s)
	}
	return p.FlavorID == "standard" && v.ProtocolVersion == 6 &&
		v.RuntimeContractVersion == vmv1.RuntimeContractFixedCPU && v.PrivatePrewarm == nil && v.CompactBoot == nil &&
		v.RunnerEnvelope == nil && v.RunnerPodResources != nil && v.RunnerPodResources.CPURequestMilli == v.RunnerPodResources.CPULimitMilli &&
		v.RunnerPodResources.CPURequestMilli >= int64(input.MaxCPU) && s != nil && s.ProtocolVersion == 1 &&
		s.CacheAllocation == nil && s.HugePoolCeiling == nil && s.hasAutomaticPolicy() && v.cacheAllocationZeroPools() &&
		p.qualifiedCPUAllocation(input, s)
}

// 发行目录的 qualified_birth_version 表示要执行一次内存投影。选择完整范围时
// selectBirthTargets 会消耗该标志，窄化范围时保留。两条路径都要验证已冻结的
// 实际目标、内存策略上下限、系统预算和首启缓冲区，不能用该标志代替资源证据。
func (p dsgaCreationPlan) qualifiedCPUAllocation(input createPayload, s *dsgaSupplyProfile) bool {
	if s == nil || input.MinMem <= 0 || input.MaxMem < input.MinMem || input.MaxMem > math.MaxInt32 || p.MemorySlotBytes == 0 ||
		p.validateSupply(input) != nil || p.checkBirthTarget() != nil {
		return false
	}
	if s.QualifiedBirthVersion == 1 {
		return true
	}
	return s.QualifiedBirthVersion == 0 && len(s.Targets) > 1 && len(s.Automatic.Targets) > 1 &&
		uint64(s.Automatic.Targets[0].VMMemoryBytes) == uint64(input.MinMem)<<20 &&
		uint64(s.Automatic.Targets[len(s.Automatic.Targets)-1].VMMemoryBytes) == uint64(input.MaxMem)<<20 &&
		s.Automatic.Allows(s.Automatic.Targets[0]) && s.Automatic.Allows(s.Automatic.Targets[len(s.Automatic.Targets)-1])
}

// 每个运行代次都使用已经受理的原操作和原端点版本。恢复或重试不读新默认值，
// 也不能借重试重新起算有效期。这里只组装控制面意图，不授权任何资源写入。
func (p dsgaCreationPlan) cpuIntent(input createPayload, operation string, version int64) (runtimeselection.CPUIntent, error) {
	var none runtimeselection.CPUIntent
	at, err := time.Parse(time.RFC3339Nano, p.AcceptedAt)
	if err != nil || version < 1 || p.AutomaticCPU == nil || !p.validCPUChoice(input, at) {
		return none, errDSGACreationIdentity
	}
	g := p.AutomaticCPU
	c := runtimeselection.CPUIntent{
		ProjectID: input.ProjectID, BranchID: input.BranchID, EndpointID: input.EndpointID, EndpointVersion: control.Uint64(version),
		OperationID: operation, Mode: runtimeselection.CPUAutomatic, AutomaticConfirmed: true,
		MinimumMillicores: uint32(input.MinCPU), MaximumMillicores: uint32(input.MaxCPU), StepMillicores: g.Step,
		QualifiedMillicores: slices.Clone(g.Targets), IssuedAtUnix: control.Uint64(at.Unix()),
		ExpiresAtUnix: control.Uint64(uint64(at.Unix()) + g.ValidFor),
	}
	if c.Validate() != nil {
		return none, errDSGACreationIdentity
	}
	return c, nil
}
