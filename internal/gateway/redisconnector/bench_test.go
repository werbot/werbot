package redisconnector

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// The hot-path payloads, against the fake database on loopback (Ruling G19).
const (
	valueBytes  = 100      // the value GET k reads
	streamBytes = 64 << 20 // the value GET stream reads
	batch       = 100      // commands of one pipelined batch
)

// allowPDP allows every operation of a profile with query rules, so every
// command is checked through the Guard's caches; it keeps nothing.
type allowPDP struct{}

func (allowPDP) Decide(gateway.AccessRequest) gateway.Decision {
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

func (allowPDP) Version() string { return "v1" }

func (allowPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true}
}

// ruled are the hooks of a person with query rules, or of an agent with
// the stage-18 limits (max_queries out of the samples' reach).
func ruled(agent bool) gateway.SessionHooks {
	h := gateway.SessionHooks{PDP: allowPDP{}}
	if agent {
		h.Limits = &gateway.AgentLimits{MaxRows: 1000, MaxResultBytes: 1 << 20, MaxQueries: 1 << 30}
	}
	return h
}

// benchDB is a fake database with the values k and stream.
func benchDB(tb testing.TB) *fakeDB {
	f := startFake(tb)
	f.set("k", bytes.Repeat([]byte("v"), valueBytes))
	f.set("stream", bytes.Repeat([]byte("s"), streamBytes))
	return f
}

// benchConn is a lean RESP client: replies are framed and dropped.
type benchConn struct {
	nc   net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
	drop *bufio.Writer
}

// dialBench connects to addr; user logs in when it is set (the database
// directly), else the gateway logs the session in.
func dialBench(tb testing.TB, addr, user string) *benchConn {
	tb.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		tb.Fatal("connect failed")
	}
	tb.Cleanup(func() { _ = nc.Close() })
	c := &benchConn{nc: nc, r: bufio.NewReaderSize(nc, bufSize), w: bufio.NewWriterSize(nc, bufSize), drop: bufio.NewWriterSize(io.Discard, bufSize)}
	if user != "" {
		if err := c.do([]byte(enc("AUTH", user, fakeUsers[user])), 1); err != nil {
			tb.Fatal("login failed")
		}
	}
	return c
}

// do sends p and reads n replies.
func (c *benchConn) do(p []byte, n int) error {
	if _, err := c.w.Write(p); err != nil {
		return err
	}
	if err := c.w.Flush(); err != nil {
		return err
	}
	for range n {
		if _, _, err := copyReply(c.drop, c.r, nil); err != nil {
			return err
		}
	}
	return nil
}

// benchPair is a connection to the database directly as user and one
// through the gateway at gw, in that order.
func benchPair(tb testing.TB, f *fakeDB, gw, user string) [2]*benchConn {
	return [2]*benchConn{dialBench(tb, f.addr, user), dialBench(tb, gw, "")}
}

// standPair is a connection to the stand's database at addr as app and one
// through the gateway at gw, in that order.
func standPair(tb testing.TB, addr, gw string) [2]*benchConn {
	return [2]*benchConn{standConn(tb, addr), dialBench(tb, gw, "")}
}

// standConn is a connection to the stand's database at addr (or a relay to
// it) logged in as app.
func standConn(tb testing.TB, addr string) *benchConn {
	c := dialBench(tb, addr, "")
	if err := c.do([]byte(enc("AUTH", "app", standPassword)), 1); err != nil {
		tb.Fatal("login failed")
	}
	return c
}

// opPair is one operation on the direct connection [0] and the same
// through the gateway [1].
type opPair [2]func() error

// cmdOps sends cmd(i) as n pipelined commands on each connection, i
// counting that connection's operations.
func cmdOps(conns [2]*benchConn, n int, cmd func(i int) []byte) opPair {
	var o opPair
	for k, c := range conns {
		i := 0
		o[k] = func() error {
			i++
			return c.do(cmd(i), n)
		}
	}
	return o
}

var repeatCmd = []byte(enc("GET", "k"))

func repeat(int) []byte { return repeatCmd }

// newCmd is the i-th distinct text: every one misses the class cache.
func newCmd(i int) []byte { return []byte(enc("GET", "k", "x"+strconv.Itoa(i))) }

var batchCmd = bytes.Repeat(repeatCmd, batch)

func pipelined(int) []byte { return batchCmd }

var streamCmd = []byte(enc("GET", "stream"))

func stream(int) []byte { return streamCmd }

