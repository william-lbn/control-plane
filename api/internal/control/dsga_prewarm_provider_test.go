package control

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestDSGAPrewarmProviderUsesOriginalGrantAndWorkerClaims(t *testing.T) {
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	workerPublic, workerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(5 * time.Minute).Truncate(time.Second)
	grant := dsgaPrewarmProviderGrant{
		dsgaPrewarmProviderLocator: dsgaPrewarmProviderLocator{
			Binding: dsgaPrewarmProviderBinding{
				OperationDigest: strings.Repeat("bc", 32), ComputeOrigin: uuid.New(),
				TenantShard: strings.Repeat("da", 16) + "-0002", TimelineID: strings.Repeat("ab", 16),
				Generation: 41, GrantSequence: 927,
			},
			ProviderOrigin: uuid.New(),
		},
		Workers: 2, MaxRequests: 120, RequestsPerSec: 12, MaxLayerBytes: 8192, ExpiresAt: uint64(expires.Unix()),
	}
	grant.Binding.TaskID = grant.taskID()
	earlier := grant
	earlier.ExpiresAt--
	if !errors.Is(earlier.validate(), errDSGAPrewarmProvider) {
		t.Fatal("same task identifier accepted a different expiry")
	}
	allowed := false
	original := dsgaPrewarmProviderReceipt{
		dsgaPrewarmProviderLocator: grant.dsgaPrewarmProviderLocator,
		ProtocolVersion:            1, Scope: "pageserver_prewarm_io", Phase: "open", HostReleaseAuthorized: &allowed,
	}
	management, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"scope": "pageserverapi"}).SignedString(signer)
	if err != nil {
		t.Fatal(err)
	}
	var registered atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+management {
			t.Error("unexpected storage management identity")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/" + dsgaPrewarmProviderPrefix + "placement/" + grant.Binding.TenantShard + "/" + grant.Binding.TimelineID:
			generation := grant.Binding.Generation
			_ = json.NewEncoder(w).Encode(dsgaPrewarmProviderPlacement{
				ProviderOrigin: grant.ProviderOrigin, NodeID: 9, TenantShard: grant.Binding.TenantShard,
				TimelineID: grant.Binding.TimelineID, Generation: &generation,
			})
		case "/" + dsgaPrewarmProviderPrefix + "register":
			var got dsgaPrewarmProviderGrant
			if json.NewDecoder(r.Body).Decode(&got) != nil || got != grant {
				t.Error("prewarm registration changed original grant")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if registered.Add(1) == 1 {
				connection, _, hijackErr := w.(http.Hijacker).Hijack()
				if hijackErr != nil {
					t.Error("failed to simulate lost original provider reply")
					return
				}
				_ = connection.Close()
				return
			}
			_ = json.NewEncoder(w).Encode(original)
		case "/" + dsgaPrewarmProviderPrefix + "observe":
			foreign := original
			foreign.Binding.TaskID = uuid.New()
			_ = json.NewEncoder(w).Encode(foreign)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c := &dsgaStorageClient{base: srv.URL, writeToken: management, publicKey: public, http: srv.Client()}
	provider := &dsgaManagedPrewarmProvider{dsgaStorageClient: c, workerKey: workerKey}
	ctx := context.Background()
	placement, err := c.prewarmPlacement(ctx, 9, grant.Binding.TenantShard, grant.Binding.TimelineID)
	if err != nil || placement.Generation == nil || grant.Binding.Generation != *placement.Generation {
		t.Fatalf("original placement was not confirmed: %v", err)
	}
	_, err = c.prewarmPlacement(ctx, 8, grant.Binding.TenantShard, grant.Binding.TimelineID)
	if !errors.Is(err, errDSGAPrewarmProvider) {
		t.Fatalf("foreign node was accepted: %v", err)
	}
	_, err = c.prewarmProvider(ctx, dsgaPrewarmProviderRegister, grant)
	if !errors.Is(err, errDSGAStorageManagement) || registered.Load() != 1 {
		t.Fatalf("lost reply was replayed or accepted: %v, %d requests", err, registered.Load())
	}
	opened, err := c.prewarmProvider(ctx, dsgaPrewarmProviderRegister, grant)
	if err != nil || registered.Load() != 2 {
		t.Fatalf("original grant replay was not confirmed: %v, %d requests", err, registered.Load())
	}
	_, err = c.prewarmProvider(ctx, dsgaPrewarmProviderObserve, grant)
	if !errors.Is(err, errDSGAPrewarmProvider) {
		t.Fatalf("foreign task result was accepted: %v", err)
	}
	worker, err := provider.signPrewarmWorker(grant, opened, 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := jwt.Parse(worker, func(*jwt.Token) (any, error) { return workerPublic, nil },
		jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithAudience(dsgaPrewarmWorkerAudience), jwt.WithExpirationRequired())
	if err != nil || parsed == nil || !parsed.Valid {
		t.Fatalf("original Worker JWT could not be verified: %v", err)
	}
	if _, err := jwt.Parse(worker, func(*jwt.Token) (any, error) { return public, nil }); err == nil {
		t.Fatal("the management issuer accepted a scoped Worker JWT")
	}
	compact := strings.Split(worker, ".")
	if len(compact) != 3 {
		t.Fatal("invalid original Worker token format")
	}
	payload, err := base64.RawURLEncoding.DecodeString(compact[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil || len(claims) != 5 ||
		string(claims["aud"]) != `"`+dsgaPrewarmWorkerAudience+`"` || string(claims["worker"]) != "1" {
		t.Fatalf("native Worker claim fields differ: %v", err)
	}
	_, err = provider.signPrewarmWorker(grant, opened, 2, time.Now())
	if !errors.Is(err, errDSGAPrewarmProvider) {
		t.Fatalf("Worker outside the grant was accepted: %v", err)
	}
	opened.Phase = "completed"
	_, err = provider.signPrewarmWorker(grant, opened, 1, time.Now())
	if !errors.Is(err, errDSGAPrewarmProvider) {
		t.Fatalf("completed task issued another Worker credential: %v", err)
	}
	allowed = true
	opened.HostReleaseAuthorized = &allowed
	if !errors.Is(opened.validate(grant), errDSGAPrewarmProvider) {
		t.Fatal("provider receipt unexpectedly authorized Host release")
	}
}

func TestDSGAPrewarmProviderTaskMatchesOriginalPageServerWire(t *testing.T) {
	grant := dsgaPrewarmProviderGrant{
		dsgaPrewarmProviderLocator: dsgaPrewarmProviderLocator{
			Binding: dsgaPrewarmProviderBinding{
				OperationDigest: strings.Repeat("bc", 32), ComputeOrigin: uuid.MustParse("a4548b83-9c31-43e8-97de-74d1c8bb2312"),
				TenantShard: strings.Repeat("da", 16) + "-0002", TimelineID: strings.Repeat("ab", 16), Generation: 41, GrantSequence: 927,
			},
			ProviderOrigin: uuid.MustParse("74472c56-916d-4ea6-9dc6-bcbc39376f27"),
		},
		Workers: 2, MaxRequests: 120, RequestsPerSec: 12, MaxLayerBytes: 8192, ExpiresAt: 1700000370,
	}
	if id := grant.taskID().String(); id != "2de31840-2569-896d-8df2-100f3b0fbcc5" {
		t.Fatalf("original Pageserver grant identifier differs: %s", id)
	}
}
