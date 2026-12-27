package control

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/google/uuid"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

func TestDSGAPrewarmWorkerFreezesOriginalProviderPlanBeforeRegistration(t *testing.T) {
	fact := dsgaPrewarmOperationFact{Stage: "provider_planning", OriginalOrigin: "a4548b83-9c31-43e8-97de-74d1c8bb2312",
		Intent: dsgaPrewarmOperationIntent{ProtocolVersion: 1, Operation: "op_prewarm", Project: "proj_original", Endpoint: "ep_original",
			Runtime: "op_original_resume", VMUID: "original-vm", ConfigUID: "original-config", Incarnation: strings.Repeat("ab", 16)}}
	id, err := dsgapi.PrewarmOperationID(fact.Intent.Operation)
	if err != nil {
		t.Fatal(err)
	}
	fact.OriginalKey = &dsgapi.Key{Instance: dsgapi.Instance{VMUID: fact.Intent.VMUID, ComputeInstanceID: "original-compute", PGBootID: 742},
		IssuerEpoch: 3, Revision: 12, OperationID: id}
	intent := dsgapi.PrewarmIntent{ProtocolVersion: 1, Origin: fact.OriginalOrigin, Key: *fact.OriginalKey}
	stripe := uint32(64)
	compute := dsgapi.PrewarmProviderPlan{ProtocolVersion: 1, Scope: "compute_prewarm_provider_plan", Origin: intent.Origin, Key: intent.Key,
		OperationDigest: "e5cf570089d4047385b66c117c26a5f88558d6f95dffce232d46b63d1418ac3d", TenantID: strings.Repeat("11", 16),
		TimelineID: strings.Repeat("22", 16), ShardCount: 2, StripeSize: &stripe, Shards: []string{"0002", "0102"}}
	generation := uint32(7)
	var placements []dsgaPrewarmPlacedShard
	for idx, shard := range compute.Shards {
		placements = append(placements, dsgaPrewarmPlacedShard{Placement: dsgaPrewarmProviderPlacement{
			ProviderOrigin: uuid.New(), NodeID: uint64(idx + 1), TenantShard: compute.TenantID + "-" + shard,
			TimelineID: compute.TimelineID, Generation: &generation}, ServiceUID: "service-" + shard,
			WorkerPublicSHA: strings.Repeat("55", 32), PageStreamHost: "pageserver.compute.svc.site.internal", PageStreamPort: 5440})
	}
	budget := dsgaPrewarmWorkerBudget{Workers: 2, MaxRequests: 9, RequestsPerSec: 5, MaxLayerBytes: 21, ExpiresAt: 1732530600}
	plan, err := buildDSGAPrewarmWorkerPlan(compute, intent, placements, budget)
	if err != nil {
		t.Fatal(err)
	}
	frozen := fact
	frozen.Stage, frozen.ProviderPlan = "provider_planned", &plan
	registered := frozen
	registered.Stage = "provider_registered"
	if !nextDSGAPrewarmOperationFact(fact, frozen) || !nextDSGAPrewarmOperationFact(frozen, registered) ||
		nextDSGAPrewarmOperationFact(fact, registered) {
		t.Fatal("Worker could register grant before freezing its scope")
	}
	placements[0].ServiceUID = "replacement-pageserver-service"
	replacement, err := buildDSGAPrewarmWorkerPlan(compute, intent, placements, budget)
	if err != nil {
		t.Fatal(err)
	}
	registered.ProviderPlan = &replacement
	if nextDSGAPrewarmOperationFact(frozen, registered) {
		t.Fatal("Worker replaced a provider after reserving the original grant")
	}
	registered.ProviderPlan = &plan
	requested := registered
	requested.Stage = "dispatch_requested"
	requested.FrozenRequestSHA256 = strings.Repeat("77", 32)
	dispatch := requested
	dispatch.Stage = "dispatch_frozen"
	if !nextDSGAPrewarmOperationFact(registered, requested) || !nextDSGAPrewarmOperationFact(requested, dispatch) ||
		nextDSGAPrewarmOperationFact(registered, dispatch) {
		t.Fatal("Worker did not require an immutable request digest before Owner authorization")
	}
	checkpoint := dsgapi.PrewarmCheckpoint{ProtocolVersion: 1, Incarnation: fact.Intent.Incarnation, Intent: intent,
		Phase: dsgapi.PrewarmProviderDispatchPending, ProviderPlanSHA256: compute.OperationDigest, ProviderRequestSHA256: requested.FrozenRequestSHA256}
	if !matchDSGAPrewarmDispatchCheckpoint(requested, &checkpoint) {
		t.Fatal("original Owner's exact dispatch authorization was rejected")
	}
	t.Run("cancel after durable dispatch", func(t *testing.T) {
		original := requested
		original.ManualAuthorization = true
		cancelled := original
		cancelled.CancelRequested = true
		epoch := uint64(original.OriginalKey.IssuerEpoch)
		expiry := original.ProviderPlan.Budget.ExpiresAt
		check := func(name string, f dsgaPrewarmOperationFact, cp *dsgapi.PrewarmCheckpoint, e, now uint64, want prewarmDispatchDecision) {
			t.Helper()
			if got := decidePrewarmDispatch(f, cp, e, now); got != want {
				t.Fatalf("%s: decision %d, want %d", name, got, want)
			}
		}
		planOnly := checkpoint
		planOnly.Phase = dsgapi.PrewarmProviderPlanning
		planOnly.ProviderPlanSHA256, planOnly.ProviderRequestSHA256 = "", ""
		check("original plan", original, &planOnly, epoch, expiry-1, publishOriginalDispatch)
		check("original frozen", original, &checkpoint, epoch, expiry-1, recordOriginalDispatch)
		check("expired", original, &checkpoint, epoch, expiry, waitForOriginalDispatch)
		check("owner changed", original, &checkpoint, epoch+1, expiry-1, waitForOriginalDispatch)
		check("no authority", requested, &checkpoint, epoch, expiry-1, waitForOriginalDispatch)
		check("no receipt", cancelled, nil, epoch, expiry-1, waitForOriginalDispatch)
		check("no publication after cancellation", cancelled, &planOnly, epoch, expiry-1, waitForOriginalDispatch)
		check("consume lost response", cancelled, &checkpoint, epoch, expiry-1, recordOriginalDispatch)
		check("successor only records original", cancelled, &checkpoint, epoch+1, expiry, recordOriginalDispatch)
		check("stale owner", cancelled, &checkpoint, epoch-1, expiry, waitForOriginalDispatch)
		for _, change := range []func(*dsgapi.PrewarmCheckpoint){
			func(c *dsgapi.PrewarmCheckpoint) { c.ProviderRequestSHA256 = strings.Repeat("dd", 32) },
			func(c *dsgapi.PrewarmCheckpoint) { c.ProviderPlanSHA256 = strings.Repeat("ee", 32) },
			func(c *dsgapi.PrewarmCheckpoint) { c.Incarnation = strings.Repeat("cd", 16) },
			func(c *dsgapi.PrewarmCheckpoint) { c.Intent.Key.Instance.PGBootID++ },
			func(c *dsgapi.PrewarmCheckpoint) { c.Phase = "running" },
		} {
			changed := checkpoint
			change(&changed)
			check("foreign receipt", cancelled, &changed, epoch, expiry-1, waitForOriginalDispatch)
		}
		recovered := cancelled
		recovered.Stage = "dispatch_frozen"
		stopping := recovered
		stopping.Stage = "stopping"
		if !nextDSGAPrewarmOperationFact(cancelled, recovered) || !nextDSGAPrewarmOperationFact(recovered, stopping) ||
			nextDSGAPrewarmOperationFact(original, recovered) || nextDSGAPrewarmOperationFact(cancelled, stopping) {
			t.Fatal("cancellation must keep the original identity and pass through the confirmed freeze")
		}
	})
	checkpoint.ProviderRequestSHA256 = strings.Repeat("99", 32)
	if matchDSGAPrewarmDispatchCheckpoint(requested, &checkpoint) {
		t.Fatal("Owner checkpoint for a revised request was accepted")
	}
	post := dispatch
	post.Stage = "watching"
	if nextDSGAPrewarmOperationFact(dispatch, post) {
		t.Fatal("unknown HTTP start advanced the original operation")
	}
	noRelease := false
	native := dsgapi.PrewarmReceipt{ProtocolVersion: 1, Scope: "compute_local_prewarm_task", ReleaseAuthorized: &noRelease,
		Origin: intent.Origin, Key: intent.Key, State: "admitted"}
	post.StartReceipt = &native
	if !nextDSGAPrewarmOperationFact(dispatch, post) {
		t.Fatal("original Compute start was rejected")
	}
	native.State = "unknown"
	if nextDSGAPrewarmOperationFact(dispatch, post) {
		t.Fatal("unconfirmed start was treated as native admission")
	}
	native.State = "admitted"
	native.Key.Instance.PGBootID++
	if nextDSGAPrewarmOperationFact(dispatch, post) {
		t.Fatal("receipt from a replacement PostgreSQL boot moved the original operation")
	}
	native.Key.Instance.PGBootID--
	t.Run("authenticated original Owner and all providers must drain", func(t *testing.T) {
		stopping := post
		stopping.Stage = "stopping"
		closed := stopping
		closed.Stage = "providers_drained"
		closed.ProviderDrainSHA256 = strings.Repeat("77", 32)
		if nextDSGAPrewarmOperationFact(stopping, closed) {
			t.Fatal("provider claims were accepted without the qualified original Compute exit")
		}
		observed := stopping
		checkpoint.ProviderRequestSHA256 = requested.FrozenRequestSHA256
		checkpoint.Phase = "local_exited"
		observed.ComputeExit = &dsgaPrewarmComputeExit{LeaseUID: "original-owner-lease", OwnerEpoch: 4,
			JournalSequence: 9, Checkpoint: checkpoint}
		if !nextDSGAPrewarmOperationFact(stopping, observed) {
			t.Fatal("original Compute exit observed by its successor Owner was rejected")
		}
		closed = observed
		closed.Stage = "providers_drained"
		for _, shard := range plan.Shards {
			closed.ProviderDrain = append(closed.ProviderDrain, dsgaPrewarmProviderReceipt{dsgaPrewarmProviderLocator: shard.Grant.dsgaPrewarmProviderLocator,
				ProtocolVersion: 1, Scope: "pageserver_prewarm_io", Phase: "completed", HostReleaseAuthorized: &noRelease})
		}
		closed.ProviderDrainSHA256 = prewarmProviderDrainDigest(*closed.ComputeExit, closed.ProviderDrain)
		if !nextDSGAPrewarmOperationFact(observed, closed) {
			t.Fatal("full original provider drain and exit did not advance the observation")
		}
		t.Run("exit and storage must corroborate useful work", func(t *testing.T) {
			testPrewarmCompletion(t, closed)
		})
		closed.ProviderDrain[1].LayerDownloadsStarted = 1
		closed.ProviderDrainSHA256 = prewarmProviderDrainDigest(*closed.ComputeExit, closed.ProviderDrain)
		if nextDSGAPrewarmOperationFact(observed, closed) {
			t.Fatal("a digest of outstanding original I/O falsely proved release")
		}
	})
}

