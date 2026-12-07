package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
)

func TestDSGAFrozenPostgresBirth(t *testing.T) {
	for _, major := range []uint32{17, 18} {
		t.Run(fmt.Sprint(major), func(t *testing.T) {
			p, plan := supplyFixture(t, major)
			birth := &dsgaPostgresBirth{1, 16, 4}
			plan.VM.GenericGuest.PostgresBirth = birth
			copy := plan.VM.clone()
			copy.GenericGuest.PostgresBirth.MaxConnections = 20
			if birth.MaxConnections != 16 {
				t.Fatal("profile edit changed the frozen instance")
			}
			for _, mode := range []string{"read_write", "read_only"} {
				p.EndpointType = mode
				raw, err := renderDSGAComputeBootstrap(p, plan, "original-vm", dsgaRenderFixture())
				if err != nil {
					t.Fatal(mode, err)
				}
				var doc struct {
					Spec struct {
						Cluster struct {
							Settings []dsgaRenderOption `json:"settings"`
						} `json:"cluster"`
					} `json:"spec"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatal(err)
				}
				want := map[string]string{"max_connections": "16", "max_worker_processes": "4",
					"superuser_reserved_connections": "5", "fsync": "on", "neon.max_file_cache_size": "0"}
				for _, opt := range doc.Spec.Cluster.Settings {
					if expected, ok := want[opt.Name]; ok {
						if opt.Value == nil || *opt.Value != expected {
							t.Fatalf("%s did not have expected %s", opt.Name, expected)
						}
						delete(want, opt.Name)
					}
				}
				if len(want) != 0 {
					t.Fatal("missing frozen settings", want)
				}
			}
			plan.VM.ResourceLimits.OutsideUpperBytes = 1 << 40
			if plan.validate(p) == nil {
				t.Fatal("overcommitted Root budget passed")
			}
			_, plan = supplyFixture(t, major)
			raw, err := renderDSGAComputeBootstrap(p, plan, "original-vm", dsgaRenderFixture())
			if err != nil || bytes.Contains(raw, []byte("max_worker_processes")) {
				t.Fatal("legacy defaults changed", err)
			}
		})
	}
}

func TestDSGAPostgresBirthRecoveryCeilings(t *testing.T) {
	compact := dsgaPostgresBirth{1, 16, 4}
	for _, item := range []struct {
		raw string
		ok  bool
	}{
		{`{"protocol_version":1,"max_connections":16,"max_worker_processes":4}`, true},
		{`{"protocol_version":1,"max_connections":12,"max_worker_processes":2}`, true},
		{`{"protocol_version":1,"max_connections":17,"max_worker_processes":4}`, false},
		{`{"protocol_version":1,"max_connections":16,"max_worker_processes":5}`, false},
		{`{"protocol_version":1,"max_connections":16}`, false},
		{`null`, false}, {`{}`, false},
	} {
		if compact.coversFrozen([]byte(item.raw)) != item.ok {
			t.Fatal(item.raw)
		}
	}
	for _, invalid := range []dsgaPostgresBirth{{2, 16, 4}, {1, 5, 4}, {1, 101, 4}, {1, 16, 0}, {1, 16, 9}} {
		if invalid.valid() {
			t.Fatal(invalid)
		}
	}
	if !(&dsgaPostgresBirth{1, 100, 8}).coversFrozen([]byte("null")) {
		t.Fatal("legacy recovery floor changed")
	}
}
