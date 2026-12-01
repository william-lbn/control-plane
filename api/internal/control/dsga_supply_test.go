package control

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	"github.com/neondatabase/autoscaling/pkg/dsga/policy"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

func supplyFixture(t *testing.T, version uint32) (createPayload, dsgaCreationPlan) {
	p, plan := genericVMFixture(t, version)
	g := plan.VM.GenericGuest
	g.ProtocolVersion = 2
	g.Supply = &dsgaSupplyProfile{ProtocolVersion: 1, AgentNamespace: "kube-system", AgentServiceAccount: "autoscaler-agent", AgentDaemonSet: "autoscaler-agent", AgentDumpPort: 10300, PlatformNamespace: "neon-control-runtime", QualifierImage: "registry.invalid/qualifier@sha256:" + strings.Repeat("b", 64),
		QualifierServiceAccount: "qualification-issuer", NodeReadClusterRole: "dsga-worker-nodes", ResourceReadHostDirectory: "/run/neon-dsga", ResourceReadSocketName: "resource.sock",
		HostLeases: []dsgaSupplyLease{{"kube-system", "host-117"}, {"kube-system", "host-118"}, {"kube-system", "host-119"}},
		Targets:    []qualificationissuer.QualifiedIntent{{VMMemoryBytes: dsgapi.Uint64(p.MinMem) << 20, NormalMemoryMaxBytes: 128 << 20}, {VMMemoryBytes: dsgapi.Uint64(p.MaxMem) << 20, NormalMemoryMaxBytes: 256 << 20}},
		Automatic: policy.Config{Targets: []policy.Target{{VMMemoryBytes: dsgapi.Uint64(p.MinMem) << 20, Buffers: uint32(plan.Budget.BootstrapBufferBytes / 8192)}, {VMMemoryBytes: dsgapi.Uint64(p.MaxMem) << 20, Buffers: uint32(plan.Budget.MaximumBufferBytes / 8192)}},
			SampleIntervalSeconds: 2, MaximumSampleGapSeconds: 10, GrowWindowSeconds: 4, ShrinkWindowSeconds: 10, CooldownSeconds: 4, RequestDeadlineSeconds: 120, ShrinkThresholdPermille: 200, GrowThresholdPermille: 700, EmergencyThresholdPermille: 900}}
	return p, plan
}

func TestDSGASupplyConfiguredPoolRequiresCompleteLeaseSet(t *testing.T) {
	for _, count := range []int{1, 5, 128} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			input, plan := supplyFixture(t, 17)
			plan.VM.Placement.NodeSelector = map[string]string{core.LabelOSStable: "linux", core.LabelArchStable: "amd64"}
			plan.VM.Placement.AllowedNodeNames = nil
			plan.VM.GenericGuest.Supply.HostLeases = nil
			for i := 0; i < count; i++ {
				name := fmt.Sprintf("node-%d", i)
				plan.VM.Placement.AllowedNodeNames = append(plan.VM.Placement.AllowedNodeNames, name)
				plan.VM.GenericGuest.Supply.HostLeases = append(plan.VM.GenericGuest.Supply.HostLeases, dsgaSupplyLease{Namespace: "platform", Name: "host-" + name})
			}
			if err := plan.validateSupply(input); err != nil {
				t.Fatal(err)
			}
			vm, err := renderDSGAVM(input, plan)
			if err != nil {
				t.Fatal(err)
			}
			vm.UID = "original-vm"
			for _, object := range dsgaSupplyAccess(vm, plan) {
				metadata, ok := object.(metav1.Object)
				if !ok || len(validation.IsDNS1123Subdomain(metadata.GetName())) != 0 {
					t.Fatal("configured pool produced invalid Kubernetes access identity")
				}
			}
			plan.VM.GenericGuest.Supply.HostLeases = plan.VM.GenericGuest.Supply.HostLeases[:count-1]
			if plan.validateSupply(input) == nil {
				t.Fatal("incomplete lease set accepted for frozen placement")
			}
		})
	}
}

