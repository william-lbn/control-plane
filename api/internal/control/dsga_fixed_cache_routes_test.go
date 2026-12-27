package control

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDSGAFixedCacheRouteChannels(t *testing.T) {
	for _, row := range []struct {
		method, path string
		execution    bool
	}{
		{http.MethodGet, "/dsg/v1/cache/lfc", false},
		{http.MethodGet, "/dsg/v1/budget/provider", false},
		{http.MethodPost, "/dsg/v1/cache/lfc/status", false},
		{http.MethodPost, "/dsg/v1/cache/lfc/allocate", true},
		{http.MethodPost, "/dsg/v1/cache/lfc/acknowledge", true},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodHead, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
			execution, known := dsgaFixedCacheRoute(method, row.path)
			if known != (method == row.method) || execution != (known && row.execution) {
				t.Fatalf("%s %s: execution=%t known=%t", method, row.path, execution, known)
			}
		}
	}
}

// Exercise ServeHTTP in memory. An invalid bearer must stop at the original
// authentication gate. Unknown routes must stop before that gate. No client,
// socket, API server, credential or native endpoint is needed.
func TestDSGAFixedCacheRouteEnvelope(t *testing.T) {
	proxy := &dsgaProxy{broker: &dsgaCredentialBroker{kube: &kubeClient{namespace: "neon"}}}
	check := func(method, path string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "https://gateway.invalid"+path, nil)
		req.Header.Set("Authorization", "invalid")
		reply := httptest.NewRecorder()
		proxy.ServeHTTP(reply, req)
		if reply.Code != want || reply.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got HTTP %d, want %d with no-store", method, path, reply.Code, want)
		}
	}
	for _, path := range []string{"/dsg/v1/cache/lfc", "/dsg/v1/budget/provider"} {
		check(http.MethodGet, path, http.StatusUnauthorized)
		check(http.MethodPost, path, http.StatusBadRequest)
	}
	for _, path := range []string{"/dsg/v1/cache/lfc/allocate", "/dsg/v1/cache/lfc/status", "/dsg/v1/cache/lfc/acknowledge"} {
		check(http.MethodPost, path, http.StatusUnauthorized)
		check(http.MethodGet, path, http.StatusBadRequest)
	}
	for _, path := range []string{
		"/dsg/v1/cache/lfc/", "/dsg/v1/cache/lfc/unknown", "/dsg/v1/cache/lfc/allocate/again",
		"/dsg/v1/cache/lfc/allocate?target=other", "/dsg/v1/cache/lfc/status?",
		"/dsg/v1/cache/lfc/%61llocate", "/dsg/v1/cache/%6cfc", "/dsg/v1/budget/provider?",
		"/dsg/v1/resource/repair-held", "/dsg/v1/resource/cancel-original",
	} {
		check(http.MethodGet, path, http.StatusBadRequest)
		check(http.MethodPost, path, http.StatusBadRequest)
	}
}
