package control

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

func idleObserverProof() (dsgaRuntimeObserver, dsgapi.MemoryResponse) {
	id := dsgapi.Instance{VMUID: "vm-idle", ComputeInstanceID: "compute-idle", PGBootID: 19}
	reader := dsgaRuntimeObserver{instance: id, epoch: 4}
	reader.source.startup.BootstrapBufferBytes = 32 * 8192
	reader.source.startup.MaximumBufferBytes = 128 * 8192
	v := dsgapi.Snapshot{Instance: id, CapacityGeneration: 2, IssuerFloorEpoch: reader.epoch, AdmissionOpen: true,
		LowBuffers: 64, HighBuffers: 64, MaximumBuffers: 128, StartupSharedUpperBytes: 128 << 20}
	for _, kind := range []dsgapi.ArrayKind{dsgapi.Descriptors, dsgapi.Blocks, dsgapi.IOCV, dsgapi.Checkpoint} {
		v.Arrays = append(v.Arrays, dsgapi.ArrayFact{Array: kind, CommittedUpperBytes: 4096, ReleaseState: dsgapi.ReleaseNone, Provider: dsgapi.ProviderFact{Status: dsgapi.ProviderUnknown}})
	}
	return reader, dsgapi.MemoryResponse{ProtocolVersion: 1, Observed: v}
}

func TestRuntimeObservationRequiresCurrentAdmission(t *testing.T) {
	o, f := idleObserverProof()
	for _, open := range []bool{true, false} {
		f.Observed.AdmissionOpen = open
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		got, err := o.decodeMemory(raw)
		if err != nil || got.AdmissionOpen != open || got.Instance != o.instance {
			t.Fatal("runtime admission must be observed on this boot", err)
		}
		for _, prefix := range []string{`{"protocol_version":1,`, `{"unexpected":true,`} {
			if _, err := o.decodeMemory(append([]byte(prefix), raw[1:]...)); err == nil {
				t.Fatal("accepted duplicate or unknown envelope field")
			}
		}
	}
}

func TestRuntimeObservationRejectsChangedIdentityAndOwner(t *testing.T) {
	for _, change := range []func(*dsgapi.Snapshot){
		func(s *dsgapi.Snapshot) { s.Instance.PGBootID++ },
		func(s *dsgapi.Snapshot) { s.Instance.VMUID = "another-vm" },
		func(s *dsgapi.Snapshot) { s.Instance.ComputeInstanceID = "another-compute" },
		func(s *dsgapi.Snapshot) { s.IssuerFloorEpoch-- },
		func(s *dsgapi.Snapshot) { s.IssuerFloorEpoch++ },
	} {
		o, f := idleObserverProof()
		change(&f.Observed)
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.decodeMemory(raw); err == nil {
			t.Fatal("accepted rebound runtime")
		}
	}
}

func TestRuntimeObservationRequiresOriginalBudget(t *testing.T) {
	for _, change := range []func(*dsgapi.MemoryResponse){
		func(f *dsgapi.MemoryResponse) { f.Observed.MaximumBuffers++ },
		func(f *dsgapi.MemoryResponse) { f.Observed.LowBuffers = 31 },
		func(f *dsgapi.MemoryResponse) { f.Observed.Arrays = nil },
		func(f *dsgapi.MemoryResponse) { f.VMShrinkPermit = true },
	} {
		o, f := idleObserverProof()
		change(&f)
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.decodeMemory(raw); err == nil {
			t.Fatal("invalid envelope or bounds")
		}
	}
}

func TestRuntimeObservationRestrictsReadPaths(t *testing.T) {
	o, _ := idleObserverProof()
	for _, path := range []string{"/dsg/v1/initialization", "/dsg/v1/memory?refresh=true", "/dsg/v1/admission", "/dsg/v1/resource/state/../memory"} {
		if _, err := o.read(context.Background(), path); err == nil {
			t.Fatal("unapproved observer path")
		}
	}
}

func TestIdleFinalSampleRejectsUnattributedSessions(t *testing.T) {
	boot := time.Unix(1700000000, 0)
	for _, delta := range []int64{0, 1, 2, 3, 4} {
		sample := dsgaLiveIdleSample{boot: boot, sessions: 10 + delta}
		if sample.follows(boot, 10) != (delta == 1) {
			t.Fatalf("unexpected decision at delta %d", delta)
		}
		sample.clients = 1
		if sample.follows(boot, 10) {
			t.Fatal("client activity accepted as idle")
		}
	}
}