func TestDSGASupplyQualificationMatchesFrozenGuestLimits(t *testing.T) {
	_, plan := supplyFixture(t, 17)
	s := plan.VM.supply()
	s.ProtocolVersion = 2
	original := plan.VM.ResourceLimits
	original.PidsMaxTasks, original.AddressSpaceMaxBytes = 128, 1<<30
	original.SystemMemoryMaxBytes, original.OutsideUpperBytes = 16<<20, 32<<20
	qualified := budget.PlatformQualification{
		ProtocolVersion: 1, Incarnation: plan.Incarnation, ReportID: "report", HoldUntilExplicitSettlement: true,
		Identity:    resourceguard.Identity{VMUID: "original-vm", ComputeInstanceID: "compute", GuestBootID: "12345678-1234-1234-1234-123456789abc", CgroupDevice: 1, CgroupInode: 2, SystemCgroupDevice: 1, SystemCgroupInode: 3},
		RunnerBirth: budget.ObjectRef{Name: "runner", UID: "original-birth"}, RootBootstrapSHA256: strings.Repeat("a", 64), RunnerIdentitySHA256: strings.Repeat("b", 64),
		RunnerPodName: "runner", RunnerPodUID: "pod", NodeName: "worker", NodeUID: "original-node",
	}
	for i := range s.Targets {
		intent := &s.Targets[i]
		intent.VMMemoryBytes = dsgapi.Uint64(7+i) << 30
		intent.HugePools = []resourceguard.HugePool{{PageSizeKB: 2048, Pages: dsgapi.Uint64(4 + i*31)}, {PageSizeKB: 1048576}}
		limits, err := intent.GuestHugeCreationTarget(*original)
		if err != nil {
			t.Fatal(err)
		}
		qualified.Targets = append(qualified.Targets, budget.QualifiedTarget{
			VMMemoryBytes: intent.VMMemoryBytes, GuestUsableMemoryBytes: 6 << 30, Limits: limits,
			SystemOutsidePGBytes: 20 << 20, TransitionBytes: 4 << 20, SafetyBytes: 8 << 20,
		})
	}
	if err := plan.matchSupplyQualification(qualified); err != nil {
		t.Fatal("original limits", qualified.Validate(), err)
	}
	// The signed usable floor and the partition inside the same Outside are measured after boot.
	qualified.Targets[0].GuestUsableMemoryBytes--
	qualified.Targets[0].SystemOutsidePGBytes++
	qualified.Targets[0].SafetyBytes--
	if err := plan.matchSupplyQualification(qualified); err != nil {
		t.Fatal("valid independent measurement", err)
	}
	raw, err := json.Marshal(qualified)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*budget.PlatformQualification){
		"extra-target": func(q *budget.PlatformQualification) {
			extra := q.Targets[1]
			extra.VMMemoryBytes += 1 << 30
			q.Targets = append(q.Targets, extra)
		},
		"absent-target": func(q *budget.PlatformQualification) { q.Targets = q.Targets[1:] },
		"normal":        func(q *budget.PlatformQualification) { q.Targets[1].Limits.MemoryMaxBytes++ },
		"two-MiB":       func(q *budget.PlatformQualification) { q.Targets[0].Limits.HugePools[0].Pages++ },
		"one-GiB":       func(q *budget.PlatformQualification) { q.Targets[1].Limits.HugePools[1].Pages++ },
		"omitted-hstate": func(q *budget.PlatformQualification) {
			q.Targets[1].Limits.HugePools = q.Targets[1].Limits.HugePools[:1]
		},
		"pids":          func(q *budget.PlatformQualification) { q.Targets[0].Limits.PidsMaxTasks++ },
		"address-space": func(q *budget.PlatformQualification) { q.Targets[0].Limits.AddressSpaceMaxBytes += 64 << 10 },
		"system-limit":  func(q *budget.PlatformQualification) { q.Targets[0].Limits.SystemMemoryMaxBytes++ },
		"outside-limit": func(q *budget.PlatformQualification) {
			q.Targets[0].Limits.OutsideUpperBytes++
			q.Targets[0].SafetyBytes++
		},
	} {
		t.Run(name, func(t *testing.T) {
			var changed budget.PlatformQualification
			if err := json.Unmarshal(raw, &changed); err != nil {
				t.Fatal(err)
			}
			change(&changed)
			if err := changed.Validate(); err != nil {
				t.Fatal("test requires an independently valid qualification", err)
			}
			if plan.matchSupplyQualification(changed) == nil {
				t.Fatal("accepted a different creation release")
			}
		})
	}
	s.ProtocolVersion = 1
	for i := range s.Targets {
		s.Targets[i].HugePools = nil
	}
	qualified.Targets[0].Limits.HugePools[0].Pages++
	if err := plan.matchSupplyQualification(qualified); err != nil {
		t.Fatal("legacy supply without an explicit SKU pool", err)
	}
}
func TestDSGASupplyCommonReleaseIsFrozenAndIdentitySpecific(t *testing.T) {
	for _, version := range []uint32{17, 18} {
		p, plan := supplyFixture(t, version)
		vm, err := renderDSGAVM(p, plan)
		if err != nil {
			t.Fatal(err)
		}
		if vm.Spec.ServiceAccountName != vm.Name+"-runner" {
			t.Fatal("shared test Runner identity")
		}
		vm.UID = "original-vm"
		vm.ResourceVersion = "1"
		vm.Status.Node = "worker-119"
		frozen := plan.VM.clone()
		plan.VM.GenericGuest.Supply.Automatic.Targets[0].Buffers++
		if reflect.DeepEqual(frozen.GenericGuest.Supply.Automatic, plan.VM.GenericGuest.Supply.Automatic) {
			t.Fatal("policy aliases release")
		}
		plan.VM = frozen
		cm, job, err := dsgaQualificationJob(vm, plan, "original-node", 17)
		if err != nil {
			t.Fatal(err)
		}
		var config qualificationissuer.CollectorConfig
		if json.Unmarshal([]byte(cm.Data["collector.json"]), &config) != nil || config.Binding.VMUID != vm.UID || config.NodeName != "worker-119" || config.PreviousQualification != nil {
			t.Fatal("foreign qualification")
		}
		if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 || job.Spec.Template.Spec.RestartPolicy != core.RestartPolicyNever || job.Spec.Template.Spec.HostPID || job.Spec.Template.Spec.Containers[0].Image != plan.VM.supply().QualifierImage {
			t.Fatal("unsafe Job execution")
		}
		if job.Spec.Template.Spec.Containers[0].Args[0] != "--collect-publish-config" {
			t.Fatal("shell-dependent supply")
		}
		job.UID = "original-job"
		job.ResourceVersion = "1"
		if !sameDSGAQualificationJob(job, job.DeepCopy()) {
			t.Fatal("original Job refused")
		}
		for _, kind := range []string{"image", "node", "retry", "privileged", "extra-volume", "extra-container", "script", "env", "deleted"} {
			t.Run(kind, func(t *testing.T) {
				changed := job.DeepCopy()
				spec := &changed.Spec.Template.Spec
				switch kind {
				case "image":
					spec.Containers[0].Image = "other"
				case "node":
					spec.NodeName = "master"
				case "retry":
					*changed.Spec.BackoffLimit = 1
				case "privileged":
					yes := true
					spec.Containers[0].SecurityContext.Privileged = &yes
				case "extra-volume":
					spec.Volumes = append(spec.Volumes, core.Volume{Name: "untrusted"})
				case "extra-container":
					spec.Containers = append(spec.Containers, core.Container{Name: "untrusted"})
				case "script":
					spec.Containers[0].Command = []string{"/bin/sh"}
				case "env":
					spec.Containers[0].Env = []core.EnvVar{{Name: "UNTRUSTED", Value: "value"}}
				case "deleted":
					now := metav1.Now()
					changed.DeletionTimestamp = &now
				}
				if sameDSGAQualificationJob(changed, job) {
					t.Fatal("altered qualification job accepted")
				}
			})
		}
		objects := dsgaSupplyAccess(vm, plan)
		var runnerRole, qualifierRole *rbac.Role
		for _, obj := range objects {
			if role, ok := obj.(*rbac.Role); ok {
				if role.Name == dsgaRunnerAccount(vm.Name) {
					runnerRole = role
				}
				if role.Name == dsgaRunnerAccount(vm.Name)+"-qualifier" {
					qualifierRole = role
				}
				for _, rule := range role.Rules {
					for _, v := range rule.Verbs {
						if v == "delete" || v == "patch" || v == "*" {
							t.Fatal("excessive write authority")
						}
					}
				}
			}
		}
		if runnerRole == nil || qualifierRole == nil {
			t.Fatal("missing per instance access")
		}
		for _, role := range []*rbac.Role{runnerRole, qualifierRole} {
			for _, rule := range role.Rules {
				if reflect.DeepEqual(rule.Resources, []string{"secrets"}) && !reflect.DeepEqual(rule.ResourceNames, []string{vm.Name + "-config"}) {
					t.Fatal("business credential exposed")
				}
				if reflect.DeepEqual(rule.Verbs, []string{"update"}) && reflect.DeepEqual(rule.Resources, []string{"configmaps"}) && (role == qualifierRole || len(rule.ResourceNames) != 1 || !strings.HasPrefix(rule.ResourceNames[0], "dsga-s-")) {
					t.Fatal("qualification can mutate resources")
				}
			}
		}
	}
}

