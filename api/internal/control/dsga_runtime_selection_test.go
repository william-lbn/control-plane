package control

import (
	"os"
	"testing"
)

// Test the same public projection used by both new projects and readers.
// No cluster, credentials or database are needed to reject an empty catalog.
func requireUnavailableRuntime(t *testing.T, key, value string) {
	t.Helper()
	for _, name := range []string{"NEON_DSGA_CREATE_ENABLED", "NEON_DSGA_CREATION_POLICY", "NEON_DSGA_RUNTIME_CATALOG"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NEON_V2_CREATE_ENABLED", "true")
	s := &server{kube: &kubeClient{namespace: "neon"}, idempotencyKey: make([]byte, 32)}
	if managedProjectCreation() {
		t.Fatal("legacy installation acquired a managed release")
	}
	t.Setenv(key, value)
	if !managedProjectCreation() {
		t.Fatal("incomplete managed configuration opened legacy creation")
	}
	options, flavors := s.runtimeChoices()
	limits := sizingLimits(options, flavors)
	if len(options)+len(flavors) != 0 || limits.createBounds != nil || len(limits.MemorySlots) != 0 {
		t.Fatal("published resources without a validated release")
	}
}

func TestManagedCreationRequiresRuntimeSource(t *testing.T) {
	requireUnavailableRuntime(t, "NEON_DSGA_CREATE_ENABLED", "true")
}

func TestManagedGateDoesNotOpenLegacy(t *testing.T) {
	requireUnavailableRuntime(t, "NEON_DSGA_CREATE_ENABLED", "false")
	requireUnavailableRuntime(t, "NEON_DSGA_CREATE_ENABLED", "unexpected")
}

func TestManagedEmptySourceDoesNotOpenLegacy(t *testing.T) {
	requireUnavailableRuntime(t, "NEON_DSGA_CREATION_POLICY", "")
	requireUnavailableRuntime(t, "NEON_DSGA_RUNTIME_CATALOG", "")
}

func TestManagedMalformedCatalogHasNoSizing(t *testing.T) {
	requireUnavailableRuntime(t, "NEON_DSGA_RUNTIME_CATALOG", "{}")
}
