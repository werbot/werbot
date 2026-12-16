package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// reportTunnel answers ModuleCall with code (0: success), counts the
// attempts and keeps the delivered payloads in order.
type reportTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	mu    sync.Mutex
	code  connect.Code
	tries int
	got   []string
}

func (f *reportTunnel) ModuleCall(_ context.Context, r *connect.Request[gatewayv1.ModuleCallRequest]) (*connect.Response[gatewayv1.ModuleCallResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tries++
	if f.code != 0 {
		return nil, connect.NewError(f.code, errors.New("report"))
	}
	f.got = append(f.got, r.Msg.GetMethod()+" "+string(r.Msg.GetPayload()))
	return connect.NewResponse(&gatewayv1.ModuleCallResponse{}), nil
}

func (f *reportTunnel) set(code connect.Code) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.code = code
}

func (f *reportTunnel) attempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tries
}

func (f *reportTunnel) delivered() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

// reportRuntime is a Runtime whose reports go to a spool in dir delivered
// through f, with SpoolMax limit, logging to out; the spool runs until stop
// or the test end.
func reportRuntime(t *testing.T, dir string, f *reportTunnel, limit int64, reg *metrics.Registry, out io.Writer) (rt *Runtime, sp *recorder.Spool,
	stop func()) {
	t.Helper()
	tc := newWriteTunnel(t, f)
	var err error
	sp, err = recorder.OpenSpool(dir, tc, recorder.SpoolOptions{RetryMin: 10 * time.Millisecond, RetryMax: 50 * time.Millisecond, Metrics: reg},
		slog.New(slog.NewTextHandler(out, nil)))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = sp.Run(ctx) }()
	stop = sync.OnceFunc(func() { cancel(); <-done; _ = sp.Shutdown() })
	t.Cleanup(stop)
	rt = NewRuntime(reg, slog.New(slog.DiscardHandler))
	rt.bindReports(sp, limit)
	return rt, sp, stop
}

func reportFileCount(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	require.NoError(t, err)
	return len(entries)
}

// TestReportDurable: a report written while the server is unavailable
// stays in spool/reports; a new Runtime on the same directory delivers it
// once the server answers, in Report order, and removes the file; a report
// the server refuses moves to spool/rejected/reports and is counted; the
// log never carries its payload.
func TestReportDurable(t *testing.T) {
	dir := t.TempDir()
	down := &reportTunnel{code: connect.CodeUnavailable}
	rt, _, stop := reportRuntime(t, dir, down, DefaultSpoolMax, metrics.NewRegistry(), io.Discard)
	require.NoError(t, rt.Report(t.Context(), "dyncreds.drop", []byte("a")))
	require.NoError(t, rt.Report(t.Context(), "dyncreds.drop", []byte("b")))
	require.Eventually(t, func() bool { return down.attempts() >= 2 }, 5*time.Second, time.Millisecond, "two failed passes")
	require.Equal(t, 2, reportFileCount(t, filepath.Join(dir, "reports")), "kept while the server is down")
	require.Empty(t, down.delivered())
	stop() // the instance stops

	up := &reportTunnel{}
	reg := metrics.NewRegistry()
	var logs syncBuffer
	rt2, _, _ := reportRuntime(t, dir, up, DefaultSpoolMax, reg, &logs)
	require.NoError(t, rt2.Report(t.Context(), "dyncreds.drop", []byte("c")))
	require.Eventually(t, func() bool {
		return slices.Equal(up.delivered(), []string{"dyncreds.drop a", "dyncreds.drop b", "dyncreds.drop c"})
	},
		5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return reportFileCount(t, filepath.Join(dir, "reports")) == 0 }, 5*time.Second, 5*time.Millisecond)

	up.set(connect.CodeInvalidArgument)
	const marker = "pw-marker-report"
	require.NoError(t, rt2.Report(t.Context(), "dyncreds.drop", []byte(marker)))
	require.Eventually(t, func() bool { return reportFileCount(t, filepath.Join(dir, "rejected", "reports")) == 1 }, 5*time.Second, 5*time.Millisecond)
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, rec.Body.String(), `werbot_gateway_reports_rejected_total{method="dyncreds.drop"} 1`)
	require.Contains(t, logs.String(), "method=dyncreds.drop", "positive control: the refusal is logged")
	require.NotContains(t, logs.String(), marker)
}

// TestReportRefusedUnstored: without a spool Report is ErrNotReady; at
// SpoolMax it is ErrSpoolMax, over 1 MiB InvalidArgument; neither writes
// anything.
func TestReportRefusedUnstored(t *testing.T) {
	require.ErrorIs(t, (*Runtime)(nil).Report(t.Context(), "dyncreds.drop", nil), ErrNotReady)
	require.ErrorIs(t, NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Report(t.Context(), "dyncreds.drop", nil), ErrNotReady)

	dir := t.TempDir()
	rt, sp, _ := reportRuntime(t, dir, &reportTunnel{code: connect.CodeUnavailable}, 60, metrics.NewRegistry(), io.Discard)
	require.NoError(t, rt.Report(t.Context(), "dyncreds.drop", []byte("a")), "positive control: below SpoolMax")
	require.Positive(t, sp.Total())
	for sp.Total() < 60 {
		require.NoError(t, rt.Report(t.Context(), "dyncreds.drop", []byte("a")))
	}
	n := reportFileCount(t, filepath.Join(dir, "reports"))
	require.ErrorIs(t, rt.Report(t.Context(), "dyncreds.drop", []byte("a")), ErrSpoolMax)
	require.Equal(t, n, reportFileCount(t, filepath.Join(dir, "reports")))

	dir = t.TempDir()
	rt, _, _ = reportRuntime(t, dir, &reportTunnel{code: connect.CodeUnavailable}, DefaultSpoolMax, metrics.NewRegistry(), io.Discard)
	err := rt.Report(t.Context(), "dyncreds.drop", make([]byte, 1<<20+1))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.Zero(t, reportFileCount(t, filepath.Join(dir, "reports")))
	require.NoError(t, rt.Report(t.Context(), "dyncreds.drop", make([]byte, 1<<20)), "positive control: 1 MiB fits")
}

// A nil Runtime ignores snapshot callbacks, as its doc says (Ruling T2-b).
func TestNilRuntimeOnSnapshot(t *testing.T) {
	require.NotPanics(t, func() { (*Runtime)(nil).OnSnapshot("m", func(context.Context) error { return nil }) })
}
