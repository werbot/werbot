package gateway

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Hot-path budgets of the session gates (preflight 36, C27).
const (
	budgetGateNone       = 20 * time.Nanosecond
	budgetGatedStreamAdd = 10 * time.Nanosecond
)

// BenchmarkGateNone: the gates of a session when no gate is added.
func BenchmarkGateNone(b *testing.B) {
	p := newPipeline(&fakeControl{}, Config{Runtime: NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))}, slog.New(slog.DiscardHandler))
	b.Cleanup(p.stopNow)
	s := &Session{ID: uuid.New(), Kind: KindStream, Resource: Resource{ID: uuid.New(), Name: "db", Type: "postgres"}}
	b.ReportAllocs()
	for b.Loop() {
		if p.gates(s) != nil {
			b.Fatal("a gate applies")
		}
	}
}

// nullStream reads and writes every byte at once.
type nullStream struct{}

func (nullStream) Read(b []byte) (int, error)  { return len(b), nil }
func (nullStream) Write(b []byte) (int, error) { return len(b), nil }
func (nullStream) Close() error                { return nil }

// benchStream reads and writes 4 KiB through st.
func benchStream(b *testing.B, st io.ReadWriteCloser) {
	buf := make([]byte, 4<<10)
	b.ReportAllocs()
	for b.Loop() {
		n, _ := st.Read(buf)
		_, _ = st.Write(buf[:n])
	}
}

// BenchmarkGatedStreamUnpaused: 4 KiB read and written through the pause
// wrapper of a stream that is not paused.
func BenchmarkGatedStreamUnpaused(b *testing.B) {
	benchStream(b, pausedStream(context.Background(), nullStream{}, &pauser{}))
}

// BenchmarkRawStream: the same loop without the wrapper, the base of
// BenchmarkGatedStreamUnpaused.
func BenchmarkRawStream(b *testing.B) { benchStream(b, nullStream{}) }

// TestHotPathGate holds the budgets of the gates (None 20 ns/op; a stream
// that is not paused raw + 10 ns/op; both 0 allocs/op), each attempt
// measuring raw and wrapped back to back, best of 3; it runs only with
// HOT_BUDGET=1 and alone (make bench-hot).
func TestHotPathGate(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	hotpath.BestOf(t, func() (bool, string) {
		r := testing.Benchmark(BenchmarkGateNone)
		per, allocs := time.Duration(r.NsPerOp()), r.AllocsPerOp()
		return per <= budgetGateNone && allocs == 0, fmt.Sprintf("GateNone %v/op, %d allocs/op", per, allocs)
	})
	hotpath.BestOf(t, func() (bool, string) {
		raw, gated := testing.Benchmark(BenchmarkRawStream), testing.Benchmark(BenchmarkGatedStreamUnpaused)
		add, allocs := time.Duration(gated.NsPerOp()-raw.NsPerOp()), gated.AllocsPerOp()
		return add <= budgetGatedStreamAdd && allocs == 0,
			fmt.Sprintf("GatedStreamUnpaused raw %d ns/op +%v, %d allocs/op", raw.NsPerOp(), add, allocs)
	})
}
