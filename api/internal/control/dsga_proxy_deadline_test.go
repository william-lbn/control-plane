package control

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestDSGAProxyAllowsBoundedAuthenticatedRootReadAfterBodyDeadline(t *testing.T) {
	const path = "/dsg/v1/resource/state"
	native := make(chan error, 1)
	_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path || r.Header.Get("Authorization") == "" {
			native <- errors.New("original authenticated request differs")
			return
		}
		select {
		case <-r.Context().Done():
			native <- context.Cause(r.Context())
		case <-time.After(11 * time.Second):
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"original":true}`))
			native <- err
		}
	})
	client.Timeout = 17 * time.Second
	code, reply := proxyRequest(t, client, http.MethodGet, base+path, token, nil)
	if err := <-native; err != nil || code != http.StatusOK || string(reply) != `{"original":true}` {
		t.Fatalf("inbound body deadline interrupted valid native observer: status=%d native=%v", code, err)
	}
}
