package control

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strings"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

const compactPilotVersion = "neon-compact-compute-pilot/v1"

// These pins come from a separately reviewed assembly, not the tenant create payload.
// The full catalog digest also binds the approved budgets, templates and site identities.
type compactPilotMaterial struct {
	Release     string              `json:"releaseSHA256"`
	Assembly    string              `json:"assemblySHA256"`
	Native      string              `json:"nativeSHA256"`
	Guest       string              `json:"guest"`
	Kernel      string              `json:"kernel"`
	ArrayHelper *compactArrayHelper `json:"arrayHelper,omitempty"`
}

// Only a separately pinned Compact release may tighten the ordinary
// helper. Neither the tenant nor a sizing request supplies these fields.
type compactArrayHelper struct {
	Address dsgapi.Uint64 `json:"array_helper_address_space_max_bytes"`
	Locked  dsgapi.Uint64 `json:"array_helper_memlock_upper_bytes"`
	Reserve dsgapi.Uint64 `json:"array_helper_reserve_bytes"`
	ELF     string        `json:"array_helper_elf_sha256"`
}

func (h compactArrayHelper) valid() bool {
	const page = 4096
	return compactReceiptHex.MatchString(h.ELF) && h.ELF != strings.Repeat("0", 64) &&
		h.Locked >= page && h.Locked <= 1<<20 && h.Locked%page == 0 &&
		h.Address >= 1<<20 && h.Address%page == 0 && h.Locked < h.Address &&
		h.Reserve > h.Address && h.Reserve < 1<<63 && h.Reserve%page == 0
}

func (h compactArrayHelper) matches(before, after json.RawMessage) bool {
	var previous, selected compactArrayHelper
	var source struct {
		Version  uint32          `json:"array_helper_protocol_version"`
		Page     uint32          `json:"page_bytes"`
		Provider json.RawMessage `json:"array_provider"`
	}
	if json.Unmarshal(before, &source) != nil || source.Version != 1 || source.Page != 4096 || source.Provider != nil ||
		json.Unmarshal(before, &previous) != nil || json.Unmarshal(after, &selected) != nil ||
		!previous.valid() || !h.valid() || h != selected {
		return false
	}
	// Changing AS cannot pay for different code, reduce locked pages,
	// or reduce the file-backed charge above the address-space limit.
	return h.ELF == previous.ELF && h.Locked == previous.Locked && h.Address < previous.Address &&
		h.Reserve-h.Address == previous.Reserve-previous.Address
}

var compactReceiptHex = regexp.MustCompile("^[0-9a-f]{64}$")

