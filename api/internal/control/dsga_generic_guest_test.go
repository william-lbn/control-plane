package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
)

func genericGuestFixture(version uint32, budget dsgaBootstrapBudget) *dsgaGenericGuestProfile {
	names := []string{"dsga-physical-kernel.json", "dsga-kernel-bootstrap.json", "dsga-prebootstrap-system.json", "dsga-normal-split.json", "dsga-native-birth.json"}
	entries := []map[string]any{}
	for _, name := range names {
		policy := map[string]any{"protocol_version": 1}
		if name == "dsga-native-birth.json" {
			policy["pg_major"] = version
			policy["max_buffers"] = budget.MaximumBufferBytes / 8192
			policy["startup_buffers"] = budget.BootstrapBufferBytes / 8192
		}
		entries = append(entries, map[string]any{"asset": name, "policy": policy})
	}
	raw, _ := json.Marshal(map[string]any{"protocol_version": 1, "scope": "neon-dsga-policy-templates-v1", "templates": entries})
	return &dsgaGenericGuestProfile{ProtocolVersion: 1, PolicyTemplates: raw}
}
func genericVMFixture(t *testing.T, version uint32) (createPayload, dsgaCreationPlan) {
	p, plan := dsgaVMFixture(t)
	plan.PostgresVersion = version
	plan.NativeBootstrapVersion = 3
	plan.VM = dsgaVMProfileV5Fixture()
	plan.VM.TLSClusterIssuer = ""
	plan.VM.ResourceLimits.SystemMemoryMaxBytes = 64 << 20
	plan.VM.GenericGuest = genericGuestFixture(version, plan.Budget)
	return p, plan
}

