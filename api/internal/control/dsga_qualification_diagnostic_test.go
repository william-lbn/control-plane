package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

const originalQualifierFailureLine = "qualification not issued stage=collection_gather_guest_root reason=unconfirmed; preserve original input and any unconfirmed protected object"

func TestDSGAQualifierDiagnosticOnlyAcceptsFrozenOutput(t *testing.T) {
	for _, reason := range []string{"unconfirmed", "agent_owner_unavailable", "agent_coordination_busy", "agent_original_journal_unconfirmed"} {
		line := strings.Replace(originalQualifierFailureLine, "reason=unconfirmed", "reason="+reason, 1)
		stage, got, ok := parseQualifierDiagnostic(line + "\n")
		if !ok || stage != "collection_gather_guest_root" || got != reason {
			t.Fatalf("qualified output differs: %q %q %v", stage, got, ok)
		}
	}
	for _, line := range []string{
		"", originalQualifierFailureLine + "\ncredentials", originalQualifierFailureLine + "\n" + originalQualifierFailureLine,
		strings.Replace(originalQualifierFailureLine, "collection_gather_guest_root", "raw_identifier", 1),
		strings.Replace(originalQualifierFailureLine, "reason=unconfirmed", "reason=password=unredacted", 1),
		originalQualifierFailureLine + strings.Repeat("a", qualifierDiagnosticLogLimit),
	} {
		if _, _, ok := parseQualifierDiagnostic(line); ok {
			t.Fatal("unstructured or unknown output entered the diagnostic")
		}
	}
}

func qualifierDiagnosticFixture() (*batch.Job, *core.Pod) {
	job, pod := stoppedQualificationFixture()
	zero := int32(0)
	job.ResourceVersion = "version-1"
	job.Spec.BackoffLimit = &zero
	job.Spec.Template.Spec.RestartPolicy = core.RestartPolicyNever
	job.Status.Conditions[0].Reason = batch.JobReasonBackoffLimitExceeded
	pod.Spec.RestartPolicy = core.RestartPolicyNever
	status := &pod.Status.ContainerStatuses[0]
	status.ContainerID = "containerd://original-id"
	status.State.Terminated.ExitCode = 1
	status.State.Terminated.ContainerID = status.ContainerID
	status.State.Terminated.Message = originalQualifierFailureLine
	return job, pod
}

func TestDSGAQualifierDiagnosticOriginalTerminationAndMissingPod(t *testing.T) {
	job, pod := qualifierDiagnosticFixture()
	ctx := context.Background()
	client := fake.NewSimpleClientset(job, pod)
	_, err := waitDSGAQualification(ctx, client, job, job)
	var failure *qualificationFailureError
	if !errors.Is(err, errDSGAQualificationJobFailed) || !errors.As(err, &failure) {
		t.Fatal("original error classification changed", err)
	}
	f := failure.fact
	if f.JobUID != job.UID || f.PodUID != pod.UID || f.Evidence != "qualifier_termination" || f.Stage != "collection_gather_guest_root" {
		t.Fatal("original termination not captured", f)
	}
	public, err := json.Marshal(&f.qualificationFailureView)
	if err != nil || strings.Contains(string(public), string(job.UID)) || strings.Contains(string(public), string(pod.UID)) {
		t.Fatal("public view exposed internal object identity")
	}
	if err := client.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	observed := observeQualificationFailure(ctx, client, job)
	if observed.JobUID != job.UID || observed.PodUID != "" || observed.Stage != "qualification_job" || observed.Evidence != "pod_missing" {
		t.Fatal("missing pod was treated as a confirmed detail", observed)
	}
}

func TestDSGAQualifierDiagnosticRejectsDuplicateAndForeignPods(t *testing.T) {
	job, pod := qualifierDiagnosticFixture()
	other := pod.DeepCopy()
	other.Name = "duplicate"
	other.UID = "different-uid"
	observed := observeQualificationFailure(context.Background(), fake.NewSimpleClientset(job, pod, other), job)
	if observed.Evidence != "pod_ambiguous" || observed.PodUID != "" {
		t.Fatal("ambiguous terminal source", observed)
	}
	twice := job.DeepCopy()
	twice.Status.Failed = 2
	observed = observeQualificationFailure(context.Background(), fake.NewSimpleClientset(twice, pod), twice)
	if observed.Evidence != "pod_ambiguous" || observed.PodUID != "" {
		t.Fatal("a single retained Pod was attributed to a Job with two executions", observed)
	}
	pod.OwnerReferences[0].UID = "foreign-job"
	observed = observeQualificationFailure(context.Background(), fake.NewSimpleClientset(job, pod), job)
	if observed.Evidence != "pod_identity_unconfirmed" || observed.PodUID != "" {
		t.Fatal("foreign terminal source", observed)
	}
}

