package control

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/william-lbn/control-plane/api/internal/functions"
)

func TestPrivateObjectDeliveryMode(t *testing.T) {
	const id = "fdp_0123456789abcdef"
	for _, v := range []struct {
		private        bool
		origin, target string
		policy         int64
		want           bool
	}{
		{true, "", id, 2, true},
		{true, "", id, 0, false},
		{true, "", id, -1, false},
		{false, "https://public.example", "", 2, false},
		{true, "https://public.example", id, 2, false},
		{true, "", "", 0, false},
		{true, "", "fnc_0123456789abcdef", 1, false},
		{false, "", id, 2, false},
		{false, "https://public.example", id, 2, false},
		{false, "https://public.example", "", 0, true},
		{false, "", "", 0, false},
	} {
		if (objectOriginAllowed(v.private, v.origin) && matchesObjectMode(v.private, v.target, v.policy)) != v.want {
			t.Fatal("delivery mode mismatch", v)
		}
	}
}

func TestPrivateObjectSnapshotScope(t *testing.T) {
	target := storageEventTarget{Trigger: "ftr_" + strings.Repeat("1", 24), Function: "fnc_0123456789abcdef", Actor: "editor", Generation: 1, Name: "orders", Slug: "handler", Path: "/uploaded"}
	key := bytes.Repeat([]byte{7}, 32)
	event := storageEventEnvelope{Targets: []storageEventTarget{target}}
	old, _ := json.Marshal(event)
	before := storageEventMAC(key, event)
	if bytes.Contains(old, []byte("private_")) {
		t.Fatal("legacy signed bytes changed")
	}
	event.Targets[0].PrivateDeployment = "fdp_0123456789abcdef"
	event.Targets[0].PrivatePolicy = 2
	tag := storageEventMAC(key, event)
	if tag == before {
		t.Fatal("private scope omitted from signed targets")
	}
	event.Targets[0].PrivateDeployment = "fdp_fedcba9876543210"
	if storageEventMAC(key, event) == tag {
		t.Fatal("delivery authorization transferred to another deployment")
	}
	event.Targets[0].PrivateDeployment = "fdp_0123456789abcdef"
	event.Targets[0].PrivatePolicy = 3
	if storageEventMAC(key, event) == tag {
		t.Fatal("policy revision not signed")
	}
	var request functionTriggerInput
	if json.Unmarshal([]byte(`{"private_deployment_id":null}`), &request) == nil {
		t.Fatal("an explicit null must not turn a private target into a public one")
	}
}

func TestPrivateObjectGuestEnvelope(t *testing.T) {
	scope := functions.Scope{InstanceID: "fni_1123456789abcdef", DeploymentID: "fdp_1123456789abcdef", ProjectID: "prj_1123456789abcdef", BranchID: "br_1123456789abcdef", Slug: "onupload", Generation: 1}
	id := "fti_" + strings.Repeat("3", 64)
	body := []byte(`{"version":1,"invocation_id":"` + id + `"}`)
	invocation := functions.Invocation{BootID: strings.Repeat("4", 32), Generation: scope.Generation, Method: "POST", URL: privateObjectOrigin + "/functions/v1/" + scope.BranchID + "/" + scope.Slug + "/uploaded", Headers: map[string][]string{"Content-Type": {"application/json"}}, Body: body, TriggerInvocationID: id}
	if scope.Validate() != nil || !functions.ValidateInvocation(scope, invocation) {
		t.Fatal("valid private manager envelope rejected")
	}
	scope.BranchID = "br_2123456789abcdef"
	if functions.ValidateInvocation(scope, invocation) {
		t.Fatal("private manager crossed a branch")
	}
}
