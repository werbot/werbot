//go:build load

package load

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// Pure L6 helpers; they run on any OS: go test -tags load -short ./test/load/

func TestP50(t *testing.T) {
	msList := func(v ...int) []time.Duration {
		d := make([]time.Duration, len(v))
		for i, x := range v {
			d[i] = time.Duration(x) * time.Millisecond
		}
		return d
	}
	assert.Zero(t, p50(nil))
	assert.Equal(t, 3*time.Millisecond, p50(msList(5, 1, 3, 2, 4))) // ceil(2.5) = 3rd
	assert.Equal(t, 2*time.Millisecond, p50(msList(4, 1, 3, 2)))    // ceil(2) = 2nd
	assert.Equal(t, 7*time.Millisecond, p50(msList(7)))             // one value
	assert.Equal(t, 5*time.Millisecond, p99(msList(5, 1, 3, 2, 4))) // p99 unchanged
	in := msList(5, 1, 3)
	p50(in)
	assert.Equal(t, msList(5, 1, 3), in, "input not sorted in place")
}

func TestInterleave(t *testing.T) {
	var order []string
	n := 0
	direct := func() time.Duration { order = append(order, "d"); return time.Millisecond }
	proxied := func() time.Duration {
		order = append(order, "v")
		n++
		return time.Millisecond + time.Duration(n)*time.Microsecond // 1.001 ms … 1.006 ms
	}
	d, v := interleave(direct, proxied, 2, 4)
	assert.Equal(t, []string{"d", "v", "d", "v", "d", "v", "d", "v", "d", "v", "d", "v"}, order, "warm-up, then samples, interleaved")
	assert.Equal(t, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}, d)
	assert.Equal(t, []time.Duration{1003 * time.Microsecond, 1004 * time.Microsecond, 1005 * time.Microsecond, 1006 * time.Microsecond}, v,
		"the warm-up is not measured")
}

func TestBestOf(t *testing.T) {
	pass := func(v int) bool { return v <= 10 }
	score := func(v int) float64 { return float64(v) }
	seq := func(v ...int) (func() int, *int) {
		calls := 0
		return func() int { calls++; return v[calls-1] }, &calls
	}
	f, calls := seq(12, 9, 1)
	v, k := bestOf(f, pass, score)
	assert.Equal(t, 9, v, "the first attempt within budget")
	assert.Equal(t, 2, k)
	assert.Equal(t, 2, *calls, "no attempt after a pass")
	f, calls = seq(30, 11, 20)
	v, k = bestOf(f, pass, score)
	assert.Equal(t, 11, v, "none within budget: the lowest score")
	assert.Equal(t, 2, k)
	assert.Equal(t, hotpath.Attempts, *calls)
	assert.Equal(t, "attempt 2 of 3", attemptOf(k))
}

func TestOverhead(t *testing.T) {
	const n = 10
	calls := 0
	direct := func() time.Duration { return time.Millisecond }
	proxied := func() time.Duration { // adds 3 ms in the first attempt, 1 ms in the second, 2 ms in the third
		calls++
		return []time.Duration{4, 2, 3}[(calls-1)/(l6Warmup+n)] * time.Millisecond
	}
	p50, p99, k := overhead(t, direct, proxied, n, 0, 2*time.Millisecond)
	assert.Equal(t, 2, k)
	assert.Equal(t, time.Millisecond, p99, "the second attempt is within budget")
	assert.Equal(t, time.Millisecond, p50)
	assert.Equal(t, 2*(l6Warmup+n), calls, "no third attempt")

	calls = 0
	p50, p99, k = overhead(t, direct, proxied, n, 500*time.Microsecond, time.Hour)
	assert.Equal(t, 2, k)
	assert.Equal(t, time.Millisecond, p99, "no attempt within the p50 budget: the lowest added p99")
	assert.Equal(t, time.Millisecond, p50)
	assert.Equal(t, hotpath.Attempts*(l6Warmup+n), calls)
}

