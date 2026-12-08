package control

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

func TestDSGAPrewarmPlacementReadsOnlyOriginalStorageController(t *testing.T) {
	tenant := "00112233445566778899aabbccddeeff"
	timeline := "ffeeddccbbaa99887766554433221100"
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	readToken, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"scope": "scrubber"}).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/control/v1/tenant/"+tenant ||
			r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer "+readToken {
			t.Error("request changed original TLS storage placement or read-only scope")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tenant_id": tenant, "stripe_size": 32768,
			"shards": []any{map[string]any{"tenant_shard_id": tenant, "node_attached": 9,
				"last_error": "", "is_reconciling": false, "is_pending_compute_notification": false,
				"is_splitting": false, "is_importing": false}}})
	}))
	t.Cleanup(server.Close)
	c := &dsgaStorageClient{base: server.URL, readToken: readToken, publicKey: public, http: server.Client()}
	ctx := context.Background()
	got, err := c.prewarmAttachedShards(ctx, tenant, 0, nil)
	if err != nil || len(got) != 1 || got[0].NodeID != 9 || got[0].Shard != tenant {
		t.Fatalf("original controller placement differs: %v, %v", got, err)
	}
	if got, err := c.prewarmPlacedShards(ctx, &kubeClient{namespace: "compute"}, nil, tenant, timeline, 0, nil); err == nil || got != nil {
		t.Fatal("unconfigured attached node was accepted")
	}
	if got, err := c.prewarmAttachedShards(ctx, tenant+"/foreign", 0, nil); err == nil || got != nil {
		t.Fatal("request with an unrelated resource path was accepted")
	}
}

func TestDSGAPrewarmAttachmentSnapshotUsesOriginalCompleteLayout(t *testing.T) {
	tenant := "00112233445566778899aabbccddeeff"
	stripe := uint32(32768)
	shard := func(id string, node json.Number) map[string]any {
		return map[string]any{"tenant_shard_id": id, "node_attached": node, "node_secondary": []any{8},
			"last_error": "", "is_reconciling": false, "is_pending_compute_notification": false,
			"is_splitting": false, "is_importing": false, "scheduling_policy": "Active", "preferred_az_id": nil}
	}
	first := shard(tenant+"-0002", "9007199254740993")
	second := shard(tenant+"-0102", "5")
	fact := map[string]any{"tenant_id": tenant, "stripe_size": stripe, "shards": []any{second, first}, "policy": "Attached", "config": map[string]any{}}
	got, err := dsgaPrewarmAttachmentSnapshot(fact, tenant, 2, &stripe)
	if err != nil || len(got) != 2 || got[0] != (dsgaPrewarmAttachedShard{tenant + "-0002", 9007199254740993}) ||
		got[1] != (dsgaPrewarmAttachedShard{tenant + "-0102", 5}) {
		t.Fatalf("unexpected original layout %v, err %v", got, err)
	}

	for _, tt := range []struct {
		field string
		value any
	}{
		{"tenant_shard_id", tenant + "-0002"},
		{"node_attached", nil},
		{"node_attached", "-1"},
		{"is_reconciling", true},
		{"is_pending_compute_notification", true},
		{"is_splitting", true},
		{"is_importing", nil},
		{"last_error", "still failing reconcile"},
	} {
		t.Run(tt.field, func(t *testing.T) {
			original := second[tt.field]
			second[tt.field] = tt.value
			defer func() { second[tt.field] = original }()
			if got, err := dsgaPrewarmAttachmentSnapshot(fact, tenant, 2, &stripe); err == nil || got != nil {
				t.Fatalf("non-authoritative placement %s was accepted", tt.field)
			}
		})
	}
	fact["stripe_size"] = 65536
	if got, err := dsgaPrewarmAttachmentSnapshot(fact, tenant, 2, &stripe); err == nil || got != nil {
		t.Fatal("shard layout differing from the original Compute was accepted")
	}
	fact["shards"] = []any{shard(tenant, "5")}
	got, err = dsgaPrewarmAttachmentSnapshot(fact, tenant, 0, nil)
	if err != nil || len(got) != 1 || got[0] != (dsgaPrewarmAttachedShard{tenant, 5}) {
		t.Fatalf("unexpected unsharded placement %v, err %v", got, err)
	}
}
