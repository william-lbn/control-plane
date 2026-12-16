package control

import (
	"errors"
	"strings"
	"testing"

	"github.com/neondatabase/autoscaling/pkg/dsga/budgetclaims"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func stoppedQualificationFixture() (*batch.Job, *core.Pod) {
	const node = "worker-117"
	const image = "registry.invalid/qualifier@sha256:original"
	controller, started := true, false
	now := metav1.Now()
	job := &batch.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "original-job", Namespace: "neon-control-runtime", UID: "original-job-uid"},
		Spec: batch.JobSpec{Template: core.PodTemplateSpec{Spec: core.PodSpec{
			NodeSelector: map[string]string{"kubernetes.io/hostname": node},
			Containers:   []core.Container{{Name: "qualifier", Image: image}},
		}}},
		Status: batch.JobStatus{Failed: 1, Conditions: []batch.JobCondition{
			{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "DeadlineExceeded"},
		}},
	}
	pod := &core.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "original-pod", Namespace: job.Namespace, UID: "original-pod-uid", DeletionTimestamp: &now,
			Labels: map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)},
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &controller},
			},
		},
		Spec: core.PodSpec{NodeName: node, Containers: []core.Container{{Name: "qualifier", Image: image}}},
		Status: core.PodStatus{Phase: core.PodFailed, ContainerStatuses: []core.ContainerStatus{
			{Name: "qualifier", Started: &started, State: core.ContainerState{
				Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "ContainerStatusUnknown"},
			}},
		}},
	}
	return job, pod
}

func TestDSGAQualificationRetryRequiresOriginalTerminalUnstartedPod(t *testing.T) {
	job, pod := stoppedQualificationFixture()
	if !dsgaQualificationStoppedWithoutImage(job, pod) {
		t.Fatal("original failed image pull was not recoverable")
	}
	cases := map[string]func(*batch.Job, *core.Pod){
		"job-not-terminal": func(j *batch.Job, _ *core.Pod) { j.Status.Conditions[0].Type = batch.JobFailureTarget },
		"active":           func(j *batch.Job, _ *core.Pod) { j.Status.Active = 1 },
		"success":          func(j *batch.Job, _ *core.Pod) { j.Status.Succeeded = 1 },
		"foreign-owner":    func(_ *batch.Job, p *core.Pod) { p.OwnerReferences[0].UID = "replacement" },
		"foreign-node":     func(_ *batch.Job, p *core.Pod) { p.Spec.NodeName = "worker-119" },
		"foreign-image":    func(_ *batch.Job, p *core.Pod) { p.Spec.Containers[0].Image = "other" },
		"pulled-image":     func(_ *batch.Job, p *core.Pod) { p.Status.ContainerStatuses[0].ImageID = "digest" },
		"ran": func(_ *batch.Job, p *core.Pod) {
			p.Status.ContainerStatuses[0].State.Terminated.StartedAt = metav1.Now()
		},
		"previous-run": func(_ *batch.Job, p *core.Pod) {
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated = &core.ContainerStateTerminated{}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			changedJob, changedPod := job.DeepCopy(), pod.DeepCopy()
			mutate(changedJob, changedPod)
			if dsgaQualificationStoppedWithoutImage(changedJob, changedPod) {
				t.Fatal("unconfirmed old execution was admitted")
			}
		})
	}
}

func TestDSGAQualificationRetryPreservesPreviouslyPublishedClaim(t *testing.T) {
	job, pod := stoppedQualificationFixture()
	const ns, vmUID, next = "neon", "original-vm-uid", "original-job-r1"
	claim := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "dsga-q-original", Namespace: ns,
		Labels:          map[string]string{budgetclaims.ClaimLabel: budgetclaims.QualificationKind},
		OwnerReferences: []metav1.OwnerReference{{Name: "original-vm", UID: vmUID}},
	}}
	if _, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(pod, claim), ns, vmUID, job, next, qualificationFailureFact{}); !errors.Is(err, errDSGAQualificationUnconfirmed) {
		t.Fatalf("existing claim should prevent retry: %v", err)
	}
	claim.OwnerReferences[0].UID = "unrelated-vm"
	got, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(pod, claim), ns, vmUID, job, next, qualificationFailureFact{})
	if err != nil || got != (dsgaQualificationRetry{JobUID: job.UID, PodUID: pod.UID, VMUID: vmUID, NextJob: next}) {
		t.Fatalf("unrelated claim should allow scoped retry: %#v, %v", got, err)
	}
	if _, err = checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(), ns, vmUID, job, next, qualificationFailureFact{}); !errors.Is(err, errDSGAQualificationUnconfirmed) {
		t.Fatalf("missing original Pod should prevent retry: %v", err)
	}
}

