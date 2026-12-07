package control

import (
	"context"
	"encoding/json"
	"testing"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestEndpointAdmissionOriginalBinding(t *testing.T) {
	fixture, input := newCreationTest(t)
	vm, err := fixture.kube.prepareDSGACreation(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	binding := journal.Binding{Namespace: vm.Namespace, Name: vm.Name, VMUID: vm.UID, Incarnation: vm.Spec.DSGABootstrap.Incarnation}
	compute := vm.Spec.DSGABootstrap.ComputeInstanceID
	for _, scenario := range []string{"original", "wrong_vm", "wrong_compute", "retiring", "missing_journal", "corrupt_journal", "legacy"} {
		t.Run(scenario, func(t *testing.T) {
			current := vm.DeepCopy()
			expected := endpointAdmission{State: "unknown"}
			expectedCompute := compute
			currentBinding := binding
			switch scenario {
			case "original":
				expected.State = "no_recorded_closure"
			case "wrong_vm":
				currentBinding.VMUID = "successor-vm"
			case "wrong_compute":
				expectedCompute = "successor-compute"
			case "retiring":
				now := metav1.Now()
				current.DeletionTimestamp = &now
			case "missing_journal":
				delete(current.Annotations, dsgapi.JournalAnnotation)
			case "corrupt_journal":
				current.Annotations[dsgapi.JournalAnnotation] = "incomplete"
			case "legacy":
				current.Spec.DSGABootstrap = nil
				current.Annotations = nil
			}
			raw, err := json.Marshal(current)
			if err != nil {
				t.Fatal(err)
			}
			var resource map[string]any
			if err := json.Unmarshal(raw, &resource); err != nil {
				t.Fatal(err)
			}
			if managedAdmissionResource(resource) != (scenario != "legacy") {
				t.Fatal("incorrect managed-workload classification")
			}
			if actual := readEndpointAdmission(resource, currentBinding, expectedCompute); actual != expected {
				t.Fatalf("got %+v, want %+v", actual, expected)
			}
		})
	}
}

func TestEndpointAdmissionProtectedRecovery(t *testing.T) {
	for _, tc := range []struct {
		closure *journal.ServiceClosure
		want    endpointAdmission
	}{
		{nil, endpointAdmission{State: "no_recorded_closure"}},
		{&journal.ServiceClosure{Reason: "idle_source_unconfirmed"}, endpointAdmission{State: "blocked", Reason: "idle_source_unconfirmed"}},
		{&journal.ServiceClosure{Reason: "internal-sensitive-detail", Reopen: &journal.ServiceReopen{}}, endpointAdmission{State: "blocked", Reason: "owner_protection"}},
	} {
		if got := projectEndpointAdmission(tc.closure); got != tc.want {
			t.Fatalf("got %+v, want %+v", got, tc.want)
		}
	}
}
