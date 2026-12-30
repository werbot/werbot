package session

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// The instances have EndLostStartupGrace from the start of the jobs on, however long
// the process has run before; then the lost sessions of every organization end.
func TestEndLostGraceFromJobsStart(t *testing.T) {
	e := setup(t)
	other := dbtest.Org(t, e.pool)
	lost := []uuid.UUID{e.lostOf(t, e.org, time.Hour), e.lostOf(t, other, time.Hour)}
	w := &endLostWorker{s: e.svc, started: time.Now().Add(-time.Hour)}
	work := func(want bool, msg string) {
		t.Helper()
		require.NoError(t, w.Work(t.Context(), nil))
		for _, id := range lost {
			assert.Equal(t, want, e.ended(t, id) != nil, msg)
		}
	}
	jobsStarted := func(ago time.Duration) {
		at := time.Now().Add(-ago)
		e.svc.started.Store(&at)
	}

	e.svc.JobsStart()
	work(false, "the jobs have just started")
	jobsStarted(EndLostStartupGrace - 10*time.Second)
	work(false, "in the grace")
	jobsStarted(EndLostStartupGrace)
	w.started = time.Now()
	work(false, "the process has just started")
	w.started = time.Now().Add(-time.Hour)
	work(true, "after the grace")
}
