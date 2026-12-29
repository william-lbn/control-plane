package control

import (
	"context"
	"encoding/json"
	"os"

	"github.com/jackc/pgx/v5"
)

type lifecycleReader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type endpointLifecycleStatus struct {
	project    string
	version    int64
	managed    bool
	capability lifecycleCapability
}

// Read the selected generation, never any historical VM. The binding, supply
// receipt and release must support this endpoint's original resume envelope.
// Only the capability projection is returned to the browser.
const endpointLifecycleQuery = `SELECT e.id,e.project_id,e.version,
 e.state='active' AND e.workload_kind='neonvm',` + dsgaEndpointLifecycleExists + `,
 EXISTS(SELECT 1 FROM operations x WHERE x.project_id=e.project_id AND x.resource_id=e.id
 AND x.resource_type='endpoint' AND x.action IN ($2,'suspend_endpoint')
 AND (x.state IN ('queued','running','retry_wait') OR (x.state='failed' AND x.retryable))),
 p.postgres_version,p.region_id,current_owner.payload,p.org_id,e.workload_name,
 COALESCE(current_owner.resume_visible,false)
 FROM endpoints e JOIN projects p ON p.id=e.project_id
 LEFT JOIN LATERAL (
   SELECT o.payload,(
     e.workload_kind='neonvm' AND e.workload_name=b.vm_name
     AND e.endpoint_type=o.payload->>'endpoint_type' AND p.tenant_id=o.payload->>'tenant_id'
     AND p.id=o.payload->>'project_id'
     AND o.payload->'min_cpu_milli'=to_jsonb(e.min_cpu_milli)
     AND o.payload->'max_cpu_milli'=to_jsonb(e.max_cpu_milli)
     AND e.min_memory_mib<=e.max_memory_mib
     AND o.payload->'min_memory_mib'<=to_jsonb(e.min_memory_mib)
     AND o.payload->'max_memory_mib'>=to_jsonb(e.max_memory_mib)
     AND b.compute_instance_id=o.payload#>>'{dsga_creation,compute_instance_id}'
     AND b.incarnation=o.payload#>>'{dsga_creation,incarnation}'
     AND b.namespace=o.payload#>>'{dsga_creation,namespace}'
     AND EXISTS (SELECT 1 FROM dsga_creation_services v WHERE v.operation_id=o.id
       AND v.vm_uid=b.vm_uid AND v.service_kind='postgres')
     AND EXISTS (SELECT 1 FROM branch_service_instances v WHERE v.branch_id=e.branch_id
       AND v.service_kind='postgres' AND v.driver_version='dsga-v1')
     AND NOT EXISTS (SELECT 1 FROM default_database_owners d
       WHERE d.project_id=e.project_id AND d.branch_id=e.branch_id AND d.state='updating')
     AND NOT EXISTS (SELECT 1 FROM operations work WHERE work.project_id=e.project_id
       AND work.state IN ('queued','running','retry_wait')
       AND ((work.resource_type='endpoint' AND work.resource_id=e.id)
         OR (work.resource_type='branch_catalog' AND work.resource_id=e.branch_id)
         OR (work.resource_type IN ('managed_auth','data_api') AND work.payload->>'endpoint_id'=e.id)
         OR (work.resource_type='function' AND work.action='delete_function'
             AND EXISTS (SELECT 1 FROM function_definitions f WHERE f.id=work.resource_id
               AND f.project_id=e.project_id AND f.endpoint_id=e.id))))
     AND (e.state='active' OR (e.state='suspended' AND EXISTS (
       SELECT 1 FROM operations gone
       JOIN dsga_suspension_retirements retired ON retired.operation_id=gone.id AND retired.vm_uid=b.vm_uid
       JOIN dsga_suspension_intents i ON i.operation_id=gone.id
       JOIN operation_steps st ON st.operation_id=gone.id AND st.ordinal=1 AND st.name=$3 AND st.state='succeeded'
       WHERE gone.project_id=e.project_id AND gone.resource_id=e.id AND gone.resource_type='endpoint'
       AND gone.action=$2 AND gone.state='succeeded' AND gone.finished_at IS NOT NULL
       AND gone.lease_owner IS NULL AND gone.lease_expires_at IS NULL
       AND gone.payload->>'creation_operation_id'=o.id AND gone.payload->>'vm_uid'=b.vm_uid
       AND gone.payload->>'branch_id'=e.branch_id
       AND i.intent#>>'{selection,next,instance,pg_boot_id}' ~ '^[1-9][0-9]{0,19}$'
       AND (length(i.intent#>>'{selection,next,instance,pg_boot_id}')<20
         OR i.intent#>>'{selection,next,instance,pg_boot_id}'<='18446744073709551615')
       AND NOT EXISTS (
         SELECT 1 FROM operations attempt WHERE attempt.action='resume_endpoint_dsga_v1'
         AND attempt.payload->>'resume_from'=gone.id AND NOT EXISTS (
           SELECT 1 FROM dsga_failed_resume_retirements r
           JOIN dsga_failed_resume_settlements settled ON settled.operation_id=r.operation_id
           JOIN operations done ON done.id=r.operation_id AND done.state='succeeded'
           WHERE r.failed_resume_operation_id=attempt.id AND attempt.state='failed'
         ))
     )))
   ) AS resume_visible
   FROM operations o
   JOIN dsga_creation_bindings b ON b.operation_id=o.id
   JOIN branches br ON br.project_id=e.project_id AND br.id=e.branch_id
   WHERE o.project_id=e.project_id AND o.payload->>'endpoint_id'=e.id
   AND o.payload->>'branch_id'=e.branch_id AND o.payload->>'timeline_id'=br.timeline_id
   AND br.state='ready' AND br.deleted_at IS NULL AND br.expires_at IS NULL
   AND p.state='ready' AND p.source='managed' AND p.deleted_at IS NULL
   AND o.state='succeeded' AND o.finished_at IS NOT NULL AND b.config_uid IS NOT NULL
   AND ((e.dsga_runtime_operation_id=o.id AND o.action='resume_endpoint_dsga_v1')
     OR (e.dsga_runtime_operation_id IS NULL AND o.action IN ('create_project_dsga_v1','create_endpoint_dsga_v1')
     AND (SELECT count(*) FROM operations original
       JOIN dsga_creation_bindings earlier ON earlier.operation_id=original.id
       WHERE original.project_id=e.project_id AND original.payload->>'endpoint_id'=e.id
       AND original.action IN ('create_project_dsga_v1','create_endpoint_dsga_v1'))=1))
   AND EXISTS(SELECT 1 FROM dsga_creation_supply_facts f WHERE f.operation_id=o.id AND f.kind='runtime_selection')
 ) current_owner ON true
 WHERE e.id=ANY($1::text[]) AND e.deleted_at IS NULL`

