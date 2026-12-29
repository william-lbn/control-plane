package control

import (
	"strings"
	"testing"
)

func TestSQLWakeAdapterRequiresReleaseIdentity(t *testing.T) {
	const current = "site-route-adapter"
	if !validSupplyAdapter(current, current, true) ||
		!validSupplyAdapter("neon-control-adapter", "", false) || !validSupplyAdapter("", "", false) {
		t.Fatal("valid release or frozen compatibility binding rejected")
	}
	if validSupplyAdapter(current, "", false) || validSupplyAdapter("neon-control-adapter", current, true) {
		t.Fatal("foreign Adapter accepted")
	}
	for _, name := range []string{"", "default", "adapter.foreign", "4worker", "UPPER", strings.Repeat("a", 64)} {
		if validSupplyAdapter(name, name, true) || validSupplyAdapter(name, current, true) {
			t.Fatal("invalid or unbound Adapter accepted")
		}
	}
}