func TestThroughput(t *testing.T) {
	calls := 0
	direct := func() time.Duration { return 100 * time.Millisecond }
	slow := func() time.Duration { calls++; return 125 * time.Millisecond } // 80 % of direct
	med, k := throughput(t, direct, slow)
	assert.Equal(t, 1, k, "all equal: the first is the best")
	assert.Equal(t, []time.Duration{100 * time.Millisecond, 125 * time.Millisecond}, med)
	assert.Equal(t, hotpath.Attempts*(l6StreamSamples+1), calls, "every attempt: one warm-up and the samples")
	calls = 0
	fast := func() time.Duration { calls++; return 105 * time.Millisecond }
	med, k = throughput(t, direct, fast)
	assert.Equal(t, 1, k)
	assert.Equal(t, 105*time.Millisecond, med[1])
	assert.Equal(t, l6StreamSamples+1, calls, "the first attempt passes")

	// with a relay, Werbot is held to the relay, not to direct (O7)
	calls = 0
	fast = func() time.Duration { return 50 * time.Millisecond }
	relay := func() time.Duration { return 200 * time.Millisecond }
	gw := func() time.Duration { calls++; return 210 * time.Millisecond } // 95 % of the relay, 24 % of direct
	med, k = throughput(t, fast, relay, gw)
	assert.Equal(t, 1, k)
	assert.Equal(t, []time.Duration{50 * time.Millisecond, 200 * time.Millisecond, 210 * time.Millisecond}, med)
	assert.Equal(t, l6StreamSamples+1, calls, "within the relay budget at the first attempt")
	assert.InDelta(t, 200.0/210, refShare(med), 1e-9)
}

func TestDeliveries(t *testing.T) {
	a, b, c, other := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	d := newDeliveries([]uuid.UUID{a, b, c})
	t0 := time.Unix(1000, 0)
	d.add([]uuid.UUID{other}, t0) // each look passes only the uids since the last one
	assert.True(t, d.first.IsZero(), "an event not inserted by the test does not start the clock")
	d.add([]uuid.UUID{a, a}, t0.Add(time.Second))
	d.add([]uuid.UUID{b, other}, t0.Add(2*time.Second))
	assert.Equal(t, 1, d.left(), "a repeat counts once")
	assert.Equal(t, 5, d.seen, "the receiver index of the next look")
	d.add(nil, t0.Add(2500*time.Millisecond))
	d.add([]uuid.UUID{c}, t0.Add(3*time.Second))
	assert.Zero(t, d.left())
	assert.Equal(t, t0.Add(time.Second), d.first)
	assert.Equal(t, t0.Add(3*time.Second), d.last)
	// 3 events over 2 s plus one poll interval: a lower bound of the real rate
	assert.InDelta(t, 3/(2*time.Second+exportPoll).Seconds(), d.rate(), 1e-9)
}

// noDeadline is a connection without deadlines, as an SSH channel
// (direct-tcpip) of golang.org/x/crypto/ssh.
type noDeadline struct{ net.Conn }

var errNoDeadline = errors.New("deadline not supported")

func (noDeadline) SetDeadline(time.Time) error      { return errNoDeadline }
func (noDeadline) SetReadDeadline(time.Time) error  { return errNoDeadline }
func (noDeadline) SetWriteDeadline(time.Time) error { return errNoDeadline }

// TestRedisClientWithoutDeadlines: the L6 Redis client works over a
// connection that refuses deadlines, as the session through the gateway.
func TestRedisClientWithoutDeadlines(t *testing.T) {
	srv, cli := net.Pipe()
	t.Cleanup(func() { _ = srv.Close() })
	go serveRESP(srv)
	err := connectRedis(t.Context(), func(context.Context) (net.Conn, error) { return noDeadline{cli}, nil }, "", "")
	assert.NoError(t, err)
}

// serveRESP answers PING with PONG and any other command with an error
// (HELLO: the client falls back to RESP2), until c closes.
func serveRESP(c net.Conn) {
	r := bufio.NewReader(c)
	for {
		head, err := r.ReadString('\n')
		if err != nil || len(head) < 2 {
			return
		}
		n, _ := strconv.Atoi(strings.TrimSpace(head[1:]))
		var cmd string
		for i := range n {
			_, _ = r.ReadString('\n') // $<len>
			arg, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if i == 0 {
				cmd = strings.ToUpper(strings.TrimSpace(arg))
			}
		}
		reply := "-ERR unknown command\r\n"
		if cmd == "PING" {
			reply = "+PONG\r\n"
		}
		if _, err := c.Write([]byte(reply)); err != nil {
			return
		}
	}
}

func TestProxyLine(t *testing.T) {
	l := &net.TCPAddr{IP: net.IPv4(10, 231, 0, 1), Port: 40000}
	r := &net.TCPAddr{IP: net.IPv4(10, 231, 0, 21), Port: 2222}
	assert.Equal(t, "PROXY TCP4 10.231.0.1 10.231.0.21 40000 2222\r\n", proxyLine(l, r), "the harness's own address, as nginx would send it")
}
