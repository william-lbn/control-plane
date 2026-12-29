package control

import (
	"context"
	"encoding/json"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"k8s.io/apimachinery/pkg/types"
)

// This describes the durable Owner gate for new connections. A reachable VM or
// an absent closure alone cannot establish an end-to-end SQL success.
type endpointAdmission struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

type admissionWorkload struct {
	endpoint record
	workload map[string]any
}

func managedAdmissionResource(workload map[string]any) bool {
	spec, _ := workload["spec"].(map[string]any)
	_, bootstrap := spec["dsgaBootstrap"]
	annotations, _ := nested(workload, "metadata", "annotations").(map[string]any)
	_, mode := annotations[dsgapi.ModeAnnotation]
	_, history := annotations[dsgapi.JournalAnnotation]
	return bootstrap || mode || history
}

func (s *server) decorateEndpoints(ctx context.Context, items []record) {
	s.decorateLifecycleCapabilities(ctx, items)
	var ids []string
	observations := make(map[string]admissionWorkload)
	for _, item := range items {
		kind := stringVal(item["workload_kind"])
		runtime, workload := s.kube.runtimeResource(ctx, kind, stringVal(item["workload_name"]))
		item["mode"], item["runtime"] = kind, runtime
		item["observed_state"], item["desired_state"] = runtime["observed_state"], item["state"]
		if (kind != "vm" && kind != "neonvm") || !managedAdmissionResource(workload) {
			continue
		}
		item["sql_admission"] = endpointAdmission{State: "unknown"}
		if !owned(workload, stringVal(item["project_id"]), stringVal(item["id"])) {
			continue
		}
		uid := stringVal(nested(workload, "metadata", "uid"))
		if uid != "" {
			ids = append(ids, uid)
			observations[uid] = admissionWorkload{item, workload}
		}
	}
	if len(ids) == 0 {
		return
	}
	// Select the same creation or successful resume that owns the current
	// endpoint. Batch the existing VM observations in one metadata query.
	rows, err := s.db.Query(ctx, `SELECT e.id,e.project_id,b.vm_uid,b.namespace,b.vm_name,b.incarnation,b.compute_instance_id
FROM dsga_creation_bindings b JOIN operations o ON o.id=b.operation_id
JOIN endpoints e ON e.id=(o.payload->>'endpoint_id') AND e.project_id=o.project_id
WHERE b.vm_uid=ANY($1::text[]) AND e.deleted_at IS NULL AND o.state='succeeded'
AND ((e.dsga_runtime_operation_id IS NULL AND o.action IN ('create_project_dsga_v1','create_branch_dsga_v1','create_endpoint_dsga_v1'))
 OR (e.dsga_runtime_operation_id=o.id AND o.action='resume_endpoint_dsga_v1'))`, ids)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var endpoint, project, uid, ns, name, incarnation, compute string
		if rows.Scan(&endpoint, &project, &uid, &ns, &name, &incarnation, &compute) != nil {
			return
		}
		observed, ok := observations[uid]
		if !ok || observed.endpoint["id"] != endpoint || observed.endpoint["project_id"] != project ||
			observed.endpoint["workload_name"] != name || name != kubeName(endpoint) {
			continue
		}
		binding := journal.Binding{Namespace: ns, Name: name, VMUID: types.UID(uid), Incarnation: incarnation}
		observed.endpoint["sql_admission"] = readEndpointAdmission(observed.workload, binding, compute)
	}
}

func readEndpointAdmission(workload map[string]any, binding journal.Binding, compute string) endpointAdmission {
	unknown := endpointAdmission{State: "unknown"}
	raw, err := json.Marshal(workload)
	var vm vmv1.VirtualMachine
	if err != nil || json.Unmarshal(raw, &vm) != nil || vm.DeletionTimestamp != nil ||
		vm.Spec.DSGABootstrap == nil || vm.Spec.DSGABootstrap.ComputeInstanceID != compute {
		return unknown
	}
	snapshot, err := journal.Inspect(&vm, binding)
	if err != nil {
		return unknown
	}
	return projectEndpointAdmission(snapshot.State().ServiceClosure)
}

func projectEndpointAdmission(closure *journal.ServiceClosure) endpointAdmission {
	if closure == nil {
		return endpointAdmission{State: "no_recorded_closure"}
	}
	reason := "owner_protection"
	if closure.Reason == "idle_source_unconfirmed" {
		reason = "idle_source_unconfirmed"
	}
	return endpointAdmission{State: "blocked", Reason: reason}
}
