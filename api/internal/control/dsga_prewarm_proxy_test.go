package control

import (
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
	if !validDSGAPrewarmProxy(http.MethodGet, dsgaPrewarmPath, nil, cl, state, "") ||
		!validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmPath, body, cl, state, string(encode(checkpoint))) ||
		!validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmProviderPlanPath, body, cl, state, string(encode(checkpoint))) {
		t.Fatal("original process discovery or durable dispatch was rejected")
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
