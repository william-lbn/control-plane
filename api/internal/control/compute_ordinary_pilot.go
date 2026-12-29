package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

const ordinaryPilotVersion = "neon-ordinary-compute-pilot/v1"
const ordinaryCommittedPilotVersion = "neon-ordinary-compute-pilot/v2"

func (p computePilot) isOrdinaryPilot() bool {
	return p.Version == ordinaryPilotVersion || p.Version == ordinaryCommittedPilotVersion
}

// The original fixed pilot remains limited to a new private flavor. Only
// the dedicated ordinary pilot may select a private copy of standard.
func (p computePilot) validPilotSelection() bool {
	b := p.Bounds
	if b.MinCPU <= 0 || b.MinMem <= 0 || (p.Version == compactPilotVersion) != (p.Compact != nil) {
		return false
	}
	switch p.Version {
	case compactPilotVersion:
		return p.Compact.valid() && p.Flavor != "" && p.Flavor != "standard" && p.Flavor != "guest-hugetlb" &&
			b.MinCPU == b.MaxCPU && b.MinMem == b.MaxMem && b.MinCPU%250 == 0 && b.MaxCPU <= 1000 && b.MaxMem <= 1<<31-1
	case "neon-compute-pilot/v1":
		return p.Flavor != "" && p.Flavor != "standard" && p.Flavor != "guest-hugetlb" &&
			b.MaxCPU == b.MinCPU && b.MaxMem == b.MinMem
	case ordinaryPilotVersion, ordinaryCommittedPilotVersion:
		if p.Version == ordinaryCommittedPilotVersion && b.MinCPU != b.MaxCPU {
			return false
		}
		return p.Flavor == "standard" && b.MinCPU <= b.MaxCPU && b.MinMem <= b.MaxMem &&
			b.MaxCPU <= 1<<31-1 && b.MaxMem <= 1<<31-1 && b.MinCPU%250 == 0 && b.MaxCPU%250 == 0
	default:
		return false
	}
}

// Raw templates can change whitespace and object key order in JSONB.
// Preserve exact numbers, JSON types and array order across that boundary.
func sameOrdinaryPolicy(a, b any) bool {
	decode := func(value any) (any, error) {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var result any
		err = d.Decode(&result)
		return result, err
	}
	left, err := decode(a)
	if err != nil {
		return false
	}
	right, err := decode(b)
	return err == nil && reflect.DeepEqual(left, right)
}

func (p computePilot) checkOrdinaryCatalog(public, candidate []byte) error {
	var original, next dsgaRuntimeCatalog
	if dsgapi.ValidateJSON(public, 1<<20, 65536) != nil || dsgapi.ValidateJSON(candidate, 1<<20, 65536) != nil ||
		decodeDSGAObject(public, &original) != nil || decodeDSGAObject(candidate, &next) != nil {
		return errors.New("ordinary pilot requires two unambiguous catalogs")
	}
	row, ok := p.ordinaryTrial(original, next)
	if !ok {
		return errors.New("private resource projection differs from the original ordinary catalog")
	}
	selected, err := selectDSGAFlavorPolicy(p.Namespace, p.PG, p.Region, p.Flavor)
	if err != nil || !reflect.DeepEqual(selected, row) {
		return errors.New("native selection differs from the private ordinary policy")
	}
	return nil
}

// This process uses its own candidate catalog. Preserve every other row,
// including every non-default flavor and every other region, in order.
func (p computePilot) ordinaryTrial(original, next dsgaRuntimeCatalog) (dsgaProjectPolicy, bool) {
	var trial dsgaProjectPolicy
	if !p.isOrdinaryPilot() || !p.validPilotSelection() || original.ProtocolVersion != 3 ||
		next.ProtocolVersion != 3 || len(original.Releases) != len(next.Releases) {
		return trial, false
	}
	found := false
	for i, base := range original.Releases {
		row := next.Releases[i]
		if base.Creation.FlavorID != p.Flavor || base.Creation.PostgresVersion != p.PG || base.Region != p.Region {
			if !sameOrdinaryPolicy(base, row) {
				return trial, false
			}
			continue
		}
		if found || !p.ordinaryProjection(base, row) {
			return trial, false
		}
		trial, found = row, true
	}
	return trial, found
}

