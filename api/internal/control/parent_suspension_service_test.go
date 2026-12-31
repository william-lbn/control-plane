package control

import (
	"errors"
	"net/http"
	"testing"
)

func originalSuspendedParentService(t *testing.T) (suspendedEndpointDeletionSource, map[string]any) {
	t.Helper()
	_, src := parentDeletionFixture(t)
	return src, map[string]any{
		"metadata": map[string]any{
			"uid": src.ServiceUID, "resourceVersion": "9",
			"labels": map[string]any{
				"neon-control/project-id":  src.Scope.ProjectID,
				"neon-control/endpoint-id": src.Scope.EndpointID,
			},
		},
		"spec": map[string]any{
			"type":     "ClusterIP",
			"selector": map[string]any{"vm.neon.tech/name": kubeName(src.Scope.EndpointID)},
		},
	}
}

func TestParentSuspensionVMCollectedService(t *testing.T) {
	src, _ := originalSuspendedParentService(t)
	if err := checkSuspendedParentService(src, nil, kubeError{Status: http.StatusNotFound}); err != nil {
		t.Fatal(err)
	}
}

func TestParentSuspensionOriginalService(t *testing.T) {
	src, svc := originalSuspendedParentService(t)
	if err := checkSuspendedParentService(src, svc, nil); err != nil {
		t.Fatal(err)
	}
}

func TestParentSuspensionUnknownServiceRead(t *testing.T) {
	src, svc := originalSuspendedParentService(t)
	for _, err := range []error{kubeError{Status: http.StatusForbidden}, kubeError{Status: http.StatusServiceUnavailable}, errors.New("unconfirmed 404")} {
		if !errors.Is(checkSuspendedParentService(src, nil, err), err) {
			t.Fatalf("lost lookup error %v", err)
		}
	}
	if checkSuspendedParentService(src, nil, nil) == nil || checkSuspendedParentService(src, svc, kubeError{Status: http.StatusNotFound}) == nil {
		t.Fatal("accepted an ambiguous service lookup")
	}
}

func TestParentSuspensionMissingOriginalProof(t *testing.T) {
	src, _ := originalSuspendedParentService(t)
	for _, change := range []func(*suspendedEndpointDeletionSource){
		func(s *suspendedEndpointDeletionSource) { s.ServiceUID = "" },
		func(s *suspendedEndpointDeletionSource) { s.VMUID = "" },
		func(s *suspendedEndpointDeletionSource) { s.Operation = "" },
		func(s *suspendedEndpointDeletionSource) { s.Scope.ProjectID = "" },
		func(s *suspendedEndpointDeletionSource) { s.Scope.EndpointID = "" },
	} {
		bad := src
		change(&bad)
		if !errors.Is(checkSuspendedParentService(bad, nil, kubeError{Status: http.StatusNotFound}), errDSGACreationIdentity) {
			t.Fatal("absence must not replace the original binding")
		}
	}
}

func TestParentSuspensionRejectsReplacementOrTerminatingService(t *testing.T) {
	for _, change := range []func(map[string]any){
		func(m map[string]any) { m["uid"] = "replacement" },
		func(m map[string]any) { m["deletionTimestamp"] = "terminating" },
		func(m map[string]any) { delete(m, "resourceVersion") },
		func(m map[string]any) { delete(m, "labels") },
	} {
		src, svc := originalSuspendedParentService(t)
		change(svc["metadata"].(map[string]any))
		if !errors.Is(checkSuspendedParentService(src, svc, nil), errDSGACreationIdentity) {
			t.Fatal("accepted changed service")
		}
	}
}

func TestParentSuspensionRejectsChangedSelector(t *testing.T) {
	src, svc := originalSuspendedParentService(t)
	svc["spec"].(map[string]any)["selector"] = map[string]any{"vm.neon.tech/name": "another-vm"}
	if !errors.Is(checkSuspendedParentService(src, svc, nil), errDSGACreationIdentity) {
		t.Fatal("accepted different VM")
	}
}
