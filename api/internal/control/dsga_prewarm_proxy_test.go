package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
)

func TestDSGAPrewarmGatewayBindsExactOwnerCheckpoint(t *testing.T) {
	pg := dsgapi.Instance{VMUID: "original-vm", ComputeInstanceID: "compute", PGBootID: 109}
	cl := dsgaProxyClaims{Scope: "compute_ctl:dsga", VMUID: pg.VMUID, ComputeInstanceID: pg.ComputeInstanceID, IssuerEpoch: 3}
	state := journal.Model{Incarnation: "1234567890abcdef1234567890abcdef", PGInstance: &pg,
		Owner: journal.Owner{Epoch: 3}, InitialHeld: &journal.HeldInitialBudget{}}
	intent := dsgaPrewarmIntent{ProtocolVersion: 1, Origin: "a4548b83-9c31-43e8-97de-74d1c8bb2312",
		Key: dsgapi.Key{Instance: pg, IssuerEpoch: 3, Revision: 8, OperationID: dsgapi.OperationID{High: 1}}}
	checkpoint := dsgaPrewarmCheckpoint{ProtocolVersion: 1, Incarnation: state.Incarnation, Intent: intent, Phase: "dispatch_pending"}
	encode := func(v any) []byte {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	body := encode(intent)
	t.Run("result only accompanies an original exit", func(t *testing.T) {
		original := checkpoint
		original.Phase = "local_exited"
		legacy := string(encode(original))
		valid := func(raw string) bool {
			return validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmStatusPath, body, cl, state, raw)
		}
		if strings.Contains(legacy, "result") || !valid(legacy) {
			t.Fatal("legacy checkpoint changed")
		}
		original.Result = dsgapi.PrewarmResult{Outcome: "completed", TotalPages: 1, InstalledPages: 1, AcknowledgedKnown: true, AcknowledgedPages: 1}
		frozen := string(encode(original))
		if !valid(frozen) || validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmPath, body, cl, state, frozen) {
			t.Fatal("unexpected dispatch or read authority")
		}
		for _, bad := range []string{
			strings.Replace(frozen, "local_exited", "running", 1),
			strings.Replace(frozen, `"installed_pages":1`, `"installed_pages":2`, 1),
			strings.Replace(frozen, `"installed_pages":1,`, "", 1),
			strings.Replace(frozen, `"installed_pages":1`, `"installed_pages":1,"installed_pages":1`, 1),
		} {
			if bad == frozen || valid(bad) {
				t.Fatal("accepted malformed exit checkpoint")
			}
		}
	})
	if !validDSGAPrewarmProxy(http.MethodGet, dsgaPrewarmPath, nil, cl, state, "") ||
		!validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmPath, body, cl, state, string(encode(checkpoint))) ||
		validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmProviderPlanPath, body, cl, state, string(encode(checkpoint))) {
		t.Fatal("legacy Owner checkpoint did not retain its original dispatch authority")
	}
	if validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmPath, body, cl, state, "") ||
		validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmProviderPlanPath, body, cl, state, "") ||
		validDSGAPrewarmProxy(http.MethodGet, dsgaPrewarmProviderPlanPath, nil, cl, state, string(encode(checkpoint))) ||
		validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmCancelPath, body, cl, state, string(encode(checkpoint))) ||
		validDSGAPrewarmProxy(http.MethodDelete, dsgaPrewarmPath, body, cl, state, string(encode(checkpoint))) {
		t.Fatal("missing intent, unrecorded cancellation or wrong verb admitted")
	}
	changed := strings.Replace(string(body), `"pg_boot_id":"109"`, `"pg_boot_id":"110"`, 1)
	if changed == string(body) || validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmStatusPath, []byte(changed), cl, state, string(encode(checkpoint))) {
		t.Fatal("foreign boot accepted")
	}
	checkpoint.Phase = "cancel_pending"
	state.Owner.Epoch, cl.IssuerEpoch = 4, 4
	state.ServiceClosure = &journal.ServiceClosure{}
	if !validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmStatusPath, body, cl, state, string(encode(checkpoint))) ||
		!validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmCancelPath, body, cl, state, string(encode(checkpoint))) ||
		validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmProviderPlanPath, body, cl, state, string(encode(checkpoint))) ||
		validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmPath, body, cl, state, string(encode(checkpoint))) {
		t.Fatal("owner takeover did not preserve only observation and stop authority")
	}
}

