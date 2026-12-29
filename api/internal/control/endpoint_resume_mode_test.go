package control

import (
	"context"
	"testing"
)

func TestComputeLifecycleExplicitResume(t *testing.T) {
	t.Setenv("NEON_V2_CREATE_ENABLED", "true")
	t.Setenv("NEON_DSGA_SUSPENSION_ENABLED", "true")
	t.Setenv("NEON_DSGA_AUTO_SUSPENSION_ENABLED", "false")
	s := server{kube: &kubeClient{namespace: "neon"}, idempotencyKey: make([]byte, 32)}
	session := user{ID: "actor", CSRFHash: "hash"}
	key := user{ID: "actor", APIKey: true, KeyID: "key", KeyOrg: "org", KeyProject: "project", KeyRole: "editor"}
	readOnly := key
	readOnly.KeyRole = "viewer"
	project := resourceAccess{OrganizationID: "org", Level: 2}
	ctx := func(u user, a resourceAccess) context.Context {
		return context.WithValue(context.WithValue(context.Background(), userKey, u), resourceAccessKey{}, a)
	}
	if s.dsgaIdleCapability(true, false).Enabled {
		t.Fatal("automatic suspension should be off")
	}
	for _, c := range []struct {
		who      context.Context
		target   string
		verified bool
		want     string
	}{
		{ctx(session, project), "project", true, "explicit"},
		{ctx(key, project), "project", true, "explicit"},
		{ctx(session, project), "project", false, "unavailable"},
		{ctx(session, resourceAccess{OrganizationID: "org", Level: 1}), "project", true, "unavailable"},
		{ctx(session, resourceAccess{OrganizationID: "other", Level: 3}), "project", true, "unavailable"},
		{ctx(user{ID: "actor"}, project), "project", true, "unavailable"},
		{ctx(readOnly, project), "project", true, "unavailable"},
		{ctx(key, project), "other", true, "unavailable"},
		{context.Background(), "project", true, "unavailable"},
	} {
		if got := s.endpointResumeMode(c.who, "org", c.target, c.verified); got != c.want {
			t.Errorf("target %s, verified %t: got %s, want %s", c.target, c.verified, got, c.want)
		}
	}
	t.Setenv("NEON_DSGA_SUSPENSION_ENABLED", "false")
	if got := s.endpointResumeMode(ctx(session, project), "org", "project", true); got != "unavailable" {
		t.Fatalf("disabled resume driver projected %s", got)
	}
}

func TestComputeLifecycleUnverifiedResume(t *testing.T) {
	t.Setenv("NEON_V2_SCALE_ZERO_ENABLED", "true")
	for _, c := range []lifecycleCapability{legacyIdleCapability(), idleCapability("available", true), idleCapability("metadata_unavailable", false)} {
		if c.ResumeMode != "unverified" {
			t.Fatalf("capability without a confirmed endpoint and caller projected %s", c.ResumeMode)
		}
	}
}