// timed is the duration of op; a failed op fails the test or benchmark.
func timed(tb testing.TB, op func() error) time.Duration {
	t0 := time.Now()
	if err := op(); err != nil {
		tb.Fatal("operation failed")
	}
	return time.Since(t0)
}

// connectTime is how long a connection to addr takes until its first PING
// is answered; user logs in first when it is set.
func connectTime(tb testing.TB, addr, user string) time.Duration {
	t0 := time.Now()
	c := dialBench(tb, addr, user)
	if err := c.do([]byte(enc("PING")), 1); err != nil {
		tb.Fatal("ping failed")
	}
	d := time.Since(t0)
	_ = c.nc.Close()
	return d
}

func micros(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e3 }

// latency samples o once per iteration each way and reports the added p50
// and p99 per command of a batch of n.
func latency(b *testing.B, o opPair, n int) {
	var d, v []time.Duration
	for b.Loop() {
		d = append(d, timed(b, o[0]))
		v = append(v, timed(b, o[1]))
	}
	b.ReportMetric(micros(hotpath.Pct(v, 50)-hotpath.Pct(d, 50))/float64(n), "added-p50-us")
	b.ReportMetric(micros(hotpath.Pct(v, 99)-hotpath.Pct(d, 99))/float64(n), "added-p99-us")
}

// BenchmarkRedisPassthrough runs GET of a 100-byte value directly and
// through the gateway, interleaved, and reports what the gateway adds (run
// it with -benchtime 10000x): plain is a person without query rules, repeat
// a person with rules (a class-cache hit), repeat-agent an agent, new a
// text the class cache misses. TestHotPathRedis holds the budgets.
func BenchmarkRedisPassthrough(b *testing.B) {
	f := benchDB(b)
	plain := startGW(b, f.addr, gwOpts{}).addr
	human := startGW(b, f.addr, gwOpts{hooks: ruled(false)}).addr
	agent := startGW(b, f.addr, gwOpts{hooks: ruled(true), secret: agentPass}).addr
	b.Run("plain", func(b *testing.B) { latency(b, cmdOps(benchPair(b, f, plain, "app"), 1, repeat), 1) })
	b.Run("repeat", func(b *testing.B) { latency(b, cmdOps(benchPair(b, f, human, "app"), 1, repeat), 1) })
	b.Run("repeat-agent", func(b *testing.B) { latency(b, cmdOps(benchPair(b, f, agent, "agent"), 1, repeat), 1) })
	b.Run("new", func(b *testing.B) { latency(b, cmdOps(benchPair(b, f, human, "app"), 1, newCmd), 1) })
}

// BenchmarkRedisPipeline sends batches of 100 GET and reports the added
// time per command.
func BenchmarkRedisPipeline(b *testing.B) {
	f := benchDB(b)
	human := startGW(b, f.addr, gwOpts{hooks: ruled(false)}).addr
	latency(b, cmdOps(benchPair(b, f, human, "app"), batch, pipelined), batch)
}

// BenchmarkRedisThroughput reads a 64 MiB value directly and through the
// gateway (a person without query rules) and reports the ratio of the
// gateway's throughput to direct.
func BenchmarkRedisThroughput(b *testing.B) {
	f := benchDB(b)
	o := cmdOps(benchPair(b, f, startGW(b, f.addr, gwOpts{}).addr, "app"), 1, stream)
	timed(b, o[0]) // warm-up
	timed(b, o[1])
	var d, v time.Duration
	for b.Loop() {
		d += timed(b, o[0])
		v += timed(b, o[1])
	}
	b.ReportMetric(float64(streamBytes)*float64(b.N)/v.Seconds()/1e6, "proxy-MB/s")
	b.ReportMetric(d.Seconds()/v.Seconds(), "ratio")
}

// BenchmarkRedisConnect compares a login to the database with one through
// the gateway (its own dial and AUTH) until the first PING and reports the
// added p99. Each iteration takes three loopback ports: keep -benchtime
// under the ephemeral range (1000x).
func BenchmarkRedisConnect(b *testing.B) {
	f := benchDB(b)
	gw := startGW(b, f.addr, gwOpts{}).addr
	var d, v []time.Duration
	for b.Loop() {
		d = append(d, connectTime(b, f.addr, "app"))
		v = append(v, connectTime(b, gw, ""))
	}
	b.ReportMetric(float64((hotpath.Pct(v, 99)-hotpath.Pct(d, 99)).Microseconds())/1000, "added-p99-ms")
}
