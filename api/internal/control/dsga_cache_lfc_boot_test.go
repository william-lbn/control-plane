package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestDSGAFixedCacheBootCeilingAndLegacyWire(t *testing.T) {
	for _, pg := range []uint32{17, 18} {
		t.Run(fmt.Sprint(pg), func(t *testing.T) {
			input, fixture := cacheSupplyFixture(t, pg)
			profile := dsgaCreationPolicy{FlavorID: "fixed-cache", PostgresVersion: pg,
				NativeBootstrapVersion: fixture.NativeBootstrapVersion, Namespace: fixture.Namespace,
				MemorySlotBytes: fixture.MemorySlotBytes, Image: fixture.Image, Budget: fixture.Budget,
				VM: fixture.VM, Storage: fixture.Storage, RetainedCatalog: true}
			parsed, err := newDSGACreationPlan(input, profile, time.Unix(1700000000, 0))
			if err != nil {
				t.Fatal(err)
			}
			if parsed.CacheLFCBootMaximumMiB != 32 {
				t.Fatalf("boot ceiling did not match the maximum frozen qualified vector: %d", parsed.CacheLFCBootMaximumMiB)
			}
			render := func(plan dsgaCreationPlan) []byte {
				t.Helper()
				rendered, err := renderDSGAComputeBootstrap(input, plan, "original-vm-uid", dsgaRenderFixture())
				if err != nil {
					t.Fatal(err)
				}
				return rendered
			}
			maximum := []byte("\"name\":\"neon.max_file_cache_size\",\"value\":\"32\",\"vartype\":\"string\"")
			limit := []byte("\"name\":\"neon.file_cache_size_limit\",\"value\":\"0\",\"vartype\":\"string\"")
			first := render(parsed)
			if !bytes.Contains(first, maximum) || !bytes.Contains(first, limit) {
				t.Fatal("new fixed cache did not explicitly plan for cold LFC under a bounded startup ceiling")
			}
			historical := parsed
			historical.CacheLFCBootMaximumMiB = 0
			old, err := json.Marshal(historical)
			if err != nil || bytes.Contains(old, []byte("cache_lfc_boot_maximum_mib")) {
				t.Fatal("legacy original plan gained a field")
			}
			var replay dsgaCreationPlan
			if err := decodeDSGAObject(old, &replay); err != nil {
				t.Fatal(err)
			}
			former := render(replay)
			if bytes.Contains(former, limit) || !bytes.Contains(former, []byte("\"name\":\"neon.max_file_cache_size\",\"value\":\"0\",\"vartype\":\"string\"")) {
				t.Fatal("replay cannot rewrite a previously frozen bootstrap Secret")
			}
			parsed.CacheLFCBootMaximumMiB++
			if _, err := renderDSGAComputeBootstrap(input, parsed, "original-vm-uid", dsgaRenderFixture()); err == nil {
				t.Fatal("a boot ceiling outside the frozen exact vector was accepted")
			}
			profile.VM.supply().CacheAllocation.Targets[1].LFCLimitBytes = 1 << 51
			if _, err := newDSGACreationPlan(input, profile, time.Unix(1700000000, 0)); err == nil {
				t.Fatal("a cache target outside PostgreSQL integer MiB and parent memory was accepted")
			}
		})
	}
}
