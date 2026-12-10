package control

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

func TestDSGAPrewarmWorkerGatewayAcceptsOnlyFrozenWorkerSelection(t *testing.T) {
	issuer, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	format := base64.RawURLEncoding
	t.Setenv("NEON_DSG_GATEWAY_PREWARM_WORKER_PUBLIC_KEY", format.EncodeToString(issuer))
	now := time.Now().Truncate(time.Second)
	operation := "op_prewarm"
	id, err := dsgapi.PrewarmOperationID(operation)
	if err != nil {
		t.Fatal(err)
	}
	instance := dsgapi.Instance{VMUID: "original", ComputeInstanceID: "original-compute", PGBootID: 19}
	executionKey := dsgapi.Key{Instance: instance, IssuerEpoch: 3, Revision: 1, OperationID: id}
	freeze := dsgapi.PrewarmOwnerCommand{
		Operation: operation, Incarnation: strings.Repeat("aa", 16), OriginalOrigin: "a4548b83-9c31-43e8-97de-74d1c8bb2312",
		IssuedAt: dsgapi.Uint64(now.Unix()), ExpiresAt: dsgapi.Uint64(now.Add(45 * time.Second).Unix()),
		Command: dsgapi.CoordinationCommand{
			ProtocolVersion: 1, Instance: dsgapi.CoordinationBinding(instance), ExpectedOwnerEpoch: 3,
			Action: dsgapi.CoordinationFreezeScopedPrewarm, Key: &executionKey,
			PrewarmProvider: &dsgapi.PrewarmProviderAuthorization{PlanSHA256: strings.Repeat("ab", 32), RequestSHA256: strings.Repeat("cd", 32)},
		},
	}
	header := func(command dsgapi.PrewarmOwnerCommand, signer ed25519.PrivateKey) string {
		t.Helper()
		msg, err := dsgapi.SignPrewarmOwnerCommand(command, signer, now)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		return dsgaWorkerPrewarmAuthScheme + format.EncodeToString(raw)
	}
	value := header(freeze, key)
	mailbox, identity, ok := decodeDSGAWorkerScopedStartAuth(value, now)
	if !ok || mailbox == "" || identity.Operation != operation || identity.Command.Key == nil || *identity.Command.Key != executionKey {
		t.Fatal("original Worker freeze was denied")
	}
	_, different, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	failed := []string{header(freeze, different), value + "=", "Bearer " + strings.TrimPrefix(value, dsgaWorkerPrewarmAuthScheme),
		dsgaWorkerPrewarmAuthScheme + strings.Repeat("a", 7200)}
	observe := freeze
	observe.Command.Action = dsgapi.CoordinationStatusPrewarm
	observe.Command.PrewarmProvider = nil
	failed = append(failed, header(observe, key))
	for _, value := range failed {
		if _, _, ok := decodeDSGAWorkerScopedStartAuth(value, now); ok {
			t.Fatal("invalid or differently scoped Worker authorization accepted")
		}
	}
	if _, _, ok := decodeDSGAWorkerScopedStartAuth(value, now.Add(time.Minute)); ok {
		t.Fatal("expired Worker command was accepted")
	}
	var native atomic.Int32
	_, client, base, _ := proxyFixture(t, func(http.ResponseWriter, *http.Request) { native.Add(1) })
	request, err := http.NewRequest(http.MethodGet, base+"/dsg/v1/memory", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", value)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || native.Load() != 0 {
		t.Fatalf("Worker authorization was accepted on another native route: %d", response.StatusCode)
	}
}
