package control

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"

	"golang.org/x/sync/errgroup"
)

type dsgaPrewarmAttachedShard struct {
	Shard  string
	NodeID uint64
}

type dsgaPrewarmPlacedShard struct {
	Placement       dsgaPrewarmProviderPlacement
	ServiceUID      string
	PageStreamHost  string
	PageStreamPort  uint16
	WorkerPublicSHA string
}

// A freeze may only use a full ordered snapshot. The Controller owns the
// attached node mapping. Each Pageserver independently owns the current
// process and attached generation on that node.
func (c *dsgaStorageClient) prewarmPlacedShards(ctx context.Context, kube *kubeClient, sites map[uint64]dsgaPrewarmProviderSite, tenant, timeline string, shardCount uint8, stripeSize *uint32) ([]dsgaPrewarmPlacedShard, error) {
	if !dsgaStorageID.MatchString(timeline) || kube == nil {
		return nil, errDSGAPrewarmProvider
	}
	attached, err := c.prewarmAttachedShards(ctx, tenant, shardCount, stripeSize)
	if err != nil {
		return nil, err
	}
	byNode := make(map[uint64][]int, len(attached))
	for index, shard := range attached {
		if site, present := sites[shard.NodeID]; !present || !site.valid(kube.namespace) {
			return nil, errDSGAPrewarmProvider
		}
		byNode[shard.NodeID] = append(byNode[shard.NodeID], index)
	}
	placed := make([]dsgaPrewarmPlacedShard, len(attached))
	group, readCtx := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for node, indexes := range byNode {
		group.Go(func() error {
			site := sites[node]
			provider, err := newDSGAManagedPrewarmProvider(readCtx, kube, site)
			if err != nil {
				return err
			}
			workerPublic := sha256.Sum256(provider.workerKey.Public().(ed25519.PublicKey))
			for _, index := range indexes {
				placement, err := provider.prewarmPlacement(readCtx, node, attached[index].Shard, timeline)
				if err != nil {
					return err
				}
				placed[index] = dsgaPrewarmPlacedShard{
					Placement: placement, ServiceUID: site.ServiceUID, PageStreamHost: provider.pageStreamHost,
					PageStreamPort: provider.pageStreamPort, WorkerPublicSHA: hex.EncodeToString(workerPublic[:]),
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return placed, nil
}

// Read the ordinary Storage Controller's placement with its read-only
// credential. A configured Pageserver still independently proves ownership
// and generation for this original shard before any I/O can be granted.
func (c *dsgaStorageClient) prewarmAttachedShards(ctx context.Context, tenant string, shardCount uint8, stripeSize *uint32) ([]dsgaPrewarmAttachedShard, error) {
	if !dsgaStorageID.MatchString(tenant) || (shardCount == 0) != (stripeSize == nil) || stripeSize != nil && *stripeSize == 0 {
		return nil, errDSGAPrewarmProvider
	}
	fact, err := c.request(ctx, http.MethodGet, "control/v1/tenant/"+tenant, nil)
	if err != nil {
		return nil, err
	}
	return dsgaPrewarmAttachmentSnapshot(fact, tenant, shardCount, stripeSize)
}

func dsgaPrewarmAttachmentSnapshot(fact map[string]any, tenant string, shardCount uint8, stripeSize *uint32) ([]dsgaPrewarmAttachedShard, error) {
	var observed struct {
		Tenant     string  `json:"tenant_id"`
		StripeSize *uint32 `json:"stripe_size"`
		Shards     []struct {
			Shard               string  `json:"tenant_shard_id"`
			Attached            *uint64 `json:"node_attached"`
			LastError           *string `json:"last_error"`
			Reconciling         *bool   `json:"is_reconciling"`
			PendingNotification *bool   `json:"is_pending_compute_notification"`
			Splitting           *bool   `json:"is_splitting"`
			Importing           *bool   `json:"is_importing"`
		} `json:"shards"`
	}
	raw, err := json.Marshal(fact)
	count := max(1, int(shardCount))
	if err != nil || json.Unmarshal(raw, &observed) != nil || observed.Tenant != tenant ||
		observed.StripeSize == nil || stripeSize != nil && *observed.StripeSize != *stripeSize ||
		len(observed.Shards) != count {
		return nil, errDSGAPrewarmProvider
	}
	attached := make(map[string]uint64, count)
	for _, shard := range observed.Shards {
		if shard.Attached == nil || shard.LastError == nil || *shard.LastError != "" ||
			shard.Reconciling == nil || *shard.Reconciling || shard.PendingNotification == nil || *shard.PendingNotification ||
			shard.Splitting == nil || *shard.Splitting || shard.Importing == nil || *shard.Importing {
			return nil, errDSGAPrewarmProvider
		}
		if _, duplicate := attached[shard.Shard]; duplicate {
			return nil, errDSGAPrewarmProvider
		}
		attached[shard.Shard] = *shard.Attached
	}
	ordered := make([]dsgaPrewarmAttachedShard, count)
	for index := range ordered {
		shard := tenant
		if shardCount != 0 {
			shard = fmt.Sprintf("%s-%02x%02x", tenant, index, shardCount)
		}
		node, exists := attached[shard]
		if !exists {
			return nil, errDSGAPrewarmProvider
		}
		ordered[index] = dsgaPrewarmAttachedShard{Shard: shard, NodeID: node}
	}
	return ordered, nil
}
