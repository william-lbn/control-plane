package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

// v4冻结通用Guest的公开构建策略；v5在该Guest合同上增加Runner Pod硬预算。
// 它是发行意图，不是资格报告或运行时证明；
// 真实原SecretUID/Runtime摘要仍由原Controller/Runner填写和核验。
type dsgaGenericGuestProfile struct {
	ProtocolVersion uint32             `json:"protocol_version"`
	PolicyTemplates json.RawMessage    `json:"policy_templates"`
	Supply          *dsgaSupplyProfile `json:"supply,omitempty"`
	PostgresBirth   *dsgaPostgresBirth `json:"postgres_birth,omitempty"`
}

var errDSGARuntime4QualificationUnavailable = errors.New("Runtime4 requires original HugeTLB qualification")

type dsgaGuestPolicyTemplate struct {
	Asset  string          `json:"asset"`
	Policy json.RawMessage `json:"policy"`
}

func (p *dsgaGenericGuestProfile) templates() ([]dsgaGuestPolicyTemplate, uint32, error) {
	if p == nil || (p.ProtocolVersion != 1 && p.ProtocolVersion != 2) || len(p.PolicyTemplates) > 16<<10 || dsgapi.ValidateJSON(p.PolicyTemplates, 16<<10, 8192) != nil {
		return nil, 0, errDSGACreationPlan
	}
	if p.ProtocolVersion == 1 && p.Supply != nil || p.ProtocolVersion == 2 && (p.Supply == nil || p.Supply.validate() != nil) {
		return nil, 0, errDSGACreationPlan
	}
	var envelope struct {
		ProtocolVersion uint32                    `json:"protocol_version"`
		Scope           string                    `json:"scope"`
		Templates       []dsgaGuestPolicyTemplate `json:"templates"`
		GuestPagePool   json.RawMessage           `json:"guest_page_pool,omitempty"`
	}
	if dsgapi.UnmarshalObject(p.PolicyTemplates, &envelope) != nil || len(envelope.Templates) != 5 {
		return nil, 0, errDSGACreationPlan
	}
	switch envelope.ProtocolVersion {
	case 1:
		if envelope.Scope != "neon-dsga-policy-templates-v1" || envelope.GuestPagePool != nil || p.Supply != nil && p.Supply.ProtocolVersion != 1 {
			return nil, 0, errDSGACreationPlan
		}
	case 2:
		if p.ProtocolVersion != 2 {
			return nil, 0, errDSGACreationPlan
		}
		if _, err := resourceguard.GuestPagePoolStageFromTemplatesJSON(p.PolicyTemplates); err != nil {
			return nil, 0, errDSGACreationPlan
		}
	default:
		return nil, 0, errDSGACreationPlan
	}
	if p.PostgresBirth != nil && (envelope.ProtocolVersion != 1 || p.Supply == nil || !p.PostgresBirth.valid()) {
		return nil, 0, errDSGACreationPlan
	}
	expected := map[string]bool{"dsga-physical-kernel.json": true, "dsga-kernel-bootstrap.json": true, "dsga-prebootstrap-system.json": true, "dsga-normal-split.json": true, "dsga-native-birth.json": true}
	for _, entry := range envelope.Templates {
		if !expected[entry.Asset] || len(entry.Policy) == 0 || entry.Policy[0] != '{' {
			return nil, 0, errDSGACreationPlan
		}
		delete(expected, entry.Asset)
	}
	return envelope.Templates, envelope.ProtocolVersion, nil
}

func (p *dsgaGenericGuestProfile) usesRuntime4() bool {
	_, version, err := p.templates()
	return err == nil && version == 2
}

// The release declares complete target shapes. The post-boot collector must
// still bind them to the actual Guest and its independent original Host.
func (p *dsgaGenericGuestProfile) validateHugeSupply(limits resourceguard.Limits, birthBytes uint64) error {
	if p.Supply == nil || p.Supply.ProtocolVersion != 2 {
		return errDSGARuntime4QualificationUnavailable
	}
	if resourceguard.ValidateGuestHugeCreationTemplates(p.PolicyTemplates) != nil {
		return errDSGACreationPlan
	}
	if p.Supply.HugePoolCeiling != nil && (len(p.Supply.Targets) == 0 || !slices.Equal(limits.HugePools, p.Supply.Targets[0].HugePools)) {
		return errDSGACreationPlan
	}
	for _, intent := range p.Supply.Targets {
		target, err := intent.GuestHugeCreationTarget(p.Supply.hugeTargetLimits(limits))
		if err != nil || resourceguard.ValidateGuestPagePoolTargetBuffers(p.PolicyTemplates, target, birthBytes) != nil {
			return errDSGACreationPlan
		}
		for _, automatic := range p.Supply.Automatic.Targets {
			if automatic.VMMemoryBytes == intent.VMMemoryBytes &&
				resourceguard.ValidateGuestPagePoolTargetBuffers(p.PolicyTemplates, target, uint64(automatic.Buffers)*8192) != nil {
				return errDSGACreationPlan
			}
		}
	}
	return nil
}

func (p *dsgaGenericGuestProfile) validateNative(version uint32, budget dsgaBootstrapBudget) error {
	entries, envelopeVersion, err := p.templates()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Asset != "dsga-native-birth.json" {
			continue
		}
		var birth struct {
			PGMajor                    uint32 `json:"pg_major"`
			MaxBuffers                 uint64 `json:"max_buffers"`
			StartupBuffers             uint64 `json:"startup_buffers"`
			ProtocolVersion            uint32 `json:"protocol_version"`
			ArrayHelperProtocolVersion uint32 `json:"array_helper_protocol_version"`
		}
		if json.Unmarshal(entry.Policy, &birth) != nil || birth.PGMajor != version || birth.MaxBuffers != budget.MaximumBufferBytes/8192 || birth.StartupBuffers != budget.BootstrapBufferBytes/8192 ||
			envelopeVersion == 2 && (birth.ProtocolVersion != 2 || birth.ArrayHelperProtocolVersion != 2) {
			return errDSGACreationPlan
		}
	}
	return nil
}
func (p *dsgaGenericGuestProfile) clone() *dsgaGenericGuestProfile {
	if p == nil {
		return nil
	}
	out := *p
	out.PolicyTemplates = bytes.Clone(p.PolicyTemplates)
	out.Supply = p.Supply.clone()
	out.PostgresBirth = p.PostgresBirth.clone()
	return &out
}
func (v dsgaVMProfile) generic() bool {
	return v.ProtocolVersion == 4 || (v.canCreateVM() && v.GenericGuest != nil)
}
func genericStartupSelection() []byte {
	raw, _ := json.Marshal(resourceguard.ComputeStartupSelection{ProtocolVersion: 1, IdentitySource: resourceguard.RuntimeComputeIdentitySource})
	return raw
}