func (m *compactPilotMaterial) valid() bool {
	if m == nil || m.Guest == m.Kernel || !dsgaPinnedImage.MatchString(m.Guest) || !dsgaPinnedImage.MatchString(m.Kernel) {
		return false
	}
	values := []string{m.Release, m.Assembly, m.Native, strings.Split(m.Guest, "@sha256:")[1], strings.Split(m.Kernel, "@sha256:")[1]}
	seen := make(map[string]bool)
	for _, v := range values {
		if !compactReceiptHex.MatchString(v) || v == strings.Repeat("0", 64) || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

func (p computePilot) originalPilotRows(old, current []dsgaProjectPolicy) bool {
	if p.Version != compactPilotVersion {
		return reflect.DeepEqual(old, current)
	}
	// The site and Helm encoders can format policy JSON differently. No
	// numeric, value, type or array-order changes are allowed.
	return sameOrdinaryPolicy(old, current)
}

func compactSuccessor(old, next string) bool {
	before, a, ok := strings.Cut(old, "@sha256:")
	after, b, ok2 := strings.Cut(next, "@sha256:")
	return ok && ok2 && before == after && a != b
}

// Keep legacy compatibility separate from the committed CPU contract.
// A v6 release must already prove both guaranteed Runner reservations.
func compactPilotBase(row dsgaProjectPolicy) bool {
	v := row.Creation.VM
	if !row.DefaultFlavor || row.Creation.FlavorID != "standard" || v.PrivatePrewarm != nil || v.fixedMemoryProfile() {
		return false
	}
	return (v.ProtocolVersion == 5 && v.RuntimeContractVersion == 0) || row.ordinaryCommittedCPU()
}

func (p computePilot) compactProjection(base, trial dsgaProjectPolicy) bool {
	m := p.Compact
	c, b := trial.Creation, base.Creation
	v := c.VM
	if p.Version != compactPilotVersion || !p.validPilotSelection() || !compactPilotBase(base) ||
		base.Region != p.Region || trial.Region != p.Region || c.PostgresVersion != p.PG || b.PostgresVersion != p.PG ||
		trial.Bounds != p.Bounds || trial.DefaultFlavor || c.FlavorID != p.Flavor || trial.ComputeSizing != nil ||
		v.CompactBoot == nil || v.validateCompactCatalogAdmission() != nil || v.GenericGuest == nil || v.GenericGuest.PostgresBirth == nil ||
		v.supply() == nil || v.supply().hasAutomaticPolicy() || v.supply().CacheAllocation != nil ||
		c.Image != m.Guest || v.KernelImage != m.Kernel || !compactSuccessor(b.Image, c.Image) || !compactSuccessor(b.VM.KernelImage, v.KernelImage) {
		return false
	}
	if _, err := validateDSGAProjectPolicy(p.Namespace, base); err != nil {
		return false
	}
	if _, err := validateDSGAProjectPolicy(p.Namespace, trial); err != nil {
		return false
	}
	if !projectFixedPilot(base, trial, m) || !m.matchesTemplates(v) || !m.compactTemplateDelta(b.VM, v) {
		return false
	}
	_, err := p.pilotFrozen(trial)
	return err == nil
}

// Preserve every policy field outside the approved birth projection. In
// particular, a material change cannot also replace the helper path, change
// the system filesystem profile, or relax the kernel controls.
func (m *compactPilotMaterial) compactTemplateDelta(base, trial dsgaVMProfile) bool {
	before, first, err := base.GenericGuest.templates()
	if err != nil || first != 1 {
		return false
	}
	after, second, err := trial.GenericGuest.templates()
	if err != nil || second != first || len(before) != len(after) {
		return false
	}
	for i, b := range before {
		if after[i].Asset != b.Asset {
			return false
		}
		var original, updated map[string]json.RawMessage
		if json.Unmarshal(b.Policy, &original) != nil || json.Unmarshal(after[i].Policy, &updated) != nil {
			return false
		}
		fields := ""
		switch b.Asset {
		case "dsga-physical-kernel.json":
			fields = "profile_id kernel_release kernel_artifact_sha256 kernel_config_sha256 kernel_notes_sha256"
		case "dsga-kernel-bootstrap.json":
			fields = "profile_id controls"
			var oldCtl, newCtl map[string]json.RawMessage
			if json.Unmarshal(original["controls"], &oldCtl) != nil || json.Unmarshal(updated["controls"], &newCtl) != nil ||
				oldCtl["pid_max"] == nil || newCtl["pid_max"] == nil {
				return false
			}
			delete(oldCtl, "pid_max")
			delete(newCtl, "pid_max")
			if !sameOrdinaryPolicy(oldCtl, newCtl) {
				return false
			}
		case "dsga-prebootstrap-system.json":
			fields = "physical_profile_id boot_memory_upper_bytes"
		case "dsga-normal-split.json":
			fields = "physical_profile_id private_memory_max_bytes initial_arrays_memory_max_bytes private_pids_max_tasks"
		case "dsga-native-birth.json":
			fields = "build_manifest_sha256 max_buffers startup_buffers"
			if m.ArrayHelper != nil {
				if !m.ArrayHelper.matches(b.Policy, after[i].Policy) {
					return false
				}
				fields += " array_helper_address_space_max_bytes array_helper_reserve_bytes"
			}
		default:
			return false
		}
		for _, field := range strings.Fields(fields) {
			if original[field] == nil || updated[field] == nil || string(updated[field]) == "null" {
				return false
			}
			delete(original, field)
			delete(updated, field)
		}
		if !sameOrdinaryPolicy(original, updated) {
			return false
		}
	}
	return true
}

// Check identity against the SDK selected by this build. The collector must
// still verify the real kernel, task bounds and native PG on first boot.
func (m *compactPilotMaterial) matchesTemplates(v dsgaVMProfile) bool {
	if !m.valid() || v.CompactBoot == nil || v.GenericGuest == nil || v.ResourceLimits == nil {
		return false
	}
	k := resourceguard.CompactKernelForPolicy(v.CompactBoot)
	entries, version, err := v.GenericGuest.templates()
	if err != nil || version != 1 || k.ProfileID == "" {
		return false
	}
	for _, e := range entries {
		var policy struct {
			Profile  string        `json:"profile_id"`
			Physical string        `json:"physical_profile_id"`
			Release  string        `json:"kernel_release"`
			Artifact string        `json:"kernel_artifact_sha256"`
			Config   string        `json:"kernel_config_sha256"`
			Notes    string        `json:"kernel_notes_sha256"`
			Manifest string        `json:"build_manifest_sha256"`
			System   dsgapi.Uint64 `json:"boot_memory_upper_bytes"`
			Private  dsgapi.Uint64 `json:"private_memory_max_bytes"`
			Arrays   dsgapi.Uint64 `json:"initial_arrays_memory_max_bytes"`
			Tasks    dsgapi.Uint64 `json:"private_pids_max_tasks"`
			Controls struct {
				PID uint32 `json:"pid_max"`
			} `json:"controls"`
		}
		if json.Unmarshal(e.Policy, &policy) != nil {
			return false
		}
		switch e.Asset {
		case "dsga-physical-kernel.json":
			if policy.Profile != k.ProfileID || policy.Release != k.KernelRelease || policy.Artifact != k.KernelArtifactSHA256 ||
				policy.Config != k.KernelConfigSHA256 || policy.Notes != k.KernelNotesSHA256 {
				return false
			}
		case "dsga-kernel-bootstrap.json":
			if policy.Profile != k.ProfileID || policy.Controls.PID != v.CompactBoot.PIDHardLimit {
				return false
			}
		case "dsga-prebootstrap-system.json":
			if policy.Physical != k.ProfileID || policy.System == 0 || policy.System%(64<<10) != 0 ||
				policy.System != v.ResourceLimits.SystemMemoryMaxBytes {
				return false
			}
		case "dsga-normal-split.json":
			// Reject an impossible kernelcore target before submitting a project.
			// Actual present pages and Outside accounting still belong to the Guest.
			limit := v.ResourceLimits.MemoryMaxBytes
			if policy.Physical != k.ProfileID || policy.Private == 0 || policy.Arrays == 0 ||
				policy.Private%(64<<10) != 0 || policy.Arrays%(64<<10) != 0 ||
				policy.Private > limit || policy.Arrays > limit-policy.Private ||
				policy.Tasks == 0 || policy.Tasks >= v.ResourceLimits.PidsMaxTasks {
				return false
			}
			remaining := limit - policy.Private - policy.Arrays
			const counterGap = 4 * 128 * 4096 // resourceguard.compactGuardBudget
			if remaining < counterGap || v.CompactBoot.KernelCoreKiB > (remaining-counterGap)/1024 {
				return false
			}
			if m.ArrayHelper != nil && m.ArrayHelper.Reserve >= policy.Arrays {
				return false
			}
		case "dsga-native-birth.json":
			if policy.Manifest != m.Native {
				return false
			}
		default:
			return false
		}
	}
	return true
}
