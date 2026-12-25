package agentic_test

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/agentic/dbq"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

var windowDenial = agentic.Denial{Resource: "web", Command: "DELETE /", Classes: []string{"destructive"}}

// pass moves every audited denial back by d, as if d went by since.
func pass(t *testing.T, sys *pgxpool.Pool, d time.Duration) {
	t.Helper()
	// near the start of a month the moved rows need the partition before it
	exec(t, sys, "SELECT werbot_month_partitions('audit_event', now() - interval '1 day', now())")
	exec(t, sys, "UPDATE audit_event SET created_at = created_at - make_interval(secs => $1) WHERE action = 'session.deny'", d.Seconds())
}

// denyRun records n denials of run.
func denyRun(t *testing.T, svc *agentic.Service, org, run uuid.UUID, n int) {
	t.Helper()
	for range n {
		_, err := svc.RecordDenial(bg, org, run, windowDenial)
		require.NoError(t, err)
	}
}

// Denials with gaps inside the window are one series however long it gets;
// after a longer gap the count starts again at 1 and five more in a row pause.
func TestDenialWindow(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	newRun := func() uuid.UUID { return dbtest.AgentRun(t, pool, f.OrgID, agent, 100, 4) }

	series := newRun()
	for i := range agentic.PauseAfterDenials {
		assert.Equal(t, runState{Status: "running", DenialsInRow: i}, stateOf(t, sys, series))
		pass(t, sys, 9*time.Minute)
		denyRun(t, svc, f.OrgID, series, 1)
	}
	assert.Equal(t, runState{Status: "paused", DenialsInRow: 5}, stateOf(t, sys, series), "36 minutes, no gap over 9")

	spaced := newRun()
	denyRun(t, svc, f.OrgID, spaced, 4)
	pass(t, sys, 11*time.Minute)
	denyRun(t, svc, f.OrgID, newRun(), 1) // a denial of another run is no part of the series
	denyRun(t, svc, f.OrgID, spaced, 1)
	assert.Equal(t, runState{Status: "running", DenialsInRow: 1}, stateOf(t, sys, spaced))
	denyRun(t, svc, f.OrgID, spaced, 3)
	assert.Equal(t, runState{Status: "running", DenialsInRow: 4}, stateOf(t, sys, spaced))
	denyRun(t, svc, f.OrgID, spaced, 1)
	assert.Equal(t, runState{Status: "paused", DenialsInRow: 5}, stateOf(t, sys, spaced))

	pass(t, sys, 11*time.Minute) // a late denial of a gateway that does not know the pause yet
	paused, err := svc.RecordDenial(bg, f.OrgID, spaced, windowDenial)
	require.NoError(t, err)
	assert.True(t, paused)
	assert.Equal(t, runState{Status: "paused", DenialsInRow: 1}, stateOf(t, sys, spaced), "only a person resumes the run")
}

// A gap of exactly the window goes on, one microsecond more does not; now()
// stands still inside one transaction.
func TestDenialWindowBoundary(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	run := dbtest.AgentRun(t, pool, f.OrgID, dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude"), 100, 4)
	denyRun(t, svc, f.OrgID, run, 1)
	pass(t, sys, 0) // the partition of the day before
	for gap, want := range map[time.Duration]bool{10 * time.Minute: true, 10*time.Minute + time.Microsecond: false} {
		require.NoError(t, dbx.InOrg(bg, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			_, err := tx.Exec(bg, "UPDATE audit_event SET created_at = now() - $1 * interval '1 microsecond' WHERE action = 'session.deny'", gap.Microseconds())
			require.NoError(t, err)
			got, err := dbq.New(tx).DeniedWithin(bg, dbq.DeniedWithinParams{OrgID: &f.OrgID, RunID: run.String(), WindowSecs: agentic.DenialWindow.Seconds()})
			assert.Equal(t, want, got, "gap %v", gap)
			return err
		}))
	}
}

// Denials on two server replicas (an agent on two gateways) just after the
// window start one series together: one counts 1, the others follow it.
func TestDenialWindowTwoReplicas(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	other, err := pgxpool.New(bg, pool.Config().ConnString())
	require.NoError(t, err)
	t.Cleanup(other.Close)
	replicas := []*agentic.Service{svc, agentic.New(other, &dbtest.Mails{}, agentic.Config{})}
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")

	for _, c := range []struct {
		gap  time.Duration
		want runState
	}{
		{10*time.Minute + time.Second, runState{Status: "running", DenialsInRow: 4}},
		{9 * time.Minute, runState{Status: "paused", DenialsInRow: 8}},
	} {
		run := dbtest.AgentRun(t, pool, f.OrgID, agent, 100, 4)
		denyRun(t, svc, f.OrgID, run, 4)
		pass(t, sys, c.gap)
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				_, err := replicas[i%2].RecordDenial(bg, f.OrgID, run, windowDenial)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		assert.Equal(t, c.want, stateOf(t, sys, run), "gap %v", c.gap)
	}
}

// Inside the window a resume and an allowed command still end the series.
func TestDenialWindowResets(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	for name, c := range map[string]struct {
		denials int
		reset   func(run uuid.UUID) error
		want    int
	}{
		"resume": {5, func(run uuid.UUID) error { return svc.ResumeRun(bg, f.Principal(f.MemberID), run) }, 1},
		"command": {4, func(run uuid.UUID) error {
			return startAction(svc, pool, f, agentic.ActionInput{OrgID: f.OrgID, RunID: run, UserID: f.MemberID, Command: true}, true)
		}, 1},
		"other session": {3, func(run uuid.UUID) error { return startSession(svc, pool, f, run, f.MemberID, true) }, 4},
	} {
		run := dbtest.AgentRun(t, pool, f.OrgID, agent, 100, 4)
		denyRun(t, svc, f.OrgID, run, c.denials)
		require.NoError(t, c.reset(run), name)
		denyRun(t, svc, f.OrgID, run, 1)
		assert.Equal(t, runState{Status: "running", DenialsInRow: c.want}, stateOf(t, sys, run), name)
	}
}
