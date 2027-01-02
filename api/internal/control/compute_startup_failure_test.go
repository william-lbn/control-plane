package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPersistedStartupFailureRequiresBoundTerminalEvidence(t *testing.T) {
	const uid = "1542ff49-6086-4d39-b36e-85898a6b10bd"
	const msg = `{"version":1,"pod_uid":"` + uid + `","container":"runner","container_index":0,"exit_code":1,"signal":0,"stage":"qemuRun","code":"failed"}`
	vm := &vmv1.VirtualMachine{}
	vm.UID = "vm"
	vm.Generation = 7
	vm.Status.Phase = vmv1.VmFailed
	vm.Status.PodName = "runner"
	cond := metav1.Condition{Type: "RunnerFailure", Reason: "RunnerFailed", Status: metav1.ConditionTrue, ObservedGeneration: vm.Generation, Message: msg}
	vm.Status.Conditions = []metav1.Condition{cond}
	for _, id := range []string{uid, ""} {
		if got := persistedStartupFailure(vm, id); got != "runner_vm_start_failed" {
			t.Fatalf("lost terminal stage: %q", got)
		}
	}
	if persistedStartupFailure(vm, "different") != "" {
		t.Fatal("replaced Pod")
	}
	for _, bad := range []string{
		msg[:len(msg)-1], msg[:len(msg)-1] + `,"code":"failed"}`,
		msg[:len(msg)-1] + `,"reason":"private"}`,
		strings.Replace(msg, uid, "invalid", 1), strings.Replace(msg, "qemuRun", "private", 1),
		strings.Replace(msg, `"version":1`, `"version":2`, 1),
		strings.Replace(msg, `"exit_code":1`, `"exit_code":0`, 1),
		strings.Replace(msg, "failed", "secret", 1), strings.Repeat("x", 4097),
	} {
		vm.Status.Conditions[0].Message = bad
		if persistedStartupFailure(vm, "") != "" {
			t.Fatal("untrusted failure")
		}
	}
	vm.Status.Conditions = []metav1.Condition{cond, cond}
	if persistedStartupFailure(vm, "") != "" {
		t.Fatal("ambiguous snapshot")
	}
	vm.Status.Conditions = []metav1.Condition{cond}
	vm.Generation++
	if persistedStartupFailure(vm, "") != "" {
		t.Fatal("stale snapshot")
	}
	vm.Generation--
	vm.Status.Phase = "Running"
	if persistedStartupFailure(vm, "") != "" {
		t.Fatal("non-failed VM")
	}
}

func TestReadinessDetailsStayInWorker(t *testing.T) {
	for _, phase := range []string{"Failed", "Running", "internal-phase\nsecret"} {
		err := vmWaitError{phase: phase, runnerReason: "runner_vm_start_failed", cause: fmt.Errorf("private value: %w", context.DeadlineExceeded)}
		if got := err.Error(); got != "Compute could not start. If you need help, share the operation ID with support." {
			t.Fatalf("unexpected public error %q", got)
		}
		raw, e := json.Marshal(err)
		if e != nil || string(raw) != "{}" {
			t.Fatal("diagnostics exported")
		}
		var typed vmWaitError
		if !errors.As(fmt.Errorf("step: %w", err), &typed) || typed.runnerReason != err.runnerReason || typed.phase != phase ||
			!errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("lost internal classification")
		}
	}
}

func TestNativeStartupMessagePreservesWorkerCause(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, errDSGAQualificationJobFailed, errDSGAQualificationUnconfirmed, errDSGANativeConfigure} {
		failure := nativeInitializationError{cause: fmt.Errorf("private value: %w", cause)}
		err := fmt.Errorf("confirm_native_initialization: %w", failure)
		if !errors.Is(err, cause) || dsgaInitializationFailureReason(err) != dsgaInitializationFailureReason(cause) {
			t.Fatal("worker lost the original failure")
		}
		if text, ok := startupFailureMessage(err, "inspect private logs"); !ok || text != startupMessage || failure.Error() != text {
			t.Fatal("internal detail reached the public message")
		}
		if raw, err := json.Marshal(failure); err != nil || string(raw) != "{}" {
			t.Fatal("exported private detail")
		}
	}
	if text, ok := startupFailureMessage(vmWaitError{phase: "Failed"}, "timeout"); !ok || text != startupMessage {
		t.Fatal("VM wait lost the public startup message")
	}
	for _, other := range []error{nil, context.DeadlineExceeded, errDSGAQualificationJobFailed} {
		if text, ok := startupFailureMessage(other, "original"); ok || text != "original" {
			t.Fatal("changed an unrelated operation")
		}
	}
}

func TestWorkerStartupPhaseIsBounded(t *testing.T) {
	if startupPhase("Failed") != "Failed" || startupPhase("Pending") != "Pending" {
		t.Fatal("lost phase")
	}
	for _, v := range []string{"", "kube-event", "Running\nsecret", strings.Repeat("a", 4096)} {
		if startupPhase(v) != "unknown" {
			t.Fatal("untrusted phase")
		}
	}
}

func TestComputePlacementUsesOnlyConfirmedDeadline(t *testing.T) {
	wait := vmWaitError{phase: "Pending", runnerReason: "runner_unschedulable", cause: fmt.Errorf("internal tenant data: %w", context.DeadlineExceeded)}
	err := fmt.Errorf("wait_neonvm_running: %w", wait)
	got, ok := startupFailureMessage(err, "private message")
	if !ok || got != placementMessage || strings.Contains(got, "internal") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unsafe or unclassified response: %q", got)
	}
}

func TestComputePlacementRejectsUnconfirmedReports(t *testing.T) {
	for _, update := range []func(*vmWaitError){
		func(e *vmWaitError) { e.phase = "Running" },
		func(e *vmWaitError) { e.phase = "Failed" },
		func(e *vmWaitError) { e.phase = "" },
		func(e *vmWaitError) { e.cause = context.Canceled },
		func(e *vmWaitError) { e.cause = errors.New("private upstream failure") },
		func(e *vmWaitError) { e.runnerReason = "runner_identity_unconfirmed" },
		func(e *vmWaitError) { e.runnerReason = "runner_image_pull_pending" },
	} {
		wait := vmWaitError{phase: "Pending", runnerReason: "runner_unschedulable", cause: context.DeadlineExceeded}
		update(&wait)
		if got, ok := startupFailureMessage(wait, "private message"); !ok || got != startupMessage {
			t.Fatal(got)
		}
	}
}
