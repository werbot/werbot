package app

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
)

// changing stands alone in the queue of user in org until free, as a change of that member
// does: a start of the person there waits inside its transaction.
func (s agentStage) changing(t *testing.T, org, user uuid.UUID) (free func()) {
	t.Helper()
	tx, err := s.sys.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock(support_end_queue($1, $2))", org, user)
	require.NoError(t, err)
	return func() { require.NoError(t, tx.Commit(context.Background())) }
}

// held waits until n transactions wait for a lock.
func (s agentStage) held(t *testing.T, n int) {
	t.Helper()
	login := dbtest.LoginPool(t, s.pool)
	require.Eventually(t, func() bool {
		var got int
		err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&got)
		return err == nil && got == n
	}, 10*time.Second, time.Millisecond)
}

// A start keeps its place until its transaction has ended: startsAtOnce are in the
// database, the next one waits before it.
func TestStartKeepsItsPlace(t *testing.T) {
	s := newAgentStage(t)
	s.f.OnlineInstance(t, s.pool, s.f.InstanceID, "ssh", session.RecheckCapability)
	places := s.d.Sessions.(tunnelSessions).starts
	free := s.changing(t, s.f.OrgID, s.f.MemberID)
	got := make(chan error, startsAtOnce+1)
	for range cap(got) {
		go func() { _, err := s.startExec(s.f.MemberID, nil); got <- err }()
	}
	require.Eventually(t, func() bool { return places.queued(s.f.OrgID, s.f.MemberID) == cap(got) }, 10*time.Second, time.Millisecond)
	s.held(t, startsAtOnce)
	assert.Equal(t, cap(got), places.queued(s.f.OrgID, s.f.MemberID))
	assert.Equal(t, startsAtOnce, places.queued(uuid.Nil, s.f.MemberID))
	assert.Empty(t, got)
	free()
	for range cap(got) {
		require.NoError(t, <-got)
	}
	assert.Zero(t, places.people())
}

// An agent that waits for a slot of max_concurrent waits for a place of its sponsor no
// longer than for the slot, and gets the same answer. A start that has its place is not cut.
func TestAgentPlaceEndsWithSlotWait(t *testing.T) {
	const wait = time.Second
	s := newAgentStage(t)
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 100, 1)
	start := s.waiting(t, wait)
	first, err := start(t.Context(), run)
	require.NoError(t, err)
	d := s.d.Sessions.(tunnelSessions)
	next := func() <-chan error {
		got := make(chan error, 1)
		go func() { _, err := start(t.Context(), run); got <- err }()
		require.Eventually(t, func() bool { return len(d.waiting) == 1 }, 10*time.Second, time.Millisecond)
		return got
	}

	begin, got := time.Now(), next()
	free := d.starts.fill(t, s.f.OrgID, s.f.MemberID)
	assertFailedPrecondition(t, <-got, "agent limit exceeded")
	assert.Less(t, time.Since(begin), wait+3*time.Second)
	assert.Empty(t, d.waiting, "the slot of those who wait is free again")
	free()

	got = next()
	change := s.changing(t, s.f.OrgID, s.f.MemberID)
	s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", first)
	s.held(t, 1)
	time.Sleep(wait)
	assert.Empty(t, got)
	change()
	require.NoError(t, <-got)
}

// What holds up the starts of a person in one organization holds up none in another: who
// is no member there waits for nothing, and a member leaves places.
func TestStartsBesideAnotherOrganization(t *testing.T) {
	s := newAgentStage(t)
	b := dbtest.Seed(t, s.pool)
	for _, f := range []dbtest.Fixture{s.f, b} {
		f.OnlineInstance(t, s.pool, f.InstanceID, "ssh", session.RecheckCapability)
	}
	places := s.d.Sessions.(tunnelSessions).starts
	defer s.changing(t, b.OrgID, s.f.MemberID)()
	there := startOf(b, s.f.MemberID, time.Now())
	here := func() {
		t.Helper()
		for range 2 * startsInAll {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			_, err := s.d.Sessions.Start(ctx, startOf(s.f, s.f.MemberID, time.Time{}))
			cancel()
			require.NoError(t, err)
		}
	}

	run := dbtest.AgentRun(t, s.pool, b.OrgID, dbtest.Agent(t, s.pool, b.OrgID, b.MemberID, "b1"), 100, 1)
	asAgent := there
	asAgent.AgentRunID = &run
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	_, err := s.d.Sessions.Start(ctx, there)
	require.EqualError(t, err, "user not found: not found", "no member there: refused at once")
	_, err = s.d.Sessions.Start(ctx, asAgent)
	assertFailedPrecondition(t, err, "agent run is not active")
	cancel()
	here()

	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", b.OrgID, s.f.MemberID)
	there.AuthAt = time.Time{}
	ctx, cancel = context.WithCancel(t.Context())
	got := make(chan error, startsAtOnce+1)
	for range cap(got) {
		go func() { _, err := s.d.Sessions.Start(ctx, there); got <- err }()
	}
	require.Eventually(t, func() bool { return places.queued(b.OrgID, s.f.MemberID) == cap(got) }, 10*time.Second, time.Millisecond)
	s.held(t, startsAtOnce)
	here()
	assert.Empty(t, got)
	cancel()
	for range cap(got) {
		require.Error(t, <-got)
	}
	assert.Zero(t, places.people())
}

// Whether the gateway decides again counts also when the answer comes after the place.
func TestStartBlindAnswerAfterPlace(t *testing.T) {
	s := newAgentStage(t)
	s.f.OnlineInstance(t, s.pool, s.f.InstanceID, "ssh", session.HostCertCapability)
	places := s.d.Sessions.(tunnelSessions).starts
	free := places.fill(t, s.f.OrgID, s.f.MemberID)
	got := make(chan error, 1)
	go func() { _, err := s.startExec(s.f.MemberID, nil); got <- err }()
	require.Eventually(t, func() bool { return places.queued(s.f.OrgID, s.f.MemberID) == startsAtOnce+1 }, 10*time.Second, time.Millisecond)
	var busy []func()
	for range s.pool.Config().MaxConns {
		conn, err := s.pool.Acquire(t.Context())
		require.NoError(t, err)
		busy = append(busy, conn.Release)
	}
	time.Sleep(blindWait + 200*time.Millisecond) // the question waits for a connection
	free()
	require.Eventually(t, func() bool { return places.queued(uuid.Nil, s.f.MemberID) == 1 }, 10*time.Second, time.Millisecond)
	for _, release := range busy {
		release()
	}
	require.ErrorIs(t, <-got, errTooManyStarts)
}