func ordinaryVM5(namespace string, row dsgaProjectPolicy) bool {
	return row.Creation.VM.ProtocolVersion == 5 && row.Creation.VM.RuntimeContractVersion == 0 &&
		ordinaryVMResources(namespace, row)
}

func (p computePilot) ordinaryCandidate(row dsgaProjectPolicy) bool {
	switch p.Version {
	case ordinaryPilotVersion:
		return ordinaryVM5(p.Namespace, row)
	case ordinaryCommittedPilotVersion:
		return row.ordinaryCommittedCPU() && ordinaryVMResources(p.Namespace, row)
	default:
		return false
	}
}

func ordinaryVMResources(namespace string, row dsgaProjectPolicy) bool {
	v := row.Creation.VM
	s := v.supply()
	if !row.DefaultFlavor || row.Creation.FlavorID != "standard" || !row.Creation.RetainedCatalog ||
		v.fixedMemoryProfile() || v.ResourceLimits == nil || len(v.ResourceLimits.HugePools) == 0 ||
		v.Placement == nil || s == nil || s.ProtocolVersion != 1 || s.QualifiedBirthVersion != 1 ||
		s.HugePoolCeiling != nil || s.CacheAllocation != nil || len(s.HostLeases) != len(v.Placement.AllowedNodeNames) {
		return false
	}
	for _, pool := range v.ResourceLimits.HugePools {
		if pool.Pages != 0 {
			return false
		}
	}
	if _, err := validateDSGAProjectPolicy(namespace, row); err != nil || len(s.Targets) < 2 ||
		len(s.Targets) != len(s.Automatic.Targets) || s.Targets[0].NormalMemoryMaxBytes != v.ResourceLimits.MemoryMaxBytes {
		return false
	}
	for i, target := range s.Targets {
		size := uint64(target.VMMemoryBytes)
		outside := uint64(v.ResourceLimits.OutsideUpperBytes)
		if size%row.Creation.MemorySlotBytes != 0 || target.VMMemoryBytes != s.Automatic.Targets[i].VMMemoryBytes ||
			outside >= size || uint64(target.NormalMemoryMaxBytes) > size-outside {
			return false
		}
	}
	return true
}

func (p computePilot) ordinaryProjection(base, trial dsgaProjectPolicy) bool {
	if !ordinaryVM5(p.Namespace, base) || !p.ordinaryCandidate(trial) ||
		trial.ComputeSizing == nil || !ordinarySupply(trial) || len(p.Nodes) == 0 || !slices.IsSorted(p.Nodes) {
		return false
	}
	expected := base
	expected.Creation.VM = base.Creation.VM.clone()
	x, t := &expected.Creation.VM, &trial.Creation.VM
	// The v2 trial explicitly upgrades the CPU contract only on a new VM.
	// All original images, scope and leases still have to match below.
	if p.Version == ordinaryCommittedPilotVersion {
		x.ProtocolVersion = t.ProtocolVersion
		x.RuntimeContractVersion = t.RuntimeContractVersion
	}
	from, to := x.supply(), t.supply()
	expected.Bounds = trial.Bounds
	expected.ComputeSizing = trial.ComputeSizing
	expected.Creation.Budget.MinimumGuestMemoryBytes = trial.Creation.Budget.MinimumGuestMemoryBytes
	expected.Creation.Budget.NonBufferReserveBytes = trial.Creation.Budget.NonBufferReserveBytes
	x.ResourceLimits.MemoryMaxBytes = t.ResourceLimits.MemoryMaxBytes
	x.ResourceLimits.OutsideUpperBytes = t.ResourceLimits.OutsideUpperBytes
	x.RunnerPodResources = t.RunnerPodResources
	from.Targets = to.Targets
	from.Automatic.Targets = to.Automatic.Targets
	if sameOrdinaryPolicy(base, expected) {
		return false
	}
	from.Automatic.MinimumVMMemoryBytes = to.Automatic.MinimumVMMemoryBytes
	from.Automatic.MaximumVMMemoryBytes = to.Automatic.MaximumVMMemoryBytes
	leases := make([]dsgaSupplyLease, 0, len(p.Nodes))
	for _, node := range p.Nodes {
		lease := dsgaSupplyLease{Namespace: p.Namespace, Name: "neon-dsga-host-" + node}
		if !slices.Contains(x.Placement.AllowedNodeNames, node) || !slices.Contains(from.HostLeases, lease) {
			return false
		}
		leases = append(leases, lease)
	}
	x.Placement.AllowedNodeNames = p.Nodes
	from.HostLeases = leases
	if !sameOrdinaryPolicy(expected, trial) {
		return false
	}
	_, err := p.pilotFrozen(trial)
	return err == nil
}

