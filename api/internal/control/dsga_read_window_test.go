package control

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDSGAReadWindowScope(t *testing.T) {
	now := time.UnixMilli(1800000000000)
	for _, row := range []struct{ method, path string }{
		{"POST", "/dsg/v1/resource/state"}, {"POST", "/dsg/v1/resource/apply"},
		{"GET", "/dsg/v1/resource/identity"}, {"GET", "/dsg/v1/resource/migration-idle"},
	} {
		req := httptest.NewRequest(row.method, row.path, nil)
		req.Header.Set(dsgaReadBudgetHeader, "bad")
		if w, status := dsgaInboundReadWindow(req, now); !w.end.IsZero() || status != 0 {
			t.Fatal("changed an unrelated route")
		}
	}
	for _, p := range []string{"process", "state"} {
		req := httptest.NewRequest("GET", "/dsg/v1/resource/"+p, nil)
		if w, status := dsgaInboundReadWindow(req, now); !w.end.IsZero() || status != 0 {
			t.Fatal("legacy clients require unchanged behavior")
		}
		for _, row := range []struct {
			b, d   []string
			status int
		}{
			{[]string{"50"}, nil, 400}, {nil, []string{"1800000000050"}, 400},
			{[]string{"50", "50"}, []string{"1800000000050"}, 400},
			{[]string{"50"}, []string{"1800000000050", "1800000000050"}, 400},
			{[]string{"+50"}, []string{"1800000000050"}, 400},
			{[]string{"05"}, []string{"1800000000050"}, 400},
			{[]string{"120001"}, []string{"1800000000050"}, 400},
			{[]string{"50"}, []string{"9223372036854775808"}, 400},
			{[]string{"50"}, []string{"1800000000000"}, 504},
			{[]string{"1"}, []string{"1800000000100"}, 504},
		} {
			req.Header[dsgaReadBudgetHeader] = row.b
			req.Header[dsgaReadDeadlineHeader] = row.d
			if w, status := dsgaInboundReadWindow(req, now); status != row.status || !w.end.IsZero() {
				t.Fatal("invalid or expired window was accepted")
			}
		}
	}
}

func TestDSGAReadWindowMonotonic(t *testing.T) {
	start := time.UnixMilli(1800000000000)
	req := httptest.NewRequest("GET", "/dsg/v1/resource/state", nil)
	req.Header.Set(dsgaReadBudgetHeader, "6000")
	req.Header.Set(dsgaReadDeadlineHeader, "1800000005400")
	w, status := dsgaInboundReadWindow(req, start)
	if status != 0 || w.end.Sub(start) != 5400*time.Millisecond {
		t.Fatal("transit time lost")
	}
	ctx := context.Background()
	for _, row := range []struct{ elapsed, cap, want int64 }{{0, 15000, 5350}, {400, 15000, 4950}, {100, 250, 225}, {5398, 15000, 1}, {5399, 15000, 0}, {5401, 15000, 0}} {
		n, ok := w.child(ctx, start.Add(time.Duration(row.elapsed)*time.Millisecond), time.Duration(row.cap)*time.Millisecond)
		if n != row.want || ok != (row.want != 0) {
			t.Fatalf("child got %d, %v", n, ok)
		}
	}
	req.Header.Set(dsgaReadDeadlineHeader, "9223372036854775807")
	w, status = dsgaInboundReadWindow(req, start)
	if status != 0 || w.end.Sub(start) != 6*time.Second {
		t.Fatal("relative bound lost")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok := w.child(canceled, start, time.Second); ok {
		t.Fatal("continued after caller cancellation")
	}
}

func TestDSGAReadWindowEarlierParent(t *testing.T) {
	start := time.Now()
	req := httptest.NewRequest("GET", "/dsg/v1/resource/state", nil)
	ctx, cancel := context.WithDeadline(req.Context(), start.Add(4*time.Second))
	defer cancel()
	w := dsgaReadWindow{end: start.Add(10 * time.Second), wallEnd: start.UnixMilli() + 10000}
	bound, stop, ok := w.bind(req.WithContext(ctx), start, 15*time.Second)
	if !ok {
		t.Fatal("unexpected expiration")
	}
	defer stop()
	deadline, set := bound.Context().Deadline()
	if !set || deadline.Sub(start) != 3950*time.Millisecond || bound.Header.Get(dsgaReadBudgetHeader) != "3950" ||
		bound.Header.Get(dsgaReadDeadlineHeader) != strconv.FormatInt(start.UnixMilli()+3950, 10) {
		t.Fatal("earlier caller budget not enforced")
	}
	cancel()
	if bound.Context().Err() != context.Canceled {
		t.Fatal("caller not propagated")
	}
}

func TestDSGAReadWindowProxy(t *testing.T) {
	seen := make(chan string, 6)
	_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path
		budget, ok := dsgaReadMillis(r.Header.Values(dsgaReadBudgetHeader))
		wall, valid := dsgaReadMillis(r.Header.Values(dsgaReadDeadlineHeader))
		if !ok || !valid || budget <= 0 || budget > 14950 || wall <= time.Now().UnixMilli() || r.Header.Get("X-Extra") != "" {
			t.Error("wrong downstream read scope")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	})
	for _, resource := range []string{"state", "process"} {
		path := "/dsg/v1/resource/" + resource
		for _, status := range []int{400, 504, 200} {
			req, err := http.NewRequest("GET", base+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Extra", "unused")
			req.Header.Set(dsgaReadBudgetHeader, "30000")
			req.Header.Set(dsgaReadDeadlineHeader, strconv.FormatInt(time.Now().UnixMilli()+30000, 10))
			if status == 400 {
				req.Header.Add(dsgaReadBudgetHeader, "30000")
			}
			if status == 504 {
				req.Header.Set(dsgaReadDeadlineHeader, "1")
			}
			response, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != status {
				t.Fatalf("proxy status %d", response.StatusCode)
			}
		}
		if len(seen) != 1 || <-seen != path {
			t.Fatal("unexpected downstream request")
		}
	}
}

// 已收到且可判定为无效的内容不能被归入临时传输失败。旧客户端保持原处理。
func TestDSGAReadWindowInvalidResponse(t *testing.T) {
	for _, reason := range []string{"encoding", "malformed", "duplicate", "conflict", "unavailable"} {
		t.Run(reason, func(t *testing.T) {
			_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := "{}"
				switch reason {
				case "encoding":
					w.Header().Set("Content-Encoding", "unknown")
				case "malformed":
					body = "!not-json"
				case "duplicate":
					w.Header().Add("Content-Type", "application/json")
				case "conflict":
					w.WriteHeader(409)
				case "unavailable":
					w.WriteHeader(503)
				}
				_, _ = io.WriteString(w, body)
			})
			for _, paired := range []bool{false, true} {
				req, err := http.NewRequest("GET", base+"/dsg/v1/resource/process", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				want := 502
				if reason == "duplicate" {
					want = 200
				}
				if paired {
					want = 409
					req.Header.Set(dsgaReadBudgetHeader, "10000")
					req.Header.Set(dsgaReadDeadlineHeader, strconv.FormatInt(time.Now().UnixMilli()+10000, 10))
				}
				if reason == "conflict" {
					want = 409
				}
				if reason == "unavailable" {
					want = 503
				}
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_, err = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if err != nil || res.StatusCode != want {
					t.Fatalf("paired=%v got %d want %d", paired, res.StatusCode, want)
				}
			}
		})
	}
}

