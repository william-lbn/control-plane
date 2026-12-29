package control

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

var errOrdinaryExport = errors.New("ordinary operation export unavailable")

type ordinaryExportBinding struct {
	OperationID       string `json:"operationID"`
	ProjectID         string `json:"projectID"`
	BranchID          string `json:"branchID"`
	EndpointID        string `json:"endpointID"`
	Namespace         string `json:"namespace"`
	VMName            string `json:"vmName"`
	VMUID             string `json:"vmUID"`
	ConfigUID         string `json:"configUID"`
	Incarnation       string `json:"incarnation"`
	ComputeInstanceID string `json:"computeInstanceID"`
	OperationUUID     string `json:"operationUUID"`
}

// []byte has the standard base64 JSON encoding. Never marshal the two
// original PostgreSQL JSONB values into replacement documents.
type ordinaryOperationExport struct {
	Version        string                `json:"apiVersion"`
	AcceptedSHA256 string                `json:"acceptedSHA256"`
	PayloadSHA256  string                `json:"payloadSHA256"`
	PlanSHA256     string                `json:"planSHA256"`
	Payload        []byte                `json:"payloadBase64"`
	Plan           []byte                `json:"planBase64"`
	Binding        ordinaryExportBinding `json:"binding"`
}

// Only the separate read-only Job can hold the exec namespace. PID 1 never
// opens the credential files or emits originals into the container log.
func ordinaryExportMode(args []string, pin string, pid int) (hold bool, err error) {
	if !validRunnerDigest(pin) {
		return false, errOrdinaryExport
	}
	if pid == 1 && len(args) == 1 && args[0] == "hold-ordinary-export" {
		return true, nil
	}
	if pid <= 1 || len(args) != 2 || args[0] != "export-ordinary" || args[1] != pin {
		return false, errOrdinaryExport
	}
	return false, nil
}

