package mongoconnector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// The hot-path payloads, against the fake database on loopback (Ruling G19).
const (
	repeatBytes = 200      // the reply of the repeated find
	streamBytes = 16 << 20 // the reply of a stream find: one 16 MiB batch
)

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

// ruled are the hooks of a person with query rules, or of an agent with
// limits (max_queries out of the samples' reach) and masking.
func ruled(agent bool) gateway.SessionHooks {
	h := gateway.SessionHooks{PDP: allowPDP{}}
	if agent {
		h.Limits = &gateway.AgentLimits{MaxResultBytes: 1 << 20, MaxQueries: 1 << 30}
		h.Mask = maskMarker
	}
	return h
}

// benchDB is a fake database whose find answers one batch of n bytes;
// with users it needs a SCRAM login.
func benchDB(tb testing.TB, n int, users map[string]string) *mongotest.DB {
	batch := mustMarshal(bson.D{{Key: "cursor", Value: bson.D{{Key: "firstBatch", Value: bson.A{bson.D{{Key: "v", Value: strings.Repeat("x", n)}}}},
		{Key: "id", Value: int64(0)}, {Key: "ns", Value: "app.t"}}}, {Key: "ok", Value: 1.0}})
	return mongotest.Start(tb, mongotest.Options{Users: users, Reply: func(bson.Raw) bson.Raw { return batch }})
}

// benchGateway serves Connector sessions of a resource on db with hooks
// and secret on a loopback listener; it returns the listener's address.
func benchGateway(tb testing.TB, db *mongotest.DB, hooks gateway.SessionHooks, secret gateway.Secret) string {
	tb.Helper()
	raw, err := protojson.Marshal(configOf(tb, db))
	if err != nil {
		tb.Fatal(err)
	}
	res := gateway.Resource{ID: uuid.New(), Name: "mongo-bench", Type: "mongodb", Config: raw}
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
				// the client stream as the pipeline hands it (countStream): no ReadFrom, WriteTo or deadlines
				s := &gateway.Session{Resource: res, Secret: secret, Dial: tcpDial, Stream: struct{ io.ReadWriteCloser }{nc}, Recording: gateway.NopRecording(uuid.Nil, 0, 0, "")}
				_ = Connector{}.Serve(ctx, s)
			})
		}
	})
	tb.Cleanup(func() { cancel(); _ = ln.Close(); wg.Wait() })
	return ln.Addr().String()
}

// wire is a client connection that sends OP_MSG commands and reads their replies.
type wire struct {
	nc  net.Conn
	r   *bufio.Reader
	buf []byte
	id  int32
}

func dialWire(tb testing.TB, addr string) *wire {
	tb.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		tb.Fatal("connect failed")
	}
	tb.Cleanup(func() { _ = nc.Close() })
	return &wire{nc: nc, r: bufio.NewReaderSize(nc, 64<<10)}
}

// do runs the command doc and reads its reply, which must be ok.
func (w *wire) do(doc []byte) error {
	w.id++
	w.buf = mongodb.AppendMsg(w.buf[:0], w.id, 0, 0, doc)
	if _, err := w.nc.Write(w.buf); err != nil {
		return err
	}
	m, err := mongodb.ReadMessage(w.r)
	if err != nil {
		return err
	}
	if ok, _ := m.Body.Lookup("ok").AsFloat64OK(); ok != 1 || m.ResponseTo != w.id {
		return errors.New("command failed")
	}
	return nil
}

// opPair is one operation on the direct connection [0] and the same
// through the gateway [1].
type opPair [2]func() error

// findOps runs doc(i) on a direct connection to db and one to gw, i
// counting that connection's operations.
func findOps(tb testing.TB, db, gw string, doc func(i int) []byte) opPair {
	var o opPair
	for k, addr := range []string{db, gw} {
		w, i := dialWire(tb, addr), 0
		o[k] = func() error { i++; return w.do(doc(i)) }
	}
	return o
}

var repeatFind = mustMarshal(bson.D{{Key: "find", Value: "t"}, {Key: "filter", Value: bson.D{{Key: "_id", Value: 42}}}, {Key: "$db", Value: "app"}})

func repeatDoc(int) []byte { return repeatFind }

