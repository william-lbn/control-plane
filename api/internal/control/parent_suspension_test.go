package control

import (
	"encoding/json"
	"reflect"
	"testing"
)

func parentDeletionFixture(t *testing.T) (deletionPayload, suspendedEndpointDeletionSource) {
	t.Helper()
	p := deletionPayload{ProjectID: "prj", BranchIDs: []string{"br1", "br2"}, EndpointIDs: []string{"ep_1", "ep_2", "ep_3"}}
	src := suspendedEndpointDeletionSource{Scope: createPayload{ProjectID: "prj", BranchID: "br2", EndpointID: "ep_2"},
		dsgaResumeSource: dsgaResumeSource{Operation: "op", VMUID: "vm", ServiceUID: "svc"}}
	if err := p.rememberSuspension(parentCompute{"ep_2", "br2", "suspended", "neonvm"}, src); err != nil {
		t.Fatal(err)
	}
	return p, src
}

func TestParentDeletionPartitionsByPinnedSuspension(t *testing.T) {
	p, src := parentDeletionFixture(t)
	wire, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot deletionPayload
	if err = json.Unmarshal(wire, &snapshot); err != nil {
		t.Fatal(err)
	}
	active, suspended, err := snapshot.parentComputeGroups()
	if err != nil || !reflect.DeepEqual(active, []string{"ep_1", "ep_3"}) ||
		!reflect.DeepEqual(suspended, []string{"ep_2"}) || !snapshot.matchesSuspension("ep_2", src) {
		t.Fatalf("wrong parent scope: %v", err)
	}
	if len(snapshot.ExpectedVMUIDs) == 0 || len(snapshot.ExpectedServiceUIDs) == 0 {
		t.Fatal("legacy worker would accept scope")
	}
	active[0] = "different"
	if snapshot.EndpointIDs[0] != "ep_1" {
		t.Fatal("mutated retained endpoint set")
	}
}

func TestParentDeletionRejectsIncompleteSuspensionSet(t *testing.T) {
	for _, change := range []func(*deletionPayload){
		func(p *deletionPayload) { p.EndpointIDs = []string{"ep_1"} },
		func(p *deletionPayload) { p.EndpointIDs = append(p.EndpointIDs, "ep_2") },
		func(p *deletionPayload) { p.BranchIDs = []string{"br1"} },
		func(p *deletionPayload) { p.Suspensions["ep_2"] = parentSuspension{BranchID: "br2"} },
		func(p *deletionPayload) { p.ExpectedVMUIDs["ep_2"] = "" },
		func(p *deletionPayload) { p.ExpectedServiceUIDs = nil },
		func(p *deletionPayload) { p.ExpectedServiceUIDs = map[string]string{"ep_1": "svc"} },
		func(p *deletionPayload) { p.ExpectedServiceUIDs["ep_3"] = "extra" },
		func(p *deletionPayload) { p.Suspensions = nil },
		func(p *deletionPayload) { p.ExpirationGeneration = 1 },
	} {
		p, _ := parentDeletionFixture(t)
		change(&p)
		if _, _, err := p.parentComputeGroups(); err == nil {
			t.Fatal("accepted malformed delete scope")
		}
	}
}

func TestParentDeletionRejectsReplacementGeneration(t *testing.T) {
	p, src := parentDeletionFixture(t)
	for _, change := range []func(*suspendedEndpointDeletionSource){
		func(s *suspendedEndpointDeletionSource) { s.Operation += "x" },
		func(s *suspendedEndpointDeletionSource) { s.VMUID += "x" },
		func(s *suspendedEndpointDeletionSource) { s.ServiceUID += "x" },
		func(s *suspendedEndpointDeletionSource) { s.Scope.ProjectID += "x" },
		func(s *suspendedEndpointDeletionSource) { s.Scope.EndpointID += "x" },
		func(s *suspendedEndpointDeletionSource) { s.Scope.BranchID = "br1" },
	} {
		next := src
		change(&next)
		if p.matchesSuspension("ep_2", next) {
			t.Fatal("accepted replacement")
		}
	}
	if p.matchesSuspension("ep_1", src) {
		t.Fatal("matched active compute")
	}
}

func TestParentDeletionLegacyActiveScope(t *testing.T) {
	for _, endpoints := range [][]string{{}, {"ep_1", "ep_2"}} {
		p := deletionPayload{EndpointIDs: endpoints}
		active, suspended, err := p.parentComputeGroups()
		if err != nil || !reflect.DeepEqual(active, endpoints) || len(suspended) != 0 {
			t.Fatal("active scope changed")
		}
	}
}

func TestParentDeletionAllSuspended(t *testing.T) {
	p, src := parentDeletionFixture(t)
	p.EndpointIDs = []string{"ep_2"}
	if err := p.rememberSuspension(parentCompute{"ep_2", "br2", "suspended", "neonvm"}, src); err == nil {
		t.Fatal("overwrote frozen generation")
	}
	active, suspended, err := p.parentComputeGroups()
	if err != nil || len(active) != 0 || !reflect.DeepEqual(suspended, p.EndpointIDs) {
		t.Fatal("suspended VM reached active deletion")
	}
}
