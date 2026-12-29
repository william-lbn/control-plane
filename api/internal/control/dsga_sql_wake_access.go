package control

import (
	"context"

	"github.com/william-lbn/control-plane/api/internal/adapter"
)

// Read-only pre-authentication check. While the new VM is starting the
// retained route still names the retired VM. Once the new route is visible
// the Worker's control_probe must finish before the client is told to login.
// Neither state authorizes another wake. No tenant SQL or Kubernetes writes.
func (s *server) sqlWakeAccessProgress(ctx context.Context, b adapter.ManagedSQLBinding) (adapter.SQLWakeReply, bool, error) {
	var state string
	var live, pending bool
	err := s.db.QueryRow(ctx, `SELECT e.state, EXISTS(
 SELECT 1 FROM operations c
 JOIN dsga_creation_bindings cb ON cb.operation_id=c.id
 JOIN dsga_creation_services v ON v.operation_id=c.id AND v.vm_uid=cb.vm_uid AND v.service_kind='postgres'
 WHERE c.project_id=e.project_id AND c.state='succeeded' AND c.payload->>'endpoint_id'=e.id
 AND c.payload->>'branch_id'=e.branch_id
 AND ((e.dsga_runtime_operation_id=c.id AND c.action='resume_endpoint_dsga_v1') OR
 (e.dsga_runtime_operation_id IS NULL AND c.action IN ('create_project_dsga_v1','create_endpoint_dsga_v1')))
 AND cb.vm_uid=$6 AND cb.config_uid=$7 AND cb.incarnation=$8 AND cb.compute_instance_id=$9 AND v.service_uid=$10),
 EXISTS(
 SELECT 1 FROM operations r
 JOIN operations gone ON gone.id=r.payload->>'resume_from' AND gone.project_id=e.project_id
 JOIN operations c ON c.id=gone.payload->>'creation_operation_id' AND c.project_id=e.project_id
 JOIN dsga_creation_bindings original ON original.operation_id=c.id
 WHERE r.project_id=e.project_id AND r.resource_type='endpoint' AND r.resource_id=e.id
 AND r.payload->>'endpoint_id'=e.id AND r.payload->>'branch_id'=e.branch_id
 AND r.action='resume_endpoint_dsga_v1' AND r.state IN ('queued','running','retry_wait')
 AND gone.resource_id=e.id AND gone.action='suspend_endpoint_dsga_v1' AND gone.state='succeeded'
 AND c.state='succeeded' AND c.payload->>'endpoint_id'=e.id AND original.compute_instance_id=$9
 AND ((e.dsga_runtime_operation_id=c.id AND c.action='resume_endpoint_dsga_v1') OR
 (e.dsga_runtime_operation_id IS NULL AND c.action IN ('create_project_dsga_v1','create_endpoint_dsga_v1'))))
 FROM endpoints e JOIN projects p ON p.id=e.project_id
 JOIN organizations org ON org.id=p.org_id AND org.state='active'
 JOIN branches br ON br.id=e.branch_id AND br.project_id=p.id
 WHERE p.id=$1 AND e.id=$2 AND br.id=$3 AND p.tenant_id=$4 AND br.timeline_id=$5
 AND p.state='ready' AND br.state='ready' AND p.deleted_at IS NULL AND br.deleted_at IS NULL
 AND (br.expires_at IS NULL OR br.expires_at>now()) AND e.deleted_at IS NULL AND e.workload_kind='neonvm'`,
		b.ProjectID, b.EndpointID, b.BranchID, b.TenantID, b.TimelineID, b.VMUID, b.ConfigSecretUID, b.Incarnation, b.ComputeInstanceID, b.ServiceUID).Scan(&state, &live, &pending)
	if err != nil {
		return adapter.SQLWakeReply{}, false, err
	}
	return sqlWakeAccessStatus(state, live, pending)
}

func sqlWakeAccessStatus(state string, live, pending bool) (adapter.SQLWakeReply, bool, error) {
	switch {
	case state == "active" && live && !pending:
		return adapter.SQLWakeReply{Ready: true}, true, nil
	case state == "suspended" && pending:
		return adapter.SQLWakeReply{Pending: true}, true, nil
	case state == "suspended":
		// Only the full original retirement proof may issue a challenge.
		return adapter.SQLWakeReply{}, false, nil
	default:
		return adapter.SQLWakeReply{}, false, errSQLWake
	}
}
