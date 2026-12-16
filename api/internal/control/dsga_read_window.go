package control

import (
	"context"
	"net/http"
	"strconv"
	"time"
)

const (
	dsgaReadBudgetHeader   = "X-Neon-Dsga-Read-Budget-Ms"
	dsgaReadDeadlineHeader = "X-Neon-Dsga-Read-Deadline-Ms"
)

// 两项只读提示只能压缩时间。绝对值扣除传输和排队，单调时钟限制时钟回拨。
// 请求身份、服务来源和 Owner 始终沿用原核验。无提示时保留旧客户端的行为。
type dsgaReadWindow struct {
	end     time.Time
	wallEnd int64
}

func dsgaReadMillis(values []string) (int64, bool) {
	if len(values) != 1 || len(values[0]) == 0 || len(values[0]) > 19 {
		return 0, false
	}
	s := values[0]
	value, err := strconv.ParseInt(s, 10, 64)
	return value, err == nil && value > 0 && strconv.FormatInt(value, 10) == s
}

func dsgaInboundReadWindow(r *http.Request, start time.Time) (dsgaReadWindow, int) {
	if r.Method != http.MethodGet ||
		(r.URL.Path != "/dsg/v1/resource/state" && r.URL.Path != "/dsg/v1/resource/process") {
		return dsgaReadWindow{}, 0
	}
	budget, absolute := r.Header.Values(dsgaReadBudgetHeader), r.Header.Values(dsgaReadDeadlineHeader)
	if len(budget) == 0 && len(absolute) == 0 {
		return dsgaReadWindow{}, 0
	}
	n, ok := dsgaReadMillis(budget)
	limit, valid := dsgaReadMillis(absolute)
	if !ok || !valid || n > 120000 {
		return dsgaReadWindow{}, http.StatusBadRequest
	}
	if start.UnixMilli() < 0 || limit <= start.UnixMilli() {
		return dsgaReadWindow{}, http.StatusGatewayTimeout
	}
	remaining := min(n, limit-start.UnixMilli())
	if remaining <= 1 {
		return dsgaReadWindow{}, http.StatusGatewayTimeout
	}
	return dsgaReadWindow{end: start.Add(time.Duration(remaining) * time.Millisecond), wallEnd: limit}, 0
}

// 取原调用、实际连接池上限和当前剩余时间中的最小值。每跳扣除返回余量。
// 重新生成固定两项。绝不把其他上游头复制到 Guest。
func (window dsgaReadWindow) child(ctx context.Context, now time.Time, timeout time.Duration) (int64, bool) {
	if ctx.Err() != nil || now.UnixMilli() < 0 || window.wallEnd <= now.UnixMilli() {
		return 0, false
	}
	end := window.end
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	n := min(end.Sub(now).Milliseconds(), window.wallEnd-now.UnixMilli())
	if timeout > 0 {
		n = min(n, timeout.Milliseconds())
	}
	if n <= 1 {
		return 0, false
	}
	return n - min(int64(50), max(int64(1), n/10)), true
}

func (window dsgaReadWindow) bind(r *http.Request, now time.Time, timeout time.Duration) (*http.Request, context.CancelFunc, bool) {
	n, ok := window.child(r.Context(), now, timeout)
	if !ok {
		return nil, nil, false
	}
	ctx, cancel := context.WithDeadline(r.Context(), now.Add(time.Duration(n)*time.Millisecond))
	if ctx.Err() != nil {
		cancel()
		return nil, nil, false
	}
	r = r.WithContext(ctx)
	r.Header.Set(dsgaReadBudgetHeader, strconv.FormatInt(n, 10))
	r.Header.Set(dsgaReadDeadlineHeader, strconv.FormatInt(now.UnixMilli()+n, 10))
	return r, cancel, true
}
