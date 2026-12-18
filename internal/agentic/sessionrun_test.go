package agentic_test

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// mcpSession seeds an agent "claude" of the member and a live MCP session bound to it.
func mcpSession(t testing.TB, pool *pgxpool.Pool, f dbtest.Fixture) (agent, session uuid.UUID) {
	t.Helper()
	agent = dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	return agent, f.MCPSession(t, pool, f.MemberID, agent)
}

func runCount(t testing.TB, sys *pgxpool.Pool, session uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, sys.QueryRow(bg, "SELECT count(*) FROM agent_run WHERE cli_session_id = $1", session).Scan(&n))
	return n
}

func TestRunForSessionStartsOnce(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent, session := mcpSession(t, pool, f)

	run, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, agent, run.AgentID)
	assert.Equal(t, "claude-code", run.Client)
	assert.Equal(t, "running", run.Status)
	assert.Equal(t, agentic.DefaultMaxRows, run.MaxRows, "the database limits of CheckRun")
	var linked uuid.UUID
	require.NoError(t, sys.QueryRow(bg, "SELECT cli_session_id FROM agent_run WHERE id = $1", run.ID).Scan(&linked))
	assert.Equal(t, session, linked)
	started := events(t, sys, "agent.run.start")
	require.Len(t, started, 1)
	assert.Equal(t, session.String(), started[0].Data["cli_session_id"])

	again, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, run.ID, again.ID, "a live run is reused")
	assert.Equal(t, 1, runCount(t, sys, session))
}

// The live run's read carries its sponsor's current role, none while the
// sponsor is disabled; a sponsor who left the organization takes the agent
// and its sessions along (FK cascade): the next call is ErrUnauthenticated
// and starts no run.
func TestRunForSessionSponsorRole(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	_, session := mcpSession(t, pool, f)
	run, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Empty(t, run.SponsorRole, "a new run is not read with its sponsor")

	live, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, run.ID, live.ID)
	assert.Equal(t, "member", live.SponsorRole)
	exec(t, sys, "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", f.OrgID, f.MemberID)
	live, err = svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, "admin", live.SponsorRole, "read at every call")

	exec(t, sys, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", f.OrgID, f.MemberID)
	live, err = svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, run.ID, live.ID)
	assert.Empty(t, live.SponsorRole, "a disabled sponsor has no role: the caller asks Membership")
	exec(t, sys, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1 AND user_id = $2", f.OrgID, f.MemberID)

	exec(t, sys, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", f.OrgID, f.MemberID)
	_, err = svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	assert.Zero(t, runCount(t, sys, session))
}

func TestRunForSessionConcurrent(t *testing.T) {
	pool, url := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	pool2, err := pgxpool.New(bg, url)
	require.NoError(t, err)
	t.Cleanup(pool2.Close)
	svc := agentic.New(pool, &dbtest.Mails{}, agentic.Config{})
	second := agentic.New(pool2, &dbtest.Mails{}, agentic.Config{})
	_, session := mcpSession(t, pool, f)
	ids := make(chan uuid.UUID, 20)
	var wg sync.WaitGroup
	for _, s := range []*agentic.Service{svc, second} {
		for range 10 {
			wg.Go(func() {
				run, err := s.RunForSession(bg, f.OrgID, session, "claude-code")
				assert.NoError(t, err)
				ids <- run.ID
			})
		}
	}
	wg.Wait()
	close(ids)
	seen := map[uuid.UUID]bool{}
	for id := range ids {
		seen[id] = true
	}
	assert.Len(t, seen, 1, "every caller got the one run")
	assert.Equal(t, 1, runCount(t, sys, session))
}

func TestRunForSessionAfterEnd(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	_, session := mcpSession(t, pool, f)
	first, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)

	end(t, sys, first.ID, "1 minute")
	second, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.NotEqual(t, first.ID, second.ID, "an ended run gets a new one")
	assert.Equal(t, "ended", stateOf(t, sys, first.ID).Status)

	exec(t, sys, "UPDATE agent_run SET expires_at = now() - interval '1 second' WHERE id = $1", second.ID)
	third, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.NotEqual(t, second.ID, third.ID, "an expired run gets a new one")
	assert.Equal(t, "running", stateOf(t, sys, second.ID).Status, "the old run is left as it is")
	assert.Equal(t, 3, runCount(t, sys, session))
}

