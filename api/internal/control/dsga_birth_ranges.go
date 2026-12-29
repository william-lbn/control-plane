package control

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
)

type birthMemoryRange struct {
	MinMiB int `json:"min_memory_mib"`
	MaxMiB int `json:"max_memory_mib"`
}

// A v5 Runner's CPU limit may be at most four times the selected Guest
// maximum. Round the ceiling up on the same grid used by admission.
func (row dsgaProjectPolicy) minSelectableMaxCPU() int {
	if row.ComputeSizing == nil && row.Creation.VM.ProtocolVersion == 5 {
		limit := row.Creation.VM.RunnerPodResources.CPULimitMilli
		const burstPerStep = 4 * dsgaCPUStepMilli
		return max(row.Bounds.MinCPU, int((limit+burstPerStep-1)/burstPerStep)*dsgaCPUStepMilli)
	}
	return row.Bounds.MinCPU
}

// Keep only the current validated catalog. Creating an endpoint always
// repeats admission against its own release and transaction.
type birthRangeCache struct {
	mu     sync.Mutex
	key    [sha256.Size]byte
	ranges []*[]birthMemoryRange
}

func (c *birthRangeCache) forPolicies(rows []dsgaProjectPolicy) []*[]birthMemoryRange {
	raw, _ := json.Marshal(rows)
	key := sha256.Sum256(raw)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ranges != nil && key == c.key {
		return c.ranges
	}
	ranges := make([]*[]birthMemoryRange, len(rows))
	for i, row := range rows {
		ranges[i] = row.memoryBirthRanges()
	}
	c.key, c.ranges = key, ranges
	return ranges
}

func (row dsgaProjectPolicy) memoryBirthRanges() *[]birthMemoryRange {
	c := row.Creation
	s := c.VM.supply()
	if s == nil {
		return nil
	}
	options := []birthMemoryRange{}
	for i, left := range s.Targets {
		for j := i; j < len(s.Targets); j++ {
			if s.QualifiedBirthVersion == 0 && (i != 0 || j != len(s.Targets)-1) {
				continue
			}
			right := s.Targets[j]
			if uint64(left.VMMemoryBytes)%(1<<20) != 0 || uint64(right.VMMemoryBytes)%(1<<20) != 0 {
				continue
			}
			low, high := int(left.VMMemoryBytes>>20), int(right.VMMemoryBytes>>20)
			if !row.supportsBirthMemory(low, high) {
				continue
			}
			options = append(options, birthMemoryRange{low, high})
		}
	}
	return &options
}

// The API projection, trusted defaults and new reservations share one
// membership test. A slot-aligned integer between targets is not a target.
func (row dsgaProjectPolicy) supportsBirthMemory(low, high int) bool {
	c := row.Creation
	s := c.VM.supply()
	if s == nil || low <= 0 || high < low || low < row.Bounds.MinMem || high > row.Bounds.MaxMem {
		return false
	}
	p := dsgaCreationPlan{dsgaCreationIdentity: dsgaCreationIdentity{Namespace: c.Namespace, PostgresVersion: c.postgresVersion()},
		MemorySlotBytes: c.MemorySlotBytes, Budget: c.Budget, VM: c.VM.clone()}
	input := createPayload{MinMem: low, MaxMem: high}
	if s.QualifiedBirthVersion == 1 && p.selectBirthTargets(input) != nil {
		return false
	}
	return p.Budget.MinimumGuestMemoryBytes <= uint64(low)<<20 && p.validateSupply(input) == nil &&
		p.VM.validateResourceBudget(p.Budget) == nil && p.VM.GenericGuest.validateNative(p.PostgresVersion, p.Budget) == nil
}