func TestDSGASupplyAdapterReadsOnlyOriginalConfigAndSQLService(t *testing.T) {
	for _, major := range []uint32{17, 18} {
		p, plan := supplyFixture(t, major)
		vm, err := renderDSGAVM(p, plan)
		if err != nil {
			t.Fatal(err)
		}
		vm.UID = "original-vm"
		prior := dsgaSupplyAccess(vm, plan)
		plan.VM.GenericGuest.Supply.AdapterServiceAccount = "neon-control-adapter"
		if err := plan.VM.supply().validate(); err != nil {
			t.Fatal(err)
		}
		access := dsgaSupplyAccess(vm, plan)
		if len(access) != len(prior)+2 || !reflect.DeepEqual(access[:len(prior)], prior) {
			t.Fatal("original access objects changed")
		}
		role := access[len(prior)].(*rbac.Role)
		binding := access[len(prior)+1].(*rbac.RoleBinding)
		wantRules := []rbac.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{vm.Name + "-config"}, Verbs: []string{"get"}},
			{APIGroups: []string{""}, Resources: []string{"services"}, ResourceNames: []string{vm.Name}, Verbs: []string{"get"}},
		}
		if !reflect.DeepEqual(role.Rules, wantRules) || binding.RoleRef.Name != role.Name || binding.RoleRef.Kind != "Role" ||
			!reflect.DeepEqual(binding.Subjects, []rbac.Subject{{Kind: "ServiceAccount", Name: "neon-control-adapter", Namespace: vm.Namespace}}) {
			t.Fatal("Adapter access is not scoped to the original SQL sources")
		}
		for _, meta := range []metav1.ObjectMeta{role.ObjectMeta, binding.ObjectMeta} {
			if meta.Namespace != vm.Namespace || meta.Labels[dsgaSupplyVMLabel] != string(vm.UID) || len(meta.OwnerReferences) != 1 || meta.OwnerReferences[0].UID != vm.UID {
				t.Fatal("Adapter grant does not follow the original VM lifecycle")
			}
		}
		plan.VM.GenericGuest.Supply.AdapterServiceAccount = "foreign-adapter"
		if err := plan.VM.supply().validate(); err == nil {
			t.Fatal("foreign Adapter identity accepted")
		}
	}
}

