package export

import (
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// scrapeLag is werbot_audit_sink_lag_seconds of sink in a scrape of reg;
// ok is false when reg exports no such series.
func scrapeLag(t *testing.T, reg *metrics.Registry, sink uuid.UUID) (lag int, ok bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	m := regexp.MustCompile(`werbot_audit_sink_lag_seconds\{sink="` + sink.String() + `"\} (\d+)`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		return 0, false
	}
	lag, err := strconv.Atoi(m[1])
	require.NoError(t, err)
	return lag, true
}

// TestLagMetricFollowsDatabase: every replica reports the sink's lag as the
// database has it at the scrape, whether or not it ran the schedule job
// (one ran it once, the other never); a disabled sink leaves every scrape.
func TestLagMetricFollowsDatabase(t *testing.T) {
	e, client := scheduleEnv(t) // replica a: its registry is e.deps.Metrics
	a := e.deps.Metrics
	b := metrics.NewRegistry() // replica b: never runs the schedule
	other := e.deps
	other.Metrics = b
	RegisterJobs(river.NewWorkers(), other)
	sink := e.webhookSink(t, newHook(t), "native")

	e.exec(t, "UPDATE audit_sink SET last_success_at = now() - interval '600 seconds' WHERE id = $1", sink)
	require.NoError(t, schedule(t.Context(), e.deps, client))
	e.exec(t, "UPDATE audit_sink SET last_success_at = now() - interval '10 seconds' WHERE id = $1", sink)
	for name, reg := range map[string]*metrics.Registry{"a": a, "b": b} {
		lag, ok := scrapeLag(t, reg, sink)
		require.True(t, ok, "replica %s exports the lag", name)
		assert.GreaterOrEqual(t, lag, 10, "replica %s", name)
		assert.Less(t, lag, 60, "replica %s reports the lag of the scrape, not of its last schedule run", name)
	}

	e.exec(t, "UPDATE audit_sink SET enabled = false WHERE id = $1", sink)
	for name, reg := range map[string]*metrics.Registry{"a": a, "b": b} {
		_, ok := scrapeLag(t, reg, sink)
		assert.False(t, ok, "replica %s drops a disabled sink", name)
	}
}

// TestLagMetricWaitingEvent: a sink whose runs find nothing they may send, because an older
// transaction is open, has the age of the event that waits. An event of a stream it does not
// read is none.
func TestLagMetricWaitingEvent(t *testing.T) {
	e, _ := scheduleEnv(t)
	reg := e.deps.Metrics
	e.exec(t, "SELECT werbot_month_partitions(p, now() - interval '1 hour', now()) FROM unnest('{audit_event,query_event}'::text[]) p")
	audit, queries := e.webhookSink(t, newHook(t), "native"), e.webhookSink(t, newHook(t), "native", "queries")
	open, err := e.sys.Begin(t.Context())
	require.NoError(t, err)
	defer open.Rollback(t.Context()) //nolint:errcheck // a no-op after Commit
	_, err = open.Exec(t.Context(), "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	lags := func() (a, q int) {
		a, okA := scrapeLag(t, reg, audit)
		q, okQ := scrapeLag(t, reg, queries)
		require.True(t, okA && okQ)
		return a, q
	}
	run := func() {
		for _, id := range []uuid.UUID{audit, queries} {
			require.NoError(t, Run(t.Context(), e.deps, e.org, id))
			require.NotNil(t, e.state(t, id).Success, "a run without an error")
		}
	}

	e.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, uuidv7(), now(), 'query', now() - interval '300 seconds')", e.org)
	run()
	a, q := lags()
	assert.Less(t, a, 60, "the sink does not read this stream")
	assert.GreaterOrEqual(t, q, 300)

	e.exec(t, "INSERT INTO audit_event (org_id, actor_kind, action, created_at) VALUES ($1, 'system', 'member.invite', now() - interval '600 seconds')", e.org)
	run()
	a, q = lags()
	assert.GreaterOrEqual(t, a, 600)
	assert.GreaterOrEqual(t, q, 600, "every sink reads the audit stream")

	require.NoError(t, open.Commit(t.Context()))
	assert.Eventually(t, func() bool {
		run()
		a, q = lags()
		return a < 60 && q < 60
	}, 20*time.Second, 50*time.Millisecond, "the events are behind the cursors")
}