func TestRunForSessionPausedNotReplaced(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	_, session := mcpSession(t, pool, f)
	run, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	pause(t, sys, run.ID, agentic.PauseAfterDenials)

	_, err = svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.ErrorIs(t, err, agentic.ErrRunNotActive)
	assert.ErrorContains(t, err, "agent run is paused")
	assert.Equal(t, 1, runCount(t, sys, session), "no new run")

	require.NoError(t, svc.ResumeRun(bg, f.Principal(f.MemberID), run.ID))
	again, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.Equal(t, run.ID, again.ID, "a resumed run is the session's again")

	pause(t, sys, run.ID, agentic.PauseAfterDenials)
	exec(t, sys, "UPDATE agent_run SET expires_at = now() - interval '1 second' WHERE id = $1", run.ID)
	fresh, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	assert.NotEqual(t, run.ID, fresh.ID, "a paused run past its expiry gets a new run")
	assert.Equal(t, 2, runCount(t, sys, session))
}

func TestRunForSessionRejects(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent, session := mcpSession(t, pool, f)
	call := func(org, id uuid.UUID) error {
		_, err := svc.RunForSession(bg, org, id, "claude-code")
		return err
	}

	assert.ErrorIs(t, call(f.OrgID, uuid.New()), apperr.ErrUnauthenticated, "unknown session")
	assert.ErrorIs(t, call(dbtest.Seed(t, pool).OrgID, session), apperr.ErrUnauthenticated, "another organization")
	noAgent := f.MCPSession(t, pool, f.MemberID, agent)
	exec(t, sys, "UPDATE cli_session SET agent_id = NULL WHERE id = $1", noAgent)
	assert.ErrorIs(t, call(f.OrgID, noAgent), apperr.ErrUnauthenticated, "a session without an agent")
	exec(t, sys, "UPDATE cli_session SET expires_at = now() - interval '1 second' WHERE id = $1", noAgent)
	assert.ErrorIs(t, call(f.OrgID, noAgent), apperr.ErrUnauthenticated, "an expired session")
	profile := f.MCPSession(t, pool, f.MemberID, agent)
	exec(t, sys, "UPDATE cli_session SET client_id = 'werbot-cli' WHERE id = $1", profile)
	assert.ErrorIs(t, call(f.OrgID, profile), apperr.ErrUnauthenticated, "an agent profile session")
	assert.Zero(t, runCount(t, sys, profile), "a profile session gets no run")
	exchanged := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 1)
	exec(t, sys, "UPDATE agent_run SET cli_session_id = $1 WHERE id = $2", profile, exchanged)
	assert.ErrorIs(t, call(f.OrgID, profile), apperr.ErrUnauthenticated, "a profile session with a run it exchanged")
	_, err := svc.RunForSession(bg, f.OrgID, session, "")
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument, "an empty client")

	for target, id := range map[string]*uuid.UUID{"agent": &agent, "agents_of_user": &f.MemberID, "all_agents": nil} {
		lock := f.Lock(t, pool, target, id)
		assert.ErrorIs(t, call(f.OrgID, session), apperr.ErrPermissionDenied, "lock "+target)
		exec(t, sys, "DELETE FROM lock WHERE id = $1", lock)
	}
	assert.Zero(t, runCount(t, sys, session), "a refused call leaves no run")

	exec(t, sys, "UPDATE agent SET status = 'frozen' WHERE id = $1", agent)
	assert.ErrorIs(t, call(f.OrgID, session), apperr.ErrPermissionDenied, "a frozen agent")
	exec(t, sys, "UPDATE agent SET status = 'active' WHERE id = $1", agent)

	run, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(t, err)
	exec(t, sys, "UPDATE agent SET status = 'frozen' WHERE id = $1", agent)
	assert.ErrorIs(t, call(f.OrgID, session), apperr.ErrPermissionDenied, "a frozen agent with a live run")
	exec(t, sys, "UPDATE agent SET status = 'active' WHERE id = $1", agent)
	f.Lock(t, pool, "agent_run", &run.ID)
	assert.ErrorIs(t, call(f.OrgID, session), apperr.ErrPermissionDenied, "a locked live run")

	exec(t, sys, "UPDATE cli_session SET revoked_at = now() WHERE id = $1", session)
	assert.ErrorIs(t, call(f.OrgID, session), apperr.ErrUnauthenticated, "a revoked session with a live run")
}