func TestDSGAPrewarmWorkerRejectsReplacementProviderAtRegistration(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	digest := sha256.Sum256(key.Public().(ed25519.PublicKey))
	stream := dsgaPrewarmWorkerEndpoint{Host: "pageserver.compute.svc.site.internal", Port: 5440}
	shard := dsgaPrewarmWorkerShard{NodeID: 1, ServiceUID: "original-pageserver-service", WorkerKeySHA: hex.EncodeToString(digest[:]), Endpoint: stream}
	site := dsgaPrewarmProviderSite{ServiceUID: shard.ServiceUID}
	provider := dsgaManagedPrewarmProvider{workerKey: key, pageStreamHost: stream.Host, pageStreamPort: stream.Port}
	if !matchesOriginalDSGAPrewarmProvider(shard, site, &provider) {
		t.Fatal("original Service, PageStream connection and issuer were rejected")
	}
	otherSite := site
	otherSite.ServiceUID = "replacement-service"
	if matchesOriginalDSGAPrewarmProvider(shard, otherSite, &provider) {
		t.Fatal("a replacement Service UID was admitted")
	}
	otherPort := provider
	otherPort.pageStreamPort++
	if matchesOriginalDSGAPrewarmProvider(shard, site, &otherPort) {
		t.Fatal("a replacement PageStream destination was admitted")
	}
	replacementSeed := make([]byte, ed25519.SeedSize)
	replacementSeed[0] = 1
	provider.workerKey = ed25519.NewKeyFromSeed(replacementSeed)
	if matchesOriginalDSGAPrewarmProvider(shard, site, &provider) {
		t.Fatal("a replacement worker issuer was admitted")
	}
}

