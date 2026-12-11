package control

import (
	"k8s.io/apimachinery/pkg/util/validation"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

// v2发行冻结供应所需的可信部署输入。这里没有资格事实、JWT或客户可指定的命令。
// Collector/Issuer仍从原节点/Root独立取证；Owner仍是唯一内存执行者。
type dsgaSupplyProfile struct {
	FixedRunnerAccess *dsgaFixedRunnerAccess `json:"fixed_runner_access,omitempty"`
	// Version 1 is published only with a Runner/Owner release supporting
	// qualification of the selected birth geometry, including one target.
	CacheAllocation           *dsgaCacheAllocationProfile           `json:"cache_allocation,omitempty"`
	QualifiedBirthVersion     uint32                                `json:"qualified_birth_version,omitempty"`
	HugePoolCeiling           []resourceguard.HugePool              `json:"huge_pool_ceiling,omitempty"`
	AgentNamespace            string                                `json:"agent_namespace"`
	AgentServiceAccount       string                                `json:"agent_service_account"`
	AgentDaemonSet            string                                `json:"agent_daemon_set"`
	AgentDumpPort             uint16                                `json:"agent_dump_port"`
	ProtocolVersion           uint32                                `json:"protocol_version"`
	PlatformNamespace         string                                `json:"platform_namespace"`
	QualifierImage            string                                `json:"qualifier_image"`
	QualifierServiceAccount   string                                `json:"qualifier_service_account"`
	AdapterServiceAccount     string                                `json:"adapter_service_account,omitempty"`
	NodeReadClusterRole       string                                `json:"node_read_cluster_role"`
	ResourceReadHostDirectory string                                `json:"resource_read_host_directory"`
	ResourceReadSocketName    string                                `json:"resource_read_socket_name"`
	HostLeases                []dsgaSupplyLease                     `json:"host_leases"`
	Targets                   []qualificationissuer.QualifiedIntent `json:"targets"`
	Automatic                 policy.Config                         `json:"automatic"`
}
type dsgaSupplyLease struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (p *dsgaSupplyProfile) validate() error {
	if p == nil || p.QualifiedBirthVersion > 1 || (p.ProtocolVersion != 1 && p.ProtocolVersion != 2) || !dsgaPlanNamespace.MatchString(p.AgentNamespace) || !dsgaPlanNamespace.MatchString(p.AgentServiceAccount) || !dsgaPlanNamespace.MatchString(p.AgentDaemonSet) || p.AgentDumpPort == 0 || !strings.HasPrefix(p.PlatformNamespace, "neon-control-") || len(p.PlatformNamespace) > 63 || !dsgaPlanNamespace.MatchString(p.PlatformNamespace) ||
		!dsgaPinnedImage.MatchString(p.QualifierImage) || !dsgaPlanNamespace.MatchString(p.QualifierServiceAccount) || len(p.QualifierServiceAccount) > 63 ||
		(p.AdapterServiceAccount != "" && p.AdapterServiceAccount != "neon-control-adapter") ||
		dsgapi.ValidateID(p.NodeReadClusterRole, "node read role") != nil || !filepath.IsAbs(p.ResourceReadHostDirectory) || filepath.Clean(p.ResourceReadHostDirectory) != p.ResourceReadHostDirectory ||
		p.ResourceReadHostDirectory == "/" || len(validation.IsDNS1123Subdomain(p.ResourceReadSocketName)) != 0 || len(p.HostLeases) < 1 || len(p.HostLeases) > 128 || len(p.Targets) < 1 || len(p.Targets) > 32 {
		return errDSGACreationPlan
	}
	if p.HugePoolCeiling != nil {
		observed, err := selectedPoolCeiling(p.Targets)
		if err != nil || p.ProtocolVersion != 2 || p.QualifiedBirthVersion != 1 || !slices.Equal(observed, p.HugePoolCeiling) {
			return errDSGACreationPlan
		}
	}
	if p.CacheAllocation != nil && (p.ProtocolVersion != 1 || p.QualifiedBirthVersion != 1 ||
		len(p.Targets) != 1 || p.hasAutomaticPolicy() || p.CacheAllocation.validate(p.Targets[0].VMMemoryBytes) != nil) {
		return errDSGACreationPlan
	}
	if p.hasAutomaticPolicy() {
		if p.Automatic.Validate() != nil {
			return errDSGACreationPlan
		}
	} else if p.ProtocolVersion != 1 || p.QualifiedBirthVersion != 1 || len(p.Targets) != 1 {
		return errDSGACreationPlan
	}
	seen := map[dsgaSupplyLease]bool{}
	if p.FixedRunnerAccess != nil && !p.FixedRunnerAccess.valid(p) {
		return errDSGACreationPlan
	}
	for _, l := range p.HostLeases {
		if !dsgaPlanNamespace.MatchString(l.Namespace) || dsgapi.ValidateID(l.Name, "host lease") != nil || seen[l] {
			return errDSGACreationPlan
		}
		seen[l] = true
	}
	var prev dsgapi.Uint64
	for _, t := range p.Targets {
		if t.VMMemoryBytes <= prev || t.NormalMemoryMaxBytes == 0 || (p.ProtocolVersion == 2) != (t.HugePools != nil) {
			return errDSGACreationPlan
		}
		prev = t.VMMemoryBytes
	}
	for _, t := range p.Automatic.Targets {
		if !slices.ContainsFunc(p.Targets, func(q qualificationissuer.QualifiedIntent) bool { return q.VMMemoryBytes == t.VMMemoryBytes }) {
			return errDSGACreationPlan
		}
	}
	return nil
}
func (p *dsgaSupplyProfile) hasAutomaticPolicy() bool {
	return !reflect.DeepEqual(p.Automatic, policy.Config{})
}

func (p *dsgaSupplyProfile) clone() *dsgaSupplyProfile {
	if p == nil {
		return nil
	}
	v := *p
	if p.FixedRunnerAccess != nil {
		fixed := *p.FixedRunnerAccess
		v.FixedRunnerAccess = &fixed
	}
	v.HugePoolCeiling = slices.Clone(p.HugePoolCeiling)
	v.HostLeases = slices.Clone(p.HostLeases)
	v.Targets = slices.Clone(p.Targets)
	for i := range v.Targets {
		v.Targets[i].HugePools = slices.Clone(p.Targets[i].HugePools)
	}
	v.Automatic.Targets = slices.Clone(p.Automatic.Targets)
	if p.CacheAllocation != nil {
		cache := *p.CacheAllocation
		cache.Targets = slices.Clone(cache.Targets)
		cache.Transitions = slices.Clone(cache.Transitions)
		if cache.Strategy != nil {
			strategy := *cache.Strategy
			cache.Strategy = &strategy
		}
		v.CacheAllocation = &cache
	}
	return &v
}
func (v dsgaVMProfile) supply() *dsgaSupplyProfile {
	if !v.generic() || v.GenericGuest == nil || v.GenericGuest.ProtocolVersion != 2 {
		return nil
	}
	return v.GenericGuest.Supply
}
func (p dsgaCreationPlan) validateSupply(input createPayload) error {
	s := p.VM.supply()
	if s == nil {
		return nil
	}
	// 可变站点规模不放宽绑定：供应Lease集合必须完整覆盖本计划冻结的节点数。
	// 真实Node/Lease UID与资格仍由后续原生供应路径逐个验证。
	if s.validate() != nil || s.PlatformNamespace == p.Namespace || p.VM.Placement == nil || len(s.HostLeases) != len(p.VM.Placement.AllowedNodeNames) {
		return errDSGACreationPlan
	}
	if fixed := s.FixedRunnerAccess; fixed != nil {
		if p.Namespace != fixed.VMNamespace {
			return errDSGACreationPlan
		}
		expected := make(map[string]bool, len(p.VM.Placement.AllowedNodeNames))
		for _, node := range p.VM.Placement.AllowedNodeNames {
			expected["neon-dsga-host-"+node] = true
		}
		for _, lease := range s.HostLeases {
			if !expected[lease.Name] {
				return errDSGACreationPlan
			}
			delete(expected, lease.Name)
		}
	}
	low, high := dsgapi.Uint64(input.MinMem)*(1<<20), dsgapi.Uint64(input.MaxMem)*(1<<20)
	if s.Targets[0].VMMemoryBytes != low || s.Targets[len(s.Targets)-1].VMMemoryBytes != high {
		return errDSGAProjectBounds
	}
	if p.VM.CompactBoot != nil {
		return p.checkBirthTarget()
	}
	if s.CacheAllocation != nil {
		if low != high || p.MemorySlotBytes == 0 || uint64(low)%p.MemorySlotBytes != 0 {
			return errDSGAProjectBounds
		}
		return p.checkBirthTarget()
	}
	if s.QualifiedBirthVersion == 1 {
		// With one qualified VM size, the validated target set supplies
		// both bounds even when the source policy omits explicit limits.
		implicitSingleton := len(s.Targets) == 1 && s.Automatic.MinimumVMMemoryBytes == 0 &&
			s.Automatic.MaximumVMMemoryBytes == 0
		if (!implicitSingleton && (s.Automatic.MinimumVMMemoryBytes != low || s.Automatic.MaximumVMMemoryBytes != high)) ||
			p.checkBirthTarget() != nil {
			return errDSGACreationPlan
		}
	}
	for _, t := range s.Targets {
		if uint64(t.VMMemoryBytes)%p.MemorySlotBytes != 0 {
			return errDSGACreationPlan
		}
	}
	for _, t := range s.Automatic.Targets {
		if uint64(t.Buffers)*8192 > p.Budget.MaximumBufferBytes || uint64(t.Buffers)*8192 < p.Budget.BootstrapBufferBytes {
			return errDSGACreationPlan
		}
	}
	return nil
}
func dsgaRunnerAccount(name string) string { return name + "-runner" }

func (p dsgaCreationPlan) runnerAccount(name string) string {
	if p.ResumeGeneration || (p.VM.supply() != nil && p.VM.supply().FixedRunnerAccess != nil) {
		// Cluster and cross-namespace grants cannot have a VM owner reference.
		// A new ServiceAccount must never activate grants left by a prior VM.
		return dsgaRunnerAccount(name) + "-" + p.Incarnation
	}
	return dsgaRunnerAccount(name)
}
