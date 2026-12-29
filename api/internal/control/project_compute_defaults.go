package control

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	errComputeDefaultsChanged = errors.New("compute defaults or catalog changed")
	errComputeDefaultsInvalid = errors.New("invalid compute default selection")
	computeCatalogToken       = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

const maxComputeRevision int64 = 1<<53 - 1

type projectComputeDefaults struct {
	ProjectID           string              `json:"project_id"`
	PostgresVersion     uint32              `json:"postgres_version"`
	RegionID            string              `json:"region_id"`
	FlavorID            string              `json:"flavor_id"`
	Autoscaling         createBounds        `json:"autoscaling"`
	Revision            int64               `json:"revision"`
	CatalogVersion      string              `json:"catalog_version"`
	Inherited           bool                `json:"inherited"`
	Stale               bool                `json:"stale"`
	Lifecycle           computeLifecycle    `json:"lifecycle"`
	LifecycleInherited  bool                `json:"lifecycle_inherited"`
	LifecycleCapability lifecycleCapability `json:"lifecycle_capability"`
}

type projectComputePatch struct {
	Revision           *int64           `json:"revision"`
	CatalogVersion     string           `json:"catalog_version"`
	Inherited          bool             `json:"inherited,omitempty"`
	FlavorID           *string          `json:"flavor_id,omitempty"`
	Autoscaling        *createBounds    `json:"autoscaling,omitempty"`
	Lifecycle          computeLifecycle `json:"lifecycle,omitzero"`
	LifecycleInherited bool             `json:"lifecycle_inherited,omitempty"`
}

func (p projectComputePatch) hasSizing() bool {
	return p.Inherited || p.FlavorID != nil || p.Autoscaling != nil
}

func (p projectComputePatch) valid() bool {
	if p.Revision == nil || *p.Revision < 0 || *p.Revision >= maxComputeRevision || !computeCatalogToken.MatchString(p.CatalogVersion) {
		return false
	}
	if p.Lifecycle != (computeLifecycle{}) && (p.LifecycleInherited || !p.Lifecycle.valid()) {
		return false
	}
	if !p.hasSizing() {
		return p.LifecycleInherited || p.Lifecycle.valid()
	}
	if p.Inherited {
		return p.FlavorID == nil && p.Autoscaling == nil
	}
	return p.FlavorID != nil && validDSGAFlavorID(*p.FlavorID) && p.Autoscaling != nil
}

// Hash the validated release snapshot for the exact PostgreSQL major and region.
// Include qualification and Runner constraints, but expose only the opaque token.
// Reordering entries or publishing a different major does not change the token.
type projectComputeCatalog struct {
	policies []dsgaProjectPolicy
	version  string
}

func (d projectComputeDefaults) catalog(rows []dsgaProjectPolicy) projectComputeCatalog {
	var policies []dsgaProjectPolicy
	for _, row := range rows {
		if row.Creation.postgresVersion() == d.PostgresVersion && row.Region == d.RegionID {
			policies = append(policies, row)
		}
	}
	sort.Slice(policies, func(i, j int) bool { return policies[i].Creation.FlavorID < policies[j].Creation.FlavorID })
	return projectComputeCatalog{policies, requestHash("project-compute-defaults-v1", policies)}
}

func (d projectComputeDefaults) selectCompute(c projectComputeCatalog, flavor string, b *createBounds) (dsgaProjectPolicy, createBounds, dsgaCreationPolicy, error) {
	policy, err := selectDSGAFlavorFrom(c.policies, d.PostgresVersion, d.RegionID, flavor)
	if err != nil || !policy.Creation.RetainedCatalog {
		return dsgaProjectPolicy{}, createBounds{}, dsgaCreationPolicy{}, errDSGARuntimeUnavailable
	}
	bounds, creation, err := policy.requestedCompute(b)
	return policy, bounds, creation, err
}

// A stale saved preference remains visible verbatim. Return the current token
// so the administrator can explicitly replace or reset it after review.
func (d projectComputeDefaults) view(c projectComputeCatalog) (projectComputeDefaults, error) {
	previous := d.CatalogVersion
	d.CatalogVersion = c.version
	if d.Inherited {
		policy, bounds, _, err := d.selectCompute(c, "", nil)
		if err != nil {
			return d, err
		}
		d.FlavorID, d.Autoscaling = policy.Creation.FlavorID, bounds
	} else {
		policy, _, _, err := d.selectCompute(c, d.FlavorID, &d.Autoscaling)
		d.Stale = previous != c.version || err != nil || policy.Creation.FlavorID != d.FlavorID
	}
	return d, nil
}

