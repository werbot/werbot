package export

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestBlockedSinksWait: nothing leaves a blocked organization, also by a job that was in the
// queue before. Its sinks keep their cursors, are in no scrape of the lag and alert nobody.
// When the organization is active again they deliver every event once. The other
// organization is served all the time, and a suspended one too.
func TestBlockedSinksWait(t *testing.T) {
	e, client := scheduleEnv(t)
	emails := &fakeEmails{}
	e.deps.Emails = emails
	dbtest.User(t, e.pool, e.org, "owner")
	b, inA, inB := e.otherOrg(t), newHook(t), newHook(t)
	sink, sinkB := e.webhookSink(t, inA, "native"), b.webhookSink(t, inB, "native")
	state := func(state string) {
		t.Helper()
		e.exec(t, "UPDATE organization SET state = $2 WHERE id = $1", e.org, state)
	}
	queued := func() (sinks []string) {
		t.Helper()
		e.exec(t, "DELETE FROM river_job WHERE kind = 'audit.export'")
		require.NoError(t, schedule(t.Context(), e.deps, client))
		return exportJobs(t, e, "available")
	}
	deliver := func(e *runEnv, sink uuid.UUID, h *hook, n int) {
		t.Helper()
		require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(h.all()) >= n }))
	}

	state("suspended")
	want := e.events(t, acts("member.invite")...)
	require.Len(t, queued(), 2, "control: suspended")
	deliver(e, sink, inA, 1)

	state("blocked")
	want = append(want, e.events(t, acts("member.remove", "team.create")...)...)
	ofB := b.events(t, acts("member.invite")...)
	e.exec(t, "UPDATE audit_sink SET last_success_at = now() - interval '2 hours', failing_since = now() - interval '2 hours', last_error = 'x' WHERE id = $1", sink)
	before := e.state(t, sink)
	jobs := queued()
	require.Len(t, jobs, 1)
	assert.Contains(t, jobs[0], sinkB.String())
	assert.Empty(t, emails.take())
	_, ok := scrapeLag(t, e.deps.Metrics, sink)
	assert.False(t, ok, "no series")
	_, ok = scrapeLag(t, e.deps.Metrics, sinkB)
	assert.True(t, ok, "B")
	deliver(b, sinkB, inB, 1) // so the events of A before that of B can be sent too
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink), "a job from before the block")
	assert.Equal(t, want[:1], inA.all())
	assert.Equal(t, before, e.state(t, sink))
	assert.Equal(t, ofB, inB.all())

	state("active")
	require.Len(t, queued(), 2)
	deliver(e, sink, inA, 3)
	require.NoError(t, Run(t.Context(), e.deps, e.org, sink))
	assert.Equal(t, want, inA.all(), "every event once, in order")
	assert.Nil(t, e.state(t, sink).FailingSince)
}