// Every tier can be selected as a birth target. Its normal allocation
// must fit the minimum Guest budget even when a higher tier starts first.
func ordinarySupply(row dsgaProjectPolicy) bool {
	c := row.Creation
	s := c.VM.supply()
	a := s.Automatic
	lim := c.VM.ResourceLimits
	b := c.Budget
	minimum := b.MinimumGuestMemoryBytes
	outside := uint64(lim.OutsideUpperBytes)
	if minimum != uint64(row.Bounds.MinMem)<<20 || b.NonBufferReserveBytes >= minimum ||
		b.MaximumBufferBytes > minimum-b.NonBufferReserveBytes || outside >= minimum || lim.OutsideUpperBytes < lim.SystemMemoryMaxBytes ||
		a.MinimumVMMemoryBytes != s.Targets[0].VMMemoryBytes ||
		a.MaximumVMMemoryBytes != s.Targets[len(s.Targets)-1].VMMemoryBytes ||
		uint64(a.MinimumVMMemoryBytes) != minimum || uint64(a.MaximumVMMemoryBytes) != uint64(row.Bounds.MaxMem)<<20 ||
		uint64(a.Targets[0].Buffers)*8192 != b.BootstrapBufferBytes {
		return false
	}
	entries, version, err := c.VM.GenericGuest.templates()
	if err != nil || version != 1 {
		return false
	}
	var split struct {
		Private dsgapi.Uint64 `json:"private_memory_max_bytes"`
		Arrays  dsgapi.Uint64 `json:"initial_arrays_memory_max_bytes"`
	}
	for _, entry := range entries {
		if entry.Asset == "dsga-normal-split.json" && json.Unmarshal(entry.Policy, &split) != nil {
			return false
		}
	}
	for i, target := range s.Targets {
		raw, normal := uint64(target.VMMemoryBytes), target.NormalMemoryMaxBytes
		tier := int(raw >> 20)
		if raw != uint64(tier)<<20 ||
			split.Private == 0 || split.Arrays == 0 || split.Private > normal || split.Arrays > normal-split.Private ||
			uint64(normal) > minimum-outside || uint64(a.Targets[i].Buffers)*8192 > b.MaximumBufferBytes ||
			i > 0 && a.Targets[i].Buffers < a.Targets[i-1].Buffers || !row.supportsBirthMemory(tier, tier) {
			return false
		}
	}
	return true
}

func (p computePilot) ordinaryInput() createPayload {
	suffix := stableSuffix(p.Actor, p.projectScope(), p.Key)
	b := creationPayload("prj_"+suffix, "br_"+suffix, "ep_"+suffix, stableHex(suffix, "tenant"), stableHex(suffix, "timeline"), p.Bounds)
	b.EndpointType = "read_write"
	return b
}