func (d projectComputeDefaults) apply(c projectComputeCatalog, p projectComputePatch) (projectComputeDefaults, error) {
	if !p.valid() {
		return d, errComputeDefaultsInvalid
	}
	if *p.Revision != d.Revision || p.CatalogVersion != c.version {
		return d, errComputeDefaultsChanged
	}
	d.Revision++
	switch {
	case p.LifecycleInherited:
		d.Lifecycle, d.LifecycleInherited = defaultComputeLifecycle(), true
	case p.Lifecycle != (computeLifecycle{}):
		d.Lifecycle, d.LifecycleInherited = p.Lifecycle, false
	}
	// A lifecycle-only save must not revalidate or relabel a stale flavor
	// with the current catalog token. It can still disable an unavailable policy.
	if !p.hasSizing() {
		return d, nil
	}
	d.Inherited = p.Inherited
	d.Stale = false
	d.FlavorID, d.CatalogVersion, d.Autoscaling = "", "", createBounds{}
	if p.Inherited {
		_, _, _, err := d.selectCompute(c, "", nil)
		return d, err
	}
	policy, bounds, _, err := d.selectCompute(c, *p.FlavorID, p.Autoscaling)
	if err != nil {
		return d, err
	}
	// The empty ID is explicit only on pre-v3 single-flavor releases.
	if policy.Creation.FlavorID != *p.FlavorID {
		return d, errComputeDefaultsInvalid
	}
	d.FlavorID, d.CatalogVersion, d.Autoscaling = *p.FlavorID, c.version, bounds
	return d, nil
}

func (d projectComputeDefaults) endpoint(c projectComputeCatalog, body endpointCreateRequest) (dsgaProjectPolicy, createBounds, dsgaCreationPolicy, error) {
	reject := func(err error) (dsgaProjectPolicy, createBounds, dsgaCreationPolicy, error) {
		return dsgaProjectPolicy{}, createBounds{}, dsgaCreationPolicy{}, err
	}
	explicit := body.FlavorID != "" || body.Autoscaling != nil
	if body.Lifecycle != (computeLifecycle{}) && (!body.Lifecycle.valid() || body.CatalogVersion == "") {
		return reject(errComputeDefaultsInvalid)
	}
	if rev := body.LifecycleRevision; rev != nil {
		if !explicit || body.Lifecycle != (computeLifecycle{}) || body.CatalogVersion == "" || *rev < 0 || *rev > maxComputeRevision {
			return reject(errComputeDefaultsInvalid)
		}
		if *rev != d.Revision {
			return reject(errComputeDefaultsChanged)
		}
	}
	// Legacy clients send neither guard. A versioned inheritance request
	// must protect both the catalog and the project selection it previewed.
	if body.CatalogVersion != "" && (!computeCatalogToken.MatchString(body.CatalogVersion) || (!explicit && body.ComputeDefaultsRevision == nil)) {
		return reject(errComputeDefaultsInvalid)
	}
	if rev := body.ComputeDefaultsRevision; rev != nil {
		if explicit || *rev < 0 || *rev > maxComputeRevision || body.CatalogVersion == "" {
			return reject(errComputeDefaultsInvalid)
		}
		if *rev != d.Revision {
			return reject(errComputeDefaultsChanged)
		}
	}
	if body.CatalogVersion != "" && body.CatalogVersion != c.version {
		return reject(errComputeDefaultsChanged)
	}
	if explicit || d.Inherited {
		// Preserve existing flavor-only and bounds-only calls. Never combine
		// part of an override with a saved project selection.
		return d.selectCompute(c, body.FlavorID, body.Autoscaling)
	}
	if d.CatalogVersion != c.version {
		return reject(errComputeDefaultsChanged)
	}
	policy, bounds, creation, err := d.selectCompute(c, d.FlavorID, &d.Autoscaling)
	if err != nil || policy.Creation.FlavorID != d.FlavorID {
		return reject(errComputeDefaultsChanged)
	}
	return policy, bounds, creation, nil
}

