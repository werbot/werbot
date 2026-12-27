package dbproxy_test

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// slowDialect takes 300 ms for a text.
type slowDialect struct{ fakeDialect }

func (d *slowDialect) Classify(text string, o sqlclass.Options) sqlclass.Result {
	time.Sleep(300 * time.Millisecond)
	return d.fakeDialect.Classify(text, o)
}

// The writer classifies every line of a running session. Once the session
// ends it does so for a second more; a later line has its whole text and says
// that it was not classified, unless its classes were known. It does not wait
// for a long text it has begun by then.
func TestGuardClassifiesForASecondAfterTheEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		pad, classified int
		end             time.Duration
	}{
		"short texts": {pad: 0, classified: 4, end: 1200 * time.Millisecond},
		"long texts":  {pad: 4 << 10, classified: 3, end: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sink := &spySink{}
				g := dbproxy.NewGuard(&gateway.Session{Recording: sink}, gateway.SessionHooks{},
					dbproxy.GuardConfig{Type: "postgres", Cache: fmt.Sprintf("%s %p", t.Name(), sink), Dialect: &slowDialect{}})
				const n = 10
				text := func(prefix string, i int) string { return prefix + strconv.Itoa(i) + strings.Repeat(" ", tc.pad) }
				log := func(prefix string) {
					for i := range n {
						g.Log(dbproxy.Entry{Kind: "query", Text: text(prefix, i)})
					}
				}
				log("running ")
				time.Sleep(time.Minute)
				log("ending ")
				g.Log(dbproxy.Entry{Kind: "query", Text: text("running ", 0)})
				g.Log(dbproxy.Entry{Kind: "query", Text: "checked", Classes: []string{"write"}})
				start := time.Now()
				g.Close()
				assert.Equal(t, tc.end, time.Since(start))

				require.Len(t, sink.entries, 2*n+2)
				for i, e := range sink.entries {
					want := []string{"read"}
					switch {
					case i == 2*n+1:
						want = []string{"write"}
					case i >= n+tc.classified && i < 2*n:
						want = []string{"opaque", "unclassified"}
						require.Equal(t, text("ending ", i-n), e.Text)
					}
					require.Equal(t, want, e.Classes, e.Text)
				}
				time.Sleep(time.Second) // the text it did not wait for
			})
		})
	}
}

// The lines that wait for the recording are bounded by the bytes of their
// texts too: past that Log waits, and no line is lost.
func TestGuardLogBytes(t *testing.T) {
	text := strings.Repeat("v", 64<<10)
	for name, tc := range map[string]struct {
		e    dbproxy.Entry
		fits int
	}{
		"texts":       {dbproxy.Entry{Text: text}, 16},
		"full texts":  {dbproxy.Entry{Text: text, Full: strings.Repeat("v", 192<<10)}, 4},
		"parameters":  {dbproxy.Entry{Params: []string{text, text}}, 8},
		"the rest":    {dbproxy.Entry{Statement: text, Error: text, Path: text, Query: text, Body: text}, 3},
		"longer ones": {dbproxy.Entry{Text: strings.Repeat("v", 2<<20)}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg, sink := metrics.NewRegistry(), &spySink{gate: make(chan struct{})}
				g := newGuard(sink, reg)
				var logged atomic.Int32
				go func() {
					for range 40 {
						g.Log(tc.e)
						logged.Add(1)
					}
				}()
				synctest.Wait()
				assert.EqualValues(t, tc.fits, logged.Load())
				assert.Contains(t, scrape(reg), `werbot_gateway_querylog_blocked_total{type="postgres"} 1`)
				close(sink.gate)
				synctest.Wait()
				g.Close()
				assert.Len(t, sink.entries, 40)
			})
		})
	}
}
