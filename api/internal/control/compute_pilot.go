package control

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type pilotObject struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}
type pilotCatalog struct {
	Name   string `json:"name"`
	UID    string `json:"uid"`
	SHA256 string `json:"sha256"`
}
type computePilot struct {
	Compact      *compactPilotMaterial `json:"compact,omitempty"`
	Version      string                `json:"apiVersion"`
	Namespace    string                `json:"namespace"`
	Release      string                `json:"release"`
	API          pilotObject           `json:"api"`
	Worker       pilotObject           `json:"worker"`
	Image        string                `json:"image"`
	Public       pilotCatalog          `json:"publicCatalog"`
	Candidate    string                `json:"candidateSHA256"`
	Actor        string                `json:"actor"`
	OwnerKey     string                `json:"ownerKeyID"`
	Organization string                `json:"organization"`
	Project      string                `json:"project"`
	Name         string                `json:"projectName"`
	Key          string                `json:"requestKey"`
	Flavor       string                `json:"flavor"`
	PG           uint32                `json:"postgresVersion"`
	Region       string                `json:"region"`
	Bounds       createBounds          `json:"bounds"`
	Nodes        []string              `json:"nodes"`
	Expires      int64                 `json:"expiresUnix"`
}

func pilotSHA(raw []byte) string { v := sha256.Sum256(raw); return hex.EncodeToString(v[:]) }

var safePilotErrorCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func pilotCreationError(status int, body []byte) error {
	var response struct {
		Code string `json:"code"`
	}
	if len(body) <= 4096 && json.Unmarshal(body, &response) == nil && safePilotErrorCode.MatchString(response.Code) {
		return fmt.Errorf("original project creation returned HTTP %d (%s); retain the same request key", status, response.Code)
	}
	return fmt.Errorf("original project creation returned HTTP %d; retain the same request key", status)
}
func (p computePilot) valid(now time.Time) error {
	id := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,100}$`)
	hash := regexp.MustCompile(`^[a-f0-9]{64}$`)
	if !p.validPilotSelection() || !dsgaPlanNamespace.MatchString(p.Namespace) || !dsgaPlanNamespace.MatchString(p.Release) ||
		!id.MatchString(p.Actor) || !id.MatchString(p.OwnerKey) || !id.MatchString(p.Organization) || !validName(p.Name, 64) || !validDSGAFlavorID(p.Flavor) ||
		!dsgaSupportedPostgresVersion(p.PG) || !dsgaPlanNamespace.MatchString(p.Region) ||
		!regexp.MustCompile(`^pilot-[a-f0-9]{32}$`).MatchString(p.Key) || p.Project != "prj_"+stableSuffix(p.Actor, p.projectScope(), p.Key) ||
		!dsgaPinnedImage.MatchString(p.Image) || !hash.MatchString(p.Public.SHA256) || !hash.MatchString(p.Candidate) || p.Public.SHA256 == p.Candidate ||
		p.Expires <= now.Unix() || p.Expires > now.Add(24*time.Hour).Unix() || len(p.Nodes) == 0 || len(p.Nodes) > 128 {
		if p.isOrdinaryPilot() {
			return errors.New("invalid ordinary qualification contract")
		}
		return errors.New("invalid fixed qualification contract")
	}
	for _, obj := range []pilotObject{p.API, p.Worker, {p.Public.Name, p.Public.UID}} {
		if !dsgaPlanNamespace.MatchString(obj.Name) || !id.MatchString(obj.UID) {
			return errors.New("original site object binding missing")
		}
	}
	seen := map[string]bool{}
	for _, name := range p.Nodes {
		if !dsgaPlanNamespace.MatchString(name) || seen[name] {
			return errors.New("invalid or duplicate qualification node")
		}
		seen[name] = true
	}
	return nil
}

func (p computePilot) checkCatalog(public, candidate []byte) error {
	if pilotSHA(public) != p.Public.SHA256 || pilotSHA(candidate) != p.Candidate {
		return errors.New("original or private candidate Catalog digest differs")
	}
	if p.isOrdinaryPilot() {
		return p.checkOrdinaryCatalog(public, candidate)
	}
	var original, next dsgaRuntimeCatalog
	if decodeDSGAObject(public, &original) != nil || decodeDSGAObject(candidate, &next) != nil || original.ProtocolVersion != 3 || next.ProtocolVersion != 3 ||
		len(next.Releases) != len(original.Releases)+1 || !p.originalPilotRows(original.Releases, next.Releases[:len(original.Releases)]) {
		return errors.New("pilot must append exactly one private policy to the original Catalog")
	}
	trial := next.Releases[len(original.Releases)]
	if trial.Creation.FlavorID != p.Flavor || trial.Creation.PostgresVersion != p.PG || trial.Creation.Namespace != p.Namespace || trial.Region != p.Region ||
		trial.DefaultFlavor || trial.Bounds != p.Bounds || trial.Creation.VM.ProtocolVersion != 6 || trial.Creation.VM.RuntimeContractVersion != 1 ||
		trial.Creation.VM.Placement == nil || !reflect.DeepEqual(trial.Creation.VM.Placement.AllowedNodeNames, p.Nodes) || trial.Creation.VM.ResourceLimits == nil {
		return errors.New("private candidate differs from authorized selection")
	}
	for _, pool := range trial.Creation.VM.ResourceLimits.HugePools {
		if pool.Pages != 0 {
			return errors.New("ordinary-page qualification required")
		}
	}
	matched := false
	for _, base := range original.Releases {
		if base.Region != p.Region || base.Creation.PostgresVersion != p.PG {
			continue
		}
		if base.Creation.FlavorID == p.Flavor {
			return errors.New("candidate already public")
		}
		if base.Creation.FlavorID != "standard" || !base.DefaultFlavor {
			continue
		}
		if p.Version == compactPilotVersion {
			matched = p.compactProjection(base, trial)
		} else {
			matched = pilotProjection(base, trial)
		}
	}
	if !matched {
		return errors.New("private policy changes the original image, placement, storage, supply or authority")
	}
	policy, err := selectDSGAFlavorPolicy(p.Namespace, p.PG, p.Region, p.Flavor)
	if err != nil || !reflect.DeepEqual(policy, trial) {
		return errors.New("native private Catalog selection differs")
	}
	if _, err := p.pilotFrozen(policy); err != nil {
		return errors.New("fixed qualification cannot reproduce the selected birth plan")
	}
	return nil
}

func pilotProjection(base, trial dsgaProjectPolicy) bool {
	return projectFixedPilot(base, trial, nil)
}

func projectFixedPilot(base, trial dsgaProjectPolicy, compact *compactPilotMaterial) bool {
	raw, err := json.Marshal(base)
	if err != nil {
		return false
	}
	var expected dsgaProjectPolicy
	if json.Unmarshal(raw, &expected) != nil {
		return false
	}
	x, t := &expected.Creation.VM, &trial.Creation.VM
	if x.Placement == nil || t.Placement == nil || x.supply() == nil || t.supply() == nil {
		return false
	}
	// The public prefix and the candidate both have pinned digests. Only the
	// new fixed v6 row can omit the v5 selection policy. Never normalize the
	// original rows or an untrusted policy supplied with the trial.
	if expected.ComputeSizing != nil {
		if !base.DefaultFlavor || base.Creation.FlavorID != "standard" || trial.ComputeSizing != nil ||
			trial.DefaultFlavor || trial.Creation.FlavorID == "" || trial.Creation.FlavorID == base.Creation.FlavorID ||
			t.ProtocolVersion != 6 || t.RuntimeContractVersion != 1 ||
			trial.Bounds.MinCPU != trial.Bounds.MaxCPU || trial.Bounds.MinMem != trial.Bounds.MaxMem {
			return false
		}
		if _, err := validateDSGAProjectPolicy(base.Creation.Namespace, base); err != nil {
			return false
		}
		if _, err := validateDSGAProjectPolicy(base.Creation.Namespace, trial); err != nil {
			return false
		}
		expected.ComputeSizing = nil
	}
	expected.DefaultFlavor = false
	expected.Bounds = trial.Bounds
	expected.Creation.FlavorID = trial.Creation.FlavorID
	expected.Creation.Budget = trial.Creation.Budget
	expected.Creation.MemorySlotBytes = trial.Creation.MemorySlotBytes
	x.ProtocolVersion = t.ProtocolVersion
	x.RuntimeContractVersion = t.RuntimeContractVersion
	x.ResourceLimits = t.ResourceLimits
	x.RunnerPodResources = t.RunnerPodResources
	allowed := map[string]dsgaSupplyLease{}
	for _, node := range x.Placement.AllowedNodeNames {
		for _, l := range x.supply().HostLeases {
			if l.Name == "neon-dsga-host-"+node && l.Namespace == base.Creation.Namespace {
				allowed[node] = l
			}
		}
	}
	leases := make([]dsgaSupplyLease, 0, len(t.Placement.AllowedNodeNames))
	for _, node := range t.Placement.AllowedNodeNames {
		l, ok := allowed[node]
		if !ok {
			return false
		}
		leases = append(leases, l)
	}
	x.Placement.AllowedNodeNames = t.Placement.AllowedNodeNames
	x.supply().HostLeases = leases
	x.supply().Automatic = t.supply().Automatic
	x.supply().Targets = t.supply().Targets
	if compact != nil {
		// Only the verified Compact release can supply these birth assets.
		// Keep service accounts, Runner, placement rules, storage and issuer
		// inherited from the actual site. Never accept a replacement row.
		expected.Creation.Image = compact.Guest
		x.KernelImage = compact.Kernel
		if !t.runnerSourceMatches(compact.Guest, trial.Creation.postgresVersion(), trial.Bounds.MinCPU, trial.Bounds.MaxCPU) ||
			t.validatePodResourcesForBounds(trial.Bounds.MaxCPU, trial.Bounds.MaxMem) != nil {
			return false
		}
		x.RunnerEnvelope = t.RunnerEnvelope
		x.CompactBoot = t.CompactBoot
		x.GenericGuest.PostgresBirth = t.GenericGuest.PostgresBirth
		x.GenericGuest.PolicyTemplates = t.GenericGuest.PolicyTemplates
		return sameOrdinaryPolicy(expected, trial)
	}
	return reflect.DeepEqual(expected, trial)
}

func (s *server) pilotSite(ctx context.Context, p computePilot) ([]byte, error) {
	for _, role := range []struct {
		name string
		obj  pilotObject
	}{{"api", p.API}, {"worker", p.Worker}} {
		doc, err := s.kube.request(ctx, http.MethodGet, s.kube.path("deployment", role.obj.Name), nil)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			return nil, err
		}
		var d struct {
			Metadata struct {
				UID               string
				Generation        int64
				Labels            map[string]string
				DeletionTimestamp *string
			}
			Spec struct {
				Replicas int32
				Template struct {
					Spec struct {
						Containers []struct {
							Name, Image string
							Env         []struct {
								Name, Value string
								ValueFrom   struct{ SecretKeyRef struct{ Name, Key string } }
							}
						}
					}
				}
			}
			Status struct {
				ObservedGeneration                 int64
				UpdatedReplicas, AvailableReplicas int32
			}
		}
		if err = json.Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		if d.Metadata.UID != role.obj.UID || d.Metadata.DeletionTimestamp != nil || d.Metadata.Labels["app.kubernetes.io/instance"] != p.Release ||
			d.Metadata.Generation <= 0 || d.Status.ObservedGeneration != d.Metadata.Generation || d.Spec.Replicas < 1 ||
			d.Status.AvailableReplicas != d.Spec.Replicas || d.Status.UpdatedReplicas != d.Spec.Replicas {
			return nil, errors.New("original ready deployment differs")
		}
		found := false
		catalog := false
		gates := map[string]bool{}
		for _, c := range d.Spec.Template.Spec.Containers {
			if c.Name == role.name && c.Image == p.Image {
				found = true
				for _, v := range c.Env {
					if v.Name == "NEON_DSGA_RUNTIME_CATALOG" && v.ValueFrom.SecretKeyRef.Name == p.Public.Name && v.ValueFrom.SecretKeyRef.Key == "catalog.json" {
						catalog = true
					}
					if v.Value == "true" {
						gates[v.Name] = true
					}
				}
			}
		}
		if !found || role.name == "api" && (!catalog || !gates["NEON_V2_CREATE_ENABLED"] || !gates["NEON_DSGA_CREATE_ENABLED"]) {
			return nil, errors.New("original API/Worker image, active creation gates or public Catalog reference differs")
		}
	}
	doc, err := s.kube.request(ctx, http.MethodGet, s.kube.path("secret", p.Public.Name), nil)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	var secret struct {
		Metadata struct {
			UID               string
			DeletionTimestamp *string
		}
		Data map[string][]byte
	}
	if err = json.Unmarshal(raw, &secret); err != nil {
		return nil, err
	}
	if secret.Metadata.UID != p.Public.UID || secret.Metadata.DeletionTimestamp != nil {
		return nil, errors.New("original runtime Secret changed")
	}
	return secret.Data["catalog.json"], nil
}

func boundedPilotFile(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if len(b) == 0 || int64(len(b)) > max {
		return nil, errors.New("pilot input size invalid")
	}
	return b, nil
}

// Use the complete draft for both fixed and elastic selections. Filtering by
// the hash in WHERE would make a conflicting reservation look absent. Keep
// the producer's exclusive lock inside its own transaction.
func (p computePilot) previousAcceptance(ctx context.Context, tx pgx.Tx, requestHash string, selected dsgaProjectPolicy) (bool, error) {
	var previous []byte
	var bound, accepted bool
	err := tx.QueryRow(ctx, `SELECT draft,
   request_hash=$3 AND org_id=$4 AND scope=$5 AND base_action='create_project',
   accepted_id IS NOT NULL
 FROM dsga_creation_reservations WHERE actor_id=$1 AND key_hash=$2`,
		p.Actor, keyHash(p.Key), requestHash, p.Organization, p.projectScope()).Scan(&previous, &bound, &accepted)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("cannot verify original qualification reservation")
	}
	if !bound {
		return false, errors.New("previous request belongs to another qualification scope")
	}
	if _, ok := p.matchesPilotRecord(previous, selected, false); !ok {
		return false, errors.New("previous request belongs to another frozen qualification plan")
	}
	return accepted, nil
}

// The reservation stores the base action. Only the operation stores the
// versioned DSGA action. Read the three records in the same database snapshot
// so a different request, credential reference or operation cannot count.
func (p computePilot) readAcceptance(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, operation, requestHash string) ([]byte, error) {
	var raw []byte
	err := db.QueryRow(ctx, `SELECT o.payload
 FROM dsga_creation_reservations r
 JOIN idempotency_keys i ON i.actor_id=r.actor_id AND i.key_hash=r.key_hash
   AND i.request_hash=r.request_hash AND i.operation_id=r.operation_id
 JOIN operations o ON o.id=r.operation_id AND o.id=r.accepted_id AND o.actor_id=r.actor_id
 WHERE r.actor_id=$1 AND r.key_hash=$2 AND r.request_hash=$3
   AND r.org_id=$4 AND r.scope=$5 AND r.base_action='create_project'
   AND o.id=$6 AND o.project_id=$7 AND o.resource_id=$7 AND o.resource_type='project'
   AND o.action='create_project_dsga_v1'
   AND (o.payload - 'dsga_creation')=(r.draft->'payload')
   AND ((o.payload->'dsga_creation') - 'credentials')=(r.draft->'plan')
   AND (o.payload#>'{dsga_creation,credentials}')=r.credential_reference`,
		p.Actor, keyHash(p.Key), requestHash, p.Organization, p.projectScope(), operation, p.Project).Scan(&raw)
	return raw, err
}

