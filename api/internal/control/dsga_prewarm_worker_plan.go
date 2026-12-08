package control

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"k8s.io/apimachinery/pkg/util/validation"
)

type dsgaPrewarmWorkerBudget struct {
	Workers        uint16 `json:"workers"`
	MaxRequests    uint32 `json:"max_requests"`
	RequestsPerSec uint32 `json:"requests_per_second"`
	MaxLayerBytes  uint64 `json:"max_layer_bytes"`
	ExpiresAt      uint64 `json:"expires_at"`
}

type dsgaPrewarmWorkerEndpoint struct {
	Host string `json:"host"`
	Port uint16 `json:"port"`
}

type dsgaPrewarmWorkerShard struct {
	NodeID       uint64                    `json:"node_id"`
	ServiceUID   string                    `json:"service_uid"`
	WorkerKeySHA string                    `json:"worker_key_sha256"`
	Endpoint     dsgaPrewarmWorkerEndpoint `json:"provider_endpoint"`
	Grant        dsgaPrewarmProviderGrant  `json:"grant"`
}

// Persist the original grants and typed endpoints. Worker credentials can be
// recreated deterministically from a matching site issuer and confirmed grant.
type dsgaPrewarmWorkerPlan struct {
	ProtocolVersion uint32                     `json:"protocol_version"`
	Compute         dsgapi.PrewarmProviderPlan `json:"compute"`
	Intent          dsgapi.PrewarmIntent       `json:"intent"`
	Budget          dsgaPrewarmWorkerBudget    `json:"budget"`
	Shards          []dsgaPrewarmWorkerShard   `json:"shards"`
}

func prewarmShardShare(total, index, count uint64) uint64 {
	share := total / count
	if index < total%count {
		return share + 1
	}
	return share
}

func buildDSGAPrewarmWorkerPlan(compute dsgapi.PrewarmProviderPlan, intent dsgapi.PrewarmIntent, placements []dsgaPrewarmPlacedShard, budget dsgaPrewarmWorkerBudget) (dsgaPrewarmWorkerPlan, error) {
	var empty dsgaPrewarmWorkerPlan
	if compute.Validate(intent) != nil || len(placements) != len(compute.Shards) || len(placements) > 128 ||
		budget.Workers == 0 || budget.Workers > 8 ||
		budget.MaxRequests < uint32(len(placements)) || budget.RequestsPerSec < uint32(len(placements)) {
		return empty, errDSGAPrewarmProvider
	}
	plan := dsgaPrewarmWorkerPlan{ProtocolVersion: 1, Compute: compute, Intent: intent, Budget: budget, Shards: make([]dsgaPrewarmWorkerShard, len(placements))}
	origin := uuid.MustParse(compute.Origin)
	count := uint64(len(placements))
	for index, placed := range placements {
		actual := placed.Placement
		if actual.Generation == nil {
			return empty, errDSGAPrewarmProvider
		}
		grant := dsgaPrewarmProviderGrant{dsgaPrewarmProviderLocator: dsgaPrewarmProviderLocator{
			ProviderOrigin: actual.ProviderOrigin, Binding: dsgaPrewarmProviderBinding{
				OperationDigest: compute.OperationDigest, ComputeOrigin: origin, TenantShard: actual.TenantShard,
				TimelineID: actual.TimelineID, Generation: *actual.Generation, GrantSequence: uint64(intent.Key.Revision),
			}}, Workers: budget.Workers, MaxRequests: uint32(prewarmShardShare(uint64(budget.MaxRequests), uint64(index), count)),
			RequestsPerSec: uint32(prewarmShardShare(uint64(budget.RequestsPerSec), uint64(index), count)),
			MaxLayerBytes:  prewarmShardShare(budget.MaxLayerBytes, uint64(index), count), ExpiresAt: budget.ExpiresAt}
		grant.Binding.TaskID = grant.taskID()
		plan.Shards[index] = dsgaPrewarmWorkerShard{NodeID: actual.NodeID, ServiceUID: placed.ServiceUID, WorkerKeySHA: placed.WorkerPublicSHA,
			Endpoint: dsgaPrewarmWorkerEndpoint{Host: placed.PageStreamHost, Port: placed.PageStreamPort}, Grant: grant}
	}
	if err := plan.validate(); err != nil {
		return empty, err
	}
	return plan, nil
}