func supportsIdleResume(policies []dsgaProjectPolicy, major uint32, region string, raw []byte) bool {
	var previous struct {
		createPayload
		Plan dsgaCreationPlan `json:"dsga_creation"`
	}
	if json.Unmarshal(raw, &previous) != nil || previous.Plan.PostgresVersion != major ||
		previous.Plan.VM.supply() == nil || previous.Plan.Credentials.validate() != nil || previous.Plan.validate(previous.createPayload) != nil {
		return false
	}
	release, err := selectDSGAFlavorFrom(policies, major, region, previous.Plan.FlavorID)
	if err != nil || !release.Creation.RetainedCatalog || release.Creation.VM.supply() == nil ||
		release.Creation.Namespace != previous.Plan.Namespace || release.Creation.Storage != previous.Plan.Storage {
		return false
	}
	b := createBounds{previous.MinCPU, previous.MaxCPU, previous.MinMem, previous.MaxMem}
	_, _, err = release.requestedCompute(&b)
	return err == nil
}

func (s *server) readEndpointLifecycle(ctx context.Context, db lifecycleReader, ids []string) (map[string]endpointLifecycleStatus, error) {
	rows, err := db.Query(ctx, endpointLifecycleQuery, ids, dsgaSuspendAction, dsgaSuspensionSteps[1])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]endpointLifecycleStatus, len(ids))
	var policies []dsgaProjectPolicy
	loaded := false
	for rows.Next() {
		var status endpointLifecycleStatus
		var endpoint, region, org, workload string
		var active, pending, resumeVisible bool
		var major uint32
		var owner []byte
		if err := rows.Scan(&endpoint, &status.project, &status.version, &active, &status.managed, &pending, &major, &region, &owner, &org, &workload, &resumeVisible); err != nil {
			return nil, err
		}
		switch {
		case !active:
			status.capability = idleCapability("endpoint_not_active", false)
		case pending:
			status.capability = idleCapability("suspension_pending", false)
		case !status.managed:
			status.capability = legacyIdleCapability()
		default:
			status.capability = s.dsgaIdleCapability(len(owner) > 0, false)
		}
		// Resume is separately authorized. A project editor can still
		// explicitly restore a suspended endpoint when automatic idle
		// suspension is disabled. Preview never admits or queues work.
		if status.managed {
			evidence := resumeVisible && !pending && workload == kubeName(endpoint)
			compatible := false
			if status.capability.Enabled || (evidence && s.kube != nil) {
				if !loaded {
					policies, _ = readDSGARuntimePolicies(s.kube.namespace)
					loaded = true
				}
				compatible = supportsIdleResume(policies, major, region, owner)
			}
			if status.capability.Enabled && !compatible {
				status.capability = idleCapability("runtime_unavailable", true)
			}
			status.capability.ResumeMode = s.endpointResumeMode(ctx, org, status.project, evidence && compatible)
		}
		result[endpoint] = status
	}
	return result, rows.Err()
}

func (s *server) decorateLifecycleCapabilities(ctx context.Context, items []record) {
	if len(items) == 0 {
		return
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		item["lifecycle_capability"] = idleCapability("metadata_unavailable", false)
		ids = append(ids, stringVal(item["id"]))
	}
	statuses, err := s.readEndpointLifecycle(ctx, s.db, ids)
	if err != nil {
		return
	}
	for _, item := range items {
		if status, ok := statuses[stringVal(item["id"])]; ok && status.project == item["project_id"] && status.version == item["version"] {
			item["lifecycle_capability"] = status.capability
		}
	}
}

// The request middleware has already checked current membership and intersected
// the issuer's project access with the key's own limits. Never infer permissions
// from a site-wide feature switch, a selector or an account-level role.
func (s *server) endpointResumeMode(ctx context.Context, org, project string, verified bool) string {
	if !verified || s.kube == nil || len(s.idempotencyKey) < 32 || !creationEnabled() || os.Getenv("NEON_DSGA_SUSPENSION_ENABLED") != "true" {
		return "unavailable"
	}
	u, _ := ctx.Value(userKey).(user)
	access, _ := ctx.Value(resourceAccessKey{}).(resourceAccess)
	if u.ID == "" || project == "" || org == "" || access.OrganizationID != org || access.Level < 2 {
		return "unavailable"
	}
	if u.APIKey {
		if u.KeyID == "" || roleLevel(u.KeyRole) < 2 || (u.KeyOrg != "" && u.KeyOrg != org) || (u.KeyProject != "" && u.KeyProject != project) {
			return "unavailable"
		}
	} else if u.CSRFHash == "" {
		return "unavailable"
	}
	return "explicit"
}