func TestDSGAQualifierDiagnosticBoundedLogsAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		replacement      bool
	}{
		{"original", originalQualifierFailureLine + "\n", "qualifier_log", false},
		{"truncated", strings.Repeat("x", qualifierDiagnosticLogLimit), "log_truncated", false},
		{"multiline", originalQualifierFailureLine + "\nextra", "detail_unavailable", false},
		{"replacement", originalQualifierFailureLine + "\n", "pod_identity_unconfirmed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, pod := qualifierDiagnosticFixture()
			pod.Status.ContainerStatuses[0].State.Terminated.Message = ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/log"):
					w.Header().Set("Content-Type", "text/plain")
					if r.URL.Query().Get("limitBytes") != "512" || r.URL.Query().Get("container") != "qualifier" {
						t.Error("wrong log query", r.URL.RawQuery)
					}
					_, _ = w.Write([]byte(tc.body))
				case strings.HasSuffix(r.URL.Path, "/pods"):
					_ = json.NewEncoder(w).Encode(core.PodList{Items: []core.Pod{*pod}})
				case strings.HasSuffix(r.URL.Path, "/jobs/"+job.Name):
					_ = json.NewEncoder(w).Encode(job)
				case strings.HasSuffix(r.URL.Path, "/pods/"+pod.Name):
					again := pod.DeepCopy()
					if tc.replacement {
						again.UID = "replacement-pod"
					}
					_ = json.NewEncoder(w).Encode(again)
				default:
					t.Error("unexpected request", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			got := observeQualificationFailure(context.Background(), client, job)
			if got.Evidence != tc.want || (!tc.replacement && tc.want == "qualifier_log" && got.Stage != "collection_gather_guest_root") {
				t.Fatalf("diagnostic = %#v", got)
			}
		})
	}
}

