package control

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	"github.com/neondatabase/autoscaling/pkg/api/runnerdiagnostic"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Match the controller's versioned snapshot exactly. This is diagnostic only.
// Never infer a host release, a QEMU signal, or the cause of a timeout from it.
type startupFailureSnapshot struct {
	Version        int                    `json:"version"`
	PodUID         string                 `json:"pod_uid"`
	Container      string                 `json:"container"`
	ContainerIndex int                    `json:"container_index"`
	ExitCode       int32                  `json:"exit_code"`
	Signal         int32                  `json:"signal"`
	Stage          runnerdiagnostic.Stage `json:"stage"`
	Code           runnerdiagnostic.Code  `json:"code"`
}

// Only called on the VM returned by originalCompute. An empty podUID is
// permitted only after the API confirmed that the named Pod is gone.
func persistedStartupFailure(vm *vmv1.VirtualMachine, podUID string) string {
	if vm == nil || vm.UID == "" || vm.Generation <= 0 || vm.DeletionTimestamp != nil || vm.Status.Phase != vmv1.VmFailed || vm.Status.PodName == "" {
		return ""
	}
	var found *metav1.Condition
	for i := range vm.Status.Conditions {
		c := &vm.Status.Conditions[i]
		if c.Type != "RunnerFailure" {
			continue
		}
		if found != nil {
			return ""
		}
		found = c
	}
	if found == nil || found.Status != metav1.ConditionTrue || found.Reason != "RunnerFailed" || found.ObservedGeneration != vm.Generation || len(found.Message) > runnerdiagnostic.MaxBytes {
		return ""
	}
	var f startupFailureSnapshot
	if json.Unmarshal([]byte(found.Message), &f) != nil {
		return ""
	}
	canonical, err := json.Marshal(f)
	if err != nil || string(canonical) != found.Message {
		return ""
	}
	id, err := uuid.Parse(f.PodUID)
	if err != nil || id == uuid.Nil || id.String() != f.PodUID || (podUID != "" && f.PodUID != podUID) {
		return ""
	}
	report := runnerdiagnostic.Report{Version: f.Version, Stage: f.Stage, Code: f.Code}
	if report.Validate() != nil || f.Container != "runner" || f.ContainerIndex != 0 || f.ExitCode < 0 || f.ExitCode > 255 || f.Signal < 0 || f.Signal > 127 || (f.Signal == 0 && f.ExitCode == 0) {
		return ""
	}
	if f.Stage == runnerdiagnostic.StageQEMURun && f.Code != runnerdiagnostic.CodeUnknown && f.Code != runnerdiagnostic.CodeOOMKilled && f.Code != runnerdiagnostic.CodeContainerExited {
		return "runner_vm_start_failed"
	}
	return "runner_container_exited"
}

// Only fixed public messages cross the operation boundary. A scheduling
// condition cannot distinguish insufficient capacity from placement constraints.
const placementMessage = "No available placement was found for this compute size. Check the original operation before retrying."

func (e vmWaitError) placementUnavailable() bool {
	return e.phase == "Pending" && e.runnerReason == "runner_unschedulable" &&
		errors.Is(e.cause, context.DeadlineExceeded) && !errors.Is(e.cause, context.Canceled)
}

const startupMessage = "Compute could not start. If you need help, share the operation ID with support."

// Native initialization runs after the VM reaches Running. Keep the cause for
// retry classification and recording the original qualification failure.
type nativeInitializationError struct{ cause error }

func (e nativeInitializationError) Error() string { return startupMessage }
func (e nativeInitializationError) Unwrap() error { return e.cause }

// Apply the user message after timeout and dependency classification. The
// original operation code and retry policy still govern recovery.
func startupFailureMessage(err error, fallback string) (string, bool) {
	var wait vmWaitError
	var native nativeInitializationError
	if errors.As(err, &wait) {
		if wait.placementUnavailable() {
			return placementMessage, true
		}
		return startupMessage, true
	}
	if errors.As(err, &native) {
		return startupMessage, true
	}
	return fallback, false
}

// VM status is external input. Never log arbitrary text, even on the operator path.
func startupPhase(phase string) string {
	switch phase {
	case "Pending", "Running", "Scaling", "Migrating", "Failed", "Succeeded", "PreMigrating":
		return phase
	}
	return "unknown"
}
