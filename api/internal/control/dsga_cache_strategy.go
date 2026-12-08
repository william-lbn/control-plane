package control

import (
	"encoding/json"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
)

// Station choices contain only timing and thresholds. The immutable cache
// qualification policy supplies all target vectors and directions once.
type dsgaCacheStrategy struct {
	SampleIntervalSeconds   uint   `json:"sample_interval_seconds"`
	MaximumSampleGapSeconds uint   `json:"maximum_sample_gap_seconds"`
	GrowWindowSeconds       uint   `json:"grow_window_seconds"`
	ShrinkWindowSeconds     uint   `json:"shrink_window_seconds"`
	CooldownSeconds         uint   `json:"cooldown_seconds"`
	UseLimitPermille        uint16 `json:"use_limit_permille"`
	NormalGuardPermille     uint16 `json:"normal_guard_permille"`
	RequestDeadlineSeconds  uint   `json:"request_deadline_seconds"`
}

func (p dsgaCacheAllocationProfile) strategyPolicy() policy.CacheConfig {
	c := p.Strategy
	cfg := policy.CacheConfig{SampleIntervalSeconds: c.SampleIntervalSeconds,
		MaximumSampleGapSeconds: c.MaximumSampleGapSeconds, GrowWindowSeconds: c.GrowWindowSeconds,
		ShrinkWindowSeconds: c.ShrinkWindowSeconds, CooldownSeconds: c.CooldownSeconds,
		UseLimitPermille: c.UseLimitPermille, NormalGuardPermille: c.NormalGuardPermille}
	for _, target := range p.Targets {
		cfg.Targets = append(cfg.Targets, policy.CacheTarget{ID: target.ID, SharedBuffers: target.Buffers, LFCLimitBytes: target.LFCLimitBytes})
	}
	for _, edge := range p.Transitions {
		cfg.Edges = append(cfg.Edges, policy.CacheEdge{From: edge.From, To: edge.To})
	}
	return cfg
}

func (p dsgaCacheAllocationProfile) authorizeCacheStrategy(selected runtimeselection.Selection, input createPayload) (runtimeselection.Selection, error) {
	if p.Strategy == nil {
		return selected, nil
	}
	settings := runtimeselection.CachePolicySelection{
		TenantID: input.TenantID, TimelineID: input.TimelineID,
		RequestDeadlineSeconds: p.Strategy.RequestDeadlineSeconds,
		Policy:                 p.strategyPolicy(),
	}
	return runtimeselection.WithAutomaticCachePolicy(selected, settings)
}

// Reject unsupported Guest contracts before allowing a profile to create any
// workload. The runtime issuer still reads the actual same-boot physical
// artifact and validates the retained allocator, kernel and four array facts.
func (g *dsgaGenericGuestProfile) validateNormalCacheTemplates() error {
	entries, version, err := g.templates()
	if err != nil || version != 1 {
		return errDSGACreationPlan
	}
	for _, entry := range entries {
		switch entry.Asset {
		case "dsga-normal-split.json":
			var split struct {
				Version          uint32        `json:"protocol_version"`
				Physical         string        `json:"physical_profile_id"`
				PrivateMax       dsgapi.Uint64 `json:"private_memory_max_bytes"`
				PrivateBaseFloor dsgapi.Uint64 `json:"private_base_floor_bytes"`
			}
			if json.Unmarshal(entry.Policy, &split) != nil || split.Version != 5 ||
				split.Physical != resourceguard.NormalSplitMetadataV1PhysicalKernelProfileID ||
				split.PrivateBaseFloor == 0 || split.PrivateBaseFloor > split.PrivateMax || split.PrivateBaseFloor%(64<<10) != 0 {
				return errDSGACreationPlan
			}
		case "dsga-native-birth.json":
			var native struct {
				Version       uint32                        `json:"protocol_version"`
				Scope         string                        `json:"scope"`
				CacheProtocol uint32                        `json:"cache_allocation_protocol_version"`
				Helper        uint32                        `json:"array_helper_protocol_version"`
				ArrayProvider json.RawMessage               `json:"array_provider,omitempty"`
				Prewarm       resourceguard.PrewarmEnvelope `json:"prewarm_envelope"`
			}
			if json.Unmarshal(entry.Policy, &native) != nil || native.Version != 2 ||
				native.Scope != "neon-native-birth-policy-v2" || native.CacheProtocol != 3 ||
				native.Helper != 1 || native.ArrayProvider != nil || native.Prewarm.Validate() != nil {
				return errDSGACreationPlan
			}
		}
	}
	return nil
}
