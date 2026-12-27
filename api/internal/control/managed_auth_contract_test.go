package control

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestManagedAuthProtocolContractAndDocumentationHaveNoDatabaseEffect(t *testing.T) {
	raw, e := os.ReadFile("../../../contracts/application-auth-v1.json")
	if e != nil {
		t.Fatal(e)
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		t.Fatal("Invalid application contract")
	}
	t.Setenv("NEON_AUTH_MAIL_ENABLED", "true")
	t.Setenv("NEON_AUTH_MAIL_SECRET", "auth-mail-ci")
	for path, entry := range doc["paths"].(map[string]any) {
		action := strings.TrimPrefix(path, "/")
		if action == "reset-password/{token}" {
			action = "reset-password/abcdefghijklmnopqrstuvwxyz"
		}
		if action == "callback/{provider}" {
			action = "callback/google"
		}
		for method := range entry.(map[string]any) {
			if !managedAuthAllowedAction(action, strings.ToUpper(method)) {
				t.Fatal("Contract describes unallowlisted route", path, method)
			}
		}
	}
	if _, exposed := doc["paths"].(map[string]any)["/email-otp/get-verification-otp"]; exposed {
		t.Fatal("Stored code retrieval documented")
	}
	directory := t.TempDir()
	file := filepath.Join(directory, "application-auth-v1.json")
	if os.WriteFile(file, raw, 0600) != nil {
		t.Fatal("Fixture failed")
	}
	t.Setenv("NEON_V2_OPENAPI", filepath.Join(directory, "openapi-v1.json"))
	s := &server{} // Nil DB/Kubernetes: documentation must never contact either.
	recorder := httptest.NewRecorder()
	s.applicationAuthOpenAPI(recorder, httptest.NewRequest(http.MethodGet, "/api/application-auth-openapi.json?branch_id=br_0123456789abcdef", nil))
	if recorder.Code != 200 {
		t.Fatal("Contract lookup failed")
	}
	var actual map[string]any
	if json.Unmarshal(recorder.Body.Bytes(), &actual) != nil {
		t.Fatal("Invalid response")
	}
	if nested(actual, "components", "securitySchemes", "applicationSession", "name") != "neon_app_br_0123456789abcdef.session_token" {
		t.Fatal("Cookie boundary incorrect")
	}
	recorder = httptest.NewRecorder()
	s.applicationAuthOpenAPI(recorder, httptest.NewRequest(http.MethodGet, "/api/application-auth-openapi.json?branch_id=../private", nil))
	if recorder.Code != 422 {
		t.Fatal("Invalid branch accepted")
	}
	if os.WriteFile(file, []byte(`{"servers":[{}]}`), 0600) != nil {
		t.Fatal("Fixture failed")
	}
	recorder = httptest.NewRecorder()
	s.applicationAuthOpenAPI(recorder, httptest.NewRequest(http.MethodGet, "/api/application-auth-openapi.json?branch_id=br_0123456789abcdef", nil))
	if recorder.Code != 503 {
		t.Fatal("Malformed packaged contract accepted")
	}
}

func TestManagedAuthMaintainedVersion(t *testing.T) {
	read := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("../../..", path))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	document := func(path string) map[string]any {
		t.Helper()
		var doc map[string]any
		if err := json.Unmarshal(read(path), &doc); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return doc
	}

	pkg := document("services/auth/package.json")
	version, _ := nested(pkg, "dependencies", "better-auth").(string)
	if !regexp.MustCompile("^[0-9]+[.][0-9]+[.][0-9]+$").MatchString(version) {
		t.Fatal("Managed Auth requires an exact Better Auth version")
	}
	lock := document("services/auth/package-lock.json")
	if nested(lock, "packages", "", "dependencies", "better-auth") != version ||
		nested(lock, "packages", "node_modules/better-auth", "version") != version {
		t.Fatal("Managed Auth npm lock differs from its manifest")
	}
	if managedAuthDriverVersion != "better-auth-"+version {
		t.Fatal("Managed Auth driver target differs from its manifest")
	}
	protocol := document("contracts/application-auth-v1.json")
	description, _ := nested(protocol, "info", "description").(string)
	if protocol["x-maintained-library"] != "better-auth@"+version ||
		!strings.Contains(description, "Better Auth "+version+" ") {
		t.Fatal("Application Auth protocol differs from its manifest")
	}
	if !strings.Contains(string(read("NOTICE")), "Better Auth "+version+" (MIT)") {
		t.Fatal("Managed Auth notice differs from its manifest")
	}
}
