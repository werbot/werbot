package app

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/tunnel"
)

// waitOpen tries again only for too many open sessions, openRetry after the
// refusal and after each try, until one ends, wait is over or the call is canceled.
func TestWaitOpen(t *testing.T) {
	const wait = openWait - time.Millisecond // so that no try falls on its end
	other := errors.New("other")
	tooMany := func(until int, then error) func(int) error {
		return func(try int) error {
			if try < until {
				return agentic.ErrTooManyOpen
			}
			return then
		}
	}
	always := func(err error) func(int) error { return func(int) error { return err } }
	for _, tc := range []struct {
		name   string
		cancel time.Duration // of the call; 0: never
		answer func(try int) error
		tries  int
		took   time.Duration
		want   error
	}{
		{"free", 0, always(nil), 1, openRetry, nil},
		{"freed", 0, tooMany(4, nil), 4, 4 * openRetry, nil},
		{"never freed", 0, always(agentic.ErrTooManyOpen), 39, 2*time.Second - time.Millisecond, agentic.ErrTooManyOpen},
		{"max_actions", 0, always(agentic.ErrLimitExceeded), 1, openRetry, agentic.ErrLimitExceeded},
		{"ended run", 0, always(agentic.ErrRunNotActive), 1, openRetry, agentic.ErrRunNotActive},
		{"other after a wait", 0, tooMany(2, other), 2, 2 * openRetry, other},
		{"canceled", 70 * time.Millisecond, always(agentic.ErrTooManyOpen), 1, 70 * time.Millisecond, agentic.ErrTooManyOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel > 0 {
					time.AfterFunc(tc.cancel, cancel)
				}
				tries, begin := 0, time.Now()
				_, err := waitOpen(ctx, wait, func(context.Context) (uuid.UUID, error) { tries++; return uuid.New(), tc.answer(tries) })
				require.ErrorIs(t, err, tc.want)
				assert.Equal(t, tc.took, time.Since(begin))
				assert.Equal(t, tc.tries, tries)
			})
		})
	}
}

// waiting is the start of the stage with a wait of its own, on an instance
// that decides again.
func (s agentStage) waiting(t *testing.T, wait time.Duration) func(ctx context.Context, run uuid.UUID) (uuid.UUID, error) {
	t.Helper()
	s.exec(t, "UPDATE gateway_instance SET connectors = ARRAY['ssh', 'session-recheck'] WHERE id = $1", s.f.InstanceID)
	d := s.d.Sessions.(tunnelSessions)
	d.openWait = wait
	return func(ctx context.Context, run uuid.UUID) (uuid.UUID, error) {
		return d.Start(ctx, tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID, InstanceID: s.f.InstanceID,
			UserID: s.f.MemberID, ResourceID: s.f.ResourceID, ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "exec", Command: "ls", AgentRunID: &run})
	}
}

// audited counts the session.start events of run.
func (s agentStage) audited(t *testing.T, run uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(context.Background(), `SELECT count(*) FROM audit_event e JOIN session s
		ON e.data->>'session_id' = s.id::text WHERE e.action = 'session.start' AND s.agent_run_id = $1`, run).Scan(&n))
	return n
}

// The start waits for a slot of max_concurrent without holding the run, and is
// recorded once however often it tried; a session that stays open refuses it.
func TestStartSessionWaitsForSlot(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 100, 1)
	first, err := s.waiting(t, time.Minute)(ctx, run)
	require.NoError(t, err)

	begin := time.Now()
	_, err = s.waiting(t, 300*time.Millisecond)(ctx, run)
	assertFailedPrecondition(t, err, "agent limit exceeded")
	assert.GreaterOrEqual(t, time.Since(begin), 300*time.Millisecond)
	assert.Equal(t, 1, s.sessionsOf(t, run))

	canceled, cancel := context.WithCancel(ctx)
	time.AfterFunc(100*time.Millisecond, cancel)
	begin = time.Now()
	_, err = s.waiting(t, time.Minute)(canceled, run)
	require.Error(t, err)
	assert.Less(t, time.Since(begin), 5*time.Second)

	started, start := make(chan error, 1), s.waiting(t, time.Minute)
	go func() { _, err := start(ctx, run); started <- err }()
	time.Sleep(4 * openRetry)
	require.Eventually(t, func() bool { // between two tries nothing holds the run
		_, err := s.sys.Exec(ctx, "SELECT 1 FROM agent_run WHERE id = $1 FOR UPDATE NOWAIT", run)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)
	select {
	case err := <-started:
		t.Fatalf("started past the limit: %v", err)
	default:
	}
	s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", first)
	require.NoError(t, <-started)
	assert.Equal(t, 2, s.sessionsOf(t, run))
	assert.Equal(t, 2, s.audited(t, run))
	var actions int
	require.NoError(t, s.sys.QueryRow(ctx, "SELECT actions FROM agent_run WHERE id = $1", run).Scan(&actions))
	assert.Equal(t, 2, actions, "a refused try counts no action")
}