// 此处仅验证控制面发行/冻结/投影，模板夹具不是可部署资格；真实模板由发行提供。
func TestDSGAGenericGuestUsesCommonPlanAndOriginalPublicStartup(t *testing.T) {
	for _, version := range []uint32{17, 18} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			p, plan := genericVMFixture(t, version)
			vm, err := renderDSGAVM(p, plan)
			if err != nil {
				t.Fatal(err)
			}
			if len(vm.Spec.Guest.Command) != 0 || len(vm.Spec.Guest.Args) != 0 || len(vm.Spec.Guest.Env) != 0 || len(vm.Spec.Disks) != 0 || vm.Spec.TLS != nil {
				t.Fatal("generic Guest bypassed fixed startup")
			}
			if vm.Spec.DSGABootstrap.ComputeInstanceID != plan.ComputeInstanceID || vm.Spec.DSGABootstrap.Ready || vm.Name == plan.ComputeInstanceID {
				t.Fatal("logical and execution identity conflated")
			}
			files, err := renderDSGABootstrapFiles(p, plan, "original-vm", dsgaRenderFixture())
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 4 || !bytes.Equal(files[resourceguard.PolicyTemplatesSecretKey], plan.VM.GenericGuest.PolicyTemplates) {
				t.Fatal("incomplete or changed original immutable startup")
			}
			var source resourceguard.SourceConfig
			if json.Unmarshal(files[resourceguard.ResourceSecretKey], &source) != nil || source.Config.ExecutionModel != resourceguard.TrustedControllerExecutionModel || !source.Config.SystemCgroup {
				t.Fatal("generic Guest lost original execution model")
			}
			var native map[string]any
			if json.Unmarshal(files["config.json"], &native) != nil || native["compute_ctl_config"].(map[string]any)["tls"] != nil {
				t.Fatal("configuration references unmounted Guest certificate")
			}
			var selection resourceguard.ComputeStartupSelection
			if json.Unmarshal(files[resourceguard.ComputeStartupSecretKey], &selection) != nil || selection.Validate() != nil {
				t.Fatal("original controller cannot select generic startup")
			}
			frozen := plan.VM.clone()
			plan.VM.GenericGuest.PolicyTemplates[0] = '['
			if frozen.GenericGuest.PolicyTemplates[0] != '{' {
				t.Fatal("later release mutation changed frozen template")
			}
		})
	}
}
func TestDSGAGenericGuestRejectsPartialOrForeignRelease(t *testing.T) {
	for _, name := range []string{"missing", "old-profile", "missing-runner-pod-resources", "issuer", "lease-contract", "no-system", "wrong-major", "buffer-drift", "duplicate-asset", "unknown-field"} {
		t.Run(name, func(t *testing.T) {
			p, plan := genericVMFixture(t, 17)
			switch name {
			case "missing":
				plan.VM.GenericGuest = nil
			case "old-profile":
				plan.VM.ProtocolVersion = 3
			case "missing-runner-pod-resources":
				plan.VM.RunnerPodResources = nil
			case "issuer":
				plan.VM.TLSClusterIssuer = "unused-issuer"
			case "lease-contract":
				plan.NativeBootstrapVersion = 2
			case "no-system":
				plan.VM.ResourceLimits.SystemMemoryMaxBytes = 0
			case "wrong-major":
				plan.PostgresVersion = 18
			case "buffer-drift":
				plan.Budget.MaximumBufferBytes -= 8192
			case "duplicate-asset":
				plan.VM.GenericGuest.PolicyTemplates = bytes.ReplaceAll(plan.VM.GenericGuest.PolicyTemplates, []byte("dsga-physical-kernel.json"), []byte("dsga-kernel-bootstrap.json"))
			case "unknown-field":
				plan.VM.GenericGuest.PolicyTemplates = bytes.Replace(plan.VM.GenericGuest.PolicyTemplates, []byte(`"protocol_version":1`), []byte(`"protocol_version":1,"extra":true`), 1)
			}
			if _, err := renderDSGAVM(p, plan); err == nil {
				t.Fatal("invalid generic release accepted")
			}
		})
	}
}
func TestDSGAGenericProjectReservationPreservesFrozenRelease(t *testing.T) {
	for _, version := range []uint32{17, 18} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			f := newDSGAProjectFixture(t)
			catalog := dsgaReleaseCatalogFixture(t)
			for i := range catalog.Releases {
				c := &catalog.Releases[i].Creation
				c.VM.ProtocolVersion = 5
				c.VM.TLSClusterIssuer = ""
				c.VM.ResourceLimits.SystemMemoryMaxBytes = 64 << 20
				c.VM.GenericGuest = genericGuestFixture(c.PostgresVersion, c.Budget)
			}
			setDSGACatalog(t, catalog)
			f.body.PostgresVersion = int(version)
			key := "generic-original-project"
			if response := f.request("creation_admin", key, f.body); response.Code != 202 {
				t.Fatalf("generic project not accepted: status=%d body=%s", response.Code, response.Body.String())
			}
			op, before, xmin := f.reservation(key)
			// 冻结发行后环境目录更换不能改原接受意图。
			for i := range catalog.Releases {
				catalog.Releases[i].Creation.Image = "example.invalid/neon@sha256:" + strings.Repeat("f", 64)
			}
			setDSGACatalog(t, catalog)
			if response := f.request("creation_admin", key, f.body); response.Code != 202 {
				t.Fatal("original idempotent request lost", response.Code)
			}
			next, after, afterXmin := f.reservation(key)
			if next != op || before != after || xmin != afterXmin {
				t.Fatal("retry rewrote original release")
			}
		})
	}
}

