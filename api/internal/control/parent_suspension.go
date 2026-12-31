package control

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// The VM and Postgres Service UIDs are stored in the existing expected-UID
// maps. Older workers reject these maps for parent deletion and recovery.
// The retained route is pinned to the original Service UID even after VM garbage collection.
type parentSuspension struct {
	BranchID    string `json:"branch_id"`
	OperationID string `json:"suspension_operation_id"`
}

type parentCompute struct {
	endpoint, branch, state, kind string
}

var errParentComputeNotReady = errors.New("parent contains a compute that cannot be retired")

func lockParentComputes(ctx context.Context, tx pgx.Tx, p *deletionPayload) error {
	rows, err := tx.Query(ctx, `SELECT id,branch_id,state,workload_kind FROM endpoints
 WHERE project_id=$1 AND branch_id=ANY($2::text[]) AND deleted_at IS NULL ORDER BY id FOR UPDATE`, p.ProjectID, p.BranchIDs)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (parentCompute, error) {
		var endpoint parentCompute
		err := row.Scan(&endpoint.endpoint, &endpoint.branch, &endpoint.state, &endpoint.kind)
		return endpoint, err
	})
	if err != nil {
		return err
	}
	// Finish reading and locking the complete set before using the tx again.
	for _, c := range list {
		if c.kind != "neonvm" || (c.state != "active" && c.state != "suspended") {
			return errParentComputeNotReady
		}
		p.EndpointIDs = append(p.EndpointIDs, c.endpoint)
		if c.state == "suspended" {
			src, err := readSuspendedEndpointDeletionSource(ctx, tx, endpointDeletionPayload{
				ProjectID: p.ProjectID, BranchID: c.branch, EndpointID: c.endpoint,
			})
			if err != nil {
				return err
			}
			if err := p.rememberSuspension(c, src); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *deletionPayload) rememberSuspension(c parentCompute, src suspendedEndpointDeletionSource) error {
	if src.Scope.ProjectID != p.ProjectID || src.Scope.BranchID != c.branch || src.Scope.EndpointID != c.endpoint ||
		c.state != "suspended" || c.kind != "neonvm" || src.Operation == "" || src.VMUID == "" || src.ServiceUID == "" {
		return errDSGACreationIdentity
	}
	if p.Suspensions == nil {
		p.Suspensions = make(map[string]parentSuspension)
		p.ExpectedVMUIDs = make(map[string]string)
		p.ExpectedServiceUIDs = make(map[string]string)
	}
	if _, exists := p.Suspensions[c.endpoint]; exists {
		return errDSGACreationIdentity
	}
	p.Suspensions[c.endpoint] = parentSuspension{BranchID: c.branch, OperationID: src.Operation}
	p.ExpectedVMUIDs[c.endpoint] = src.VMUID
	p.ExpectedServiceUIDs[c.endpoint] = src.ServiceUID
	return nil
}

func (p deletionPayload) parentComputeGroups() (active, suspended []string, err error) {
	if p.ExpirationGeneration != 0 || len(p.Suspensions) != len(p.ExpectedVMUIDs) || len(p.Suspensions) != len(p.ExpectedServiceUIDs) {
		return nil, nil, errDSGACreationIdentity
	}
	if len(p.Suspensions) == 0 {
		return p.EndpointIDs, []string{}, nil
	}
	branches := map[string]bool{}
	for _, b := range p.BranchIDs {
		branches[b] = true
	}
	seen := map[string]bool{}
	for _, ep := range p.EndpointIDs {
		key := selector(ep)
		if ep == "" || seen[key] {
			return nil, nil, errDSGACreationIdentity
		}
		seen[key] = true
		pin, ok := p.Suspensions[ep]
		if !ok {
			active = append(active, ep)
			continue
		}
		if pin.BranchID == "" || !branches[pin.BranchID] || pin.OperationID == "" ||
			p.ExpectedVMUIDs[ep] == "" || p.ExpectedServiceUIDs[ep] == "" {
			return nil, nil, errDSGACreationIdentity
		}
		suspended = append(suspended, ep)
	}
	if len(suspended) != len(p.Suspensions) {
		return nil, nil, errDSGACreationIdentity
	}
	return active, suspended, nil
}

func (p deletionPayload) matchesSuspension(ep string, src suspendedEndpointDeletionSource) bool {
	pin, ok := p.Suspensions[ep]
	return ok && src.Scope.ProjectID == p.ProjectID && src.Scope.BranchID == pin.BranchID &&
		src.Scope.EndpointID == ep && src.Operation == pin.OperationID &&
		src.VMUID == p.ExpectedVMUIDs[ep] && src.ServiceUID == p.ExpectedServiceUIDs[ep]
}

// A completed suspension already released the VM. A same-name VM now belongs
// to a different generation. It must never enter the active VM delete loop.
// A suspended VM owns its PostgreSQL Service. Garbage collection can remove
// the Service before the project or branch is retired. Its original UID is
// still mandatory in the suspension proof and in the retained SQL binding.
// Only call this after checking the original suspension and host settlement.
func checkSuspendedParentService(src suspendedEndpointDeletionSource, svc map[string]any, err error) error {
	if src.ServiceUID == "" || src.VMUID == "" || src.Operation == "" || src.Scope.ProjectID == "" || src.Scope.EndpointID == "" {
		return errDSGACreationIdentity
	}
	if err != nil {
		if svc == nil && kubeStatusIs(err, http.StatusNotFound) {
			return nil
		}
		return err
	}
	scope := endpointDeletionPayload{ProjectID: src.Scope.ProjectID, EndpointID: src.Scope.EndpointID}
	if !failedEndpointServiceOwned(svc, scope) || nested(svc, "metadata", "uid") != src.ServiceUID ||
		nested(svc, "metadata", "deletionTimestamp") != nil {
		return errDSGACreationIdentity
	}
	return nil
}

func (s *server) observeParentSuspensions(ctx context.Context, p deletionPayload) (map[string]suspendedEndpointDeletionSource, error) {
	_, suspended, err := p.parentComputeGroups()
	if err != nil {
		return nil, err
	}
	proofs := make(map[string]suspendedEndpointDeletionSource, len(suspended))
	for _, ep := range suspended {
		pin := p.Suspensions[ep]
		scope := endpointDeletionPayload{ProjectID: p.ProjectID, BranchID: pin.BranchID, EndpointID: ep, SuspensionOperationID: pin.OperationID}
		src, err := readSuspendedEndpointDeletionSource(ctx, s.db, scope)
		if err != nil {
			return nil, err
		}
		if !p.matchesSuspension(ep, src) {
			return nil, errDSGACreationIdentity
		}
		if err := s.observeSuspendedEndpointDeletion(ctx, src); err != nil {
			return nil, err
		}
		svc, getErr := s.kube.request(ctx, http.MethodGet, s.kube.path("service", kubeName(ep)), nil)
		if err := checkSuspendedParentService(src, svc, getErr); err != nil {
			return nil, err
		}
		proofs[selector(ep)] = src
	}
	return proofs, nil
}

func (s *server) setParentRoutes(ctx context.Context, p deletionPayload, op string, recovering bool) error {
	proofs, err := s.observeParentSuspensions(ctx, p)
	if err != nil {
		return err
	}
	return s.kube.setDeletionRoutesBound(ctx, p, op, recovering, nil, nil, proofs)
}

func restoreParentComputes(ctx context.Context, tx pgx.Tx, p deletionPayload) error {
	_, suspended, err := p.parentComputeGroups()
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE endpoints SET state=CASE WHEN id=ANY($3::text[]) THEN 'suspended' ELSE 'active' END,
        deleted_at=NULL,deletion_operation_id=NULL,version=version+1,updated_at=now()
        WHERE id=ANY($1::text[]) AND deletion_operation_id=$2 AND project_id=$4 AND state='deleted'`,
		p.EndpointIDs, p.TombstoneID, suspended, p.ProjectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(p.EndpointIDs)) {
		return errDSGACreationIdentity
	}
	return nil
}