func (p dsgaPrewarmWorkerPlan) validate() error {
	if p.ProtocolVersion != 1 || p.Compute.Validate(p.Intent) != nil || len(p.Shards) != len(p.Compute.Shards) || len(p.Shards) > 128 {
		return errDSGAPrewarmProvider
	}
	count := uint64(len(p.Shards))
	for index, shard := range p.Shards {
		want := p.Compute.TenantID
		if p.Compute.ShardCount != 0 {
			want += "-" + p.Compute.Shards[index]
		}
		grant := shard.Grant
		if grant.validate() != nil || grant.Binding.TenantShard != want || grant.Binding.TimelineID != p.Compute.TimelineID ||
			grant.Binding.ComputeOrigin.String() != p.Compute.Origin || grant.Binding.OperationDigest != p.Compute.OperationDigest ||
			grant.Binding.GrantSequence != uint64(p.Intent.Key.Revision) || grant.Workers != p.Budget.Workers ||
			grant.ExpiresAt != p.Budget.ExpiresAt || !canonicalPrewarmDigest(shard.WorkerKeySHA) ||
			uint64(grant.MaxRequests) != prewarmShardShare(uint64(p.Budget.MaxRequests), uint64(index), count) ||
			uint64(grant.RequestsPerSec) != prewarmShardShare(uint64(p.Budget.RequestsPerSec), uint64(index), count) ||
			grant.MaxLayerBytes != prewarmShardShare(p.Budget.MaxLayerBytes, uint64(index), count) ||
			shard.Endpoint.Port == 0 || len(validation.IsDNS1123Subdomain(shard.Endpoint.Host)) != 0 ||
			dsgapi.ValidateID(shard.ServiceUID, "Pageserver prewarm Service") != nil {
			return errDSGAPrewarmProvider
		}
	}
	return nil
}

type dsgaPrewarmWorkerSource struct {
	Provider   *dsgaManagedPrewarmProvider
	ServiceUID string
	Receipt    dsgaPrewarmProviderReceipt
}

func (p dsgaPrewarmWorkerPlan) scopedStart(sources []dsgaPrewarmWorkerSource, now time.Time) ([]byte, dsgapi.PrewarmProviderAuthorization, error) {
	var authorization dsgapi.PrewarmProviderAuthorization
	if p.validate() != nil || len(sources) != len(p.Shards) {
		return nil, authorization, errDSGAPrewarmProvider
	}
	type start struct {
		Intent      dsgapi.PrewarmIntent        `json:"intent"`
		Digest      string                      `json:"operation_digest"`
		Endpoints   []dsgaPrewarmWorkerEndpoint `json:"provider_endpoints"`
		Credentials [][]string                  `json:"worker_credentials"`
	}
	request := start{Intent: p.Intent, Digest: p.Compute.OperationDigest, Endpoints: make([]dsgaPrewarmWorkerEndpoint, len(p.Shards)),
		Credentials: make([][]string, int(p.Shards[0].Grant.Workers))}
	for index := range request.Credentials {
		request.Credentials[index] = make([]string, len(p.Shards))
	}
	for shardIndex, shard := range p.Shards {
		live := sources[shardIndex]
		provider := live.Provider
		if provider == nil || len(provider.workerKey) != ed25519.PrivateKeySize || live.ServiceUID != shard.ServiceUID ||
			provider.pageStreamHost != shard.Endpoint.Host || provider.pageStreamPort != shard.Endpoint.Port {
			return nil, authorization, errDSGAPrewarmProvider
		}
		public := sha256.Sum256(provider.workerKey.Public().(ed25519.PublicKey))
		if hex.EncodeToString(public[:]) != shard.WorkerKeySHA {
			return nil, authorization, errDSGAPrewarmProvider
		}
		request.Endpoints[shardIndex] = shard.Endpoint
		for workerIndex := range request.Credentials {
			credential, err := provider.signPrewarmWorker(shard.Grant, live.Receipt, uint16(workerIndex), now)
			if err != nil {
				return nil, authorization, err
			}
			request.Credentials[workerIndex][shardIndex] = credential
		}
	}
	raw, err := json.Marshal(request)
	if err != nil || dsgapi.ValidateJSON(raw, dsgaPrewarmScopedStartLimit, 2048) != nil {
		return nil, authorization, errDSGAPrewarmProvider
	}
	fields, err := dsgaArrayExactObject(raw, "intent", "operation_digest", "provider_endpoints", "worker_credentials")
	if err != nil || !prewarmScopedRouteShape(fields["provider_endpoints"], fields["worker_credentials"]) {
		return nil, authorization, errDSGAPrewarmProvider
	}
	digest := sha256.Sum256(raw)
	authorization = dsgapi.PrewarmProviderAuthorization{PlanSHA256: p.Compute.OperationDigest, RequestSHA256: hex.EncodeToString(digest[:])}
	return raw, authorization, nil
}
