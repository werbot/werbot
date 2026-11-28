package mysqlconnector

import (
	"context"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// The hot-path payloads, against the fake database on loopback (Ruling G19).
const (
	repeatSQL   = "SELECT c FROM t WHERE id = 42"
	preparedSQL = "SELECT c FROM t WHERE id = ?"
	streamSQL   = "SELECT c FROM stream"

	// A stream result is 100 000 rows of 100 bytes.
	streamRows     = 100_000
	streamRowBytes = 100
)

// newText is the i-th distinct text of a typical shape (JOIN, WHERE,
// ORDER BY, LIMIT): every one misses the class cache.
func newText(i int) string {
	return "SELECT o.id, o.total, c.name FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.id = " +
		strconv.Itoa(i) + " AND c.country = 'DE' AND o.status IN ('paid', 'shipped') ORDER BY o.created_at DESC LIMIT 50"
}

// allowPDP allows every operation of a profile with query rules, so every
// operation is checked; it keeps nothing, as samples would grow it.
type allowPDP struct{}

func (allowPDP) Decide(gateway.AccessRequest) gateway.Decision {
	return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
}

func (allowPDP) Version() string { return "v1" }

func (allowPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true}
}

// ruled are the hooks of a person with query rules, or of an agent with the
// stage-18 limits (max_queries out of the samples' reach).
func ruled(agent bool) gateway.SessionHooks {
	h := gateway.SessionHooks{PDP: allowPDP{}}
	if agent {
		h.Limits = &gateway.AgentLimits{MaxRows: 1000, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 1 << 30}
	}
	return h
}

// benchDB is a fake database of account app/marker whose SELECT answers rows
// rows of width bytes.
func benchDB(tb testing.TB, rows, width int) *mysqltest.DB {
	return mysqltest.Start(tb, mysqltest.Options{User: "app", Password: marker, Rows: rows, RowWidth: width})
}

// benchGateway serves Connector sessions of a resource on db (database "app",
// agent_username "app") with hooks on a loopback listener; it returns the
// listener's address.
func benchGateway(tb testing.TB, db *mysqltest.DB, hooks gateway.SessionHooks) string {
	tb.Helper()
	host, port, _ := net.SplitHostPort(db.Addr)
	p, _ := strconv.Atoi(port)
	raw, err := protojson.Marshal(&mysqlv1.Config{Host: host, Port: uint32(p), Database: "app", //nolint:gosec // a listener port
		TlsMode: "disable", Username: "app", AgentUsername: "app"})
	if err != nil {
		tb.Fatal(err)
	}
	res := gateway.Resource{ID: uuid.New(), Name: "mysql-bench", Type: "mysql", Config: raw}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	ctx, cancel := context.WithCancel(gateway.WithHooks(context.Background(), hooks))
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				s := testSession()
				s.Resource, s.Stream, s.Recording = res, nc, gateway.NopRecording(uuid.Nil, 0, 0, "")
				_ = Connector{}.Serve(ctx, s)
			})
		}
	})
	tb.Cleanup(func() { cancel(); _ = ln.Close(); wg.Wait() })
	return ln.Addr().String()
}

// benchLogin connects to addr as the fake's account (direct) or as anyone without
// a password (the gateway), to database "app".
func benchLogin(addr string, gw bool) (*client.Conn, error) {
	if gw {
		return client.Connect(addr, "anyone", "", "app")
	}
	return client.Connect(addr, "app", marker, "app")
}

// benchPair is a connection to db directly and one through the gateway at
// gw, in that order; both close with the test.
func benchPair(tb testing.TB, db, gw string) [2]*client.Conn {
	tb.Helper()
	var conns [2]*client.Conn
	for i, addr := range []string{db, gw} {
		c, err := benchLogin(addr, i == 1)
		if err != nil {
			tb.Fatal("connect failed")
		}
		tb.Cleanup(func() { _ = c.Close() })
		conns[i] = c
	}
	return conns
}

// opPair is one operation on the direct connection [0] and the same
// through the gateway [1].
type opPair [2]func() error

// textOps runs text(i) on each connection, i counting that connection's operations.
func textOps(conns [2]*client.Conn, text func(i int) string) opPair {
	var o opPair
	for k, c := range conns {
		i := 0
		o[k] = func() error {
			i++
			r, err := c.Execute(text(i))
			if r != nil {
				r.Close()
			}
			return err
		}
	}
	return o
}

// preparedOps prepares preparedSQL on each connection and executes it.
func preparedOps(tb testing.TB, conns [2]*client.Conn) opPair {
	tb.Helper()
	var o opPair
	for k, c := range conns {
		st, err := c.Prepare(preparedSQL)
		if err != nil {
			tb.Fatal("prepare failed")
		}
		o[k] = func() error {
			r, err := st.Execute(42)
			if r != nil {
				r.Close()
			}
			return err
		}
	}
	return o
}