// Project state and the optional row are read at one snapshot. PATCH and new
// reservations already hold the same project lock before this statement.
func readProjectComputeDefaults(ctx context.Context, db connectionDefaultReader, project string) (projectComputeDefaults, error) {
	d := projectComputeDefaults{ProjectID: project}
	b := &d.Autoscaling
	err := db.QueryRow(ctx, `SELECT p.postgres_version,p.region_id,COALESCE(d.revision,0),
 COALESCE(d.catalog_version,''),COALESCE(d.flavor_id,''),COALESCE(d.min_cpu_milli,0),
 COALESCE(d.max_cpu_milli,0),COALESCE(d.min_memory_mib,0),COALESCE(d.max_memory_mib,0),
 d.scale_to_zero IS NULL,COALESCE(d.scale_to_zero,false),COALESCE(d.idle_timeout_seconds,$2::integer)
 FROM projects p LEFT JOIN project_compute_defaults d ON d.project_id=p.id
 WHERE p.id=$1 AND p.state='ready' AND p.source='managed' AND p.deleted_at IS NULL
 AND EXISTS(SELECT 1 FROM operations WHERE project_id=p.id AND action='create_project_dsga_v1')`, project, defaultIdleSeconds).
		Scan(&d.PostgresVersion, &d.RegionID, &d.Revision, &d.CatalogVersion, &d.FlavorID, &b.MinCPU, &b.MaxCPU, &b.MinMem, &b.MaxMem, &d.LifecycleInherited, &d.Lifecycle.ScaleToZero, &d.Lifecycle.IdleTimeoutSeconds)
	d.Inherited = d.CatalogVersion == ""
	if errors.Is(err, pgx.ErrNoRows) {
		err = errDSGARuntimeUnavailable
	}
	return d, err
}

func (s *server) resolveEndpointCompute(ctx context.Context, tx pgx.Tx, project string, version uint32, region string, body endpointCreateRequest) (dsgaProjectPolicy, createBounds, dsgaCreationPolicy, computeLifecycle, error) {
	d, err := readProjectComputeDefaults(ctx, tx, project)
	if err != nil {
		return dsgaProjectPolicy{}, createBounds{}, dsgaCreationPolicy{}, computeLifecycle{}, err
	}
	if version != d.PostgresVersion || region != d.RegionID {
		return dsgaProjectPolicy{}, createBounds{}, dsgaCreationPolicy{}, computeLifecycle{}, errDSGARuntimeUnavailable
	}
	rows, err := readDSGARuntimePolicies(s.kube.namespace)
	if err != nil {
		return dsgaProjectPolicy{}, createBounds{}, dsgaCreationPolicy{}, computeLifecycle{}, errDSGARuntimeUnavailable
	}
	policy, bounds, creation, err := d.endpoint(d.catalog(rows), body)
	if err != nil {
		return policy, bounds, creation, computeLifecycle{}, err
	}
	idle := d.Lifecycle
	if body.Lifecycle != (computeLifecycle{}) {
		idle = body.Lifecycle
	}
	if !idle.valid() {
		return policy, bounds, creation, computeLifecycle{}, errLifecycleInvalid
	}
	if idle.ScaleToZero && !s.birthIdleCapability(creation).Enabled {
		return policy, bounds, creation, computeLifecycle{}, errLifecycleUnavailable
	}
	return policy, bounds, creation, idle, nil
}

func (s *server) projectComputeDefaults(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.kube == nil {
		s.dsgaCreationFailure(w, r, errDSGARuntimeUnavailable)
		return
	}
	project := r.PathValue("project")
	var result projectComputeDefaults
	var err error
	if r.Method == http.MethodPatch {
		var p projectComputePatch
		if readJSON(r, &p) != nil || !p.valid() {
			s.dsgaCreationFailure(w, r, errComputeDefaultsInvalid)
			return
		}
		result, err = s.saveProjectComputeDefaults(r, p)
	} else {
		var d projectComputeDefaults
		d, err = readProjectComputeDefaults(r.Context(), s.db, project)
		if err == nil {
			var rows []dsgaProjectPolicy
			rows, err = readDSGARuntimePolicies(s.kube.namespace)
			if err == nil {
				result, err = s.defaultsView(d, d.catalog(rows))
			}
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, errDSGACreationAuthority):
			fail(w, r, 403, "forbidden", "Current project administrator permission is required")
		case errors.Is(err, errLifecycleUnavailable), errors.Is(err, errLifecycleInvalid), errors.Is(err, errComputeDefaultsInvalid), errors.Is(err, errComputeDefaultsChanged),
			errors.Is(err, errDSGARuntimeUnavailable), errors.Is(err, errDSGAProjectBounds):
			s.dsgaCreationFailure(w, r, err)
		default:
			fail(w, r, 503, "compute_defaults_unavailable", "Read back the project defaults before attempting another save")
		}
		return
	}
	jsonResponse(w, http.StatusOK, result)
}

