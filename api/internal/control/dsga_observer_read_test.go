package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDSGAObserverReadClass(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&url.Error{Op: "Get", Err: context.DeadlineExceeded}, "deadline_exceeded"},
		{fmt.Errorf("body: %w", context.Canceled), "canceled"},
		{fmt.Errorf("dial: %w", os.ErrDeadlineExceeded), "transport_timeout"},
		{errors.New("timeout text only"), "non_timeout"},
		{nil, "non_timeout"},
	} {
		if got := dsgaObserverReadClass(tc.err); got != tc.want {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
}

func TestDSGAObserverReadLog(t *testing.T) {
	const prefix = "/dsg/v1/resource/"
	var b bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&b, nil))
	err := &url.Error{Op: "Get", URL: "http://host.invalid:3080/secret", Err: errors.New("Bearer token-secret body-secret")}
	for _, tc := range []struct {
		resource, phase string
		status          int
		cause           error
	}{
		{"state", "round_trip", 0, err},
		{"process", "headers", 200, err},
		{"process", "body", 200, err},
		{"state", "upstream_status", 502, nil},
	} {
		b.Reset()
		writeDSGAObserverRead(logger, http.MethodGet, prefix+tc.resource, tc.phase, tc.status, 17*time.Millisecond, tc.cause)
		var got map[string]any
		if json.Unmarshal(b.Bytes(), &got) != nil || len(got) != 8 || got["resource"] != tc.resource ||
			got["phase"] != tc.phase || got["class"] != "non_timeout" ||
			got["upstream_status"] != float64(tc.status) || got["elapsed_ms"] != float64(17) {
			t.Fatal("unexpected observer record")
		}
		for _, raw := range []string{"secret", "host.invalid", ":3080/", "Bearer", prefix} {
			if strings.Contains(b.String(), raw) {
				t.Fatal("raw request data in observer record")
			}
		}
	}
	b.Reset()
	writeDSGAObserverRead(logger, http.MethodPost, prefix+"state", "body", 200, 0, err)
	writeDSGAObserverRead(logger, http.MethodGet, prefix+"identity", "body", 200, 0, err)
	writeDSGAObserverRead(logger, http.MethodGet, prefix+"state", "secret", 200, 0, err)
	if b.Len() != 0 {
		t.Fatal("logged a request outside observer scope")
	}
}

func TestDSGAObserverProxyPreservesResponse(t *testing.T) {
	const payload = `{"original":true}`
	_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		if r.URL.Path == "/dsg/v1/resource/process" {
			_, _ = w.Write([]byte("invalid-json"))
			return
		}
		_, _ = w.Write([]byte(payload))
	})
	for _, resource := range []string{"state", "process"} {
		code, body := proxyRequest(t, client, http.MethodGet, base+"/dsg/v1/resource/"+resource, token, nil)
		if code != http.StatusBadGateway || resource == "state" && string(body) != payload ||
			resource == "process" && bytes.Contains(body, []byte("invalid-json")) {
			t.Fatalf("unexpected %s proxy response", resource)
		}
	}
}

func TestDSGAObserverProxyDeadline(t *testing.T) {
	f, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dsg/v1/resource/process" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("observer request remained open")
		}
	})
	f.proxy.observer.Timeout = 250 * time.Millisecond
	for _, resource := range []string{"state", "process"} {
		code, _ := proxyRequest(t, client, http.MethodGet, base+"/dsg/v1/resource/"+resource, token, nil)
		if code != http.StatusBadGateway {
			t.Fatalf("unexpected %s timeout response %d", resource, code)
		}
	}
}