// Follow the actual reservation and birth selection paths. No identity,
// credentials or operation are generated by this projection.
func (p computePilot) pilotFrozen(row dsgaProjectPolicy) (dsgaCreationPolicy, error) {
	// This is the same calculation for both qualification paths. Preserve
	// the original release when the producer has no birth projection.
	if !p.validPilotSelection() || row.Region != p.Region || row.Creation.Namespace != p.Namespace ||
		row.Creation.PostgresVersion != p.PG || row.Creation.FlavorID != p.Flavor ||
		(p.Version == ordinaryCommittedPilotVersion && !p.ordinaryCandidate(row)) ||
		(p.Version == ordinaryPilotVersion && row.Creation.VM.ProtocolVersion != 5) ||
		(!p.isOrdinaryPilot() && (row.DefaultFlavor || row.Bounds != p.Bounds ||
			row.Creation.VM.ProtocolVersion != 6 || row.Creation.VM.RuntimeContractVersion != 1)) {
		return dsgaCreationPolicy{}, errDSGACreationPlan
	}
	c, err := row.reserveComputeSelection(p.Bounds)
	if err != nil {
		return dsgaCreationPolicy{}, err
	}
	plan := dsgaCreationPlan{
		dsgaCreationIdentity: dsgaCreationIdentity{Namespace: c.Namespace, PostgresVersion: c.PostgresVersion},
		MemorySlotBytes:      c.MemorySlotBytes,
		Budget:               c.Budget,
		VM:                   c.VM.clone(),
	}
	input := p.ordinaryInput()
	supply := plan.VM.supply()
	if input.ProjectID != p.Project || supply == nil || plan.VM.ResourceLimits == nil ||
		(supply.QualifiedBirthVersion == 1 && plan.selectBirthTargets(input) != nil) || plan.validateSupply(input) != nil ||
		plan.VM.validateResourceBudget(plan.Budget) != nil || plan.VM.GenericGuest.validateNative(p.PG, plan.Budget) != nil {
		return dsgaCreationPolicy{}, errDSGACreationPlan
	}
	c.Budget, c.VM = plan.Budget, plan.VM
	return c, nil
}

func (p computePilot) matchesPilotRecord(raw []byte, row dsgaProjectPolicy, accepted bool) ([]byte, bool) {
	expected, err := p.pilotFrozen(row)
	if err != nil {
		return nil, false
	}
	var frozen json.RawMessage
	var input createPayload
	if accepted {
		var operation struct {
			createPayload
			Creation json.RawMessage `json:"dsga_creation"`
		}
		if decodeDSGAObject(raw, &operation) != nil {
			return nil, false
		}
		input, frozen = operation.createPayload, operation.Creation
	} else {
		var draft dsgaCreationDraft
		if decodeDSGAObject(raw, &draft) != nil || draft.ProtocolVersion != 1 || draft.CredentialSource != nil ||
			draft.Region != p.Region || draft.ResourceName != p.Name || draft.DefaultBranch != "main" {
			return nil, false
		}
		input = draft.Payload
		frozen, err = json.Marshal(draft.Plan)
		if err != nil {
			return nil, false
		}
	}
	var plan dsgaCreationPlan
	if decodeDSGAObject(frozen, &plan) != nil || input != p.ordinaryInput() || plan.validate(input) != nil ||
		plan.RetainCatalog || plan.ResumeGeneration || plan.CacheLFCBootMaximumMiB != 0 ||
		accepted != (plan.Credentials != (dsgaCredentialReference{})) {
		return nil, false
	}
	return frozen, plan.PostgresVersion == expected.PostgresVersion && plan.Namespace == expected.Namespace &&
		plan.Image == expected.Image && plan.FlavorID == expected.FlavorID && plan.NativeBootstrapVersion == expected.NativeBootstrapVersion &&
		plan.MemorySlotBytes == expected.MemorySlotBytes && plan.Budget == expected.Budget && plan.Storage == expected.Storage &&
		plan.LogicalBufferDemand == expected.LogicalBufferDemand && plan.SlotWALKeepMiB == expected.SlotWALKeepMiB && sameOrdinaryPolicy(plan.VM, expected.VM)
}
