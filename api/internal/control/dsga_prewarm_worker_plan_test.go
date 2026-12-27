package control

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

func TestDSGAPrewarmWorkerPlanReplaysExactAuthorizedRequest(t *testing.T) {
	// Original Rust/Go provider-plan golden shared with the Owner SDK.
	var compute dsgapi.PrewarmProviderPlan
	if err := json.Unmarshal([]byte(`{
		"protocol_version":1,"scope":"compute_prewarm_provider_plan","origin":"a4548b83-9c31-43e8-97de-74d1c8bb2312",
		"key":{"instance":{"vm_uid":"original-vm","compute_instance_id":"original-compute","pg_boot_id":"742"},
			"issuer_epoch":"3","revision":"12","operation_id":{"high":"26","low":"117"}},
		"operation_digest":"2ebd9f9886e4dc2dc24f2d881b79e960eeaa13f8756b7dddb9092cafa7a6771c",
		"tenant_id":"11111111111111111111111111111111","timeline_id":"22222222222222222222222222222222",
		"shard_count":2,"stripe_size":64,"shards":["0002","0102"]}`), &compute); err != nil {
		t.Fatal(err)
	}
	intent := dsgapi.PrewarmIntent{ProtocolVersion: 1, Origin: compute.Origin, Key: compute.Key}
	var placements []dsgaPrewarmPlacedShard
	var sources []dsgaPrewarmWorkerSource
	gen := uint32(7)
	for i, host := range []string{"pageserver-a.compute.svc.site.internal", "pageserver-b.compute.svc.site.internal"} {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(public)
		serviceUID := "service-" + compute.Shards[i]
		placements = append(placements, dsgaPrewarmPlacedShard{Placement: dsgaPrewarmProviderPlacement{
			ProviderOrigin: uuid.New(), NodeID: uint64(i + 1), TenantShard: compute.TenantID + "-" + compute.Shards[i],
			TimelineID: compute.TimelineID, Generation: &gen}, ServiceUID: serviceUID,
			PageStreamHost: host, PageStreamPort: 16401, WorkerPublicSHA: hex.EncodeToString(digest[:])})
		sources = append(sources, dsgaPrewarmWorkerSource{Provider: &dsgaManagedPrewarmProvider{
			pageStreamHost: host, pageStreamPort: 16401, workerKey: private}, ServiceUID: serviceUID})
	}
	now := time.Unix(1732530000, 0)
	budget := dsgaPrewarmWorkerBudget{Workers: 2, MaxRequests: 9, RequestsPerSec: 5, MaxLayerBytes: 21,
		ExpiresAt: uint64(now.Add(10 * time.Minute).Unix())}
	plan, err := buildDSGAPrewarmWorkerPlan(compute, intent, placements, budget)
	if err != nil || len(plan.Shards) != 2 {
		t.Fatalf("original worker plan was not available: %v", err)
	}
	allowed := false
	for index, shard := range plan.Shards {
		sources[index].Receipt = dsgaPrewarmProviderReceipt{dsgaPrewarmProviderLocator: shard.Grant.dsgaPrewarmProviderLocator,
			ProtocolVersion: 1, Scope: "pageserver_prewarm_io", Phase: "open", HostReleaseAuthorized: &allowed}
	}
	if plan.Shards[0].Grant.MaxRequests != 5 || plan.Shards[1].Grant.MaxRequests != 4 ||
		plan.Shards[0].Grant.MaxLayerBytes+plan.Shards[1].Grant.MaxLayerBytes != budget.MaxLayerBytes {
		t.Fatal("global quota changed across original shards")
	}
	body, authorization, err := plan.scopedStart(sources, now)
	if err != nil || authorization.PlanSHA256 != compute.OperationDigest || authorization.Validate() != nil {
		t.Fatalf("original scoped authorization was not built: %v", err)
	}
	frozen, err := json.Marshal(plan)
	if err != nil || bytes.Contains(frozen, []byte("worker_credentials")) {
		t.Fatal("worker credentials must not enter the durable plan")
	}
	var resumed dsgaPrewarmWorkerPlan
	if err := json.Unmarshal(frozen, &resumed); err != nil {
		t.Fatal(err)
	}
	replay, resumedAuthorization, err := resumed.scopedStart(sources, now.Add(time.Second))
	if err != nil || !bytes.Equal(body, replay) || authorization != resumedAuthorization {
		t.Fatalf("retry changed original request bytes: %v", err)
	}
	foreign := append([]dsgaPrewarmWorkerSource(nil), sources...)
	foreign[1].Receipt.Binding.Generation++
	if _, _, err := resumed.scopedStart(foreign, now); err == nil {
		t.Fatal("receipt from another original Pageserver generation was accepted")
	}
	foreign = append([]dsgaPrewarmWorkerSource(nil), sources...)
	foreign[0].ServiceUID += "-replaced"
	if _, _, err := resumed.scopedStart(foreign, now); err == nil {
		t.Fatal("same-name replaced Service was accepted")
	}
	if _, _, err := resumed.scopedStart(sources, now.Add(time.Hour)); err == nil {
		t.Fatal("expired prewarm credentials were minted again")
	}
	t.Run("original Compute and all providers have drained", func(t *testing.T) {
		checkpoint := dsgapi.PrewarmCheckpoint{
			ProtocolVersion: 1, Incarnation: "12121212121212121212121212121212", Intent: intent, Phase: "local_exited",
			ProviderPlanSHA256: authorization.PlanSHA256, ProviderRequestSHA256: authorization.RequestSHA256,
		}
		computeReceipt := dsgapi.PrewarmReceipt{
			ProtocolVersion: 1, Scope: "compute_local_prewarm_task", ReleaseAuthorized: &allowed,
			Origin: intent.Origin, Key: intent.Key, State: "local_exited",
		}
		drained := append([]dsgaPrewarmWorkerSource(nil), sources...)
		drained[0].Receipt.Phase, drained[1].Receipt.Phase = "completed", "cancelled"
		completed, err := resumed.drain(checkpoint, authorization.RequestSHA256, computeReceipt, drained)
		if err != nil || completed.OperationDigest != compute.OperationDigest || len(completed.Shards) != 2 {
			t.Fatalf("original distributed drain was unconfirmed: %v", err)
		}
		if _, err := resumed.drain(checkpoint, authorization.RequestSHA256, computeReceipt, sources); err == nil {
			t.Fatal("local exit released a Pageserver with open I/O")
		}
		if _, err := resumed.drain(checkpoint, authorization.RequestSHA256, computeReceipt, drained[:1]); err == nil {
			t.Fatal("one missing shard was accepted")
		}
		drained[1].ServiceUID += "-replaced"
		if _, err := resumed.drain(checkpoint, authorization.RequestSHA256, computeReceipt, drained); err == nil {
			t.Fatal("terminal response from a replacement Service was accepted")
		}
		drained[1].ServiceUID = sources[1].ServiceUID
		drained[0].Receipt.LayerDownloadsStarted = 1
		if _, err := resumed.drain(checkpoint, authorization.RequestSHA256, computeReceipt, drained); err == nil {
			t.Fatal("terminal phase hid an unconfirmed layer download")
		}
		drained[0].Receipt.LayerDownloadsInitialized = 1
		computeReceipt.State = "unknown"
		if _, err := resumed.drain(checkpoint, authorization.RequestSHA256, computeReceipt, drained); err == nil {
			t.Fatal("provider closure released a Compute with unknown exit")
		}
	})
	resumed.Shards[0].Grant.MaxRequests++
	resumed.Shards[0].Grant.Binding.TaskID = resumed.Shards[0].Grant.taskID()
	if _, _, err := resumed.scopedStart(sources, now); err == nil {
		t.Fatal("new task ID tried to hide an increased original quota")
	}
}
