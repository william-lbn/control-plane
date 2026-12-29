package control

import (
	"strings"
	"testing"
)

func TestPublicSiteLabel(t *testing.T) {
	legacy := []postgresRuntimeOption{{PostgresVersion: 16, RegionID: "legacy-region"}}
	single := []postgresRuntimeOption{{PostgresVersion: 17, RegionID: "east"}}
	multiple := []postgresRuntimeOption{{PostgresVersion: 17, RegionID: "east"}, {PostgresVersion: 18, RegionID: "west"}}
	for _, tc := range []struct {
		name, site string
		managed    bool
		options    []postgresRuntimeOption
		id, source string
	}{
		{"configured", "site-7", true, multiple, "site-7", "site_name"},
		{"no catalog", "site-7", true, nil, "site-7", "site_name"},
		{"empty", "", true, nil, "", "unconfigured"},
		{"one region", "", true, single, "", "unconfigured"},
		{"several regions", "", true, multiple, "", "unconfigured"},
		{"legacy", "", false, legacy, "legacy-region", "legacy_region"},
		{"legacy explicit name", "old-site", false, legacy, "old-site", "site_name"},
		{"wrong driver", "", true, legacy, "", "unconfigured"},
		{"invalid", "private/path", false, legacy, "", "unconfigured"},
		{"too long", strings.Repeat("a", 64), true, single, "", "unconfigured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, source := publicSiteLabel(tc.site, tc.managed, tc.options)
			if id != tc.id || source != tc.source {
				t.Fatalf("got (%q, %q), want (%q, %q)", id, source, tc.id, tc.source)
			}
		})
	}
}