func TestDSGAQualificationJobKeepsOriginalDeadlineContract(t *testing.T) {
	original, _ := stoppedQualificationFixture()
	original.ResourceVersion = "42"
	original.Spec.Template.Spec.RestartPolicy = core.RestartPolicyNever
	deadline := int64(dsgaQualifierPodDeadlineSeconds)
	original.Spec.ActiveDeadlineSeconds = &deadline
	current := original.DeepCopy()
	current.Spec.ActiveDeadlineSeconds = nil
	current.Spec.Template.Spec.ActiveDeadlineSeconds = &deadline

	for _, job := range []*batch.Job{original, current} {
		matched, ok := matchDSGAQualificationJob(job, current)
		if !ok || !sameDSGAQualificationJob(job, matched) {
			t.Fatal("could not resume the original frozen job deadline contract")
		}
	}
	shifted := int64(dsgaQualifierPodDeadlineSeconds + 1)
	changed := current.DeepCopy()
	changed.Spec.Template.Spec.ActiveDeadlineSeconds = &shifted
	if _, ok := matchDSGAQualificationJob(changed, current); ok {
		t.Fatal("an unrelated deadline change matched the frozen Job")
	}
	changed = original.DeepCopy()
	changed.Spec.Template.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": "worker-119"}
	if _, ok := matchDSGAQualificationJob(changed, current); ok {
		t.Fatal("compatibility changed the recorded target Node")
	}
}

func TestDSGAQualificationRetryRequiresPodDeadlineWithNoExecution(t *testing.T) {
	job, pod := stoppedQualificationFixture()
	deadline := int64(dsgaQualifierPodDeadlineSeconds)
	job.Spec.Template.Spec.ActiveDeadlineSeconds = &deadline
	job.Status.Conditions[0].Reason = batch.JobReasonBackoffLimitExceeded
	pod.DeletionTimestamp = nil
	pod.Status.Reason = "DeadlineExceeded"
	if !dsgaQualificationStoppedWithoutImage(job, pod) {
		t.Fatal("terminal kubelet deadline with no container execution was not recoverable")
	}
	pod.Status.Reason = "Evicted"
	if dsgaQualificationStoppedWithoutImage(job, pod) {
		t.Fatal("a different Pod failure is not no-execution proof")
	}
	pod.Status.Reason = "DeadlineExceeded"
	pod.Status.ContainerStatuses[0].ContainerID = "containerd://started"
	if dsgaQualificationStoppedWithoutImage(job, pod) {
		t.Fatal("a prior runtime allocation is not no-execution proof")
	}
}