func RunOrdinaryPilotExport(ctx context.Context, args []string) error {
	pin := os.Getenv("NEON_ORDINARY_EXPORT_SHA256")
	hold, err := ordinaryExportMode(args, pin, os.Getpid())
	if err != nil || os.Getenv("NEON_V2_CREATE_ENABLED") != "false" || os.Getenv("NEON_DSGA_CREATE_ENABLED") != "false" {
		return errOrdinaryExport
	}
	if hold {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Second):
			return nil // Only the private exec stream can attest an export.
		}
	}
	for _, f := range []*os.File{os.Stdin, os.Stdout} {
		info, err := f.Stat()
		if err != nil || info.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
			return errOrdinaryExport
		}
	}
	accepted, err := io.ReadAll(io.LimitReader(os.Stdin, 4097))
	if err != nil || len(accepted) > 4096 || pilotSHA(accepted) != pin {
		return errOrdinaryExport
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	result, err := readOrdinaryExport(ctx, pin, accepted)
	if err != nil || result == nil || ctx.Err() != nil {
		return errOrdinaryExport
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func (p computePilot) ordinaryAcceptance(raw []byte, pin string) (operation, frozen string, err error) {
	var fields map[string]string
	if p.Version != ordinaryCommittedPilotVersion || !validRunnerDigest(pin) || pilotSHA(raw) != pin ||
		dsgapi.ValidateJSON(raw, 4096, 64) != nil || json.Unmarshal(raw, &fields) != nil || len(fields) != 5 ||
		fields["status"] != "accepted" || fields["project"] != p.Project || fields["candidateSHA256"] != p.Candidate ||
		!validRunnerDigest(fields["frozenPlanSHA256"]) || !regexp.MustCompile(`^op_[a-f0-9]{24}$`).MatchString(fields["operation"]) {
		return "", "", errOrdinaryExport
	}
	return fields["operation"], fields["frozenPlanSHA256"], nil
}

func readOrdinaryExport(ctx context.Context, pin string, accepted []byte) (*ordinaryOperationExport, error) {
	const root = "/run/neon-compute-pilot/"
	var p computePilot
	contract, err := boundedPilotFile(root+"contract.json", 32<<10)
	if err != nil || dsgapi.ValidateJSON(contract, 32<<10, 4096) != nil ||
		decodeDSGAObject(contract, &p) != nil || p.valid(time.Now()) != nil {
		return nil, errOrdinaryExport
	}
	operation, frozen, err := p.ordinaryAcceptance(accepted, pin)
	if err != nil {
		return nil, err
	}
	candidate, err := boundedPilotFile(root+"catalog.json", 1<<20)
	if err != nil || os.Getenv("NEON_DSGA_RUNTIME_CATALOG") != "" || os.Getenv("NEON_DSGA_CREATION_POLICY") != "" ||
		os.Setenv("NEON_DSGA_RUNTIME_CATALOG", string(candidate)) != nil {
		return nil, errOrdinaryExport
	}
	defer os.Unsetenv("NEON_DSGA_RUNTIME_CATALOG")
	kube, err := newKubeClient()
	if err != nil || kube.namespace != p.Namespace {
		return nil, errOrdinaryExport
	}
	s := &server{kube: kube, processRole: roleAPI}
	public, err := s.pilotSite(ctx, p)
	if err != nil || p.checkCatalog(public, candidate) != nil {
		return nil, errOrdinaryExport
	}
	row, err := selectDSGAFlavorPolicy(p.Namespace, p.PG, p.Region, p.Flavor)
	if err != nil {
		return nil, errOrdinaryExport
	}
	secret, err := boundedPilotFile(root+"idempotency-key", 8192)
	if err != nil {
		return nil, errOrdinaryExport
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(secret)))
	if err != nil || len(key) < 32 {
		return nil, errOrdinaryExport
	}
	s.idempotencyKey = key
	token, err := boundedPilotFile(root+"owner-token", 512)
	if err != nil {
		return nil, errOrdinaryExport
	}
	password, err := boundedPilotFile(root+"database-password", 257)
	if err != nil {
		return nil, errOrdinaryExport
	}
	hash := s.createRequestHash(p.projectScope(), projectCreateRequest{Name: p.Name, Password: strings.TrimSuffix(string(password), "\n"),
		DefaultBranchName: "main", RegionID: p.Region, FlavorID: p.Flavor, PostgresVersion: int(p.PG), Autoscaling: &p.Bounds})
	url := os.Getenv("NEON_V2_DATABASE_URL")
	if url == "" {
		return nil, errOrdinaryExport
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errOrdinaryExport
	}
	config.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, errOrdinaryExport
	}
	defer db.Close()
	s.db = db

	// Use the existing authenticated GET policy in-process. No listener,
	// public payload route, request replay, migration or background worker.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/api/v1/projects/"+p.Project+"/operations/"+operation, nil)
	if err != nil {
		return nil, errOrdinaryExport
	}
	req.SetPathValue("project", p.Project)
	req.SetPathValue("operation", operation)
	bearer := strings.TrimSpace(string(token))
	req.Header.Set("Authorization", "Bearer "+bearer)
	var result *ordinaryOperationExport
	s.auth(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if pilotOwner(p, userFrom(r), accessFrom(r)) {
			result, err = p.exportOrdinarySnapshot(ctx, db, row, digest(bearer), hash, operation, frozen, pin)
		}
	}), false).ServeHTTP(httptest.NewRecorder(), req)
	if err != nil || result == nil {
		return nil, errOrdinaryExport
	}
	return result, nil
}

