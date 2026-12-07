package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const qualificationFailurePrefix = "qualification_failure_"
const qualifierDiagnosticLogLimit = 512

type qualificationFailureView struct {
	Stage    string `json:"stage"`
	Reason   string `json:"reason"`
	Evidence string `json:"evidence"`
}

type qualificationFailureFact struct {
	JobUID types.UID `json:"job_uid"`
	PodUID types.UID `json:"pod_uid,omitempty"`
	qualificationFailureView
}

type qualificationFailureError struct {
	fact  qualificationFailureFact
	cause error
}

func (e *qualificationFailureError) Error() string { return e.cause.Error() }
func (e *qualificationFailureError) Unwrap() error { return e.cause }

func qualifierDiagnosticStage(stage string) bool {
	switch stage {
	case "client_or_output", "collector_input", "collector_root", "collector_setup", "output_volume", "evidence_write",
		"issuer_input", "issuer_root", "issuer_setup", "issuer_report", "publication", "publication_unconfirmed",
		"collection_unknown", "collection_gather", "collection_capture_first", "collection_capture_second",
		"collection_capture_drift", "collection_final_guest", "collection_final_guest_drift",
		"collection_gather_original_vm", "collection_gather_guest_root", "collection_gather_runtime_secret",
		"collection_gather_owner_lease", "collection_gather_runner_publication",
		"collection_gather_prior_qualification", "collection_gather_original_host":
		return true
	default:
		return false
	}
}

func qualifierDiagnosticReason(reason string) bool {
	switch reason {
	case "unconfirmed", "outside_budget_below_proof", "target_budget_above_usable_memory",
		"deadline", "canceled", "forbidden", "unauthorized", "not_found",
		"agent_owner_unavailable", "agent_coordination_busy", "agent_original_journal_unconfirmed":
		return true
	default:
		return false
	}
}

func parseQualifierDiagnostic(raw string) (stage, reason string, ok bool) {
	if len(raw) >= qualifierDiagnosticLogLimit {
		return "", "", false
	}
	line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
	const prefix = "qualification not issued stage="
	const suffix = "; preserve original input and any unconfirmed protected object"
	if !strings.HasPrefix(line, prefix) || !strings.HasSuffix(line, suffix) {
		return "", "", false
	}
	stage, reason, ok = strings.Cut(strings.TrimSuffix(strings.TrimPrefix(line, prefix), suffix), " reason=")
	return stage, reason, ok && qualifierDiagnosticStage(stage) && qualifierDiagnosticReason(reason)
}

func (f qualificationFailureView) valid() bool {
	switch f.Evidence {
	case "qualifier_termination", "qualifier_log":
		return qualifierDiagnosticStage(f.Stage) && qualifierDiagnosticReason(f.Reason)
	case "pod_unavailable", "pod_missing", "pod_ambiguous", "pod_identity_unconfirmed",
		"log_unavailable", "log_truncated", "detail_unavailable":
		return f.Stage == "qualification_job" && (f.Reason == "job_failed" || f.Reason == "deadline")
	default:
		return false
	}
}

func originalFailedQualifierPod(job *batch.Job, pod *core.Pod) *core.ContainerStateTerminated {
	spec := job.Spec.Template.Spec
	if pod.UID == "" || pod.Namespace != job.Namespace || pod.Spec.NodeName == "" ||
		pod.Spec.NodeName != spec.NodeSelector["kubernetes.io/hostname"] || pod.Status.Phase != core.PodFailed ||
		job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 || len(spec.Containers) != 1 ||
		pod.Spec.RestartPolicy != core.RestartPolicyNever || len(pod.Spec.Containers) != 1 ||
		len(pod.Spec.InitContainers) != 0 || len(pod.Spec.EphemeralContainers) != 0 ||
		len(pod.Status.ContainerStatuses) != 1 || len(pod.Status.InitContainerStatuses) != 0 ||
		len(pod.Status.EphemeralContainerStatuses) != 0 {
		return nil
	}
	owner := metav1.GetControllerOf(pod)
	c, status := pod.Spec.Containers[0], pod.Status.ContainerStatuses[0]
	end := status.State.Terminated
	if owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.Name != job.Name ||
		owner.UID != job.UID || c.Name != "qualifier" || c.Image != spec.Containers[0].Image ||
		status.Name != c.Name || status.RestartCount != 0 || end == nil || end.ExitCode != 1 ||
		status.ContainerID == "" || end.ContainerID != status.ContainerID {
		return nil
	}
	return end
}

func singleFailedQualifierExecution(job *batch.Job) bool {
	status := job.Status
	return status.Failed == 1 && status.Succeeded == 0 && status.Active == 0 &&
		(status.Terminating == nil || *status.Terminating == 0)
}

