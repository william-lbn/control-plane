package control

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/neondatabase/autoscaling/pkg/dsga/budget"
	"github.com/neondatabase/autoscaling/pkg/dsga/qualificationissuer"
)

func TestDSGAQualifierResultTranscript(t *testing.T) {
	const drift = "qualification collection attempt failed stage=capture_drift reason=unconfirmed"
	const unavailable = "qualification collection attempt failed stage=capture_first reason=root_resource_service_unavailable"
	digest := strings.Repeat("a", 64)
	src := budget.QualificationSource{Claim: budget.ObjectRef{Name: "original", UID: "original-id"}, SHA256: digest}
	want := qualificationissuer.Result{Source: src, ReportSHA256: digest, LinuxArtifactSHA256: digest, ContinuousArtifactSHA256: digest}
	encode := func(v qualificationissuer.Result) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	body := encode(want)
	for _, raw := range []string{body, body + "\n", drift + "\n" + unavailable + "\n" + body + "\n", unavailable + "\r\n" + body + "\r\n"} {
		got, err := decodeDSGAQualificationResult([]byte(raw))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("successful qualification transcript rejected: %v", err)
		}
	}
	parent := src
	parent.Claim.Name = "base"
	want.BaseSource = &parent
	got, err := decodeDSGAQualificationResult([]byte(drift + "\n" + encode(want) + "\n"))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("cache base source changed")
	}
	for k, raw := range map[string]string{
		"empty": "", "attempt only": drift + "\n", "noise": "other\n" + body, "unknown stage": strings.Replace(drift, "capture_drift", "future", 1) + "\n" + body,
		"unknown reason":       strings.Replace(drift, "unconfirmed", "future", 1) + "\n" + body,
		"terminal before body": ownerTerminal + "\n" + body, "same attempt twice": drift + "\n" + drift + "\n" + body,
		"two bodies": body + "\n" + body, "trailing record": body + "\n" + drift, "trailing blank": body + "\n\n",
		"unknown field": strings.Replace(body, "{", "{\"unknown\":true,", 1),
		"missing hash":  strings.Replace(body, digest, "", 1), "bad digest": strings.Replace(body, "report_sha256\":\""+digest, "report_sha256\":\""+strings.Repeat("z", 64), 1),
		"truncated": body[:len(body)-1], "at log limit": strings.Repeat(" ", (64<<10)-len(body)) + body,
		"failed publication": "{\"issued\":false,\"unconfirmed\":true}",
		"malformed prefix":   drift + " extra\n" + body, "bad parent": strings.Replace(encode(want), "original-id", "", 1),
	} {
		if v, err := decodeDSGAQualificationResult([]byte(raw)); err == nil || !reflect.DeepEqual(v, qualificationissuer.Result{}) {
			t.Errorf("accepted %s", k)
		}
	}
}