func (s *server) saveProjectComputeDefaults(r *http.Request, p projectComputePatch) (projectComputeDefaults, error) {
	var empty projectComputeDefaults
	u, project, org := userFrom(r), r.PathValue("project"), accessFrom(r).OrganizationID
	ctx, err := dsgaCreationRequestContext(r)
	if err != nil || (u.APIKey && roleLevel(u.KeyRole) < 3) {
		return empty, errDSGACreationAuthority
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback(ctx)
	if _, _, _, err = lockDSGAProjectActor(ctx, tx, org, project, u.ID, 3); err != nil {
		return empty, err
	}
	if err = lockDSGARequestCredentialForProject(ctx, tx, org, u.ID, project); err != nil {
		return empty, err
	}
	d, err := readProjectComputeDefaults(ctx, tx, project)
	if err != nil {
		return empty, err
	}
	rows, err := readDSGARuntimePolicies(s.kube.namespace)
	if err != nil {
		return empty, err
	}
	catalog := d.catalog(rows)
	next, err := d.apply(catalog, p)
	if err != nil {
		return empty, err
	}
	var scale, seconds any
	if !next.LifecycleInherited {
		scale, seconds = next.Lifecycle.ScaleToZero, next.Lifecycle.IdleTimeoutSeconds
	}
	b := next.Autoscaling
	tag, err := tx.Exec(ctx, `INSERT INTO project_compute_defaults(project_id,revision,catalog_version,flavor_id,
 min_cpu_milli,max_cpu_milli,min_memory_mib,max_memory_mib,scale_to_zero,idle_timeout_seconds)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
 ON CONFLICT(project_id) DO UPDATE SET revision=EXCLUDED.revision,catalog_version=EXCLUDED.catalog_version,
 flavor_id=EXCLUDED.flavor_id,min_cpu_milli=EXCLUDED.min_cpu_milli,max_cpu_milli=EXCLUDED.max_cpu_milli,
 min_memory_mib=EXCLUDED.min_memory_mib,max_memory_mib=EXCLUDED.max_memory_mib,
 scale_to_zero=EXCLUDED.scale_to_zero,idle_timeout_seconds=EXCLUDED.idle_timeout_seconds
 WHERE project_compute_defaults.revision=EXCLUDED.revision-1`,
		project, next.Revision, next.CatalogVersion, next.FlavorID, b.MinCPU, b.MaxCPU, b.MinMem, b.MaxMem, scale, seconds)
	if err != nil {
		return empty, err
	}
	if tag.RowsAffected() != 1 {
		return empty, errComputeDefaultsChanged
	}
	stored, err := readProjectComputeDefaults(ctx, tx, project)
	if err != nil {
		return empty, err
	}
	if stored != next {
		return empty, errComputeDefaultsChanged
	}
	result, err := s.defaultsView(stored, catalog)
	if err != nil {
		return empty, err
	}
	if p.Lifecycle.ScaleToZero && !result.LifecycleCapability.Enabled {
		return empty, errLifecycleUnavailable
	}
	if _, err = tx.Exec(ctx, `INSERT INTO audit_events(actor_id,action,resource_type,resource_id,outcome,request_id)
 VALUES($1,'update_compute_defaults','project',$2,'succeeded',$3)`, u.ID, project, requestID(r)); err != nil {
		return empty, err
	}
	if err = lockDSGARequestCredentialForProject(ctx, tx, org, u.ID, project); err != nil {
		return empty, err
	}
	return result, tx.Commit(ctx)
}
