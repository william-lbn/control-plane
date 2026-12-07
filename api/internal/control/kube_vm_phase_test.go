package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNeonVMObservedPhase(t *testing.T) {
	for _, tc := range []struct{ phase, observed string }{
		{"Failed", "failed"}, {"Succeeded", "succeeded"}, {"Pending", "starting"},
		{"Running", "active"}, {"Scaling", "active"}, {"Absent", "suspended"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/apis/vm.neon.tech/v1/namespaces/test/virtualmachines/original" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if tc.phase == "Absent" {
					http.NotFound(w, r)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{
					"metadata": map[string]string{"uid": "original-uid"},
					"status":   map[string]string{"phase": tc.phase},
				})
			}))
			defer srv.Close()
			client := kubeClient{base: srv.URL, namespace: "test", http: srv.Client()}
			got, vm := client.runtimeResource(t.Context(), "neonvm", "original")
			if got["phase"] != tc.phase || got["observed_state"] != tc.observed {
				t.Fatalf("phase %s: got %v, want %s", tc.phase, got, tc.observed)
			}
			if tc.phase != "Absent" && (vm == nil || got["workload_uid"] != "original-uid") {
				t.Fatalf("original workload identity missing: %v", got)
			}
		})
	}
}
