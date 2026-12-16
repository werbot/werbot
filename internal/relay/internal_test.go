package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

func (f *fakeTickets) CreateInternal(_ context.Context, _ principal.Principal, _ InternalTicket, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	return f.add(target)
}

func (s *spyTickets) CreateInternal(ctx context.Context, p principal.Principal, in InternalTicket, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	call := ""
	if in.ToolCallID != nil {
		call = in.ToolCallID.String()
	}
	s.record(fmt.Sprintf("internal %s %s %s %q %q %s %s", p.UserID, in.Mode, in.Resource, in.Command, in.Target, call, target))
	return s.fakeTickets.CreateInternal(ctx, p, in, target)
}

// spied is a cluster of n replicas whose tickets all go through one spy.
func spied(t testing.TB, n int, tune func(r *Relay)) (*cluster, *spyTickets) {
	t.Helper()
	var spy *spyTickets
	c := newCluster(t, n, func(_ int, r *Relay) {
		if spy == nil {
			spy = &spyTickets{fakeTickets: r.tickets.(*fakeTickets)}
		}
		r.tickets = spy
		if tune != nil {
			tune(r)
		}
	})
	return c, spy
}

// echo copies every data frame gw reads back to it until the stream ends;
// the returned channel gets the close reason gw read.
func echo(gw *memPipe) <-chan string {
	done := make(chan string, 1)
	go func() {
		for {
			d, cols, _, _, err := gw.Read()
			if err != nil {
				done <- reasonOf(err)
				return
			}
			if cols == 0 {
				_ = gw.Write(d)
			}
		}
	}()
	return done
}

// readFull reads n bytes from c within wait.
func readFull(t testing.TB, c net.Conn, n int) []byte {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))
	b := make([]byte, n)
	_, err := io.ReadFull(c, b)
	require.NoError(t, err)
	return b
}

// Exec issues an exec ticket of the run's tool call for this replica and
// bridges the gateway's stream to the caller, both ways; the gateway's close
// reaches the caller as its reason and frees the slot.
func TestRelayExecLocalBridge(t *testing.T) {
	c, spy := spied(t, 1, nil)
	b := c.rs[0]
	g := startGateway(t, c, b)
	call := uuid.New()

	p, err := b.Exec(context.Background(), agent, "db1", "uname -a", &call)
	require.NoError(t, err)
	take(t, g.ids)
	gw := peer(t, g)
	assert.Equal(t, []string{fmt.Sprintf("internal %s exec db1 %q %q %s %s", agent.UserID, "uname -a", "", call, b.cfg.InstanceID)}, spy.list())
	assert.EqualValues(t, 1, streams(t, b))

	require.NoError(t, p.Write([]byte("in")))
	assert.Equal(t, "in", readData(t, gw))
	require.NoError(t, gw.Write([]byte("frames")))
	assert.Equal(t, "frames", readData(t, p))

	require.NoError(t, gw.Close(ReasonClosed))
	err = within(t, func() error { _, _, _, _, err := p.Read(); return err })
	assert.Equal(t, ReasonClosed, reasonOf(err))
	require.NoError(t, take(t, g.results))
	drained(t, b)
}

// A stream ticket opened on one replica and bridged on another carries 100
// KiB whole and in order, honours read deadlines and ends on Close with
// "closed" at the gateway; both replicas free their slots.
func TestRelayStreamAcrossReplicas(t *testing.T) {
	c, spy := spied(t, 2, nil)
	b, bridge := c.rs[0], c.rs[1]
	g := startGateway(t, c, bridge)

	conn, err := b.Stream(context.Background(), agent, "pg1", "pg1:5432")
	require.NoError(t, err)
	take(t, g.ids)
	gw := peer(t, g)
	assert.Equal(t, []string{fmt.Sprintf("internal %s stream pg1 %q %q  %s", agent.UserID, "", "pg1:5432", b.cfg.InstanceID)}, spy.list())
	done := echo(gw)

	big := make([]byte, 100<<10)
	_, _ = rand.Read(big)
	go func() { _, _ = conn.Write(big) }()
	assert.True(t, bytes.Equal(big, readFull(t, conn, len(big))), "100 KiB arrive whole and in order")

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	_, err = conn.Read(make([]byte, 1))
	var ne net.Error
	require.True(t, errors.As(err, &ne) && ne.Timeout(), "read deadline fires: %v", err)

	require.NoError(t, conn.Close())
	assert.Equal(t, ReasonClosed, take(t, done))
	require.NoError(t, take(t, g.results))
	drained(t, b, bridge)
}

// The setup context only bounds the wait for the gateway: once Stream
// returned, cancelling it leaves the stream up until Close. A gateway that
// ends the stream gives the caller io.EOF.
func TestRelayStreamOutlivesSetupCtx(t *testing.T) {
	c, _ := spied(t, 1, nil)
	b := c.rs[0]
	g := startGateway(t, c, b)

	ctx, cancel := context.WithCancel(context.Background())
	conn, err := b.Stream(ctx, agent, "pg1", "")
	require.NoError(t, err)
	gw := peer(t, g)
	done := echo(gw)
	cancel()
	time.Sleep(50 * time.Millisecond)

	_, err = conn.Write([]byte("still up"))
	require.NoError(t, err)
	assert.Equal(t, "still up", string(readFull(t, conn, 8)))
	assert.EqualValues(t, 1, streams(t, b))

	// the deadline goes first: net.Pipe refuses it once the far end closed
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
	require.NoError(t, gw.Close(ReasonClosed))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the gateway's end is io.EOF")
	require.NoError(t, conn.Close())
	take(t, done)
	require.NoError(t, take(t, g.results))
	drained(t, b)
}