// Only an instance whose last heartbeat had the capability lets a start wait;
// any other gateway, an older one or one of an unknown version, is refused at once.
func TestStartSessionOldGatewayRefusedAtOnce(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 100, 1)
	start := s.waiting(t, time.Minute)
	_, err := start(ctx, run)
	require.NoError(t, err)
	for _, reported := range [][]string{{}, {"ssh", "ssh-hostcert", "ssh-relay"}} { // nothing reported; what 1.2 reports and more
		s.exec(t, "UPDATE gateway_instance SET connectors = $1 WHERE id = $2", reported, s.f.InstanceID)
		begin := time.Now()
		_, err = start(ctx, run)
		assertFailedPrecondition(t, err, "agent limit exceeded")
		assert.Less(t, time.Since(begin), 10*time.Second)
	}
	assert.Equal(t, 1, s.sessionsOf(t, run))
}

// The reason of the run wins over the limit: a run locked during the wait
// refuses the start with its own text and leaves no session.
func TestStartSessionLockedDuringWait(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	agent := dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1")
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, agent, 100, 1)
	start := s.waiting(t, time.Minute)
	first, err := start(ctx, run)
	require.NoError(t, err)
	refused := make(chan error, 1)
	go func() { _, err := start(ctx, run); refused <- err }()
	time.Sleep(4 * openRetry)
	select {
	case err := <-refused:
		t.Fatalf("the start did not wait: %v", err)
	default:
	}
	s.f.Lock(t, s.pool, "agent", &agent)
	s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", first) // the slot is free too
	assertFailedPrecondition(t, <-refused, "agent run is not active")
	assert.Equal(t, 1, s.sessionsOf(t, run))
}

// At most maxWaiting starts wait on a replica; one more is refused at once,
// and a start that has ended makes room.
func TestStartSessionWaitingBound(t *testing.T) {
	s := newAgentStage(t)
	require.Equal(t, 64, cap(s.d.Sessions.(tunnelSessions).waiting))
	d := s.d.Sessions.(tunnelSessions)
	d.waiting = make(chan struct{}, 1)
	s.d.Sessions = d
	ctx := context.Background()
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 100, 1)
	start := s.waiting(t, time.Minute)
	_, err := start(ctx, run)
	require.NoError(t, err)
	for range 2 { // the second round shows that the first waiter left
		canceled, cancel := context.WithCancel(ctx)
		waited := make(chan error, 1)
		go func() { _, err := start(canceled, run); waited <- err }()
		require.Eventually(t, func() bool { return len(d.waiting) == 1 }, 5*time.Second, time.Millisecond)
		begin := time.Now()
		_, err = start(ctx, run)
		assertFailedPrecondition(t, err, "agent limit exceeded")
		assert.Less(t, time.Since(begin), 10*time.Second)
		cancel()
		require.Error(t, <-waited)
		require.Empty(t, d.waiting)
	}
}

// Starts that wait at once never open more sessions than the limit; each
// gets its turn as the others end. A session stays open until the test ends
// it, so the outcome does not depend on how fast the machine is.
func TestStartSessionWaitKeepsLimit(t *testing.T) {
	const limit, starts = 2, 12
	s := newAgentStage(t)
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 100, limit)
	start, probe := s.waiting(t, time.Minute), s.waiting(t, 2*openRetry)
	ctx, cancel := context.WithCancel(context.Background())
	type answer struct {
		id  uuid.UUID
		err error
	}
	answers := make(chan answer, starts)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	for range starts {
		wg.Go(func() {
			id, err := start(ctx, run)
			answers <- answer{id, err}
		})
	}
	var held []uuid.UUID // the open sessions, oldest first
	started := func() {
		t.Helper()
		a := <-answers
		require.NoError(t, a.err)
		held = append(held, a.id)
	}
	open := func() (n int) {
		t.Helper()
		require.NoError(t, s.sys.QueryRow(ctx, "SELECT count(*) FROM session WHERE agent_run_id = $1 AND ended_at IS NULL", run).Scan(&n))
		return n
	}
	for range limit {
		started()
	}
	_, err := probe(ctx, run) // one more finds no slot, however late the others are
	assertFailedPrecondition(t, err, "agent limit exceeded")
	require.Equal(t, limit, open())
	for range starts - limit {
		s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", held[0])
		held = held[1:]
		started()
		require.Equal(t, limit, open())
	}
	assert.Equal(t, starts, s.sessionsOf(t, run))
}

// max_actions and a run that ended refuse without the wait, also while the run
// has too many open sessions.
func TestStartSessionRefusesAtOnce(t *testing.T) {
	s := newAgentStage(t)
	run := dbtest.AgentRun(t, s.pool, s.f.OrgID, dbtest.Agent(t, s.pool, s.f.OrgID, s.f.MemberID, "a1"), 1, 1)
	start := s.waiting(t, time.Minute)
	_, err := start(context.Background(), run)
	require.NoError(t, err)
	refusedAtOnce := func(text string) {
		t.Helper()
		fastest := time.Hour // of several, so that a busy machine does not count as a wait
		for range 10 {
			begin := time.Now()
			_, err := start(context.Background(), run)
			assertFailedPrecondition(t, err, text)
			fastest = min(fastest, time.Since(begin))
		}
		assert.Less(t, fastest, openRetry)
	}
	refusedAtOnce("agent limit exceeded")
	s.exec(t, "UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = 'client_exit' WHERE id = $1", run)
	refusedAtOnce("agent run is not active")
}
