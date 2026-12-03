package mongoconnector

import (
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"google.golang.org/protobuf/proto"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// Hot-path budgets (spec 13 §4.1): what the gateway may add to a direct
// session with the database.
const (
	budgetP50     = 100 * time.Microsecond // repeat, repeat-agent: added p50
	budgetP99     = 500 * time.Microsecond // repeat, repeat-agent: added p99
	budgetNewP99  = 2 * time.Millisecond   // new command: added p99
	budgetStream  = 0.9                    // stream: gateway throughput ≥ 0.9 × a minimal relay in the same run (hotpath.Relay)
	budgetConnect = 30 * time.Millisecond  // connect: added p99

	hotWarmup   = 200
	hotSamples  = 5000
	hotConnects = 200
	// An attempt compares the median of 5 interleaved stream reads each way
	// (direct, reference relay, gateway).
	hotStreamSamples = 5
)

// TestHotPathMongo measures, against the fake database on loopback (Ruling
// G19), what the gateway adds to a direct session; the stream scenario
// runs against the stand's MongoDB (Ruling CB1, make e2e-databases) and
// compares the gateway with a minimal relay to it (hotpath.Relay, owner
// decision O7), logging direct too. Each
// scenario interleaves direct and gateway operations and passes when one of
// hotpath.Attempts attempts meets its budget. It runs only with
// HOT_BUDGET=1 (make bench-hot) and alone: other tests would share its CPU.
func TestHotPathMongo(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	db := benchDB(t, repeatBytes, nil)
	human, agent := benchGateway(t, db, ruled(false), gateway.Secret{}), benchGateway(t, db, ruled(true), gateway.Secret{})
	t.Run("repeat", func(t *testing.T) { latencyBudget(t, findOps(t, db.Addr, human, repeatDoc), budgetP50, budgetP99) })
	t.Run("repeat-agent", func(t *testing.T) { latencyBudget(t, findOps(t, db.Addr, agent, repeatDoc), budgetP50, budgetP99) })
	t.Run("new", func(t *testing.T) { latencyBudget(t, findOps(t, db.Addr, human, newDoc), 0, budgetNewP99) })
	t.Run("stream", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("the stream budget is measured on Linux only, as in stage 17: elsewhere a loopback relay is bound by syscalls")
		}
		hotpath.Stand(t, "WERBOT_TEST_MONGO")
		cfg, gw := standConfig(t), standGW(t, standPassword, gateway.SessionHooks{}).addr
		ref := relayConfig(t, cfg)
		w := standWire(t, cfg)
		doc := bson.D{{Key: "_id", Value: 1}, {Key: "v", Value: strings.Repeat("x", streamBytes-64<<10)}} // one batch under 16 MiB
		if w.do(mustMarshal(bson.D{{Key: "insert", Value: "stream"}, {Key: "documents", Value: bson.A{doc}}, {Key: "$db", Value: standDB}})) != nil {
			t.Fatal("insert failed")
		}
		t.Cleanup(func() { _ = w.do(mustMarshal(bson.D{{Key: "dropDatabase", Value: 1}, {Key: "$db", Value: standDB}})) })
		hotpath.BestOf(t, func() (bool, string) { // new connections each attempt
			return hotpath.Stream(t, streamBytes, hotStreamSamples, budgetStream, standWire(t, cfg).find, standWire(t, ref).find, dialWire(t, gw).find)
		})
	})
	t.Run("connect", func(t *testing.T) {
		cdb := benchDB(t, 1, map[string]string{"app": marker})
		gw := benchGateway(t, cdb, gateway.SessionHooks{}, passwordSecret(marker))
		hotpath.BestOf(t, func() (bool, string) {
			var d, v []time.Duration
			for range hotConnects {
				d = append(d, connectTime(t, cdb, ""))
				v = append(v, connectTime(t, cdb, gw))
			}
			added := hotpath.Pct(v, 99) - hotpath.Pct(d, 99)
			return added <= budgetConnect, fmt.Sprintf("added p99 %v (budget %v; direct p99 %v)", added, budgetConnect, hotpath.Pct(d, 99))
		})
	})
}

// latencyBudget checks the added p50 (unless p50Budget is 0) and p99 of o
// over hotSamples interleaved operations, after hotWarmup of each.
func latencyBudget(t *testing.T, o opPair, p50Budget, p99Budget time.Duration) {
	t.Helper()
	hotpath.BestOf(t, func() (bool, string) {
		for range hotWarmup {
			timed(t, o[0])
			timed(t, o[1])
		}
		d, v := make([]time.Duration, 0, hotSamples), make([]time.Duration, 0, hotSamples)
		for range hotSamples {
			d = append(d, timed(t, o[0]))
			v = append(v, timed(t, o[1]))
		}
		p50, p99 := hotpath.Pct(v, 50)-hotpath.Pct(d, 50), hotpath.Pct(v, 99)-hotpath.Pct(d, 99)
		return (p50Budget == 0 || p50 <= p50Budget) && p99 <= p99Budget, fmt.Sprintf("added p50 %v p99 %v (budget %v, %v; direct p50 %v p99 %v)",
			p50, p99, p50Budget, p99Budget, hotpath.Pct(d, 50), hotpath.Pct(d, 99))
	})
}

// standDB is the database of the stream scenario on the stand.
const standDB = "werbot_hot"

// standFind reads the stream document of standDB in one batch.
var standFind = mustMarshal(bson.D{{Key: "find", Value: "stream"}, {Key: "singleBatch", Value: true}, {Key: "$db", Value: standDB}})

// find reads the stream document of standDB on w.
func (w *wire) find() error { return w.do(standFind) }

// relayConfig is cfg with a reference relay (hotpath.Relay) to its database
// as the address.
func relayConfig(t *testing.T, cfg *mongodbv1.Config) *mongodbv1.Config {
	t.Helper()
	host, port, _ := net.SplitHostPort(hotpath.Relay(t, net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))))
	p, _ := strconv.Atoi(port)
	r := proto.CloneOf(cfg)
	r.Host, r.Port = host, uint32(p) //nolint:gosec // a listener port
	return r
}

// standWire is a connection to the stand of cfg logged in as app.
func standWire(t *testing.T, cfg *mongodbv1.Config) *wire {
	t.Helper()
	up, err := dialUpstream(t.Context(), tcpDial, cfg, "app", passwordSecret(standPassword))
	if err != nil {
		t.Fatal("login failed")
	}
	t.Cleanup(up.close)
	return &wire{nc: up.conn, r: up.r}
}
