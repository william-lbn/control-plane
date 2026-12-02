package control

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"
)

func TestDSGAProxySlowRootPreservesAuthenticatedKeepalive(t *testing.T) {
	var nativeCalls atomic.Int32
	firstResult := make(chan error, 1)
	_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if nativeCalls.Add(1) == 1 {
			select {
			case <-r.Context().Done():
				firstResult <- context.Cause(r.Context())
				return
			case <-time.After(11 * time.Second):
				firstResult <- nil
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"original":true}`)
	})
	client.Timeout = 17 * time.Second
	read := func(c *http.Client) (int, bool) {
		t.Helper()
		reused := false
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		request, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
			http.MethodGet, base+"/dsg/v1/resource/state", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		start := time.Now()
		resp, err := c.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		t.Logf("authenticated state status=%d reused=%t native_calls=%d elapsed=%s", resp.StatusCode, reused, nativeCalls.Load(), time.Since(start))
		return resp.StatusCode, reused
	}
	first, _ := read(client)
	result := <-firstResult
	second, same := read(client)
	third, again := read(client)
	newPool := client.Transport.(*http.Transport).Clone()
	t.Cleanup(newPool.CloseIdleConnections)
	fourth, freshReused := read(&http.Client{Transport: newPool, Timeout: client.Timeout})
	if result != nil || first != 200 || second != 200 || third != 200 || fourth != 200 ||
		!same || !again || freshReused || nativeCalls.Load() != 4 {
		t.Fatalf("authenticated TLS connection changed independent observations: original=%v, statuses=%v, reuse=%v, native_calls=%d",
			result, []int{first, second, third, fourth}, []bool{same, again, freshReused}, nativeCalls.Load())
	}
}
