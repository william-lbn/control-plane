package control

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestManagedCPUStepProjection(t *testing.T) {
	s := &server{kube: &kubeClient{namespace: "neon"}, idempotencyKey: make([]byte, 32)}
	for _, key := range []string{"NEON_DSGA_RUNTIME_CATALOG", "NEON_DSGA_CREATION_POLICY", "NEON_DSGA_CREATE_ENABLED"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	legacy, _ := s.runtimeChoices()
	raw, err := json.Marshal(legacy)
	if err != nil || len(legacy) != 1 || bytes.Contains(raw, []byte(`"cpu_step_milli"`)) {
		t.Fatal("legacy paired profiles cannot advertise an independent CPU grid")
	}

	setDSGACatalog(t, dsgaFlavorCatalogFixture(t))
	t.Setenv("NEON_V2_CREATE_ENABLED", "true")
	t.Setenv("NEON_DSGA_CREATE_ENABLED", "true")
	defaults, flavors := s.runtimeChoices()
	if len(defaults) != 2 || len(flavors) != 4 {
		t.Fatal("missing release projections")
	}
	for _, option := range append(defaults, flavors...) {
		raw, err := json.Marshal(option)
		if err != nil || !bytes.Contains(raw, []byte(`"cpu_step_milli":250`)) || option.CPUStepMilli != 250 ||
			option.Bounds.MinCPU%option.CPUStepMilli != 0 || option.Bounds.MaxCPU%option.CPUStepMilli != 0 ||
			option.MinSelectableMaxCPU%option.CPUStepMilli != 0 {
			t.Fatal("managed grid and projected limits disagree")
		}
	}
	t.Setenv("NEON_DSGA_CREATE_ENABLED", "false")
	_, flavors = s.runtimeChoices()
	if len(flavors) != 4 || flavors[0].CPUStepMilli != dsgaCPUStepMilli || flavors[0].CreateEnabled {
		t.Fatal("advertising a step must not enable creation")
	}
}

func TestManagedCPUStepAdmission(t *testing.T) {
	row := sizingRelease(t)
	bounds := createBounds{750, 1750, 1024, 4096}
	if got, _, err := row.requestedCompute(&bounds); err != nil || got != bounds {
		t.Fatal("valid non-default selection changed")
	}
	for _, invalid := range []createBounds{{751, 1750, 1024, 4096}, {750, 1751, 1024, 4096}, {250, 1750, 1024, 4096}} {
		_, _, err := row.requestedCompute(&invalid)
		var hint *dsgaSizingHint
		if !errors.As(err, &hint) || hint.Reason != "cpu_bounds" {
			t.Fatalf("accepted or misclassified %+v", invalid)
		}
	}
	row.ComputeSizing = nil
	row.Creation.VM.RunnerPodResources.CPULimitMilli = 4000
	if row.minSelectableMaxCPU() != 1000 {
		t.Fatal("aligned CPU ceiling moved")
	}
	row.Creation.VM.RunnerPodResources.CPULimitMilli++
	if row.minSelectableMaxCPU() != 1250 {
		t.Fatal("fractional Runner floor rounded down")
	}
}

// No listener, database or worker. Compare the original strict error payload
// byte-for-byte before and after an opted-in response to the same correction.
func TestManagedCPUStepNegotiation(t *testing.T) {
	row := sizingRelease(t)
	_, err := row.reserveComputeSelection(createBounds{500, 501, 1024, 1024})
	var hint *dsgaSizingHint
	if !errors.As(err, &hint) {
		t.Fatal("no correction")
	}
	original, err := json.Marshal(hint.response(""))
	if err != nil || bytes.Contains(original, []byte("cpu_step_milli")) {
		t.Fatal("legacy shape changed")
	}
	const token = "cpu-step-milli"
	for _, tc := range []struct {
		method  string
		headers []string
		expose  bool
	}{
		{http.MethodPost, nil, false},
		{http.MethodPost, []string{token}, true},
		{http.MethodPost, []string{token, token}, false},
		{http.MethodPost, []string{"unknown"}, false},
		{http.MethodPatch, []string{token}, false},
		{http.MethodPost, nil, false},
	} {
		req := httptest.NewRequest(tc.method, "/", nil)
		for _, value := range tc.headers {
			req.Header.Add("X-Neon-Compute-Sizing", value)
		}
		response := httptest.NewRecorder()
		(&server{}).dsgaCreationFailure(response, req, hint)
		if response.Code != http.StatusUnprocessableEntity || hint.CPUStepMilli != 0 {
			t.Fatal("changed rejection or mutated original correction")
		}
		wire := bytes.TrimSpace(response.Body.Bytes())
		if !tc.expose {
			if !bytes.Equal(wire, original) {
				t.Fatal("legacy correction changed")
			}
			continue
		}
		var decoded dsgaSizingResponse
		if json.Unmarshal(wire, &decoded) != nil || decoded.Sizing == nil ||
			decoded.Sizing.CPUStepMilli != dsgaCPUStepMilli || decoded.Sizing.Reason != "cpu_bounds" ||
			decoded.Code != "invalid_dsga_bounds" || decoded.Retryable {
			t.Fatal("missing or incorrect negotiated correction")
		}
	}
}