func (p computePilot) projectScope() string {
	return "POST:/organizations/" + p.Organization + "/projects"
}

// RunComputePilot submits one authenticated request in memory. It never starts an HTTP
// listener, worker, migration runner, bootstrap administrator or background services.
func RunComputePilot(ctx context.Context) error {
	if _, marked := os.LookupEnv("NEON_ORDINARY_EXPORT_SHA256"); marked {
		return errors.New("export Jobs cannot enter creation")
	}
	const root = "/run/neon-compute-pilot/"
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	contract, err := boundedPilotFile(root+"contract.json", 32<<10)
	if err != nil {
		return err
	}
	var p computePilot
	if err = decodeDSGAObject(contract, &p); err != nil {
		return err
	}
	if err = p.valid(time.Now()); err != nil {
		return err
	}
	candidate, err := boundedPilotFile(root+"catalog.json", 8<<20)
	if err != nil {
		return err
	}
	if os.Getenv("NEON_DSGA_RUNTIME_CATALOG") != "" || os.Getenv("NEON_DSGA_CREATION_POLICY") != "" || !creationEnabled() || os.Getenv("NEON_DSGA_CREATE_ENABLED") != "true" {
		return errors.New("pilot requires separate private selection and original enabled creation gates")
	}
	if err = os.Setenv("NEON_DSGA_RUNTIME_CATALOG", string(candidate)); err != nil {
		return err
	}
	defer os.Unsetenv("NEON_DSGA_RUNTIME_CATALOG")
	kube, err := newKubeClient()
	if err != nil {
		return err
	}
	if kube.namespace != p.Namespace {
		return errors.New("original Kubernetes namespace differs")
	}
	db, err := pgxpool.New(ctx, os.Getenv("NEON_V2_DATABASE_URL"))
	if err != nil {
		return err
	}
	defer db.Close()
	secret, err := boundedPilotFile(os.Getenv("NEON_V2_IDEMPOTENCY_KEY_FILE"), 8192)
	if err != nil {
		return err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(secret)))
	if err != nil || len(key) < 32 {
		return errors.New("original idempotency key unavailable")
	}
	s := &server{db: db, kube: kube, idempotencyKey: key, logger: slog.Default(), processRole: roleAPI}
	original, err := s.pilotSite(ctx, p)
	if err != nil {
		return err
	}
	if err = p.checkCatalog(original, candidate); err != nil {
		return err
	}
	selected, err := selectDSGAFlavorPolicy(p.Namespace, p.PG, p.Region, p.Flavor)
	if err != nil {
		return err
	}
	token, err := boundedPilotFile(root+"owner-token", 512)
	if err != nil {
		return err
	}
	password, err := boundedPilotFile(root+"database-password", 257)
	if err != nil {
		return err
	}
	body := projectCreateRequest{Name: p.Name, Password: strings.TrimSuffix(string(password), "\n"), DefaultBranchName: "main", RegionID: p.Region, FlavorID: p.Flavor, PostgresVersion: int(p.PG), Autoscaling: &p.Bounds}
	requestHash := s.createRequestHash(p.projectScope(), body)
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/api/v1/organizations/"+p.Organization+"/projects", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.SetPathValue("org", p.Organization)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Idempotency-Key", p.Key)
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	var gateErr error
	s.middleware(s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := userFrom(r)
		if !pilotOwner(p, u, accessFrom(r)) {
			gateErr = errors.New("explicit organization-scoped owner credential required")
			return
		}
		tx, e := db.Begin(ctx)
		if e != nil {
			gateErr = e
			return
		}
		defer tx.Rollback(ctx)
		// Hold only the membership row in a compatible shared lock. The original
		// create path still locks the organization, credential, reservation and quota.
		var role string
		if e = tx.QueryRow(ctx, "SELECT role FROM organization_members WHERE org_id=$1 AND user_id=$2 FOR SHARE", p.Organization, p.Actor).Scan(&role); e != nil || roleLevel(role) < 3 {
			gateErr = errors.New("original organization management role changed")
			return
		}
		var creator bool
		if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM audit_events WHERE actor_id=$1 AND action='create_organization' AND resource_type='organization' AND resource_id=$2 AND outcome='succeeded')", p.Actor, p.Organization).Scan(&creator); e != nil || !creator {
			gateErr = errors.New("original qualification organization creator evidence missing")
			return
		}
		var others bool
		if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE org_id=$1 AND id<>$2 AND deleted_at IS NULL)", p.Organization, p.Project).Scan(&others); e != nil || others {
			gateErr = errors.New("dedicated qualification organization has unrelated projects or is unavailable")
			return
		}
		accepted, e := p.previousAcceptance(ctx, tx, requestHash, selected)
		if e != nil {
			gateErr = e
			return
		}
		if !time.Now().Before(time.Unix(p.Expires, 0)) {
			gateErr = errors.New("qualification window closed")
			return
		}
		if accepted {
			// Never enter creation again for an accepted original. The final
			// read below binds its exact operation to the original reservation.
			if !s.replayCreate(w, r, p.Key, requestHash, "", "project") {
				gateErr = errors.New("accepted request has no replay record; inspect the original operation")
			}
			return
		}
		s.createProject(w, r)
	}), true)).ServeHTTP(recorder, req)
	if gateErr != nil {
		return gateErr
	}
	if recorder.Code != http.StatusAccepted {
		return pilotCreationError(recorder.Code, recorder.Body.Bytes())
	}
	var out struct {
		Resource  struct{ ID string }
		Operation struct{ ID string }
	}
	if err = json.Unmarshal(recorder.Body.Bytes(), &out); err != nil || out.Resource.ID != p.Project || out.Operation.ID == "" {
		return errors.New("accepted project receipt differs; retain the original key")
	}
	rawOperation, err := p.readAcceptance(ctx, db, out.Operation.ID, requestHash)
	frozen, matches := p.matchesPilotRecord(rawOperation, selected, true)
	if err != nil || !matches {
		return errors.New("accepted operation's original plan differs; retain the original request and inspect it")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"status": "accepted", "project": out.Resource.ID, "operation": out.Operation.ID, "candidateSHA256": p.Candidate, "frozenPlanSHA256": pilotSHA(frozen)})
}

func pilotOwner(p computePilot, u user, a resourceAccess) bool {
	return u.APIKey && u.ID == p.Actor && u.KeyID != "" && u.KeyID == p.OwnerKey && u.KeyOrg == p.Organization && u.KeyProject == "" && roleLevel(u.KeyRole) >= 2 &&
		a.OrganizationID == p.Organization && roleLevel(a.OrganizationRole) >= 3 && a.Level >= 2
}