func (p computePilot) exportOrdinarySnapshot(ctx context.Context, db *pgxpool.Pool, row dsgaProjectPolicy, tokenHash, requestHash, operation, frozen, pin string) (*ordinaryOperationExport, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, errOrdinaryExport
	}
	defer tx.Rollback(ctx)
	payload, err := p.readAcceptance(ctx, tx, operation, requestHash)
	if err != nil {
		return nil, errOrdinaryExport
	}
	result, bound, err := p.ordinaryOriginals(row, operation, frozen, pin, payload)
	if err != nil {
		return nil, err
	}
	uid, config, err := bound.read(ctx, tx)
	if err != nil || uid == "" || config == "" {
		return nil, errOrdinaryExport
	}
	result.Binding.VMUID, result.Binding.ConfigUID = uid, config

	// Recheck the original Owner, credential and active writer in the same
	// read-only snapshot as the reservation, immutable payload and VM binding.
	var membership, maxRole string
	err = tx.QueryRow(ctx, `SELECT m.role,k.max_role FROM operations o
 JOIN projects p ON p.id=o.project_id AND p.state='ready' AND p.deleted_at IS NULL
 JOIN organizations org ON org.id=p.org_id AND org.state='active'
 JOIN organization_members m ON m.org_id=p.org_id AND m.user_id=o.actor_id
 JOIN users u ON u.id=m.user_id AND NOT u.disabled
 JOIN api_keys k ON k.user_id=u.id AND k.org_id=p.org_id AND k.project_id IS NULL
 JOIN branches b ON b.id=o.payload->>'branch_id' AND b.project_id=p.id AND b.state='ready'
 JOIN endpoints e ON e.id=o.payload->>'endpoint_id' AND e.project_id=p.id AND e.branch_id=b.id
 WHERE o.id=$1 AND o.state='succeeded' AND o.finished_at IS NOT NULL AND p.org_id=$2 AND u.id=$3
 AND k.id=$4 AND k.key_hash=$5 AND k.revoked_at IS NULL AND k.expires_at>clock_timestamp()
 AND b.deleted_at IS NULL AND b.expires_at IS NULL AND b.timeline_id=o.payload->>'timeline_id'
 AND p.tenant_id=o.payload->>'tenant_id' AND e.state='active' AND e.deleted_at IS NULL
 AND e.endpoint_type='read_write' AND e.dsga_runtime_operation_id IS NULL AND e.workload_name=$6
 AND e.min_cpu_milli=$7 AND e.max_cpu_milli=$8 AND e.min_memory_mib=$9 AND e.max_memory_mib=$10
 AND EXISTS (SELECT 1 FROM audit_events WHERE actor_id=$3 AND action='create_organization'
  AND resource_type='organization' AND resource_id=$2 AND outcome='succeeded')
 AND NOT EXISTS (SELECT 1 FROM projects other WHERE other.org_id=p.org_id AND other.id<>p.id AND other.deleted_at IS NULL)`,
		operation, p.Organization, p.Actor, p.OwnerKey, tokenHash, result.Binding.VMName,
		p.Bounds.MinCPU, p.Bounds.MaxCPU, p.Bounds.MinMem, p.Bounds.MaxMem).Scan(&membership, &maxRole)
	if err != nil || roleLevel(membership) < 3 || roleLevel(maxRole) < 2 || time.Now().Unix() >= p.Expires || tx.Commit(ctx) != nil {
		return nil, errOrdinaryExport
	}
	return result, nil
}

func (p computePilot) ordinaryOriginals(row dsgaProjectPolicy, operation, frozen, pin string, payload []byte) (*ordinaryOperationExport, *dsgaCreationBinding, error) {
	plan, ok := p.matchesPilotRecord(payload, row, true)
	var identity dsgaCreationPlan
	if p.Version != ordinaryCommittedPilotVersion || !ok || pilotSHA(plan) != frozen || decodeDSGAObject(plan, &identity) != nil {
		return nil, nil, errOrdinaryExport
	}
	input := p.ordinaryInput()
	bound := &dsgaCreationBinding{operationID: operation, digest: sha256.Sum256(payload),
		intent: dsgaCreationEnvelope{createPayload: input, Creation: identity.dsgaCreationIdentity}}
	return &ordinaryOperationExport{
		Version: "neon-ordinary-operation-export/v2", AcceptedSHA256: pin,
		PayloadSHA256: pilotSHA(payload), PlanSHA256: frozen, Payload: payload, Plan: plan,
		Binding: ordinaryExportBinding{OperationID: operation, ProjectID: input.ProjectID, BranchID: input.BranchID,
			EndpointID: input.EndpointID, Namespace: identity.Namespace, VMName: kubeName(input.EndpointID),
			Incarnation: identity.Incarnation, ComputeInstanceID: identity.ComputeInstanceID, OperationUUID: identity.OperationUUID},
	}, bound, nil
}
