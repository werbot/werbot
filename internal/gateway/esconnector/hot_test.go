package esconnector

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// Hot-path budgets (spec 13 §4.1): what the gateway may add to a direct
// session with the database.
const (
	budgetP50     = 100 * time.Microsecond // repeat, repeat-agent: added p50
	budgetP99     = 500 * time.Microsecond // repeat, repeat-agent: added p99
	budgetNewP99  = 2 * time.Millisecond   // new request: added p99
	budgetStream  = 0.9                    // stream: gateway throughput ≥ 0.9 × direct
	budgetConnect = 30 * time.Millisecond  // connect: added p99

	hotWarmup        = 200
	hotSamples       = 5000
	hotConnects      = 200
	hotStreamSamples = 5 // an attempt compares the median of 5 interleaved stream reads each way
)

// TestHotPathES measures, against the fake database on loopback (Ruling
// G19), what the gateway adds to a direct connection; the stream scenario
// runs against the stand's Elasticsearch (Ruling CB1, make e2e-databases).
// Each scenario interleaves direct and gateway requests and passes when one of
// hotpath.Attempts attempts meets its budget. It runs only with
// HOT_BUDGET=1 (make bench-hot) and alone: other tests would share its CPU.
func TestHotPathES(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	es := benchES(t)
	direct := es.URL
	t.Run("repeat", func(t *testing.T) {
		latencyBudget(t, direct, benchGW(t, es, ruled(false)), func(int) string { return "" }, budgetP50, budgetP99)
	})
	t.Run("repeat-agent", func(t *testing.T) {
		latencyBudget(t, direct, benchGW(t, es, ruled(true)), func(int) string { return "" }, budgetP50, budgetP99)
	})
	t.Run("new", func(t *testing.T) {
		latencyBudget(t, direct, benchGW(t, es, ruled(false)), newBody, 0, budgetNewP99)
	})
	t.Run("stream", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("the stream budget is measured on Linux only, as in stage 17: elsewhere a loopback relay is bound by syscalls")
		}
		base := strings.TrimSuffix(hotpath.Stand(t, "WERBOT_TEST_ES"), "/")
		standStream(t, base)
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(standAdmin, standAdminPW)
		gw := "http://" + listenGW(t, base, func(c *elasticsearchv1.Config) { c.Username = standAdmin }, passwordSecret(standAdminPW), gateway.SessionHooks{})
		hotpath.BestOf(t, func() (bool, string) { return streamAttempt(t, u.String(), gw, standPath) })
	})
	t.Run("connect", func(t *testing.T) {
		gw := benchGW(t, es, gateway.SessionHooks{})
		fresh := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		hotpath.BestOf(t, func() (bool, string) {
			var d, v []time.Duration
			for range hotConnects {
				d = append(d, timed(t, func() error { return call(fresh, direct, repeatPath, "") }))
				v = append(v, timed(t, func() error { return call(fresh, gw, repeatPath, "") }))
			}
			added := hotpath.Pct(v, 99) - hotpath.Pct(d, 99)
			return added <= budgetConnect, fmt.Sprintf("added p99 %v (budget %v; direct p99 %v)", added, budgetConnect, hotpath.Pct(d, 99))
		})
	})
}

// latencyBudget checks the added p50 (unless p50Budget is 0) and p99 of
// the search with body(i) over hotSamples interleaved requests on a kept
// connection each way, after hotWarmup of each.
func latencyBudget(t *testing.T, direct, gw string, body func(int) string, p50Budget, p99Budget time.Duration) {
	t.Helper()
	dc, gc := keepAlive(), keepAlive()
	i := 0
	op := func(c *http.Client, base string) func() error {
		return func() error { return call(c, base, repeatPath, body(i)) }
	}
	hotpath.BestOf(t, func() (bool, string) {
		for range hotWarmup {
			timed(t, op(dc, direct))
			timed(t, op(gc, gw))
			i++
		}
		d, v := make([]time.Duration, 0, hotSamples), make([]time.Duration, 0, hotSamples)
		for range hotSamples {
			d = append(d, timed(t, op(dc, direct)))
			v = append(v, timed(t, op(gc, gw)))
			i++
		}
		p50, p99 := hotpath.Pct(v, 50)-hotpath.Pct(d, 50), hotpath.Pct(v, 99)-hotpath.Pct(d, 99)
		return (p50Budget == 0 || p50 <= p50Budget) && p99 <= p99Budget, fmt.Sprintf("added p50 %v p99 %v (budget %v, %v; direct p50 %v p99 %v)",
			p50, p99, p50Budget, p99Budget, hotpath.Pct(d, 50), hotpath.Pct(d, 99))
	})
}

// streamAttempt reads hotStreamSamples replies of path each way,
// interleaved, after one warm-up each, and compares the median durations.
func streamAttempt(t *testing.T, direct, gw, path string) (bool, string) {
	dc, gc := keepAlive(), keepAlive()
	read := func(c *http.Client, base string) func() error {
		return func() error { return call(c, base, path, "") }
	}
	timed(t, read(dc, direct))
	timed(t, read(gc, gw))
	var d, v []time.Duration
	for range hotStreamSamples {
		d = append(d, timed(t, read(dc, direct)))
		v = append(v, timed(t, read(gc, gw)))
	}
	md, mv := hotpath.Pct(d, 50), hotpath.Pct(v, 50)
	ratio := md.Seconds() / mv.Seconds()
	mb := float64(streamSize) / 1e6
	return ratio >= budgetStream, fmt.Sprintf("ratio %.3f (budget %.2f; direct %.0f MB/s, gateway %.0f MB/s)",
		ratio, budgetStream, mb/md.Seconds(), mb/mv.Seconds())
}

// standPath reads the stand's streamSize of documents that standStream writes.
const standPath = "/werbot-hot/_search?size=8"

// standStream writes eight documents of an eighth of streamSize each to
// the index werbot-hot of the stand at base, made again, which keeps their
// source only (the stand's indexing memory limit takes four times a
// document: a 64 MiB one would pass it).
func standStream(t *testing.T, base string) {
	admin(t, base, "DELETE", "/werbot-hot?ignore_unavailable=true", "")
	admin(t, base, "PUT", "/werbot-hot", `{"settings":{"number_of_replicas":0},"mappings":{"enabled":false}}`)
	doc := `{"v":"` + strings.Repeat("x", streamSize/8-16) + `"}`
	for i := range 8 {
		admin(t, base, "PUT", "/werbot-hot/_doc/"+strconv.Itoa(i)+"?refresh=true", doc)
	}
}