// Recompute the two-sided digest for each case so a mismatched receipt cannot
// accidentally make a semantic assertion pass by failing earlier.
func testPrewarmCompletion(t *testing.T, base dsgaPrewarmOperationFact) {
	good := dsgapi.PrewarmResult{Outcome: "completed", TotalPages: 2, InstalledPages: 1, SkippedPages: 1, AcknowledgedPages: 1, AcknowledgedKnown: true}
	type fact = dsgaPrewarmOperationFact
	for _, tc := range []struct {
		name, state, code string
		change            func(*fact)
	}{
		{"one active shard", "succeeded", "", nil},
		{"legacy", "failed", "prewarm_result_unconfirmed", func(f *fact) { f.ComputeExit.Checkpoint.Result = dsgapi.PrewarmResult{} }},
		{"explicit unknown", "failed", "prewarm_result_unconfirmed", func(f *fact) { f.ComputeExit.Checkpoint.Result = dsgapi.PrewarmResult{Outcome: "unconfirmed"} }},
		{"storage idle", "failed", "prewarm_result_unconfirmed", func(f *fact) { f.ProviderDrain[0].RequestsAdmitted = 0; f.ProviderDrain[0].WorkersCompleted = 0 }},
		{"storage incomplete", "failed", "prewarm_provider_unconfirmed", func(f *fact) { f.ProviderDrain[0].WorkersCompleted = 0 }},
		{"worker without requests", "failed", "prewarm_result_unconfirmed", func(f *fact) { f.ProviderDrain[0].RequestsAdmitted = 0 }},
		{"unknown ack", "failed", "prewarm_result_unconfirmed", func(f *fact) {
			f.ComputeExit.Checkpoint.Result.AcknowledgedPages = 0
			f.ComputeExit.Checkpoint.Result.AcknowledgedKnown = false
		}},
		{"installed beyond ack", "failed", "prewarm_result_unconfirmed", func(f *fact) { f.ComputeExit.Checkpoint.Result.AcknowledgedPages = 0 }},
		{"ack beyond provider", "failed", "prewarm_result_unconfirmed", func(f *fact) { f.ComputeExit.Checkpoint.Result.AcknowledgedPages = 2 }},
		{"zero", "failed", "prewarm_no_pages_installed", func(f *fact) { f.ComputeExit.Checkpoint.Result = dsgapi.PrewarmResult{Outcome: "completed"} }},
		{"all skipped", "failed", "prewarm_no_pages_installed", func(f *fact) {
			f.ComputeExit.Checkpoint.Result.InstalledPages = 0
			f.ComputeExit.Checkpoint.Result.SkippedPages = 2
		}},
		{"skipped", "failed", "prewarm_skipped", func(f *fact) { f.ComputeExit.Checkpoint.Result = dsgapi.PrewarmResult{Outcome: "skipped"} }},
		{"compute failed", "failed", "prewarm_compute_failed", func(f *fact) { f.ComputeExit.Checkpoint.Result = dsgapi.PrewarmResult{Outcome: "failed"} }},
		{"compute cancelled", "cancelled", "", func(f *fact) { f.ComputeExit.Checkpoint.Result = dsgapi.PrewarmResult{Outcome: "cancelled"} }},
		{"cancelled provider", "cancelled", "", func(f *fact) { f.ProviderDrain[1].Phase = "cancelled" }},
		{"late shard cancelled after unconfirmed worker", "cancelled", "", func(f *fact) {
			f.ProviderDrain[0].WorkersCompleted = 0
			f.ProviderDrain[1].Phase = "cancelled"
		}},
		{"early shard cancelled before unconfirmed worker", "cancelled", "", func(f *fact) {
			f.ProviderDrain[0].Phase = "cancelled"
			f.ProviderDrain[1].RequestsAdmitted = 1
		}},
		{"deadline", "cancelled", "", func(f *fact) { f.ComputeExit.Cancellation = true }},
		{"cancel after drain", "cancelled", "", func(f *fact) { f.CancelRequested = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := base
			exit := *base.ComputeExit
			f.ComputeExit = &exit
			exit.Checkpoint.Result = good
			f.ProviderDrain = append([]dsgaPrewarmProviderReceipt(nil), base.ProviderDrain...)
			f.ProviderDrain[0].RequestsAdmitted = 1
			f.ProviderDrain[0].WorkersCompleted = 1
			if tc.change != nil {
				tc.change(&f)
			}
			f.ProviderDrainSHA256 = prewarmProviderDrainDigest(exit, f.ProviderDrain)
			if !f.validate() {
				t.Fatal("invalid evidence fixture")
			}
			state, code, message := prewarmCompletion(f)
			if state != tc.state || code != tc.code || (message != "") != (state == "failed") {
				t.Fatalf("got %s %s %q", state, code, message)
			}
			exit.Checkpoint.Result = dsgapi.PrewarmResult{Outcome: "unconfirmed"}
			exit.JournalSequence++
			if f.validate() {
				t.Fatal("altered exit retained the frozen drain digest")
			}
		})
	}
}