// streamOps reads every row of streamSQL on each connection and drops it.
func streamOps(conns [2]*client.Conn) opPair {
	var o opPair
	for k, c := range conns {
		o[k] = func() error {
			var r mysql.Result
			return c.ExecuteSelectStreaming(streamSQL, &r, func([]mysql.FieldValue) error { return nil }, nil)
		}
	}
	return o
}

func repeatText(int) string { return repeatSQL }

// timed is the duration of op; a failed op fails the test or benchmark.
func timed(tb testing.TB, op func() error) time.Duration {
	t0 := time.Now()
	if err := op(); err != nil {
		tb.Fatal("operation failed")
	}
	return time.Since(t0)
}

// connectTime is how long a login to addr takes; the connection is closed.
func connectTime(tb testing.TB, addr string, gw bool) time.Duration {
	t0 := time.Now()
	c, err := benchLogin(addr, gw)
	if err != nil {
		tb.Fatal("connect failed")
	}
	d := time.Since(t0)
	_ = c.Close()
	return d
}

// pct is the q-th percentile of ds.
// ponytail: copy of pgconnector's pct (Ruling G19); extract a shared test
// helper when stage 20 needs a third copy.
func pct(ds []time.Duration, q int) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[(len(s)*q)/100]
}

func micros(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e3 }

// BenchmarkMySQLPassthrough runs each operation directly and through the
// gateway, interleaved, and reports what the gateway adds (run it with
// -benchtime 10000x). direct is a person without query rules (relayed
// without classification); repeat, prepared and new a person with query
// rules (a class-cache hit, a prepared execute, a full parse); repeat-agent
// an agent. TestHotPathMySQL holds the budgets.
func BenchmarkMySQLPassthrough(b *testing.B) {
	db := benchDB(b, 1, 1)
	plain, human, agent := benchGateway(b, db, gateway.SessionHooks{}), benchGateway(b, db, ruled(false)), benchGateway(b, db, ruled(true))
	b.Run("direct", func(b *testing.B) { latency(b, textOps(benchPair(b, db.Addr, plain), repeatText)) })
	b.Run("repeat", func(b *testing.B) { latency(b, textOps(benchPair(b, db.Addr, human), repeatText)) })
	b.Run("repeat-agent", func(b *testing.B) { latency(b, textOps(benchPair(b, db.Addr, agent), repeatText)) })
	b.Run("prepared", func(b *testing.B) { latency(b, preparedOps(b, benchPair(b, db.Addr, human))) })
	b.Run("new", func(b *testing.B) { latency(b, textOps(benchPair(b, db.Addr, human), newText)) })
}

// latency samples o once per iteration each way and reports the added p50 and p99.
func latency(b *testing.B, o opPair) {
	var d, v []time.Duration
	for b.Loop() {
		d = append(d, timed(b, o[0]))
		v = append(v, timed(b, o[1]))
	}
	b.ReportMetric(micros(pct(v, 50)-pct(d, 50)), "added-p50-us")
	b.ReportMetric(micros(pct(v, 99)-pct(d, 99)), "added-p99-us")
}

// BenchmarkMySQLResultStream reads streamRows rows of streamRowBytes
// directly and through the gateway (a person without query rules) and
// reports the gateway's ratio of throughput to direct.
func BenchmarkMySQLResultStream(b *testing.B) {
	db := benchDB(b, streamRows, streamRowBytes)
	o := streamOps(benchPair(b, db.Addr, benchGateway(b, db, gateway.SessionHooks{})))
	timed(b, o[0]) // warm-up
	timed(b, o[1])
	var d, v time.Duration
	for b.Loop() {
		d += timed(b, o[0])
		v += timed(b, o[1])
	}
	b.ReportMetric(float64(streamRows*streamRowBytes)*float64(b.N)/v.Seconds()/1e6, "proxy-MB/s")
	b.ReportMetric(d.Seconds()/v.Seconds(), "ratio")
}

// BenchmarkMySQLConnect compares a login to the database with one through
// the gateway (client handshake, database dial, lexing read) and reports
// the added p99. Each iteration takes three loopback ports: keep
// -benchtime under the ephemeral range (1000x).
func BenchmarkMySQLConnect(b *testing.B) {
	db := benchDB(b, 1, 1)
	gw := benchGateway(b, db, gateway.SessionHooks{})
	connectTime(b, gw, true) // the gateway's server (RSA key) on first use
	var d, v []time.Duration
	for b.Loop() {
		d = append(d, connectTime(b, db.Addr, false))
		v = append(v, connectTime(b, gw, true))
	}
	b.ReportMetric(float64((pct(v, 99)-pct(d, 99)).Microseconds())/1000, "added-p99-ms")
}