func readWindowReply(t *testing.T, client *http.Client, base, token, route string, paired bool) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/dsg/v1/resource/"+route, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if paired {
		req.Header.Set(dsgaReadBudgetHeader, "5000")
		req.Header.Set(dsgaReadDeadlineHeader, strconv.FormatInt(time.Now().UnixMilli()+5000, 10))
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 33000))
	if err != nil || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("read window response or cache control")
	}
	return res.StatusCode, string(body)
}

// The upstream never finishes its body until the caller has a reply. No scheduler
// timing or fixed sleep is needed to reproduce the original circular wait.
func TestDSGAReadWindowDenialBeforeBody(t *testing.T) {
	for _, route := range []string{"state", "process"} {
		for _, code := range []int{400, 401, 403, 404, 409, 429, 500} {
			t.Run(route+"/"+strconv.Itoa(code), func(t *testing.T) {
				stop := make(chan struct{})
				defer close(stop)
				seen := make(chan struct{}, 1)
				_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
					select {
					case seen <- struct{}{}:
					default:
						t.Error("duplicate upstream read")
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Length", "120")
					w.WriteHeader(code)
					_, _ = io.WriteString(w, "private-fragment")
					w.(http.Flusher).Flush()
					select {
					case <-stop:
					case <-r.Context().Done():
					}
				})
				status, body := readWindowReply(t, client, base, token, route, true)
				if status != code || len(seen) != 1 || body != `{"error":"resource_unconfirmed","vm_shrink_permit":false}` {
					t.Fatalf("denial was lost, retried or not redacted: status=%d", status)
				}
			})
		}
	}
}

func TestDSGAReadWindowInterruptedResponses(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		status, length, want int
		paired               bool
	}{
		{"truncated-denial", 409, 256, 409, true},
		{"legacy-denial", 409, 256, 502, false},
		{"truncated-allowed", 200, 32768, 502, true},
		{"oversize", 200, 32769, 409, true},
		{"oversize-transient", 503, 32769, 409, true},
		{"unexpected-success", 202, 256, 409, true},
		{"legacy-size", 200, 32769, 502, false},
		{"upstream-502", 502, 2, 502, true},
		{"upstream-503", 503, 2, 503, true},
		{"upstream-504", 504, 2, 504, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa(tc.length))
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "{}")
			})
			got, _ := readWindowReply(t, client, base, token, "state", tc.paired)
			if got != tc.want {
				t.Fatalf("got %d want %d", got, tc.want)
			}
		})
	}
}

func TestDSGAReadWindowStreamBoundary(t *testing.T) {
	for _, size := range []int{32768, 32769} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			_, client, base, token := proxyFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, "\""+strings.Repeat("a", size-2)+"\"")
			})
			got, body := readWindowReply(t, client, base, token, "process", true)
			if size == 32768 && (got != 200 || len(body) != size) || size > 32768 && got != 409 {
				t.Fatalf("size=%d status=%d bytes=%d", size, got, len(body))
			}
		})
	}
}
