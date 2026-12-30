package gateway

import (
	"bytes"
	"context"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// chanStream is a server stream over channels: in carries the client's data
// to the gateway, out what the gateway writes back.
type chanStream struct {
	in, out chan []byte
	done    chan struct{}
	once    sync.Once
}

func newChanStream() *chanStream {
	return &chanStream{in: make(chan []byte), out: make(chan []byte, 16), done: make(chan struct{})}
}

func (s *chanStream) Read() ([]byte, int, int, *gatewayv1.ModeratorCommand, error) {
	select {
	case d := <-s.in:
		return d, 0, 0, nil, nil
	case <-s.done:
		return nil, 0, 0, nil, streamCloseError{reason: "closed"}
	}
}

func (s *chanStream) Write(p []byte) error {
	select {
	case s.out <- bytes.Clone(p): // the tunnel marshals p before Write returns
		return nil
	case <-s.done:
		return errStreamClosed
	}
}

func (*chanStream) Resize(int, int) error                     { return nil }
func (*chanStream) Command(*gatewayv1.ModeratorCommand) error { return nil }
func (*chanStream) Taken(int) error                           { return nil }

func (s *chanStream) Close(string) error {
	s.once.Do(func() { close(s.done) })
	return nil
}

// benchWebControl hands out one stream ticket and its stream.
type benchWebControl struct {
	user User
	wt   WebTicket
	st   *chanStream
}

func (c benchWebControl) AuthenticateWebTicket(context.Context, uuid.UUID) (User, WebTicket, error) {
	return c.user, c.wt, nil
}

func (c benchWebControl) OpenStream(context.Context, uuid.UUID) (relayStream, error) {
	return c.st, nil
}

// webEchoPair is a stream to "pg" (plainstream: echo) through the web front,
// served until tb ends, and a bare channel echo to compare it with.
func webEchoPair(tb testing.TB) (via, bare *chanStream) {
	tb.Helper()
	e, _ := newWebAgentPipe(tb)
	via, bare = newChanStream(), newChanStream()
	wf := newWebFront(benchWebControl{user: e.f.user, wt: streamTicket("pg", ""), st: via}, e.p.log)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = wf.Serve(ctx, e.p) }()
	go func() {
		for {
			select {
			case d := <-bare.in:
				bare.out <- d
			case <-bare.done:
				return
			}
		}
	}()
	tb.Cleanup(func() { _ = via.Close(""); _ = bare.Close(""); cancel(); <-done })
	wf.enqueue(streamOpen{Ticket: uuid.New()})
	for deadline := time.Now().Add(2 * time.Second); len(e.p.active.ids()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			tb.Fatal("no stream session")
		}
	}
	return via, bare
}

// echoTrip times msg sent on s and read back whole.
func echoTrip(s *chanStream, msg []byte) time.Duration {
	start := time.Now()
	s.in <- msg
	for got := 0; got < len(msg); {
		got += len(<-s.out)
	}
	return time.Since(start)
}

// p99Added is the p99 of via and what it adds to the p99 of bare.
func p99Added(via, bare []time.Duration) (p99, added time.Duration) {
	slices.Sort(via)
	slices.Sort(bare)
	p99 = via[len(via)*99/100]
	return p99, p99 - bare[len(bare)*99/100]
}

// BenchmarkWebFrontStreamEcho: 1 KiB there and back through a web stream
// session (front, pipeline, metered stream, echo connector) adds at most
// 0.5 ms to the p99 of a bare channel echo.
func BenchmarkWebFrontStreamEcho(b *testing.B) {
	via, bare := webEchoPair(b)
	msg := make([]byte, 1<<10)
	var v, d []time.Duration
	for b.Loop() {
		v = append(v, echoTrip(via, msg))
		d = append(d, echoTrip(bare, msg))
	}
	p99, added := p99Added(v, d)
	b.ReportMetric(float64(p99)/float64(time.Millisecond), "p99-ms")
	b.ReportMetric(float64(added)/float64(time.Millisecond), "added-p99-ms")
	if added > 500*time.Microsecond {
		b.Fatalf("the web front adds %v to the p99, over 0.5 ms", added)
	}
}

// TestHotPathWebFrontStreamEcho holds the 0.5 ms budget, best of 3; it runs
// only with HOT_BUDGET=1 and alone.
func TestHotPathWebFrontStreamEcho(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	via, bare := webEchoPair(t)
	msg := make([]byte, 1<<10)
	var results []time.Duration
	for range 3 {
		var v, d []time.Duration
		for range 2000 {
			v = append(v, echoTrip(via, msg))
			d = append(d, echoTrip(bare, msg))
		}
		p99, added := p99Added(v, d)
		t.Logf("p99 %v, added %v", p99, added)
		if added <= 500*time.Microsecond {
			return
		}
		results = append(results, added)
	}
	t.Errorf("over the 0.5 ms budget in 3 attempts: %v", results)
}