// A gateway that ends a stream with another reason than "closed" (a refused
// stream, a connector failure) gives the caller that CloseError, not io.EOF.
func TestStreamCloseReason(t *testing.T) {
	for _, reason := range []string{ReasonDenied, ReasonError} {
		c, _ := spied(t, 1, nil)
		b := c.rs[0]
		g := startGateway(t, c, b)
		conn, err := b.Stream(context.Background(), agent, "pg1", "")
		require.NoError(t, err)
		gw := peer(t, g)
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
		require.NoError(t, gw.Close(reason))
		_, err = conn.Read(make([]byte, 1))
		var ce CloseError
		require.ErrorAs(t, err, &ce, reason)
		assert.Equal(t, reason, ce.Reason)
		require.NoError(t, conn.Close())
		require.NoError(t, take(t, g.results))
		drained(t, b)
	}
}

// A gateway that never opens the stream fails Exec and Stream with
// ErrAwaitTimeout and frees the slot.
func TestRelayExecAwaitTimeout(t *testing.T) {
	c, _ := spied(t, 1, func(r *Relay) { r.awaitTimeout = 200 * time.Millisecond })
	b := c.rs[0]
	startGateway(t, c, nil)

	_, err := b.Exec(context.Background(), agent, "db1", "id", nil)
	require.ErrorIs(t, err, ErrAwaitTimeout)
	_, err = b.Stream(context.Background(), agent, "db1", "")
	require.ErrorIs(t, err, ErrAwaitTimeout)
	assert.EqualValues(t, 2, rejected(t, b, "timeout"))
	drained(t, b)
}

// Origin keeps the stage-13 normalisation: scheme and lower-case host, the
// scheme's default port dropped, anything but http(s) with a host empty.
func TestOriginExported(t *testing.T) {
	for in, want := range map[string]string{
		"https://UI.Example.com":       "https://ui.example.com",
		"https://ui.example.com:443/x": "https://ui.example.com",
		"http://ui.example.com:80":     "http://ui.example.com",
		"http://127.0.0.1:8080/mcp":    "http://127.0.0.1:8080",
		"https://ui.example.com:8443":  "https://ui.example.com:8443",
		"null":                         "",
		"":                             "",
		"ftp://ui.example.com":         "",
		"https://":                     "",
		"://bad":                       "",
	} {
		assert.Equal(t, want, Origin(in), in)
	}
}

// echoPair is a Stream to an echoing gateway on one replica and a bare
// net.Pipe echo, both closed when the test ends.
func echoPair(tb testing.TB) (stream, direct net.Conn) {
	tb.Helper()
	c, _ := spied(tb, 1, nil)
	b := c.rs[0]
	g := startGateway(tb, c, b)
	stream, err := b.Stream(context.Background(), agent, "pg1", "")
	require.NoError(tb, err)
	echo(peer(tb, g))
	direct, far := net.Pipe()
	go func() { _, _ = io.Copy(far, far) }()
	tb.Cleanup(func() { _ = stream.Close(); _ = direct.Close() })
	return stream, direct
}

// roundTrip times 1 KiB written to c and read back.
func roundTrip(tb testing.TB, c net.Conn, msg, buf []byte) time.Duration {
	start := time.Now()
	go func() { _, _ = c.Write(msg) }()
	if _, err := io.ReadFull(c, buf); err != nil {
		tb.Fatal(err)
	}
	return time.Since(start)
}

// added is what via adds to the p99 of bare.
func added(via, bare []time.Duration) time.Duration {
	slices.Sort(via)
	slices.Sort(bare)
	return via[len(via)*99/100] - bare[len(bare)*99/100]
}

// BenchmarkRelayStreamRoundTrip: 1 KiB there and back through Stream adds at
// most 1 ms to the p99 of a bare net.Pipe.
func BenchmarkRelayStreamRoundTrip(b *testing.B) {
	stream, direct := echoPair(b)
	msg, buf := make([]byte, 1<<10), make([]byte, 1<<10)
	var via, bare []time.Duration
	for b.Loop() {
		via = append(via, roundTrip(b, stream, msg, buf))
		bare = append(bare, roundTrip(b, direct, msg, buf))
	}
	d := added(via, bare)
	b.ReportMetric(float64(d)/float64(time.Millisecond), "added-p99-ms")
	if d > time.Millisecond {
		b.Fatalf("relay adds %v to the p99, over 1 ms", d)
	}
}

// TestHotPathRelayStreamRoundTrip holds the 1 ms budget, best of 3; it runs
// only with HOT_BUDGET=1 and alone.
func TestHotPathRelayStreamRoundTrip(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	stream, direct := echoPair(t)
	msg, buf := make([]byte, 1<<10), make([]byte, 1<<10)
	var results []time.Duration
	for range 3 {
		var via, bare []time.Duration
		for range 2000 {
			via = append(via, roundTrip(t, stream, msg, buf))
			bare = append(bare, roundTrip(t, direct, msg, buf))
		}
		d := added(via, bare)
		t.Logf("added p99 %v", d)
		if d <= time.Millisecond {
			return
		}
		results = append(results, d)
	}
	t.Errorf("over the 1 ms budget in 3 attempts: %v", results)
}
