package control

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
)

func queuedQualifier(t *testing.T, major uint32) *batch.Job {
	t.Helper()
	input, plan := supplyFixture(t, major)
	vm, err := renderDSGAVM(input, plan)
	if err != nil {
		t.Fatal(err)
	}
	vm.UID, vm.ResourceVersion, vm.Status.Node = "original-vm", "1", "worker-119"
	_, j, err := dsgaQualificationJob(vm, plan, "original-node", 17)
	if err != nil {
		t.Fatal(err)
	}
	j.UID, j.ResourceVersion = "original-job", "2"
	return j
}

func assertBoundedQualifier(t *testing.T, j *batch.Job) {
	t.Helper()
	s, p := j.Spec, j.Spec.Template.Spec
	if s.ActiveDeadlineSeconds == nil || p.ActiveDeadlineSeconds == nil || *s.ActiveDeadlineSeconds != dsgaQualifierPodDeadlineSeconds ||
		*p.ActiveDeadlineSeconds != dsgaQualifierPodDeadlineSeconds || s.ActiveDeadlineSeconds == p.ActiveDeadlineSeconds ||
		s.BackoffLimit == nil || *s.BackoffLimit != 0 || p.RestartPolicy != core.RestartPolicyNever {
		t.Fatal("queue, execution and no-replay boundaries must hold independently")
	}
}

func TestDSGAQualificationDeadlineIncludesPlacement(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		assertBoundedQualifier(t, queuedQualifier(t, pg))
	}
}

func TestDSGACacheQualificationDeadlineIncludesPlacement(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		input, fixture := cacheSupplyFixture(t, pg)
		profile := dsgaCreationPolicy{FlavorID: "fixed-cache", PostgresVersion: pg,
			NativeBootstrapVersion: fixture.NativeBootstrapVersion, Namespace: fixture.Namespace,
			MemorySlotBytes: fixture.MemorySlotBytes, Image: fixture.Image, Budget: fixture.Budget,
			VM: fixture.VM, Storage: fixture.Storage, RetainedCatalog: true}
		plan, err := newDSGACreationPlan(input, profile, time.Unix(1700000000, 0))
		if err != nil {
			t.Fatal(err)
		}
		plan.Credentials = fixture.Credentials
		vm, err := renderDSGAVM(input, plan)
		if err != nil {
			t.Fatal(err)
		}
		vm.UID, vm.Status.Node = "original-vm", "worker-119"
		instance := dsgapi.Instance{VMUID: string(vm.UID), ComputeInstanceID: plan.ComputeInstanceID, PGBootID: 17}
		base := budget.QualificationSource{Claim: budget.ObjectRef{Name: "base", UID: "original-base-uid"}, SHA256: strings.Repeat("a", 64)}
		_, job, err := dsgaCacheQualificationJob(vm, plan, "original-node", instance, base)
		if err != nil {
			t.Fatal(err)
		}
		assertBoundedQualifier(t, job)
	}
}

func frozenQualifierBytes(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDSGAQualificationDeadlineLostReplyKeepsIdentity(t *testing.T) {
	want := queuedQualifier(t, 17)
	actual := want.DeepCopy()
	off := false
	actual.Spec.Suspend = &off
	matched, ref, err := bindDSGAQualificationJob(actual, want, nil)
	if err != nil || matched != want || ref.UID != string(actual.UID) || ref.Name != actual.Name || ref.SHA256 == "" {
		t.Fatalf("new contract: %v", err)
	}
	prior := frozenQualifierBytes(t, ref)
	actual.ResourceVersion = "3"
	_, again, err := bindDSGAQualificationJob(actual, want, prior)
	if err != nil || again != ref {
		t.Fatalf("recorded contract: %v", err)
	}
	actual.UID = "replacement"
	if _, _, err = bindDSGAQualificationJob(actual, want, prior); !errors.Is(err, errDSGACreationIdentity) {
		t.Fatal("replacement accepted")
	}
}

func TestDSGAQualificationDeadlineNoUnrecordedDowngrade(t *testing.T) {
	want := queuedQualifier(t, 18)
	_, ref, err := bindDSGAQualificationJob(want, want, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*batch.Job){
		func(j *batch.Job) { j.Spec.ActiveDeadlineSeconds = nil },
		func(j *batch.Job) { j.Spec.Template.Spec.ActiveDeadlineSeconds = nil },
		func(j *batch.Job) {
			j.Spec.ActiveDeadlineSeconds = nil
			j.Spec.Template.Spec.ActiveDeadlineSeconds = nil
		},
		func(j *batch.Job) { *j.Spec.ActiveDeadlineSeconds++ },
		func(j *batch.Job) { *j.Spec.Template.Spec.ActiveDeadlineSeconds-- },
		func(j *batch.Job) { yes := true; j.Spec.Suspend = &yes },
		func(j *batch.Job) { *j.Spec.BackoffLimit++ },
		func(j *batch.Job) { j.Spec.Template.Spec.NodeSelector["kubernetes.io/hostname"] = "other" },
	} {
		actual := want.DeepCopy()
		change(actual)
		for _, prior := range [][]byte{nil, frozenQualifierBytes(t, ref)} {
			if _, _, err := bindDSGAQualificationJob(actual, want, prior); !errors.Is(err, errDSGACreationIdentity) {
				t.Fatal("downgraded execution accepted")
			}
		}
	}
}

func TestDSGAQualificationDeadlineRecoversOnlyFrozenContracts(t *testing.T) {
	want := queuedQualifier(t, 17)
	for _, jobOnly := range []bool{false, true} {
		old := want.DeepCopy()
		if jobOnly {
			old.Spec.Template.Spec.ActiveDeadlineSeconds = nil
		} else {
			old.Spec.ActiveDeadlineSeconds = nil
		}
		ref := dsgaSupplyObject{old.Name, string(old.UID), managedSQLDigest(frozenQualifierBytes(t, old.Spec.Template.Spec))}
		prior := frozenQualifierBytes(t, ref)
		matched, got, err := bindDSGAQualificationJob(old, want, prior)
		if err != nil || got != ref || !sameDSGAQualificationJob(old, matched) {
			t.Fatalf("cannot resume recorded job: %v", err)
		}
		if _, _, err := bindDSGAQualificationJob(want, want, prior); !errors.Is(err, errDSGACreationIdentity) {
			t.Fatal("recorded execution was rewritten")
		}
		ref.UID = "other"
		if _, _, err := bindDSGAQualificationJob(old, want, frozenQualifierBytes(t, ref)); !errors.Is(err, errDSGACreationIdentity) {
			t.Fatal("foreign legacy proof accepted")
		}
	}
}

func TestDSGAQualificationDeadlineDoesNotAuthorizeReplay(t *testing.T) {
	job, pod := stoppedQualificationFixture()
	j, p := int64(dsgaQualifierPodDeadlineSeconds), int64(dsgaQualifierPodDeadlineSeconds)
	job.Spec.ActiveDeadlineSeconds = &j
	job.Spec.Template.Spec.ActiveDeadlineSeconds = &p
	if !isDSGAExpiredQualificationJob(job) || dsgaQualificationStoppedWithoutImage(job, pod) {
		t.Fatal("a queue deadline by itself cannot authorize a second publication")
	}
}