func TestDSGAScopedPrewarmGatewayRequiresOriginalWireCheckpoint(t *testing.T) {
	pg := dsgapi.Instance{VMUID: "original-vm", ComputeInstanceID: "compute", PGBootID: 109}
	claims := dsgaProxyClaims{Scope: "compute_ctl:dsga", VMUID: pg.VMUID, ComputeInstanceID: pg.ComputeInstanceID, IssuerEpoch: 3}
	state := journal.Model{Incarnation: "1234567890abcdef1234567890abcdef", PGInstance: &pg,
		Owner: journal.Owner{Epoch: 3}, InitialHeld: &journal.HeldInitialBudget{}}
	intent := dsgaPrewarmIntent{ProtocolVersion: 1, Origin: "a4548b83-9c31-43e8-97de-74d1c8bb2312",
		Key: dsgapi.Key{Instance: pg, IssuerEpoch: 3, Revision: 8, OperationID: dsgapi.OperationID{High: 1}}}
	checkpoint := dsgaPrewarmCheckpoint{ProtocolVersion: 1, Incarnation: state.Incarnation, Intent: intent, Phase: "provider_planning"}
	encode := func(value any) []byte {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	valid := func(path string, body []byte) bool {
		return validDSGAPrewarmProxy(http.MethodPost, path, body, claims, state, string(encode(checkpoint)))
	}
	native := encode(intent)
	plan := strings.Repeat("ab", 32)
	body := encode(map[string]any{"intent": intent, "operation_digest": plan,
		"provider_endpoints": []map[string]any{{"host": "pageserver-prewarm.internal", "port": 6401}},
		"worker_credentials": [][]string{{"opaque.test.fixture"}},
	})
	if !valid(dsgaPrewarmProviderPlanPath, native) || valid(dsgaPrewarmScopedStartPath, body) || valid(dsgaPrewarmPath, native) {
		t.Fatal("provider planning gained start authority")
	}
	checkpoint.Phase, checkpoint.ProviderPlanSHA = "provider_dispatch_pending", plan
	digest := sha256.Sum256(body)
	checkpoint.ProviderBodySHA = hex.EncodeToString(digest[:])
	if !valid(dsgaPrewarmScopedStartPath, body) || valid(dsgaPrewarmPath, native) {
		t.Fatal("durable scoped checkpoint did not select just its original route")
	}
	modified := []byte(strings.Replace(string(body), "opaque.test.fixture", "opaque.test.foreign", 1))
	if valid(dsgaPrewarmScopedStartPath, modified) {
		t.Fatal("changed Worker credential was forwarded under the original credential set")
	}
	foreignRoute := []byte(strings.Replace(string(body), "pageserver-prewarm.internal", "foreign.internal", 1))
	if valid(dsgaPrewarmScopedStartPath, foreignRoute) {
		t.Fatal("changed PageStream endpoint was forwarded under the original routing checkpoint")
	}
	invalidRoute := []byte(strings.Replace(string(body), "pageserver-prewarm.internal", "pageserver-prewarm.internal?hostaddr=fixture", 1))
	invalidDigest := sha256.Sum256(invalidRoute)
	checkpoint.ProviderBodySHA = hex.EncodeToString(invalidDigest[:])
	if valid(dsgaPrewarmScopedStartPath, invalidRoute) {
		t.Fatal("invalid PageStream endpoint accepted under a matching raw checkpoint")
	}
	checkpoint.ProviderBodySHA = ""
	if valid(dsgaPrewarmScopedStartPath, body) {
		t.Fatal("partial credential authority was accepted")
	}
}

func TestPrewarmResultNegotiationOnlyForOriginalReads(t *testing.T) {
	const header = "X-Neon-Prewarm-Result"
	for _, path := range []string{dsgaPrewarmStatusPath, dsgaPrewarmCancelPath, dsgaPrewarmPath, dsgaPrewarmProviderPlanPath, dsgaPrewarmScopedStartPath, "/other"} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			for _, values := range [][]string{nil, {"1"}, {"1", "1"}, {"1, 1"}, {"0"}, {"2"}} {
				req, err := http.NewRequest(method, path, nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range values {
					req.Header.Add(header, v)
				}
				req.Header.Set("X-Foreign-Option", "drop")
				dst := make(http.Header)
				forwardPrewarmResultVersion(dst, req)
				want := method == http.MethodPost && (path == dsgaPrewarmStatusPath || path == dsgaPrewarmCancelPath) && len(values) == 1 && values[0] == "1"
				if want != (dst.Get(header) == "1") || dst.Get("X-Foreign-Option") != "" || len(dst.Values(header)) > 1 {
					t.Fatalf("forwarded option on %s %s %v", method, path, values)
				}
			}
		}
	}
}