func TestDSGAQualificationRetryUsesExactGuestRootPrepublicationFailure(t *testing.T) {
	job, pod := stoppedQualificationFixture()
	const ns, vm, next = "neon", "original-vm-uid", "original-job-r1"
	zero := int32(0)
	job.Spec.BackoffLimit = &zero
	job.Status.Conditions[0].Reason = batch.JobReasonBackoffLimitExceeded
	digest := strings.Repeat("a", 64)
	image := "registry.invalid/qualifier@sha256:" + digest
	job.Spec.Template.Spec.Containers[0].Image = image
	pod.Spec.Containers[0].Image = image
	pod.Spec.RestartPolicy = core.RestartPolicyNever
	pod.DeletionTimestamp = nil
	state := &pod.Status.ContainerStatuses[0]
	state.ContainerID = "containerd://original"
	state.ImageID = image
	state.State.Terminated = &core.ContainerStateTerminated{
		ContainerID: state.ContainerID, ExitCode: 1, StartedAt: metav1.Now(), FinishedAt: metav1.Now(),
	}
	fact := qualificationFailureFact{JobUID: job.UID, PodUID: pod.UID,
		qualificationFailureView: qualificationFailureView{"collection_gather_guest_root", "unconfirmed", "qualifier_log"}}
	got, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(pod), ns, vm, job, next, fact)
	if err != nil || got != (dsgaQualificationRetry{JobUID: job.UID, PodUID: pod.UID, VMUID: vm, NextJob: next}) {
		t.Fatalf("original pre-publication failure rejected: %+v %v", got, err)
	}
	// A running image rules out the no-execution fallback. Neither a
	// recognized hard rejection nor a legacy reader's opaque failure can retry.
	for _, view := range []qualificationFailureView{
		{"collection_gather_guest_huge_root", "guest_huge_physical_source_required", "qualifier_log"},
		{"collection_gather_guest_huge_root", "guest_huge_physical_source_required", "qualifier_termination"},
		{"qualification_job", "job_failed", "detail_unavailable"},
	} {
		rejected := fact
		rejected.qualificationFailureView = view
		if _, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(pod), ns, vm, job, next, rejected); !errors.Is(err, errDSGAQualificationUnconfirmed) {
			t.Errorf("hard or unrecognized HugeTLB failure retried: %s", view.Evidence)
		}
	}
	for _, reason := range []string{"root_discovery_owner_unavailable", "root_resource_busy", "root_resource_service_unavailable"} {
		nextFact := fact
		nextFact.Reason = reason
		if _, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(pod), ns, vm, job, next, nextFact); err != nil {
			t.Errorf("transient %s: %v", reason, err)
		}
	}
	for _, reason := range []string{"root_discovery_wire", "root_resource_schema", "root_resource_owner_mismatch", "root_discovery_socket_identity", "root_resource_http_status"} {
		nextFact := fact
		nextFact.Reason = reason
		if _, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(pod), ns, vm, job, next, nextFact); !errors.Is(err, errDSGAQualificationUnconfirmed) {
			t.Errorf("nontransient %s accepted", reason)
		}
	}
	cases := map[string]func(*batch.Job, *core.Pod, *qualificationFailureFact){
		"uncertain publication": func(_ *batch.Job, _ *core.Pod, f *qualificationFailureFact) {
			f.Stage = "publication_unconfirmed"
		},
		"forbidden read": func(_ *batch.Job, _ *core.Pod, f *qualificationFailureFact) {
			f.Reason = "forbidden"
		},
		"ambiguous execution": func(j *batch.Job, _ *core.Pod, _ *qualificationFailureFact) { j.Status.Failed++ },
		"replacement pod":     func(_ *batch.Job, p *core.Pod, _ *qualificationFailureFact) { p.UID = "other-pod" },
		"unverified image": func(_ *batch.Job, p *core.Pod, _ *qualificationFailureFact) {
			p.Status.ContainerStatuses[0].ImageID = "sha256:" + strings.Repeat("b", 64)
		},
		"missing terminal fact": func(_ *batch.Job, p *core.Pod, _ *qualificationFailureFact) {
			p.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.Time{}
		},
	}
	for name, alter := range cases {
		t.Run(name, func(t *testing.T) {
			j, p, f := job.DeepCopy(), pod.DeepCopy(), fact
			alter(j, p, &f)
			if _, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(p), ns, vm, j, next, f); !errors.Is(err, errDSGAQualificationUnconfirmed) {
				t.Fatalf("unconfirmed recovery admitted: %v", err)
			}
		})
	}
	claim := &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "original-claim", Namespace: ns,
		Labels:          map[string]string{budgetclaims.ClaimLabel: budgetclaims.QualificationKind},
		OwnerReferences: []metav1.OwnerReference{{Name: "original-vm", UID: vm}},
	}}
	if _, err := checkDSGAQualificationRetry(t.Context(), fake.NewSimpleClientset(pod, claim), ns, vm, job, next, fact); !errors.Is(err, errDSGAQualificationUnconfirmed) {
		t.Fatalf("a recorded claim must retain the original publication responsibility: %v", err)
	}
}
