package control

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

// Use the same API release as the fixed pilot. Do not invoke a client or a
// handler. The test only exercises projection and reservation calculations.
func compactPilotInput(t *testing.T, pg uint32) (computePilot, dsgaProjectPolicy, dsgaProjectPolicy) {
	t.Helper()
	raw, err := os.ReadFile("testdata/qualified_birth/fixed-pg" + strconv.Itoa(int(pg)) + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog dsgaRuntimeCatalog
	if decodeDSGAObject(raw, &catalog) != nil {
		t.Fatal("catalog")
	}
	var base dsgaProjectPolicy
	for _, row := range catalog.Releases {
		if row.Creation.PostgresVersion == pg && row.DefaultFlavor && row.Creation.FlavorID == "standard" {
			base = row
		}
	}
	if base.Creation.VM.Placement == nil {
		t.Fatal("original placement")
	}
	nodes := base.Creation.VM.Placement.AllowedNodeNames
	s := base.Creation.VM.supply()
	for i, name := range nodes {
		s.HostLeases[i] = dsgaSupplyLease{Namespace: base.Creation.Namespace, Name: "neon-dsga-host-" + name}
	}
	input, plan := compactVMFixture(t, pg)
	trial := base
	trial.DefaultFlavor = false
	trial.ComputeSizing = nil
	trial.Bounds = createBounds{input.MinCPU, input.MaxCPU, input.MinMem, input.MaxMem}
	c := &trial.Creation
	c.FlavorID, c.Budget, c.MemorySlotBytes = plan.FlavorID, plan.Budget, plan.MemorySlotBytes
	c.VM = base.Creation.VM.clone()
	v := &c.VM
	v.ProtocolVersion, v.RuntimeContractVersion = plan.VM.ProtocolVersion, plan.VM.RuntimeContractVersion
	v.CompactBoot, v.ResourceLimits, v.RunnerPodResources = plan.VM.CompactBoot, plan.VM.ResourceLimits, plan.VM.RunnerPodResources
	v.GenericGuest.PostgresBirth = plan.VM.GenericGuest.PostgresBirth
	v.supply().Targets, v.supply().Automatic = plan.VM.supply().Targets, plan.VM.supply().Automatic
	reference := func(previous, token string) string {
		return strings.Split(previous, "@")[0] + "@sha256:" + strings.Repeat(token, 64)
	}
	c.Image = reference(c.Image, "4")
	v.KernelImage = reference(v.KernelImage, "5")
	m := &compactPilotMaterial{Release: strings.Repeat("1", 64), Assembly: strings.Repeat("2", 64),
		Native: strings.Repeat("3", 64), Guest: c.Image, Kernel: v.KernelImage}
	p := computePilot{Compact: m, Version: compactPilotVersion, Namespace: c.Namespace, Region: trial.Region,
		PG: pg, Flavor: c.FlavorID, Bounds: trial.Bounds, Nodes: nodes, Actor: "actor", Organization: "org", Key: "pilot-" + strings.Repeat("a", 32)}
	p.Project = p.ordinaryInput().ProjectID
	ref := resourceguard.CompactKernelForPolicy(v.CompactBoot)
	var doc map[string]any
	if err = json.Unmarshal(v.GenericGuest.PolicyTemplates, &doc); err != nil {
		t.Fatal(err)
	}
	for _, item := range doc["templates"].([]any) {
		entry := item.(map[string]any)
		r := entry["policy"].(map[string]any)
		switch entry["asset"] {
		case "dsga-physical-kernel.json":
			r["profile_id"], r["kernel_release"] = ref.ProfileID, ref.KernelRelease
			r["kernel_artifact_sha256"], r["kernel_config_sha256"], r["kernel_notes_sha256"] = ref.KernelArtifactSHA256, ref.KernelConfigSHA256, ref.KernelNotesSHA256
		case "dsga-kernel-bootstrap.json":
			r["profile_id"] = ref.ProfileID
			r["controls"].(map[string]any)["pid_max"] = v.CompactBoot.PIDHardLimit
		case "dsga-prebootstrap-system.json":
			r["physical_profile_id"] = ref.ProfileID
			r["boot_memory_upper_bytes"] = v.ResourceLimits.SystemMemoryMaxBytes
		case "dsga-normal-split.json":
			r["physical_profile_id"] = ref.ProfileID
			r["private_memory_max_bytes"] = "134217728"
			r["initial_arrays_memory_max_bytes"] = "134217728"
		case "dsga-native-birth.json":
			r["build_manifest_sha256"] = m.Native
			r["max_buffers"], r["startup_buffers"] = c.Budget.MaximumBufferBytes/8192, c.Budget.BootstrapBufferBytes/8192
		}
	}
	v.GenericGuest.PolicyTemplates = ordinaryBytes(t, doc)
	return p, base, trial
}

func TestCompactPilotUsesOriginalAuthority(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		p, base, trial := compactPilotInput(t, pg)
		if !p.compactProjection(base, trial) || pilotProjection(base, trial) {
			t.Fatalf("PG%d Compact projection or separation from original fixed trial", pg)
		}
		frozen, err := p.pilotFrozen(trial)
		if err != nil || !sameOrdinaryPolicy(frozen, trial.Creation) {
			t.Fatalf("PG%d frozen projection: %v", pg, err)
		}
		old := p
		old.Version = "neon-compute-pilot/v1"
		if old.validPilotSelection() {
			t.Fatal("old approval accepted Compact credentials")
		}
		p.Compact = nil
		if p.validPilotSelection() {
			t.Fatal("missing material")
		}
	}
}

func TestCompactPilotRejectsIdentityDrift(t *testing.T) {
	for _, field := range []string{"template", "source", "guest", "budget", "issuer", "lease", "secret", "runner", "kernel", "birth", "pg", "placement"} {
		p, base, trial := compactPilotInput(t, 17)
		v := &trial.Creation.VM
		switch field {
		case "template":
			data := v.GenericGuest.PolicyTemplates
			v.GenericGuest.PolicyTemplates = bytes.Replace(data, []byte("array_helper_path"), []byte("changed_helper_path"), 1)
		case "source":
			p.Compact.Release = p.Compact.Assembly
		case "guest":
			trial.Creation.Image = base.Creation.Image
		case "budget":
			v.RunnerPodResources.MemoryRequestBytes--
		case "issuer":
			v.supply().QualifierImage = v.KernelImage
		case "lease":
			v.supply().HostLeases[0].Name = "other"
		case "secret":
			trial.Creation.Storage.CredentialNamespace = "other"
		case "runner":
			v.RunnerImage = v.KernelImage
		case "kernel":
			v.CompactBoot.KernelSHA256 = strings.Repeat("9", 64)
		case "birth":
			v.GenericGuest.PostgresBirth = nil
		case "pg":
			p.PG = 18
		case "placement":
			v.Placement.AllowedNodeNames[0] = "different"
		}
		if p.compactProjection(base, trial) {
			t.Fatal("accepted drift", field)
		}
	}
}
