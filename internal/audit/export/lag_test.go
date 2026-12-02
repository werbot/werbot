package export

import (
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"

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