func TestPreviewAgent(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	want := agentic.Limits{MaxActions: agentic.DefaultMaxActions, MaxDuration: agentic.DefaultMaxDuration,
		MaxConcurrent: agentic.DefaultMaxConcurrent, MaxRows: agentic.DefaultMaxRows, MaxResultBytes: agentic.DefaultMaxResultBytes,
		StatementTimeout: agentic.DefaultStatementTimeout, MaxQueries: agentic.DefaultMaxQueries}

	got, err := svc.PreviewAgent(bg, f.OrgID, f.MemberID, "claude")
	require.NoError(t, err)
	assert.Equal(t, want, got, "no agent: the defaults")
	var n int
	require.NoError(t, sys.QueryRow(bg, "SELECT count(*) FROM agent").Scan(&n))
	assert.Zero(t, n, "a preview creates nothing")

	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	exec(t, sys, `UPDATE agent SET limits = '{"max_actions": 7, "max_duration": 600}' WHERE id = $1`, agent)
	got, err = svc.PreviewAgent(bg, f.OrgID, f.MemberID, "claude")
	require.NoError(t, err)
	assert.Equal(t, 7, got.MaxActions)
	assert.Equal(t, 10*time.Minute, got.MaxDuration)
	assert.Equal(t, want.MaxRows, got.MaxRows)

	got, err = svc.PreviewAgent(bg, f.OrgID, f.OtherMemberID, "claude")
	require.NoError(t, err)
	assert.Equal(t, want, got, "another sponsor's agent is not seen")
	got, err = svc.PreviewAgent(bg, dbtest.Seed(t, pool).OrgID, f.MemberID, "claude")
	require.NoError(t, err)
	assert.Equal(t, want, got, "another organization's agent is not seen")
	_, err = svc.PreviewAgent(bg, f.OrgID, f.MemberID, "Bad Name")
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)
}

// BenchmarkRunForSessionWarm: a live run takes the fast path (one read).
func BenchmarkRunForSessionWarm(b *testing.B) {
	pool, _ := dbtest.New(b)
	f := dbtest.Seed(b, pool)
	svc := agentic.New(pool, &dbtest.Mails{}, agentic.Config{})
	_, session := mcpSession(b, pool, f)
	_, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
	require.NoError(b, err)
	lat := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for b.Loop() {
		start := time.Now()
		if _, err := svc.RunForSession(bg, f.OrgID, session, "claude-code"); err != nil {
			b.Fatal(err)
		}
		lat = append(lat, time.Since(start))
	}
	b.StopTimer()
	if len(lat) == 0 {
		return
	}
	slices.Sort(lat)
	p99 := lat[len(lat)*99/100]
	b.ReportMetric(float64(p99)/float64(time.Millisecond), "p99-ms")
	if p99 > 2*time.Millisecond {
		b.Fatalf("p99 %v over 2 ms", p99)
	}
}