func TestDSGAQualifierDiagnosticPostgresRetention(t *testing.T) {
	dsn := os.Getenv("NEON_V2_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("disposable control_ci required")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || cfg.ConnConfig.Database != "control_ci" {
		t.Fatal("disposable control_ci required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := pgx.Identifier{"v2_qualifier_failure_" + randomToken(6)}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture keeps the supply-fact columns and original restriction used
	// by these two queries. Apply the actual release migration to that table.
	exec(`CREATE TABLE operations(id text PRIMARY KEY, project_id text NOT NULL);
    CREATE TABLE dsga_creation_supply_facts (
        operation_id text NOT NULL REFERENCES operations(id),
        kind text NOT NULL CHECK(kind IN ('collector_config','qualification_job','qualification_result','runtime_selection')),
        value jsonb NOT NULL,
        created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
        PRIMARY KEY(operation_id,kind)
    );`)
	migration, err := migrations.ReadFile("migrations/900000110_dsga_qualification_failure_diagnostic.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(migration))
	exec(`INSERT INTO operations VALUES ('own','project-a'),('foreign','project-b');
        INSERT INTO dsga_creation_supply_facts(operation_id,kind,value)
        VALUES ('own','qualification_job','{"uid":"original-job-uid"}'),
               ('foreign','qualification_job','{"uid":"foreign-job-uid"}')`)
	save := func(op string, f qualificationFailureFact) error {
		tx, err := db.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if err = appendQualificationFailure(ctx, tx, op, f); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	job, pod := qualifierDiagnosticFixture()
	kube := fake.NewSimpleClientset(job, pod)
	captured := observeQualificationFailure(ctx, kube, job)
	if err = save("foreign", captured); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("foreign project accepted this Job", err)
	}
	if err = save("own", captured); err != nil {
		t.Fatal(err)
	}
	if err = kube.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	lost := observeQualificationFailure(ctx, kube, job)
	if err = save("own", lost); err != nil {
		t.Fatal(err)
	}
	s := &server{db: db}
	public, err := s.latestQualificationFailure(ctx, "project-a", "own")
	if err != nil || public == nil || *public != captured.qualificationFailureView || public.Evidence != "qualifier_termination" {
		t.Fatal("first diagnostic lost after Pod removal", public, err)
	}
	unrelated, err := s.latestQualificationFailure(ctx, "project-b", "own")
	if err != nil || unrelated != nil {
		t.Fatal("foreign project can read original diagnostic", err)
	}
}

const ownerAttempt = "qualification collection attempt failed stage=gather_guest_root reason=root_discovery_owner_unavailable"
const ownerTerminal = "qualification not issued stage=collection_gather_guest_root reason=root_discovery_owner_unavailable; preserve original input and any unconfirmed protected object"

func TestDSGAQualifierDiagnosticAttemptProtocol(t *testing.T) {
	for _, raw := range []string{
		ownerAttempt + "\n" + ownerTerminal + "\n",
		ownerAttempt + "\r\n" + ownerTerminal + "\r\n",
		strings.Replace(ownerAttempt, "root_discovery_owner_unavailable", "root_resource_busy", 1) + "\n" + ownerAttempt + "\n" + ownerTerminal,
	} {
		stage, reason, ok := parseQualifierDiagnostic(raw)
		if !ok || stage != "collection_gather_guest_root" || reason != "root_discovery_owner_unavailable" {
			t.Fatalf("attempt receipt not recognized: %q %q", stage, reason)
		}
	}
	for _, raw := range []string{
		ownerAttempt, ownerAttempt + "\n", ownerTerminal + "\n" + ownerTerminal,
		ownerAttempt + "\n" + ownerAttempt + "\n" + ownerTerminal,
		"foreign\n" + ownerTerminal,
		strings.Replace(ownerAttempt, "gather_guest_root", "gather_guest_huge_host", 1) + "\n" + ownerTerminal,
		strings.Replace(ownerAttempt, "root_discovery_owner_unavailable", "root_discovery_private", 1) + "\n" + ownerTerminal,
		strings.Replace(ownerAttempt, "gather_guest_root", "publication", 1) + "\n" + ownerTerminal,
		ownerAttempt + "\n" + strings.Replace(ownerTerminal, "owner_unavailable", "busy", 1),
		ownerAttempt + "\n" + ownerTerminal + "\nextra",
		ownerAttempt + "\n" + ownerTerminal + "\n\n",
		strings.Repeat("x", qualifierDiagnosticLogLimit) + "\n" + ownerTerminal,
	} {
		if _, _, ok := parseQualifierDiagnostic(raw); ok {
			t.Fatal("ambiguous or incomplete receipt accepted")
		}
	}
	// Attempts can precede a complete collection followed by issuer failure.
	// This terminal message can be reported but never counts as a collection failure.
	raw := ownerAttempt + "\n" + strings.NewReplacer("collection_gather_guest_root", "publication_unconfirmed", "root_discovery_owner_unavailable", "unconfirmed").Replace(ownerTerminal)
	if stage, _, ok := parseQualifierDiagnostic(raw); !ok || stage != "publication_unconfirmed" {
		t.Fatal("issuer terminal stage lost")
	}
}

func TestDSGAQualifierHugeBootTerminalContract(t *testing.T) {
	const stage = "collection_gather_guest_huge_root"
	const reason = "guest_huge_physical_source_required"
	const attempt = "qualification collection attempt failed stage=gather_guest_huge_root reason=" + reason + "\r\n"
	const prefix = "qualification not issued stage=" + stage + " reason=" + reason
	const legacy = prefix + "; preserve original input and any unconfirmed protected object"
	const end = "; preserve all originals"
	const terminal = prefix + " detail=owner_boot" + end
	for _, code := range []string{"root_boot", "owner_instance", "owner_boot", "journal_instance", "journal_boot", "binding_guard", "owner_transition", "refresh_invalid", "refresh_stale", "refresh_identity", "refresh_binding"} {
		line := prefix + " detail=" + code + end
		if len(line) > len(legacy) {
			t.Fatal("diagnostic log budget grew")
		}
		for _, raw := range []string{legacy, attempt + legacy, line, attempt + line + "\r\n"} {
			if s, r, ok := parseQualifierDiagnostic(raw); !ok || s != stage || r != reason {
				t.Fatal("terminal classification changed", code)
			}
		}
	}
	for _, raw := range []string{
		prefix + " detail=" + end, prefix + " detail=unknown" + end,
		prefix + " detail=owner_boot detail=owner_boot" + end,
		prefix + " detail=owner_boot; preserve original input and any unconfirmed protected object",
		strings.Replace(terminal, stage, "collection_gather_guest_root", 1),
		strings.Replace(terminal, reason, "unconfirmed", 1),
		strings.Replace(attempt, reason, "agent_original_journal_unconfirmed", 1) + terminal,
		strings.Replace(attempt, "guest_huge_root", "guest_root", 1) + terminal,
		strings.Replace(attempt, "\r\n", " detail=owner_boot\n", 1) + terminal,
		attempt + attempt + terminal, terminal + "\nextra", terminal + " ", terminal + "\n\n",
		strings.Repeat("x", qualifierDiagnosticLogLimit-len(terminal)) + terminal,
	} {
		if _, _, ok := parseQualifierDiagnostic(raw); ok {
			t.Fatal("malformed detail accepted")
		}
	}
	job, pod := qualifierDiagnosticFixture()
	pod.Status.ContainerStatuses[0].State.Terminated.Message = attempt + terminal
	_, err := waitDSGAQualification(context.Background(), fake.NewSimpleClientset(job, pod), job, job)
	var failure *qualificationFailureError
	if !errors.Is(err, errDSGAQualificationJobFailed) || !errors.As(err, &failure) {
		t.Fatal("lost terminal error")
	}
	f := failure.fact
	if f.JobUID != job.UID || f.PodUID != pod.UID || f.Evidence != "qualifier_termination" || f.Stage != stage || f.Reason != reason || !f.valid() {
		t.Fatal("lost original identity or hard failure")
	}
	public, err := json.Marshal(f.qualificationFailureView)
	if err != nil || strings.Contains(string(public), "owner_boot") || strings.Contains(string(public), "detail") {
		t.Fatal("terminal-only detail persisted")
	}
}
