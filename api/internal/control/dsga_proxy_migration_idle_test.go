package control

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestDSGAProxyMigrationIdleForwardsOnlyAnAuthenticatedEmptyRead(t *testing.T) {
	const path = "/dsg/v1/resource/migration-idle"
	const body = `{"guest_services_idle":false}`
	for _, status := range []int{http.StatusOK, http.StatusConflict, http.StatusNotImplemented} {
		var calls atomic.Int32
		_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			raw, err := io.ReadAll(r.Body)
			if r.Method != http.MethodGet || r.URL.Path != path || err != nil || len(raw) != 0 || r.Header.Get("Authorization") == "" {
				t.Error("original native migration observation differs")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
		for _, invalid := range []struct{ method, path, token, data string }{
			{http.MethodPost, path, token, "{}"}, {http.MethodGet, path, token, "{}"},
			{http.MethodGet, path + "?override=1", token, ""}, {http.MethodGet, path, "invalid", ""},
		} {
			code, _ := proxyRequest(t, client, invalid.method, base+invalid.path, invalid.token, []byte(invalid.data))
			if code < 400 || calls.Load() != 0 {
				t.Fatal("invalid migration observation reached the native domain")
			}
		}
		code, got := proxyRequest(t, client, http.MethodGet, base+path, token, nil)
		if code != status || string(got) != body || calls.Load() != 1 {
			t.Fatalf("native result changed, status %d, calls %d", code, calls.Load())
		}
	}
}