// newDoc is the i-th distinct find of a typical shape: every one misses the class cache.
func newDoc(i int) []byte {
	return mustMarshal(bson.D{{Key: "find", Value: "orders"}, {Key: "filter", Value: bson.D{{Key: "customer", Value: i},
		{Key: "status", Value: bson.D{{Key: "$in", Value: bson.A{"paid", "shipped"}}}}}},
		{Key: "sort", Value: bson.D{{Key: "created", Value: -1}}}, {Key: "limit", Value: 50}, {Key: "$db", Value: "app"}})
}

// timed is the duration of op; a failed op fails the test or benchmark.
func timed(tb testing.TB, op func() error) time.Duration {
	t0 := time.Now()
	if err := op(); err != nil {
		tb.Fatal("operation failed")
	}
	return time.Since(t0)
}

// connectTime is how long a session to the database takes: directly the
// hello and SCRAM login (the gateway's own), through the gateway the dial
// and the client's hello, answered once the gateway logged in.
func connectTime(tb testing.TB, db *mongotest.DB, gw string) time.Duration {
	t0 := time.Now()
	if gw == "" {
		up, err := dialUpstream(context.Background(), tcpDial, configOf(tb, db), "app", passwordSecret(marker))
		if err != nil {
			tb.Fatal("connect failed")
		}
		d := time.Since(t0)
		up.close()
		return d
	}
	w := dialWire(tb, gw)
	if err := w.do(mustMarshal(bson.D{{Key: "hello", Value: 1}, {Key: "$db", Value: "admin"}})); err != nil {
		tb.Fatal("connect failed")
	}
	d := time.Since(t0)
	_ = w.nc.Close()
	return d
}

func micros(d time.Duration) float64 { return float64(d.Nanoseconds()) / 1e3 }

// BenchmarkMongoPassthrough runs a repeated find with a 200-byte reply
// directly and through the gateway, interleaved, and reports what the
// gateway adds (run it with -benchtime 10000x): direct is a person without
// query rules, repeat one with rules (a class-cache hit), repeat-agent an
// agent with limits and masking. TestHotPathMongo holds the budgets.
func BenchmarkMongoPassthrough(b *testing.B) {
	db := benchDB(b, repeatBytes, nil)
	for name, h := range map[string]gateway.SessionHooks{"direct": {}, "repeat": ruled(false), "repeat-agent": ruled(true)} {
		gw := benchGateway(b, db, h, gateway.Secret{})
		b.Run(name, func(b *testing.B) { latency(b, findOps(b, db.Addr, gw, repeatDoc)) })
	}
}

// BenchmarkMongoNewCommand runs a distinct find each time (a class-cache miss).
func BenchmarkMongoNewCommand(b *testing.B) {
	db := benchDB(b, repeatBytes, nil)
	latency(b, findOps(b, db.Addr, benchGateway(b, db, ruled(false), gateway.Secret{}), newDoc))
}

// latency samples o once per iteration each way and reports the added p50 and p99.
func latency(b *testing.B, o opPair) {
	var d, v []time.Duration
	for b.Loop() {
		d = append(d, timed(b, o[0]))
		v = append(v, timed(b, o[1]))
	}
	b.ReportMetric(micros(hotpath.Pct(v, 50)-hotpath.Pct(d, 50)), "added-p50-us")
	b.ReportMetric(micros(hotpath.Pct(v, 99)-hotpath.Pct(d, 99)), "added-p99-us")
}

// BenchmarkMongoThroughput reads a 16 MiB batch directly and through the
// gateway (a person without query rules) and reports the ratio of
// throughputs.
func BenchmarkMongoThroughput(b *testing.B) {
	db := benchDB(b, streamBytes, nil)
	o := findOps(b, db.Addr, benchGateway(b, db, gateway.SessionHooks{}, gateway.Secret{}), repeatDoc)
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

// BenchmarkMongoConnect compares the gateway's own login (hello and SCRAM)
// with a session through it and reports the added p99 (-benchtime 500x).
func BenchmarkMongoConnect(b *testing.B) {
	db := benchDB(b, 1, map[string]string{"app": marker})
	gw := benchGateway(b, db, gateway.SessionHooks{}, passwordSecret(marker))
	var d, v []time.Duration
	for b.Loop() {
		d = append(d, connectTime(b, db, ""))
		v = append(v, connectTime(b, db, gw))
	}
	b.ReportMetric(float64((hotpath.Pct(v, 99)-hotpath.Pct(d, 99)).Microseconds())/1000, "added-p99-ms")
}