func runtime4GuestFixture(t *testing.T, version uint32) (createPayload, dsgaCreationPlan) {
	t.Helper()
	input, plan := supplyFixture(t, version)
	p := plan.VM.GenericGuest
	entries, _, err := p.templates()
	if err != nil {
		t.Fatal(err)
	}
	for i := range entries {
		if entries[i].Asset != "dsga-native-birth.json" {
			continue
		}
		entries[i].Policy, err = json.Marshal(map[string]any{
			"protocol_version": 2, "array_helper_protocol_version": 2, "pg_major": version,
			"startup_buffers": plan.Budget.BootstrapBufferBytes / 8192,
			"max_buffers":     plan.Budget.MaximumBufferBytes / 8192,
			"element_bytes":   [4]uint64{64, 8192, 8, 8},
			"array_provider": resourceguard.NativeArrayProviderPolicy{
				ProtocolVersion: 1, Kind: "hugetlb",
				PageBytes:          [4]uint32{2 << 20, 2 << 20, 2 << 20, 2 << 20},
				MainSharedProvider: "normal", HugetlbShmGroupGID: 70,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	p.PolicyTemplates, err = json.Marshal(map[string]any{
		"protocol_version": 2, "scope": "neon-dsga-policy-templates-v2", "templates": entries,
		"guest_page_pool": resourceguard.GuestPagePoolStagePolicy{
			ProtocolVersion: 1, Scope: resourceguard.GuestPagePoolStageScope, Kind: "hugetlb",
			EarlyPool: "zero", FinalPool: "original-source-limits", Phase: "root-bootstrap-before-pg",
			NormalMemoryExcludesHugeTLB: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return input, plan
}

func TestDSGARuntime4PreflightBlocksPublicationWithoutHugeQualification(t *testing.T) {
	for _, version := range []uint32{17, 18} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			input, plan := runtime4GuestFixture(t, version)
			p := plan.VM.GenericGuest
			if !p.usesRuntime4() || p.validateNative(version, plan.Budget) != nil || p.validateNative(35-version, plan.Budget) == nil {
				t.Fatal("Runtime4 does not bind the original PG major")
			}
			if err := plan.VM.validateResourceBudget(plan.Budget); !errors.Is(err, errDSGARuntime4QualificationUnavailable) {
				t.Fatalf("expected independent HugeTLB qualification for valid static input, got %v", err)
			}
			if _, err := renderDSGAVM(input, plan); err == nil {
				t.Fatal("normal-only issuer cannot create a Runtime4 VM")
			}
			if files, err := renderDSGABootstrapFiles(input, plan, "original-vm", dsgaRenderFixture()); err == nil || files != nil {
				t.Fatal("Runtime4 published original startup files without HugeTLB qualification")
			}
			plan.VM.ResourceLimits.HugePools[0].Pages = 1
			if err := plan.VM.validateResourceBudget(plan.Budget); !errors.Is(err, errDSGACreationPlan) {
				t.Fatalf("under-budget HugeTLB input must fail before qualification, got %v", err)
			}
		})
	}
}

func TestDSGARuntime4PreflightRejectsMissingPoolAndHelperContracts(t *testing.T) {
	_, plan := runtime4GuestFixture(t, 17)
	p := plan.VM.GenericGuest
	original := bytes.Clone(p.PolicyTemplates)
	p.PolicyTemplates = bytes.Replace(original, []byte(`"normal_memory_excludes_hugetlb":true`), []byte(`"normal_memory_excludes_hugetlb":false`), 1)
	if p.usesRuntime4() {
		t.Fatal("Runtime4 accepted overlapping normal and HugeTLB, or a pool with missing terms")
	}
	p.PolicyTemplates = bytes.Replace(original, []byte(`"array_helper_protocol_version":2`), []byte(`"array_helper_protocol_version":1`), 1)
	if p.validateNative(17, plan.Budget) == nil {
		t.Fatal("Runtime4 accepted ABI1 helper")
	}
}

func TestDSGARuntime4QualifiedSupplyUsesOriginalTargets(t *testing.T) {
	for _, major := range []uint32{17, 18} {
		t.Run(fmt.Sprint(major), func(t *testing.T) {
			input, plan := runtime4GuestFixture(t, major)
			p := plan.VM.GenericGuest
			plan.Budget.MaximumBufferBytes = 96 << 20
			p.Supply.Automatic.Targets[len(p.Supply.Automatic.Targets)-1].Buffers = uint32(plan.Budget.MaximumBufferBytes / 8192)
			var envelope map[string]json.RawMessage
			var entries []dsgaGuestPolicyTemplate
			if err := json.Unmarshal(p.PolicyTemplates, &envelope); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(envelope["templates"], &entries); err != nil {
				t.Fatal(err)
			}
			build, err := resourceguard.LookupPhysicalKernelBuild(resourceguard.GuestHugePhysicalKernelProfileID)
			if err != nil {
				t.Fatal(err)
			}
			for i := range entries {
				entry := &entries[i]
				var values map[string]any
				if err = json.Unmarshal(entry.Policy, &values); err != nil {
					t.Fatal(err)
				}
				switch entry.Asset {
				case "dsga-physical-kernel.json":
					encoded, _ := json.Marshal(build)
					if err = json.Unmarshal(encoded, &values); err != nil {
						t.Fatal(err)
					}
				case "dsga-kernel-bootstrap.json":
					values["protocol_version"], values["profile_id"] = 2, build.ProfileID
				case "dsga-prebootstrap-system.json", "dsga-normal-split.json":
					values["physical_profile_id"] = build.ProfileID
				case "dsga-native-birth.json":
					values["max_buffers"] = plan.Budget.MaximumBufferBytes / 8192
					values["scope"], values["page_bytes"] = "neon-native-birth-policy-v2", 4096
					values["element_bytes"] = [4]uint64{64, 8192, 16, 20}
					values["build_manifest_sha256"] = strings.Repeat("a", 64)
					values["array_helper_path"] = "/neonvm/bin/neon-dsga-array-populate"
					values["array_helper_elf_sha256"] = strings.Repeat("b", 64)
					values["array_helper_address_space_max_bytes"] = "4194304"
					values["array_helper_memlock_upper_bytes"] = "4096"
					values["array_helper_reserve_bytes"] = "4096"
				}
				entry.Policy, err = json.Marshal(values)
				if err != nil {
					t.Fatal(err)
				}
			}
			envelope["templates"], err = json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			p.PolicyTemplates, err = json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			p.Supply.ProtocolVersion = 2
			for i := range p.Supply.Targets {
				p.Supply.Targets[i].HugePools = append([]resourceguard.HugePool(nil), plan.VM.ResourceLimits.HugePools...)
				p.Supply.Targets[i].HugePools[0].Pages = 40
			}
			p.Supply.Targets[len(p.Supply.Targets)-1].HugePools[0].Pages = 56
			if err = resourceguard.ValidateGuestHugeCreationTemplates(p.PolicyTemplates); err != nil {
				t.Fatal(err)
			}
			vm, err := renderDSGAVM(input, plan)
			if err != nil {
				t.Fatal(err)
			}
			vm.UID, vm.Status.Node = "original-b3-vm", "worker-119"
			cm, _, err := dsgaQualificationJob(vm, plan, "original-worker", 17)
			if err != nil {
				t.Fatal(err)
			}
			var cfg qualificationissuer.CollectorConfig
			if err = json.Unmarshal([]byte(cm.Data["collector.json"]), &cfg); err != nil || cfg.ProtocolVersion != 3 || len(cfg.Targets[0].HugePools) != 2 || cfg.Targets[0].HugePools[0].Pages != 40 {
				t.Fatal(cfg, err)
			}
			frozen := plan.VM.clone()
			p.Supply.Targets[0].HugePools[0].Pages = 1
			if frozen.supply().Targets[0].HugePools[0].Pages != 40 || plan.VM.validateResourceBudget(plan.Budget) == nil {
				t.Fatal("frozen SKU alias or undersized four-array target")
			}
			plan.VM = frozen
			plan.VM.GenericGuest.PolicyTemplates = bytes.Replace(plan.VM.GenericGuest.PolicyTemplates, []byte(build.KernelNotesSHA256), []byte(strings.Repeat("c", 64)), 1)
			if _, _, err = dsgaQualificationJob(vm, plan, "original-worker", 17); err == nil {
				t.Fatal("foreign kernel obtained a B3 qualification job")
			}
		})
	}
}