func observeQualificationFailure(ctx context.Context, clients kubernetes.Interface, job *batch.Job) qualificationFailureFact {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	f := qualificationFailureFact{JobUID: job.UID,
		qualificationFailureView: qualificationFailureView{"qualification_job", "job_failed", "pod_unavailable"}}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batch.JobFailed && condition.Status == core.ConditionTrue && condition.Reason == batch.JobReasonDeadlineExceeded {
			f.Reason = "deadline"
			break
		}
	}
	if !singleFailedQualifierExecution(job) {
		f.Evidence = "pod_ambiguous"
		return f
	}
	pods := clients.CoreV1().Pods(job.Namespace)
	listed, err := pods.List(ctx, metav1.ListOptions{Limit: 2,
		LabelSelector: labels.Set{"batch.kubernetes.io/controller-uid": string(job.UID)}.String()})
	if err != nil {
		return f
	}
	switch {
	case len(listed.Items) == 0 && listed.Continue == "":
		f.Evidence = "pod_missing"
		return f
	case len(listed.Items) != 1 || listed.Continue != "":
		f.Evidence = "pod_ambiguous"
		return f
	}
	pod := &listed.Items[0]
	end := originalFailedQualifierPod(job, pod)
	f.Evidence = "pod_identity_unconfirmed"
	if end == nil {
		return f
	}
	f.PodUID = pod.UID
	// Only the exact one-line collector protocol can enter the failure receipt.
	stage, reason, known := parseQualifierDiagnostic(end.Message)
	evidence := "qualifier_termination"
	if !known {
		evidence = "qualifier_log"
		limit := int64(qualifierDiagnosticLogLimit)
		stream, err := pods.GetLogs(pod.Name, &core.PodLogOptions{Container: "qualifier", LimitBytes: &limit}).Stream(ctx)
		if err != nil {
			f.Evidence = "log_unavailable"
			return f
		}
		raw, err := io.ReadAll(io.LimitReader(stream, limit))
		_ = stream.Close()
		switch {
		case err != nil:
			f.Evidence = "log_unavailable"
			return f
		case int64(len(raw)) >= limit:
			f.Evidence = "log_truncated"
			return f
		}
		stage, reason, known = parseQualifierDiagnostic(string(raw))
		if !known {
			f.Evidence = "detail_unavailable"
			return f
		}
	}
	// GetLogs takes a Pod name. Check UID and container identity after the read;
	// a vanished or replacement pod cannot give the original job a diagnosis.
	again, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil || again.UID != pod.UID {
		return f
	}
	after := originalFailedQualifierPod(job, again)
	if after == nil || after.ContainerID != end.ContainerID || (evidence == "qualifier_termination" && after.Message != end.Message) {
		return f
	}
	observedJob, err := clients.BatchV1().Jobs(job.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
	if err != nil || observedJob.UID != job.UID || !sameDSGAQualificationJob(observedJob, job) || !dsgaQualificationJobFailed(observedJob) || !singleFailedQualifierExecution(observedJob) {
		return f
	}
	f.qualificationFailureView = qualificationFailureView{stage, reason, evidence}
	return f
}

// Only facts for a recorded original Job in this Operation can be inserted.
// The first observation survives retries and any later Kubernetes cleanup.
func appendQualificationFailure(ctx context.Context, tx pgx.Tx, operationID string, f qualificationFailureFact) error {
	if f.JobUID == "" || !f.valid() {
		return errDSGACreationIdentity
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	kind := qualificationFailurePrefix + managedSQLDigest([]byte(f.JobUID))
	tag, err := tx.Exec(ctx, `INSERT INTO dsga_creation_supply_facts(operation_id,kind,value)
 SELECT $1,$2,$3::jsonb WHERE EXISTS(SELECT 1 FROM dsga_creation_supply_facts
 WHERE operation_id=$1 AND (kind IN ('qualification_job','cache_qualification_job') OR kind ~ '^qualification_job_retry_[1-9][0-9]{0,9}$')
 AND value->>'uid'=$4) ON CONFLICT(operation_id,kind) DO NOTHING`, operationID, kind, string(raw), string(f.JobUID))
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	var original string
	if err := tx.QueryRow(ctx, `SELECT value->>'job_uid' FROM dsga_creation_supply_facts
 WHERE operation_id=$1 AND kind=$2`, operationID, kind).Scan(&original); err != nil {
		return err
	}
	if original != string(f.JobUID) {
		return errDSGACreationIdentity
	}
	return nil
}

func (b *dsgaCreationBinding) keepQualificationFailure(ctx context.Context, f qualificationFailureFact) error {
	tx, err := b.lockOperation(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := appendQualificationFailure(ctx, tx, b.operationID, f); err != nil {
		return err
	}
	if err := b.checkLease(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *server) latestQualificationFailure(ctx context.Context, project, operation string) (*qualificationFailureView, error) {
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT f.value FROM dsga_creation_supply_facts f JOIN operations o ON o.id=f.operation_id
 WHERE o.project_id=$1 AND o.id=$2 AND f.kind ~ '^qualification_failure_[0-9a-f]{64}$'
 ORDER BY f.created_at DESC, f.kind DESC LIMIT 1`, project, operation).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f qualificationFailureFact
	if decodeDSGAObject(raw, &f) != nil || !f.valid() {
		return nil, errDSGACreationIdentity
	}
	return &f.qualificationFailureView, nil
}