func TestDSGASupplyRejectsIncompleteAndOutOfClassRelease(t *testing.T) {
	for _, kind := range []string{"namespace", "image", "host", "targets", "policy", "slot", "maxbuffers", "class", "version"} {
		t.Run(kind, func(t *testing.T) {
			p, plan := supplyFixture(t, 17)
			s := plan.VM.supply()
			switch kind {
			case "namespace":
				s.PlatformNamespace = plan.Namespace
			case "image":
				s.QualifierImage = "image:latest"
			case "host":
				s.HostLeases[1] = s.HostLeases[0]
			case "targets":
				s.Targets[0].NormalMemoryMaxBytes = 0
			case "policy":
				s.Automatic.RequestDeadlineSeconds = 0
			case "slot":
				s.Targets[0].VMMemoryBytes++
			case "maxbuffers":
				s.Automatic.Targets[1].Buffers++
			case "class":
				p.MaxMem += 1024
			case "version":
				plan.VM.GenericGuest.ProtocolVersion = 1
			}
			if plan.validate(p) == nil {
				t.Fatal("invalid automatic supply accepted")
			}
		})
	}
}
func TestDSGASupplyFactsKeepOriginalUIDAndRequireCurrentLease(t *testing.T) {
	ctx, b, _, _, _, _, _, fact := initializationBindingFixture(t, "create_project")
	// fixture has original operation, VM and immutable Config, no real cluster effects.
	v := dsgaSupplyObject{"job", "original-job", "hash"}
	if _, err := b.supplyFact(ctx, "qualification_job", v); err != nil {
		t.Fatal(err)
	}
	if _, err := b.supplyFact(ctx, "qualification_job", v); err != nil {
		t.Fatal(err)
	}
	v.UID = "replacement"
	if _, err := b.supplyFact(ctx, "qualification_job", v); err == nil {
		t.Fatal("replaced original job accepted")
	}
	if _, err := b.server.db.Exec(ctx, "UPDATE dsga_creation_supply_facts SET value='{}'"); err == nil {
		t.Fatal("immutable receipt editable")
	}
	if _, err := b.server.db.Exec(ctx, "UPDATE operations SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1", b.operationID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.supplyFact(context.Background(), "qualification_result", fact); err == nil {
		t.Fatal("expired worker published fact")
	}
}
